package api

// Phase 3.12 wiring: the Socket.IO event hub, the optional SMTP relay, the safe
// runtime settings and the streaming integrity reports. Everything here drives
// the real HTTP stack (httptest + SQLite + the local storage backend), so the
// routes, the auth and the wire shapes are covered rather than the handlers.

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/mailer"
	"github.com/andreisugu/stainich/internal/media"
	"github.com/andreisugu/stainich/internal/storage"
	"github.com/andreisugu/stainich/internal/store"
)

// ---------------------------------------------------------------------------
// Fixture
// ---------------------------------------------------------------------------

// w5WiringOptions are the two departures from a default deployment this file
// needs: a relay to send through, and a handler with no storage at all.
type w5WiringOptions struct {
	mailer    *mailer.Config
	noStorage bool
}

type w5WiringServer struct {
	*httptest.Server
	handler     *Handler
	store       *store.Store
	cfg         *config.Config
	storageRoot string
}

// newW5WiringServer serves the API against a real directory tree. The local
// storage backend is deliberate: the integrity walk reads directories and file
// sizes, and an in-memory WebDAV mock would answer PROPFINDs instead of being a
// tree to walk.
func newW5WiringServer(t *testing.T, options w5WiringOptions) *w5WiringServer {
	t.Helper()
	dir := t.TempDir()
	storageRoot := filepath.Join(dir, "storage")
	for _, sub := range []string{"immich/library", "thumbs"} {
		if err := os.MkdirAll(filepath.Join(storageRoot, sub), 0o755); err != nil {
			t.Fatalf("create %s: %v", sub, err)
		}
	}
	st, err := store.Open(filepath.Join(dir, "stainich.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	cfg := &config.Config{
		DataDir:           dir,
		StoragePath:       storageRoot,
		UploadPrefix:      "immich/library",
		EncodedPrefix:     "immich/encoded-video",
		TrashDays:         30,
		StreamTTLSeconds:  21600,
		DefaultStreamMode: "auto",
	}
	secrets := config.Secrets{}
	if err := cfg.SaveSecrets(secrets); err != nil {
		t.Fatalf("save secrets: %v", err)
	}
	var dav *storage.Client
	if !options.noStorage {
		dav, err = storage.NewLocal(storageRoot, "", "", time.Hour)
		if err != nil {
			t.Fatalf("new local storage: %v", err)
		}
	}
	handler := New(Deps{
		Config:  cfg,
		Secrets: &secrets,
		Store:   st,
		Storage: dav,
		Thumbs:  media.NewThumbCache(filepath.Join(dir, "thumbs")),
		Mailer:  options.mailer,
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(func() {
		handler.Close()
		srv.Close()
		_ = st.Close()
	})
	return &w5WiringServer{Server: srv, handler: handler, store: st, cfg: cfg, storageRoot: storageRoot}
}

// ---------------------------------------------------------------------------
// Socket.IO long-polling
// ---------------------------------------------------------------------------

// handshake opens an Engine.IO v4 session and returns its id.
func (fx *w5WiringServer) handshake(t *testing.T, token string) string {
	t.Helper()
	resp, body := w5Do(t, http.MethodGet, fx.URL+"/api/socket.io/?EIO=4&transport=polling", token, nil, nil)
	w5RequireStatus(t, "socket.io handshake", resp, http.StatusOK)
	payload := string(body)
	if !strings.HasPrefix(payload, "0{") {
		t.Fatalf("handshake payload = %q, want an Engine.IO open packet", payload)
	}
	var open struct {
		SID         string `json:"sid"`
		PingTimeout int    `json:"pingTimeout"`
		Upgrades    []any  `json:"upgrades"`
	}
	if err := json.Unmarshal([]byte(payload[1:]), &open); err != nil {
		t.Fatalf("decode open packet %q: %v", payload, err)
	}
	if open.SID == "" {
		t.Fatalf("open packet carries no sid: %q", payload)
	}
	if len(open.Upgrades) != 0 {
		t.Fatalf("open packet offers upgrades %v, want none", open.Upgrades)
	}
	if open.PingTimeout != 20000 {
		t.Fatalf("pingTimeout = %d, want 20000", open.PingTimeout)
	}
	return open.SID
}

// poll performs one GET on sid and returns the packets it carried. It asks for
// gzip on purpose: the long-poll answers text/plain, so the compression
// middleware would otherwise buffer it.
func (fx *w5WiringServer) poll(t *testing.T, token, sid string) string {
	t.Helper()
	resp, body := w5Do(t, http.MethodGet,
		fx.URL+"/api/socket.io/?EIO=4&transport=polling&sid="+sid, token, nil,
		map[string]string{"Accept-Encoding": "gzip"})
	w5RequireStatus(t, "socket.io poll", resp, http.StatusOK)
	if encoding := resp.Header.Get("Content-Encoding"); encoding != "" {
		t.Fatalf("poll answered Content-Encoding %q, want an uncompressed body", encoding)
	}
	if contentType := resp.Header.Get("Content-Type"); contentType != "text/plain; charset=UTF-8" {
		t.Fatalf("poll content type = %q", contentType)
	}
	if cache := resp.Header.Get("Cache-Control"); cache != "no-store" {
		t.Fatalf("poll cache control = %q, want no-store", cache)
	}
	return string(body)
}

// send posts one Engine.IO packet on sid.
func (fx *w5WiringServer) send(t *testing.T, token, sid, packet string) {
	t.Helper()
	resp, body := w5Do(t, http.MethodPost,
		fx.URL+"/api/socket.io/?EIO=4&transport=polling&sid="+sid, token,
		strings.NewReader(packet), map[string]string{"Content-Type": "text/plain;charset=UTF-8"})
	w5RequireStatus(t, "socket.io post", resp, http.StatusOK)
	if got := strings.TrimSpace(string(body)); got != "ok" {
		t.Fatalf("socket.io post body = %q, want ok", got)
	}
}

// requirePacket asserts one poll payload carries want.
func requirePacket(t *testing.T, payload, want string) {
	t.Helper()
	if !strings.Contains(payload, want) {
		t.Fatalf("poll payload %q does not carry %q", payload, want)
	}
}

// TestLiveSocketIOEventStream is the whole Socket.IO story in one pass: the
// handshake, the namespace connect ack, an event for each mutation an Immich
// client listens for, and the Engine.IO close.
func TestLiveSocketIOEventStream(t *testing.T) {
	fx := newW5WiringServer(t, w5WiringOptions{})
	token, _ := signUpAdmin(t, fx.URL)

	sid := fx.handshake(t, token)

	// A Socket.IO v4 client sends the namespace connect and waits for the ack
	// before it subscribes; without one it reconnects forever.
	fx.send(t, token, sid, "40")
	requirePacket(t, fx.poll(t, token, sid), `40{"sid":"`+sid+`"}`)

	// Upload.
	assetID := w5UploadAsset(t, fx.URL, token, "live-stream.jpg", 11)
	payload := fx.poll(t, token, sid)
	requirePacket(t, payload, `42["on_upload_success"`)
	requirePacket(t, payload, `"`+assetID+`"`)

	// Trash.
	resp, _ := w5DoJSON(t, http.MethodDelete, fx.URL+"/api/assets", token,
		map[string]any{"ids": []string{assetID}, "force": false}, nil)
	w5RequireStatus(t, "trash asset", resp, http.StatusNoContent)
	payload = fx.poll(t, token, sid)
	requirePacket(t, payload, `42["on_asset_trash"`)
	requirePacket(t, payload, `"`+assetID+`"`)

	// Restore.
	resp, _ = w5DoJSON(t, http.MethodPost, fx.URL+"/api/trash/restore/assets", token,
		map[string]any{"ids": []string{assetID}}, nil)
	w5RequireStatus(t, "restore asset", resp, http.StatusOK)
	payload = fx.poll(t, token, sid)
	requirePacket(t, payload, `42["on_asset_restore"`)
	requirePacket(t, payload, `"`+assetID+`"`)

	// Metadata update.
	resp, _ = w5DoJSON(t, http.MethodPut, fx.URL+"/api/assets/"+assetID, token,
		map[string]any{"isFavorite": true}, nil)
	w5RequireStatus(t, "update asset", resp, http.StatusOK)
	payload = fx.poll(t, token, sid)
	requirePacket(t, payload, `42["on_asset_update"`)
	requirePacket(t, payload, `"`+assetID+`"`)

	// Permanent delete.
	resp, _ = w5DoJSON(t, http.MethodDelete, fx.URL+"/api/assets", token,
		map[string]any{"ids": []string{assetID}, "force": true}, nil)
	w5RequireStatus(t, "delete asset", resp, http.StatusNoContent)
	payload = fx.poll(t, token, sid)
	requirePacket(t, payload, `42["on_asset_delete"`)
	requirePacket(t, payload, `"`+assetID+`"`)

	// A quiet poll answers the keep-alive ping rather than blocking forever.
	if got := fx.poll(t, token, sid); got != "2" {
		t.Fatalf("idle poll = %q, want the ping packet", got)
	}

	// Engine.IO close: the session is gone afterwards, and a poll on it is the
	// protocol's "unknown session" answer.
	fx.send(t, token, sid, "1")
	resp, body := w5Do(t, http.MethodGet,
		fx.URL+"/api/socket.io/?EIO=4&transport=polling&sid="+sid, token, nil, nil)
	w5RequireStatus(t, "poll a closed session", resp, http.StatusBadRequest)
	if got := w5DecodeMap(t, body)["message"]; got != "Session ID unknown" {
		t.Fatalf("closed session message = %#v", got)
	}
}

// TestLiveSocketIOScopesEventsToTheOwner: an anonymous handshake still gets a
// valid open packet, but it must not receive another user's events.
func TestLiveSocketIOScopesEventsToTheOwner(t *testing.T) {
	fx := newW5WiringServer(t, w5WiringOptions{})

	anonymous := fx.handshake(t, "")
	token, _ := signUpAdmin(t, fx.URL)
	owner := fx.handshake(t, token)

	w5UploadAsset(t, fx.URL, token, "live-scope.jpg", 12)

	if payload := fx.poll(t, anonymous, anonymous); strings.Contains(payload, "on_upload_success") {
		t.Fatalf("anonymous session received another owner's event: %q", payload)
	}
	requirePacket(t, fx.poll(t, token, owner), `42["on_upload_success"`)
}

// TestLiveHubCloseUnblocksPoll: shutdown must not wait out an open long-poll,
// which is why the hub is closed before the HTTP server is asked to drain.
func TestLiveHubCloseUnblocksPoll(t *testing.T) {
	fx := newW5WiringServer(t, w5WiringOptions{})
	token, _ := signUpAdmin(t, fx.URL)
	sid := fx.handshake(t, token)

	target := fx.URL + "/api/socket.io/?EIO=4&transport=polling&sid=" + sid
	status := make(chan int, 1)
	errs := make(chan error, 1)
	go func() {
		req, err := http.NewRequest(http.MethodGet, target, nil)
		if err != nil {
			errs <- err
			return
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			errs <- err
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		status <- resp.StatusCode
	}()

	// Let the poll reach the hub, then close it the way a SIGTERM would.
	time.Sleep(50 * time.Millisecond)
	closedAt := time.Now()
	fx.handler.Close()

	select {
	case err := <-errs:
		t.Fatalf("poll failed: %v", err)
	case code := <-status:
		if waited := time.Since(closedAt); waited > 200*time.Millisecond {
			t.Fatalf("poll returned %v after Close, want under 200ms", waited)
		}
		// The session is gone, so the handler answers the protocol's error.
		if code != http.StatusBadRequest {
			t.Fatalf("poll after Close = %d, want 400", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("poll did not return after the hub was closed")
	}
}

// ---------------------------------------------------------------------------
// SMTP
// ---------------------------------------------------------------------------

// w5MockSMTP is a one-message-at-a-time SMTP relay: enough of RFC 5321 for
// net/smtp to complete a conversation, and it records what it was sent.
type w5MockSMTP struct {
	listener net.Listener
	port     int
	mu       sync.Mutex
	messages []string
	greeted  int
}

func newW5MockSMTP(t *testing.T) *w5MockSMTP {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen smtp: %v", err)
	}
	relay := &w5MockSMTP{listener: listener, port: listener.Addr().(*net.TCPAddr).Port}
	go relay.serve()
	t.Cleanup(func() { _ = listener.Close() })
	return relay
}

func (s *w5MockSMTP) serve() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		go s.converse(conn)
	}
}

func (s *w5MockSMTP) converse(conn net.Conn) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	write := func(line string) { _, _ = io.WriteString(conn, line+"\r\n") }
	write("220 mock.invalid ESMTP")

	var data strings.Builder
	inData := false
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		if inData {
			if strings.TrimRight(line, "\r\n") == "." {
				inData = false
				s.record(data.String())
				data.Reset()
				write("250 2.0.0 queued")
				continue
			}
			data.WriteString(line)
			continue
		}
		command := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(command, "EHLO"), strings.HasPrefix(command, "HELO"):
			s.mu.Lock()
			s.greeted++
			s.mu.Unlock()
			// No STARTTLS: the mailer only uses it when the relay offers it, and
			// a test that speaks TLS covers nothing the standard library does
			// not already own. AUTH PLAIN is advertised because the fixture
			// configures a username.
			write("250-mock.invalid")
			write("250-AUTH PLAIN")
			write("250 8BITMIME")
		case strings.HasPrefix(command, "AUTH"):
			// A one-line "AUTH PLAIN <base64>" carries the credentials already.
			if len(strings.Fields(command)) < 3 {
				write("334 ")
				if _, err := reader.ReadString('\n'); err != nil {
					return
				}
			}
			write("235 2.7.0 Authentication successful")
		case strings.HasPrefix(command, "MAIL FROM"):
			write("250 2.1.0 Ok")
		case strings.HasPrefix(command, "RCPT TO"):
			write("250 2.1.5 Ok")
		case command == "DATA":
			inData = true
			write("354 End data with <CR><LF>.<CR><LF>")
		case command == "RSET", command == "NOOP":
			write("250 2.0.0 Ok")
		case command == "QUIT":
			write("221 2.0.0 Bye")
			return
		default:
			write("250 2.0.0 Ok")
		}
	}
}

