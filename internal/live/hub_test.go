package live

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

// open is a test shorthand: a session that must open.
func open(t *testing.T, h *Hub, userID string) string {
	t.Helper()
	sid, ok := h.OpenSession(userID)
	if !ok {
		t.Fatalf("OpenSession(%q) refused", userID)
	}
	return sid
}

// pollOnce is a test shorthand: one poll with no wait, which must not be
// allowed to hang.
func pollOnce(t *testing.T, h *Hub, sid string) ([]string, bool) {
	t.Helper()
	packets, ok := h.Poll(context.Background(), sid, 0)
	return packets, ok
}

func TestPublishPollRoundTrip(t *testing.T) {
	h := New()
	defer h.Close()
	sid := open(t, h, "user-a")

	h.Publish("user-a", "on_upload_success", map[string]any{"id": "asset-1"})
	packets, ok := pollOnce(t, h, sid)
	if !ok {
		t.Fatal("poll closed a live session")
	}
	if len(packets) != 1 {
		t.Fatalf("got %d packets, want 1: %q", len(packets), packets)
	}
	const want = `42["on_upload_success",{"id":"asset-1"}]`
	if packets[0] != want {
		t.Fatalf("packet = %q, want %q", packets[0], want)
	}

	// The queue is drained: a second poll returns nothing but stays open.
	packets, ok = pollOnce(t, h, sid)
	if !ok || len(packets) != 0 {
		t.Fatalf("second poll = %q, %v; want empty and open", packets, ok)
	}
}

func TestPollWaitsForFirstEvent(t *testing.T) {
	h := New()
	defer h.Close()
	sid := open(t, h, "user-a")

	go func() {
		time.Sleep(20 * time.Millisecond)
		h.Publish("user-a", "on_asset_delete", map[string]any{"ids": []string{"a"}})
	}()

	start := time.Now()
	packets, ok := h.Poll(context.Background(), sid, 2*time.Second)
	if !ok || len(packets) != 1 {
		t.Fatalf("poll = %q, %v; want one packet", packets, ok)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("poll waited %v for a published event", elapsed)
	}
	if want := `42["on_asset_delete",{"ids":["a"]}]`; packets[0] != want {
		t.Fatalf("packet = %q, want %q", packets[0], want)
	}
}

func TestPollTimesOutWithPing(t *testing.T) {
	h := New()
	defer h.Close()
	sid := open(t, h, "user-a")

	start := time.Now()
	packets, ok := h.Poll(context.Background(), sid, 30*time.Millisecond)
	elapsed := time.Since(start)
	if !ok {
		t.Fatal("poll closed a live session on timeout")
	}
	if len(packets) != 0 {
		t.Fatalf("timeout returned packets: %q", packets)
	}
	if elapsed < 20*time.Millisecond {
		t.Fatalf("poll returned after %v, before its wait elapsed", elapsed)
	}
	if body := EncodePollingPayload(packets); body != "2" {
		t.Fatalf("empty polling payload = %q, want ping %q", body, "2")
	}
}

func TestEncodePollingPayloadSeparator(t *testing.T) {
	body := EncodePollingPayload([]string{`42["a",1]`, `42["b",2]`})
	if want := "42[\"a\",1]\x1e42[\"b\",2]"; body != want {
		t.Fatalf("payload = %q, want %q", body, want)
	}
	if strings.Count(body, "\x1e") != 1 {
		t.Fatalf("payload %q does not use exactly one record separator", body)
	}
	if got := EncodePollingPayload(nil); got != "2" {
		t.Fatalf("empty payload = %q, want %q", got, "2")
	}
}

func TestEncodeEventFraming(t *testing.T) {
	got, err := encodeEvent(Event{Name: "on_server_version", Payload: map[string]string{"major": "1"}})
	if err != nil {
		t.Fatalf("encodeEvent: %v", err)
	}
	if want := `42["on_server_version",{"major":"1"}]`; got != want {
		t.Fatalf("packet = %q, want %q", got, want)
	}
	if !strings.HasPrefix(got, "42[") {
		t.Fatalf("packet %q is not an Engine.IO v4 Socket.IO EVENT", got)
	}

	// A nil payload is still valid JSON, and the name is escaped rather than
	// pasted, so a quote in an event name cannot break the frame.
	got, err = encodeEvent(Event{Name: `a"b`, Payload: nil})
	if err != nil {
		t.Fatalf("encodeEvent(nil payload): %v", err)
	}
	if want := `42["a\"b",null]`; got != want {
		t.Fatalf("packet = %q, want %q", got, want)
	}

	// The frame is one JSON array after the two-byte prefix.
	var decoded []json.RawMessage
	if err := json.Unmarshal([]byte(got[len(packetEventPrefix):]), &decoded); err != nil {
		t.Fatalf("frame after the prefix is not JSON: %v", err)
	}
	if len(decoded) != 2 {
		t.Fatalf("event frame has %d elements, want 2", len(decoded))
	}
}

