// Package live is the bounded pub/sub hub behind the Socket.IO endpoint.
//
// Immich clients keep a long-poll open on GET /api/socket.io and expect the
// server to hand them Engine.IO v4 packets as soon as an upload, delete, trash
// or metadata event happens. The API cannot answer that from the request
// handler: the event happens on another goroutine, often on another connection.
//
// The hub therefore keeps a small table of polling sessions and a bounded queue
// per session. Every limit here is deliberate. A phone that loses its network
// leaves a session behind that nothing will ever drain, and an unbounded queue
// would then grow until the process is killed, so a queue holds at most
// queueCap events and drops the oldest to make room. A session that stops
// polling is reaped after sessionTTL. A hub holds at most maxSessions sessions.
//
// Publish never blocks and never encodes when nobody is listening: the session
// table is consulted first, so the cost of a write on a server with no
// connected clients is one mutex acquire.
package live

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Engine.IO v4 packet prefixes. The hub only ever emits Socket.IO EVENT
// packets, but the constants are named so the framing below reads as the
// protocol rather than as string literals.
const (
	// packetPing is the Engine.IO ping the client answers with a pong. A poll
	// that has nothing to deliver answers with it so the connection stays open.
	packetPing = "2"
	// packetNoop is "no operation", the answer to a poll that has nothing to
	// say and must not be answered with a ping.
	packetNoop = "6"
	// packetEventPrefix is Engine.IO message (4) carrying Socket.IO EVENT (2).
	packetEventPrefix = "42"
	// packetSeparator separates packets in one polling payload.
	packetSeparator = "\x1e"
)

// Limits of the hub. They are constants rather than options because the host
// this runs on has one gigabyte of memory, and there is no configuration
// scenario in which a larger queue is the right answer.
const (
	// maxSessions is the total number of concurrent polling sessions.
	maxSessions = 64
	// queueCap is the number of events one session may have queued. When it is
	// reached the oldest event is dropped: a slow client loses a stale asset
	// update and recovers by refreshing, instead of growing the server's heap
	// without limit.
	queueCap = 16
	// sessionTTL is how long a session may go without polling before it is
	// reaped. Clients poll at least every pingInterval (25s), so a minute
	// without a poll means the client is gone.
	sessionTTL = 60 * time.Second
)

// Event is one Socket.IO event: the name the client listens for and the payload
// it is handed.
type Event struct {
	Name    string
	Payload any
}

// session is one polling session. queue holds already-encoded packets, so a
// publish encodes once and copies nothing per session.
type session struct {
	sid    string
	userID string
	mu     sync.Mutex
	queue  []string
	wake   chan struct{}
	closed bool
	// lastSeen is Unix nanoseconds of the last publish or poll. It is atomic
	// rather than guarded by mu because the reaper reads it for every session
	// under the hub lock while publishers write it under their own.
	lastSeen atomic.Int64
}

// Hub is the session table. The zero value is not usable; call New.
type Hub struct {
	mu       sync.Mutex
	sessions map[string]*session
	closed   bool
	closeCh  chan struct{}
	sidSeq   atomic.Uint64

	// now is time.Now, except in tests that need to age a session out.
	now func() time.Time
}

// New returns an empty hub.
func New() *Hub {
	return &Hub{
		sessions: make(map[string]*session),
		closeCh:  make(chan struct{}),
		now:      time.Now,
	}
}

// OpenSession registers a polling session for userID and returns its id.
//
// ok is false when the hub is at maxSessions even after expired sessions have
// been reaped, or when the hub has been closed. The caller answers such a
// request with a plain Engine.IO error rather than a session.
func (h *Hub) OpenSession(userID string) (sid string, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return "", false
	}
	h.reapLocked(h.now())
	if len(h.sessions) >= maxSessions {
		return "", false
	}
	s := &session{
		sid:    h.newSIDLocked(),
		userID: userID,
		wake:   make(chan struct{}, 1),
	}
	s.touch(h.now())
	h.sessions[s.sid] = s
	return s.sid, true
}

// CloseSession removes sid and wakes anyone blocked in Poll on it. Closing a
// session that is already gone does nothing, so a handler that closes in a
// defer after the client disconnected does not need to know.
func (h *Hub) CloseSession(sid string) {
	h.mu.Lock()
	s := h.sessions[sid]
	delete(h.sessions, sid)
	h.mu.Unlock()
	if s != nil {
		s.close()
	}
}

// Publish encodes one Socket.IO event and queues it for every live session of
// userID, or for every session when userID is empty (a server-wide event such
// as on_server_version).
//
// It never blocks: a session whose queue is full drops its oldest event. It
// never fails either; a payload that cannot be encoded is dropped, because the
// caller is a write handler whose success must not depend on a client's
// connection.
func (h *Hub) Publish(userID, eventName string, payload any) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	// The common case on a quiet server: nobody is polling, so the write
	// handler pays for one mutex acquire and nothing else.
	if len(h.sessions) == 0 {
		h.mu.Unlock()
		return
	}
	now := h.now()
	h.reapLocked(now)
	targets := make([]*session, 0, len(h.sessions))
	for _, s := range h.sessions {
		if userID == "" || s.userID == userID {
			targets = append(targets, s)
		}
	}
	h.mu.Unlock()
	if len(targets) == 0 {
		return
	}

	packet, err := encodeEvent(Event{Name: eventName, Payload: payload})
	if err != nil {
		return
	}
	for _, s := range targets {
		s.push(packet, now)
	}
}