func (s *w5MockSMTP) record(message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messages = append(s.messages, message)
}

// message waits for the first delivered message.
func (s *w5MockSMTP) message(t *testing.T) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		if len(s.messages) > 0 {
			message := s.messages[0]
			s.mu.Unlock()
			return message
		}
		s.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the mock relay received no message")
	return ""
}

// TestEmailFeatureFlagAndTestEmailRoute: with no relay the feature is off and
// the trigger refuses; with one, a real message is delivered and the admin
// config never carries the password back.
func TestEmailFeatureFlagAndTestEmailRoute(t *testing.T) {
	t.Run("disabled", func(t *testing.T) {
		fx := newW5WiringServer(t, w5WiringOptions{})
		token, _ := signUpAdmin(t, fx.URL)

		resp, body := w5DoJSON(t, http.MethodGet, fx.URL+"/api/server/features", token, nil, nil)
		w5RequireStatus(t, "features", resp, http.StatusOK)
		if features := w5DecodeMap(t, body); features["email"] != false {
			t.Fatalf("email feature = %#v, want false with no relay", features["email"])
		}

		resp, body = w5DoJSON(t, http.MethodPost, fx.URL+"/api/admin/notifications/test-email", token, nil, nil)
		w5RequireStatus(t, "test email without a relay", resp, http.StatusBadRequest)
		if message := w5DecodeMap(t, body)["message"]; message != "SMTP email is not configured" {
			t.Fatalf("refusal message = %#v", message)
		}

		resp, body = w5DoJSON(t, http.MethodGet, fx.URL+"/api/system-config", token, nil, nil)
		w5RequireStatus(t, "system config", resp, http.StatusOK)
		smtp := w5NestedMap(t, w5DecodeMap(t, body), "notifications", "smtp")
		if smtp["enabled"] != false {
			t.Fatalf("notifications.smtp.enabled = %#v, want false", smtp["enabled"])
		}
	})

	t.Run("enabled", func(t *testing.T) {
		relay := newW5MockSMTP(t)
		fx := newW5WiringServer(t, w5WiringOptions{mailer: &mailer.Config{
			Host:     "127.0.0.1",
			Port:     relay.port,
			Username: "stainich",
			Password: "relay-secret",
			From:     "photos@example.com",
		}})
		token, _ := signUpAdmin(t, fx.URL)

		resp, body := w5DoJSON(t, http.MethodGet, fx.URL+"/api/server/features", token, nil, nil)
		w5RequireStatus(t, "features", resp, http.StatusOK)
		if features := w5DecodeMap(t, body); features["email"] != true {
			t.Fatalf("email feature = %#v, want true with a relay", features["email"])
		}

		// The admin surface reports the relay without ever echoing its secret.
		resp, body = w5DoJSON(t, http.MethodGet, fx.URL+"/api/system-config", token, nil, nil)
		w5RequireStatus(t, "system config", resp, http.StatusOK)
		smtp := w5NestedMap(t, w5DecodeMap(t, body), "notifications", "smtp")
		if smtp["enabled"] != true || smtp["from"] != "photos@example.com" {
			t.Fatalf("notifications.smtp = %#v", smtp)
		}
		transport := w5NestedMap(t, smtp, "transport")
		if transport["host"] != "127.0.0.1" || transport["port"] != float64(relay.port) {
			t.Fatalf("smtp transport = %#v", transport)
		}
		if transport["username"] != "stainich" {
			t.Fatalf("smtp transport username = %#v", transport["username"])
		}
		if transport["secure"] != false {
			t.Fatalf("smtp transport secure = %#v, want false on submission", transport["secure"])
		}
		if password, present := transport["password"]; present && password != "" {
			t.Fatalf("smtp transport leaked a password: %#v", password)
		}

		// A real message, to the address in the body.
		resp, body = w5DoJSON(t, http.MethodPost, fx.URL+"/api/admin/notifications/test-email", token,
			map[string]any{"to": "someone@example.com"}, nil)
		w5RequireStatus(t, "test email", resp, http.StatusOK)
		answer := w5DecodeMap(t, body)
		if answer["to"] != "someone@example.com" || answer["message"] != "Test email sent" {
			t.Fatalf("test email answer = %#v", answer)
		}
		message := relay.message(t)
		for _, want := range []string{
			"To: someone@example.com",
			"From: photos@example.com",
			"Subject: Stainich test email",
			"Content-Type: text/plain; charset=UTF-8",
		} {
			if !strings.Contains(message, want) {
				t.Fatalf("delivered message is missing %q:\n%s", want, message)
			}
		}

		// With no body the recipient is the caller's own address.
		resp, _ = w5DoJSON(t, http.MethodPost, fx.URL+"/api/admin/notifications/test-email", token, nil, nil)
		w5RequireStatus(t, "test email to self", resp, http.StatusOK)

		// A header value carrying a line break is refused rather than escaped.
		resp, _ = w5DoJSON(t, http.MethodPost, fx.URL+"/api/admin/notifications/test-email", token,
			map[string]any{"to": "evil@example.com\r\nBcc: someone@example.com"}, nil)
		w5RequireStatus(t, "test email header injection", resp, http.StatusBadRequest)
	})

	t.Run("non-admin", func(t *testing.T) {
		relay := newW5MockSMTP(t)
		fx := newW5WiringServer(t, w5WiringOptions{mailer: &mailer.Config{
			Host: "127.0.0.1",
			Port: relay.port,
			From: "photos@example.com",
		}})
		adminToken, _ := signUpAdmin(t, fx.URL)
		plainToken := w5CreatePlainUser(t, fx.URL, adminToken, "mail-plain@example.com")

		resp, _ := w5DoJSON(t, http.MethodPost, fx.URL+"/api/admin/notifications/test-email", plainToken, nil, nil)
		w5RequireStatus(t, "test email as a plain user", resp, http.StatusForbidden)
	})
}