func TestDropOldestOnOverflow(t *testing.T) {
	h := New()
	defer h.Close()
	sid := open(t, h, "user-a")

	total := queueCap + 3
	for i := 0; i < total; i++ {
		h.Publish("user-a", "on_asset_update", i)
	}

	packets, ok := pollOnce(t, h, sid)
	if !ok {
		t.Fatal("poll closed a live session")
	}
	if len(packets) != queueCap {
		t.Fatalf("queue held %d packets, want the cap %d", len(packets), queueCap)
	}
	// The three oldest events were dropped to make room for the newest.
	if want := `42["on_asset_update",3]`; packets[0] != want {
		t.Fatalf("oldest retained packet = %q, want %q", packets[0], want)
	}
	if want := `42["on_asset_update",18]`; packets[len(packets)-1] != want {
		t.Fatalf("newest packet = %q, want %q", packets[len(packets)-1], want)
	}
}

func TestMaxSessionsAndReaping(t *testing.T) {
	h := New()
	defer h.Close()

	sids := make([]string, 0, maxSessions)
	for i := 0; i < maxSessions; i++ {
		sids = append(sids, open(t, h, "user-a"))
	}
	if _, ok := h.OpenSession("user-a"); ok {
		t.Fatalf("opened session %d, past the cap of %d", maxSessions+1, maxSessions)
	}

	// Age every session past its TTL. Opening another one reaps them first, so
	// the cap is not a permanent refusal after a fleet of phones went away.
	real := h.now
	h.now = func() time.Time { return real().Add(sessionTTL + time.Second) }

	sid, ok := h.OpenSession("user-a")
	if !ok {
		t.Fatalf("OpenSession refused %d seconds after the last activity", sessionTTL/time.Second)
	}
	if len(h.sessions) != 1 {
		t.Fatalf("%d sessions live after the reap, want 1", len(h.sessions))
	}
	for _, old := range sids {
		if _, alive := h.Poll(context.Background(), old, 0); alive {
			t.Fatalf("reaped session %q is still pollable", old)
		}
	}
	if _, alive := h.Poll(context.Background(), sid, 0); !alive {
		t.Fatal("the fresh session was closed")
	}

	// A session that keeps polling is never reaped, even though time moves.
	h.Publish("user-a", "on_person_thumbnail", map[string]string{"id": "p"})
	if packets, alive := h.Poll(context.Background(), sid, 0); !alive || len(packets) != 1 {
		t.Fatalf("active poll = %q, %v; want one packet", packets, alive)
	}
}

func TestUserIsolation(t *testing.T) {
	h := New()
	defer h.Close()
	a := open(t, h, "user-a")
	b := open(t, h, "user-b")

	h.Publish("user-a", "on_upload_success", map[string]string{"id": "a1"})
	h.Publish("user-b", "on_upload_success", map[string]string{"id": "b1"})

	packetsB, ok := pollOnce(t, h, b)
	if !ok || len(packetsB) != 1 {
		t.Fatalf("user-b poll = %q, %v; want one packet", packetsB, ok)
	}
	if want := `42["on_upload_success",{"id":"b1"}]`; packetsB[0] != want {
		t.Fatalf("user-b saw %q, want only its own event %q", packetsB[0], want)
	}

	packetsA, ok := pollOnce(t, h, a)
	if !ok || len(packetsA) != 1 {
		t.Fatalf("user-a poll = %q, %v; want one packet", packetsA, ok)
	}
	if want := `42["on_upload_success",{"id":"a1"}]`; packetsA[0] != want {
		t.Fatalf("user-a saw %q, want only its own event %q", packetsA[0], want)
	}

	// An empty user id is the server-wide broadcast: both users see it, and
	// nobody sees the other user's copy of a private event.
	h.Publish("", "on_server_version", map[string]string{"major": "1"})
	for _, sid := range []string{a, b} {
		packets, ok := pollOnce(t, h, sid)
		if !ok || len(packets) != 1 {
			t.Fatalf("broadcast poll on %q = %q, %v; want one packet", sid, packets, ok)
		}
		if want := `42["on_server_version",{"major":"1"}]`; packets[0] != want {
			t.Fatalf("broadcast packet = %q, want %q", packets[0], want)
		}
	}
}

func TestPublishWithNoSessionsIsFree(t *testing.T) {
	h := New()
	defer h.Close()
	// A write on a server nobody is watching must not panic or encode into a
	// queue that does not exist. A payload json cannot encode is dropped too.
	h.Publish("user-a", "on_upload_success", map[string]string{"id": "x"})
	if n := len(h.sessions); n != 0 {
		t.Fatalf("%d sessions appeared from a publish", n)
	}
	sid := open(t, h, "user-a")
	h.Publish("user-a", "on_upload_success", make(chan int))
	if packets, ok := pollOnce(t, h, sid); !ok || len(packets) != 0 {
		t.Fatalf("unencodable payload produced %q, %v", packets, ok)
	}
}