// EnqueueRaw queues an already-framed Engine.IO packet on sid. The API uses it
// for the Socket.IO namespace connect ack, which is not one of the events
// Publish frames. It reports whether the session still exists; a queue that is
// full drops its oldest entry, exactly as Publish does.
func (h *Hub) EnqueueRaw(sid, packet string) bool {
	if strings.TrimSpace(sid) == "" || packet == "" || h.isClosed() {
		return false
	}
	s := h.session(sid)
	if s == nil {
		return false
	}
	s.push(packet, h.now())
	return true
}

// Poll drains sid's queue, waiting up to wait for the first event when it is
// empty. It returns as soon as the queue has something, the deadline passes,
// ctx is cancelled, or the hub is closed, which is what lets a SIGTERM shut the
// server down without waiting out every open long-poll.
//
// ok is false only when the session no longer exists, either because it was
// closed or because the hub was. A cancelled ctx or an expired wait returns
// ok = true with no packets: the caller answers that poll with a ping and the
// client comes back.
func (h *Hub) Poll(ctx context.Context, sid string, wait time.Duration) (packets []string, ok bool) {
	s := h.session(sid)
	if s == nil {
		return nil, false
	}
	deadline := time.Now().Add(wait)
	for {
		packets, ok = s.drain(h.now())
		if !ok {
			return nil, false
		}
		if len(packets) > 0 {
			return packets, true
		}
		if h.isClosed() {
			return nil, false
		}
		if wait <= 0 {
			return nil, true
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, true
		}
		timer := time.NewTimer(remaining)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, true
		case <-h.closeCh:
			timer.Stop()
			return nil, false
		case <-s.wake:
			timer.Stop()
			// Either a publish landed or the session was closed. The drain at
			// the top of the loop tells the two apart.
		case <-timer.C:
			return nil, true
		}
	}
}

// EncodePollingPayload joins already-framed packets into one polling response
// body. Engine.IO v4 separates packets with the ASCII record separator, and a
// body with nothing in it is a ping, which keeps the client's connection alive.
func EncodePollingPayload(packets []string) string {
	if len(packets) == 0 {
		return packetPing
	}
	return strings.Join(packets, packetSeparator)
}

// encodeEvent frames ev as the Engine.IO v4 packet a Socket.IO client expects:
// message (4) + EVENT (2) + ["name",payload].
func encodeEvent(ev Event) (string, error) {
	name, err := json.Marshal(ev.Name)
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(ev.Payload)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.Grow(len(packetEventPrefix) + len(name) + len(payload) + 3)
	b.WriteString(packetEventPrefix)
	b.WriteByte('[')
	b.Write(name)
	b.WriteByte(',')
	b.Write(payload)
	b.WriteByte(']')
	return b.String(), nil
}

// Close shuts the hub down: every blocked Poll returns at once, and no new
// session can be opened.
func (h *Hub) Close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	close(h.closeCh)
	sessions := make([]*session, 0, len(h.sessions))
	for _, s := range h.sessions {
		sessions = append(sessions, s)
	}
	h.sessions = make(map[string]*session)
	h.mu.Unlock()
	for _, s := range sessions {
		s.close()
	}
}

func (h *Hub) isClosed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closed
}

func (h *Hub) session(sid string) *session {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessions[sid]
}

// reapLocked drops sessions that have not polled within sessionTTL. The caller
// holds h.mu; the sessions leave the table before they are closed so a publish
// racing the reap cannot find them again.
func (h *Hub) reapLocked(now time.Time) {
	var expired []*session
	for sid, s := range h.sessions {
		if s.idle(now) > sessionTTL {
			expired = append(expired, s)
			delete(h.sessions, sid)
		}
	}
	for _, s := range expired {
		s.close()
	}
}

func (h *Hub) newSIDLocked() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "sess-" + strconv.FormatUint(h.sidSeq.Add(1), 10)
	}
	return "sess-" + hex.EncodeToString(b[:])
}

// push appends packet, dropping the oldest event when the queue is full, and
// wakes a waiting poll. The wake is sent under mu because close() closes that
// channel, and a send racing the close would panic.
func (s *session) push(packet string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.touch(now)
	if len(s.queue) >= queueCap {
		copy(s.queue, s.queue[1:])
		s.queue = s.queue[:len(s.queue)-1]
	}
	s.queue = append(s.queue, packet)
	select {
	case s.wake <- struct{}{}:
	default:
		// A wake is already pending, which is all the waiter needs.
	}
}

// drain hands over everything queued and reports whether the session is still
// open. The returned slice is fresh, but the packets are strings, so copying
// the header array does not copy the payloads.
func (s *session) drain(now time.Time) ([]string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, false
	}
	s.touch(now)
	if len(s.queue) == 0 {
		return nil, true
	}
	packets := make([]string, len(s.queue))
	copy(packets, s.queue)
	s.queue = s.queue[:0]
	return packets, true
}

// touch records activity. The reaper compares it against sessionTTL.
func (s *session) touch(now time.Time) {
	s.lastSeen.Store(now.UnixNano())
}

// idle reports how long the session has gone without a publish or a poll.
func (s *session) idle(now time.Time) time.Duration {
	return now.Sub(time.Unix(0, s.lastSeen.Load()))
}

// close marks the session closed and releases a blocked Poll. It is idempotent.
func (s *session) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	close(s.wake)
	s.queue = nil
}