// ---------------------------------------------------------------------------
// Safe runtime settings
// ---------------------------------------------------------------------------

// w5NestedMap walks decoded JSON to a nested object.
func w5NestedMap(t *testing.T, cfg map[string]any, path ...string) map[string]any {
	t.Helper()
	current := cfg
	for _, segment := range path {
		next, ok := current[segment].(map[string]any)
		if !ok {
			t.Fatalf("config has no object at %v: %#v", path, current[segment])
		}
		current = next
	}
	return current
}

// w5CreatePlainUser creates a non-admin account and logs it in.
func w5CreatePlainUser(t *testing.T, base, adminToken, email string) string {
	t.Helper()
	resp, _ := w5DoJSON(t, http.MethodPost, base+"/api/admin/users", adminToken,
		map[string]any{"email": email, "password": "password123", "name": "Plain"}, nil)
	w5RequireStatus(t, "create plain user", resp, http.StatusCreated, http.StatusOK)
	resp, body := w5DoJSON(t, http.MethodPost, base+"/api/auth/login", "",
		map[string]any{"email": email, "password": "password123"}, nil)
	w5RequireStatus(t, "plain login", resp, http.StatusOK, http.StatusCreated)
	return w5StringField(t, w5DecodeMap(t, body), "accessToken")
}