func TestPollUnblocksOnContextCancel(t *testing.T) {
	h := New()
	defer h.Close()
	sid := open(t, h, "user-a")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var (
		packets []string
		ok      bool
	)
	go func() {
		defer close(done)
		packets, ok = h.Poll(ctx, sid, time.Minute)
	}()

	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cancelling the context did not unblock Poll")
	}
	if !ok {
		t.Fatal("cancelled poll reported a closed session")
	}
	if len(packets) != 0 {
		t.Fatalf("cancelled poll returned packets: %q", packets)
	}
}

func TestPollUnblocksOnHubClose(t *testing.T) {
	h := New()
	sid := open(t, h, "user-a")

	type result struct {
		ok bool
	}
	done := make(chan result, 1)
	go func() {
		_, ok := h.Poll(context.Background(), sid, time.Minute)
		done <- result{ok: ok}
	}()

	time.Sleep(20 * time.Millisecond)
	start := time.Now()
	h.Close()
	select {
	case r := <-done:
		if r.ok {
			t.Fatal("close reported the session as still open")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Hub.Close did not unblock Poll")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Hub.Close took %v to unblock Poll", elapsed)
	}

	// Closing twice, and opening after the close, are both safe no-ops.
	h.Close()
	if _, ok := h.OpenSession("user-a"); ok {
		t.Fatal("opened a session on a closed hub")
	}
	if _, ok := h.Poll(context.Background(), sid, 0); ok {
		t.Fatal("polled a closed session")
	}
}

func TestCloseSessionReleasesAndForgets(t *testing.T) {
	h := New()
	defer h.Close()
	sid := open(t, h, "user-a")
	other := open(t, h, "user-a")

	done := make(chan bool, 1)
	go func() {
		_, ok := h.Poll(context.Background(), sid, time.Minute)
		done <- ok
	}()
	time.Sleep(20 * time.Millisecond)
	h.CloseSession(sid)
	select {
	case ok := <-done:
		if ok {
			t.Fatal("CloseSession did not release the waiting poll")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("CloseSession did not unblock Poll")
	}

	if _, ok := h.Poll(context.Background(), sid, 0); ok {
		t.Fatal("closed session is still pollable")
	}
	if _, ok := h.Poll(context.Background(), other, 0); !ok {
		t.Fatal("closing one session closed another")
	}
	h.CloseSession(sid) // idempotent
	h.CloseSession("sid-that-never-existed")
}

func TestSessionIDsAreUnique(t *testing.T) {
	h := New()
	defer h.Close()
	seen := make(map[string]bool, maxSessions)
	for i := 0; i < maxSessions; i++ {
		sid := open(t, h, "user-a")
		if seen[sid] {
			t.Fatalf("duplicate session id %q", sid)
		}
		seen[sid] = true
	}
}

func TestConcurrentPublishAndPoll(t *testing.T) {
	h := New()
	defer h.Close()

	const pollers = 4
	const publishers = 4
	const perPublisher = 50

	sids := make([]string, 0, pollers)
	for i := 0; i < pollers; i++ {
		sids = append(sids, open(t, h, "user-a"))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Pollers hammer the same sessions until the publishers are done. They
	// cannot count packets: the queue is bounded, so a fast publisher is
	// allowed to drop the oldest event, and a test that expected every event
	// would be testing the absence of the bound.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	received := make([]int, pollers)
	for i := 0; i < pollers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sid := sids[i]
			for {
				select {
				case <-stop:
					return
				default:
				}
				packets, ok := h.Poll(ctx, sid, 5*time.Millisecond)
				if !ok {
					return
				}
				received[i] += len(packets)
			}
		}(i)
	}
	// Publishers race the pollers on the same sessions, and one of them
	// broadcasts to every session.
	go func() {
		var pw sync.WaitGroup
		for p := 0; p < publishers; p++ {
			pw.Add(1)
			go func(p int) {
				defer pw.Done()
				for i := 0; i < perPublisher; i++ {
					if p == 0 {
						h.Publish("", "on_upload_success", map[string]int{"n": i})
						continue
					}
					h.Publish("user-a", "on_asset_update", map[string]int{"n": i})
				}
			}(p)
		}
		pw.Wait()
		// Give the pollers a moment to drain what the publishers queued.
		time.Sleep(20 * time.Millisecond)
		close(stop)
	}()
	// A reaper and a closer race too: a concurrent map write is the bug this
	// test exists to catch.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			sid, ok := h.OpenSession("user-b")
			if ok {
				h.CloseSession(sid)
			}
			time.Sleep(time.Millisecond)
		}
	}()

	waitDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(15 * time.Second):
		t.Fatal("concurrent publish/poll did not finish")
	}

	total := 0
	for _, n := range received {
		total += n
	}
	if total == 0 {
		t.Fatal("no packets reached any poller")
	}
	for _, sid := range sids {
		h.CloseSession(sid)
	}
}