// TestRuntimeSettingsPersist: the six allowlisted keys survive a restart of the
// handler's cache, and every surface that reports them agrees.
func TestRuntimeSettingsPersist(t *testing.T) {
	fx := newW5WiringServer(t, w5WiringOptions{})
	token, _ := signUpAdmin(t, fx.URL)

	put := func(route string, body map[string]any) *http.Response {
		t.Helper()
		resp, _ := w5DoJSON(t, http.MethodPut, fx.URL+route, token, body, nil)
		return resp
	}

	// Sparse writes, one key at a time, through both spellings of the route.
	w5RequireStatus(t, "login page message", put("/api/system-config", map[string]any{
		"server": map[string]any{"loginPageMessage": "Welcome back"},
	}), http.StatusOK)
	w5RequireStatus(t, "public users", put("/api/admin/config", map[string]any{
		"server": map[string]any{"publicUsers": true},
	}), http.StatusOK)
	w5RequireStatus(t, "custom css", put("/api/system-config", map[string]any{
		"theme": map[string]any{"customCss": "body { color: rebeccapurple; }"},
	}), http.StatusOK)
	w5RequireStatus(t, "trash", put("/api/system-config", map[string]any{
		"trash": map[string]any{"days": 7, "enabled": false},
	}), http.StatusOK)
	w5RequireStatus(t, "min faces", put("/api/admin/config", map[string]any{
		"machineLearning": map[string]any{"facialRecognition": map[string]any{"minFaces": 5}},
	}), http.StatusOK)

	// GET /api/system-config is the admin document.
	resp, body := w5DoJSON(t, http.MethodGet, fx.URL+"/api/system-config", token, nil, nil)
	w5RequireStatus(t, "system config", resp, http.StatusOK)
	admin := w5DecodeMap(t, body)
	if got := w5NestedMap(t, admin, "server")["loginPageMessage"]; got != "Welcome back" {
		t.Fatalf("system-config loginPageMessage = %#v", got)
	}
	if got := w5NestedMap(t, admin, "server")["publicUsers"]; got != true {
		t.Fatalf("system-config publicUsers = %#v", got)
	}
	if got := w5NestedMap(t, admin, "theme")["customCss"]; got != "body { color: rebeccapurple; }" {
		t.Fatalf("system-config customCss = %#v", got)
	}
	trash := w5NestedMap(t, admin, "trash")
	if trash["days"] != float64(7) || trash["enabled"] != false {
		t.Fatalf("system-config trash = %#v", trash)
	}
	if got := w5NestedMap(t, admin, "machineLearning", "facialRecognition")["minFaces"]; got != float64(5) {
		t.Fatalf("system-config minFaces = %#v", got)
	}

	// GET /api/server/config is the flat document the mobile app reads.
	resp, body = w5DoJSON(t, http.MethodGet, fx.URL+"/api/server/config", token, nil, nil)
	w5RequireStatus(t, "server config", resp, http.StatusOK)
	flat := w5DecodeMap(t, body)
	if flat["loginPageMessage"] != "Welcome back" {
		t.Fatalf("server/config loginPageMessage = %#v", flat["loginPageMessage"])
	}
	if flat["publicUsers"] != true {
		t.Fatalf("server/config publicUsers = %#v", flat["publicUsers"])
	}
	if flat["trashDays"] != float64(7) {
		t.Fatalf("server/config trashDays = %#v", flat["trashDays"])
	}
	if flat["minFaces"] != float64(5) {
		t.Fatalf("server/config minFaces = %#v", flat["minFaces"])
	}

	// GET /api/server/theme carries the sheet.
	resp, body = w5DoJSON(t, http.MethodGet, fx.URL+"/api/server/theme", token, nil, nil)
	w5RequireStatus(t, "server theme", resp, http.StatusOK)
	if got := w5DecodeMap(t, body)["customCss"]; got != "body { color: rebeccapurple; }" {
		t.Fatalf("server/theme customCss = %#v", got)
	}

	// GET /api/config is the user document, which carries the banner and the
	// face threshold too.
	resp, body = w5DoJSON(t, http.MethodGet, fx.URL+"/api/config", token, nil, nil)
	w5RequireStatus(t, "user config", resp, http.StatusOK)
	userCfg := w5DecodeMap(t, body)
	if got := w5NestedMap(t, userCfg, "server")["loginPageMessage"]; got != "Welcome back" {
		t.Fatalf("config loginPageMessage = %#v", got)
	}
	if got := w5NestedMap(t, userCfg, "machineLearning", "facialRecognition")["minFaces"]; got != float64(5) {
		t.Fatalf("config minFaces = %#v", got)
	}

	// The public config feeds the login screen, which renders the banner.
	resp, body = w5DoJSON(t, http.MethodGet, fx.URL+"/api/public/config", "", nil, nil)
	w5RequireStatus(t, "public config", resp, http.StatusOK)
	if got := w5NestedMap(t, w5DecodeMap(t, body), "server")["loginPageMessage"]; got != "Welcome back" {
		t.Fatalf("public config loginPageMessage = %#v", got)
	}

	// A fresh handler over the same database sees the persisted values without
	// any request having warmed it: the overrides live in the meta table.
	fresh := New(Deps{Config: fx.cfg, Store: fx.store})
	if got := w5NestedMap(t, fresh.w5UserConfig(), "server")["loginPageMessage"]; got != "Welcome back" {
		t.Fatalf("fresh handler loginPageMessage = %#v", got)
	}
}

// TestRuntimeSettingsRefusals: everything outside the allowlist is refused when
// it would change, an empty body changes nothing, and the bounds hold.
func TestRuntimeSettingsRefusals(t *testing.T) {
	fx := newW5WiringServer(t, w5WiringOptions{})
	token, _ := signUpAdmin(t, fx.URL)

	cases := []struct {
		name   string
		route  string
		body   map[string]any
		status int
	}{
		{
			name:  "empty body",
			route: "/api/admin/config",
			body:  map[string]any{},
		},
		{
			name:  "file-managed key",
			route: "/api/system-config",
			body:  map[string]any{"server": map[string]any{"externalDomain": "example.com"}},
		},
		{
			name:  "file-managed nested key",
			route: "/api/system-config",
			body:  map[string]any{"ffmpeg": map[string]any{"crf": 35}},
		},
		{
			name:  "oversized custom css",
			route: "/api/system-config",
			body:  map[string]any{"theme": map[string]any{"customCss": strings.Repeat("a", 32769)}},
		},
		{
			name:  "oversized login message",
			route: "/api/system-config",
			body:  map[string]any{"server": map[string]any{"loginPageMessage": strings.Repeat("a", 1001)}},
		},
		{
			name:  "trash days out of range",
			route: "/api/system-config",
			body:  map[string]any{"trash": map[string]any{"days": 4000}},
		},
		{
			name:  "min faces below range",
			route: "/api/admin/config",
			body:  map[string]any{"machineLearning": map[string]any{"facialRecognition": map[string]any{"minFaces": 0}}},
		},
		{
			name:  "wrong type",
			route: "/api/system-config",
			body:  map[string]any{"server": map[string]any{"publicUsers": "yes"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, _ := w5DoJSON(t, http.MethodPut, fx.URL+tc.route, token, tc.body, nil)
			w5RequireStatus(t, tc.name, resp, http.StatusBadRequest)
		})
	}

	// Nothing above was persisted: a refused write leaves the file values.
	resp, body := w5DoJSON(t, http.MethodGet, fx.URL+"/api/system-config", token, nil, nil)
	w5RequireStatus(t, "system config", resp, http.StatusOK)
	admin := w5DecodeMap(t, body)
	if got := w5NestedMap(t, admin, "server")["loginPageMessage"]; got != "" {
		t.Fatalf("loginPageMessage = %#v after refused writes", got)
	}
	if got := w5NestedMap(t, admin, "ffmpeg")["crf"]; got == float64(35) {
		t.Fatal("a file-managed key was persisted despite the refusal")
	}

	// A non-admin cannot write at all.
	plainToken := w5CreatePlainUser(t, fx.URL, token, "runtime-plain@example.com")
	resp, _ = w5DoJSON(t, http.MethodPut, fx.URL+"/api/system-config", plainToken,
		map[string]any{"server": map[string]any{"loginPageMessage": "nope"}}, nil)
	w5RequireStatus(t, "non-admin write", resp, http.StatusForbidden)
}

// TestRuntimeSettingsAcceptEchoedSystemConfigDto is the case that matters for
// the real admin UI: it submits the whole document, and only the allowlisted key
// it edited has actually changed.
func TestRuntimeSettingsAcceptEchoedSystemConfigDto(t *testing.T) {
	fx := newW5WiringServer(t, w5WiringOptions{})
	token, _ := signUpAdmin(t, fx.URL)

	resp, body := w5DoJSON(t, http.MethodGet, fx.URL+"/api/system-config", token, nil, nil)
	w5RequireStatus(t, "system config", resp, http.StatusOK)
	echo := w5DecodeMap(t, body)

	w5NestedMap(t, echo, "server")["loginPageMessage"] = "Banner from the full DTO"
	w5NestedMap(t, echo, "theme")["customCss"] = "h1 { color: teal; }"

	resp, body = w5DoJSON(t, http.MethodPut, fx.URL+"/api/system-config", token, echo, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("echoed SystemConfigDto: status %d, body %s", resp.StatusCode, body)
	}

	resp, body = w5DoJSON(t, http.MethodGet, fx.URL+"/api/system-config", token, nil, nil)
	w5RequireStatus(t, "system config after echo", resp, http.StatusOK)
	admin := w5DecodeMap(t, body)
	if got := w5NestedMap(t, admin, "server")["loginPageMessage"]; got != "Banner from the full DTO" {
		t.Fatalf("loginPageMessage = %#v", got)
	}
	if got := w5NestedMap(t, admin, "theme")["customCss"]; got != "h1 { color: teal; }" {
		t.Fatalf("customCss = %#v", got)
	}
}

// ---------------------------------------------------------------------------
// Integrity reports
// ---------------------------------------------------------------------------

// TestIntegrityReports walks a three-file library: one asset with its file, one
// asset whose file is gone, and one file no row names.
func TestIntegrityReports(t *testing.T) {
	fx := newW5WiringServer(t, w5WiringOptions{})
	token, userID := signUpAdmin(t, fx.URL)

	matched := w5UploadAsset(t, fx.URL, token, "integrity-matched.jpg", 21)
	asset, err := fx.store.GetAsset(matched)
	if err != nil {
		t.Fatalf("get uploaded asset: %v", err)
	}
	// A file on storage that no row names.
	directory := filepath.Join(fx.storageRoot, filepath.FromSlash(asset.FolderPath))
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatalf("create asset directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(directory, "untracked.jpg"), []byte("orphan"), 0o600); err != nil {
		t.Fatalf("write untracked file: %v", err)
	}
	// A row whose file storage does not have.
	missingPath := "immich/library/2024/01/missing.jpg"
	if err := fx.store.UpsertAsset(&store.Asset{
		OwnerID:          userID,
		OriginalPath:     missingPath,
		OriginalFileName: "missing.jpg",
		SizeBytes:        4096,
	}); err != nil {
		t.Fatalf("upsert missing asset: %v", err)
	}

	// Nothing has run yet: the summary and the list are honest and empty.
	resp, body := w5DoJSON(t, http.MethodGet, fx.URL+"/api/admin/integrity/summary", token, nil, nil)
	w5RequireStatus(t, "empty summary", resp, http.StatusOK)
	if got := w5DecodeMap(t, body)["reportCount"]; got != float64(0) {
		t.Fatalf("reportCount before any run = %#v", got)
	}
	resp, body = w5DoJSON(t, http.MethodGet, fx.URL+"/api/admin/integrity/report", token, nil, nil)
	w5RequireStatus(t, "empty list", resp, http.StatusOK)
	if got := w5DecodeArray(t, body); len(got) != 0 {
		t.Fatalf("report list before any run = %#v", got)
	}

	// ---- run -------------------------------------------------------------
	// The trigger answers 202 and walks in the background: a 221k-file check
	// outlives the 100 s a proxy allows, so a synchronous answer could only ever
	// be a timeout. The summary reports "running", which is the field a caller
	// polls; a test library finishes in milliseconds.
	resp, body = w5DoJSON(t, http.MethodPost, fx.URL+"/api/admin/integrity/report", token, nil, nil)
	w5RequireStatus(t, "run integrity report", resp, http.StatusAccepted)
	if started := w5DecodeMap(t, body); started["running"] != true || started["started"] != true {
		t.Fatalf("run response = %#v, want running and started", started)
	}
	w5AwaitIntegrityIdle(t, fx.URL, token)
	resp, body = w5DoJSON(t, http.MethodGet, fx.URL+"/api/admin/integrity/report", token, nil, nil)
	w5RequireStatus(t, "report list after the run", resp, http.StatusOK)
	written := w5DecodeArray(t, body)
	if len(written) != 1 {
		t.Fatalf("report list after the run has %d entries, want 1", len(written))
	}
	report, _ := written[0].(map[string]any)
	reportID := w5StringField(t, report, "id")
	if report["missingFiles"] != float64(1) {
		t.Fatalf("missingFiles = %#v, want 1: %#v", report["missingFiles"], report)
	}
	if report["untrackedFiles"] != float64(1) {
		t.Fatalf("untrackedFiles = %#v, want 1: %#v", report["untrackedFiles"], report)
	}
	if report["checksumMismatches"] != float64(0) {
		t.Fatalf("checksumMismatches = %#v, want 0", report["checksumMismatches"])
	}
	if report["directories"] == float64(0) {
		t.Fatalf("directories = 0, want the walk to have listed something")
	}
	if report["truncated"] != false {
		t.Fatalf("truncated = %#v on a three-file library", report["truncated"])
	}

	// ---- summary and list ------------------------------------------------
	resp, body = w5DoJSON(t, http.MethodGet, fx.URL+"/api/admin/integrity/summary", token, nil, nil)
	w5RequireStatus(t, "summary", resp, http.StatusOK)
	summary := w5DecodeMap(t, body)
	if summary["reportCount"] != float64(1) || summary["missingFiles"] != float64(1) || summary["untrackedFiles"] != float64(1) {
		t.Fatalf("summary = %#v", summary)
	}
	if summary["lastReportId"] != reportID {
		t.Fatalf("summary lastReportId = %#v, want %q", summary["lastReportId"], reportID)
	}

	resp, body = w5DoJSON(t, http.MethodGet, fx.URL+"/api/admin/integrity/report", token, nil, nil)
	w5RequireStatus(t, "report list", resp, http.StatusOK)
	list := w5DecodeArray(t, body)
	if len(list) != 1 {
		t.Fatalf("report list has %d entries, want 1", len(list))
	}
	if entry, _ := list[0].(map[string]any); entry["id"] != reportID {
		t.Fatalf("report list entry = %#v", entry)
	}

	// ---- the stored document ---------------------------------------------
	resp, body = w5DoJSON(t, http.MethodGet, fx.URL+"/api/admin/integrity/report/"+reportID+"/file", token, nil, nil)
	w5RequireStatus(t, "report file", resp, http.StatusOK)
	if contentType := resp.Header.Get("Content-Type"); !strings.HasPrefix(contentType, "application/json") {
		t.Fatalf("report file content type = %q", contentType)
	}
	if disposition := resp.Header.Get("Content-Disposition"); !strings.Contains(disposition, "attachment") {
		t.Fatalf("report file disposition = %q", disposition)
	}
	stored := w5DecodeMap(t, body)
	findings, _ := stored["findings"].([]any)
	if len(findings) != 2 {
		t.Fatalf("stored findings = %d, want 2: %#v", len(findings), stored["findings"])
	}
	byType := map[string]string{}
	for _, raw := range findings {
		finding, _ := raw.(map[string]any)
		kind, _ := finding["type"].(string)
		found, _ := finding["path"].(string)
		byType[kind] = found
	}
	if byType[integrityMissingFile] != missingPath {
		t.Fatalf("missing_file finding = %q, want %q", byType[integrityMissingFile], missingPath)
	}
	if !strings.HasSuffix(byType[integrityUntrackedFile], "untracked.jpg") {
		t.Fatalf("untracked_file finding = %q", byType[integrityUntrackedFile])
	}

	// ---- CSV exports -----------------------------------------------------
	for _, tc := range []struct {
		kind string
		rows int
	}{
		{integrityMissingFile, 1},
		{integrityUntrackedFile, 1},
		// Nothing computes checksums yet, but the type is a valid export and
		// answers a header rather than a 404.
		{integrityChecksumMismatch, 0},
	} {
		resp, body = w5DoJSON(t, http.MethodGet,
			fx.URL+"/api/admin/integrity/report/"+tc.kind+"/csv", token, nil, nil)
		w5RequireStatus(t, "csv "+tc.kind, resp, http.StatusOK)
		if contentType := resp.Header.Get("Content-Type"); !strings.HasPrefix(contentType, "text/csv") {
			t.Fatalf("csv content type = %q", contentType)
		}
		lines := strings.Split(strings.TrimRight(string(body), "\n"), "\n")
		if len(lines) != tc.rows+1 {
			t.Fatalf("csv %s has %d lines, want %d: %q", tc.kind, len(lines), tc.rows+1, string(body))
		}
		if !strings.HasPrefix(lines[0], "type,path,sizeBytes") {
			t.Fatalf("csv %s header = %q", tc.kind, lines[0])
		}
		if tc.rows > 0 && !strings.HasPrefix(lines[1], tc.kind+",") {
			t.Fatalf("csv %s row = %q", tc.kind, lines[1])
		}
	}

	resp, _ = w5DoJSON(t, http.MethodGet, fx.URL+"/api/admin/integrity/report/not_a_type/csv", token, nil, nil)
	w5RequireStatus(t, "unknown csv type", resp, http.StatusBadRequest)

	// ---- refusals --------------------------------------------------------
	resp, _ = w5DoJSON(t, http.MethodGet,
		fx.URL+"/api/admin/integrity/report/"+strings.Repeat("a", 65)+"/file", token, nil, nil)
	w5RequireStatus(t, "over-long id", resp, http.StatusBadRequest)
	// A traversal cannot be expressed: the id whitelist refuses it before it
	// reaches the filesystem.
	resp, _ = w5DoJSON(t, http.MethodGet,
		fx.URL+"/api/admin/integrity/report/%2e%2e%2f%2e%2e%2fsecrets/file", token, nil, nil)
	w5RequireStatus(t, "traversal id", resp, http.StatusBadRequest)
	resp, _ = w5DoJSON(t, http.MethodDelete,
		fx.URL+"/api/admin/integrity/report/%2e%2e%2f%2e%2e%2fsecrets", token, nil, nil)
	w5RequireStatus(t, "traversal delete", resp, http.StatusBadRequest)

	plainToken := w5CreatePlainUser(t, fx.URL, token, "integrity-plain@example.com")
	resp, _ = w5DoJSON(t, http.MethodGet, fx.URL+"/api/admin/integrity/summary", plainToken, nil, nil)
	w5RequireStatus(t, "non-admin summary", resp, http.StatusForbidden)
	resp, _ = w5DoJSON(t, http.MethodPost, fx.URL+"/api/admin/integrity/report", plainToken, nil, nil)
	w5RequireStatus(t, "non-admin run", resp, http.StatusForbidden)

	// ---- delete ----------------------------------------------------------
	resp, _ = w5DoJSON(t, http.MethodDelete, fx.URL+"/api/admin/integrity/report/"+reportID, token, nil, nil)
	w5RequireStatus(t, "delete report", resp, http.StatusNoContent)
	resp, _ = w5DoJSON(t, http.MethodDelete, fx.URL+"/api/admin/integrity/report/"+reportID, token, nil, nil)
	w5RequireStatus(t, "delete an already deleted report", resp, http.StatusNotFound)
	resp, body = w5DoJSON(t, http.MethodGet, fx.URL+"/api/admin/integrity/summary", token, nil, nil)
	w5RequireStatus(t, "summary after delete", resp, http.StatusOK)
	if got := w5DecodeMap(t, body)["reportCount"]; got != float64(0) {
		t.Fatalf("reportCount after delete = %#v", got)
	}
}

// TestIntegrityReportGuards covers the two answers that are not about the walk:
// a second concurrent trigger, and a server with no storage to walk at all.
func TestIntegrityReportGuards(t *testing.T) {
	fx := newW5WiringServer(t, w5WiringOptions{})
	token, _ := signUpAdmin(t, fx.URL)

	// While a check holds the flag, a second trigger is refused rather than
	// starting a walk beside the first. The flag is what the async trigger sets
	// before it returns 202, so holding it here is the same state.
	fx.handler.integrityRunning.Store(1)
	resp, _ := w5DoJSON(t, http.MethodPost, fx.URL+"/api/admin/integrity/report", token, nil, nil)
	w5RequireStatus(t, "concurrent run", resp, http.StatusConflict)
	fx.handler.integrityRunning.Store(0)

	// A server with no storage backend has nothing to compare, and says so.
	bare := newW5WiringServer(t, w5WiringOptions{noStorage: true})
	bareToken, _ := signUpAdmin(t, bare.URL)
	resp, _ = w5DoJSON(t, http.MethodPost, bare.URL+"/api/admin/integrity/report", bareToken, nil, nil)
	w5RequireStatus(t, "run without storage", resp, http.StatusBadRequest)

	resp, body := w5DoJSON(t, http.MethodGet, bare.URL+"/api/admin/integrity/summary", bareToken, nil, nil)
	w5RequireStatus(t, "summary without storage", resp, http.StatusOK)
	if got := w5DecodeMap(t, body)["reportCount"]; got != float64(0) {
		t.Fatalf("summary without storage = %#v", body)
	}
	resp, body = w5DoJSON(t, http.MethodGet, bare.URL+"/api/admin/integrity/report", bareToken, nil, nil)
	w5RequireStatus(t, "list without storage", resp, http.StatusOK)
	if got := w5DecodeArray(t, body); len(got) != 0 {
		t.Fatalf("list without storage = %#v", got)
	}
}
