package mailer

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"math/big"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// mockServer is a minimal SMTP relay. It speaks just enough of RFC 5321 for
// net/smtp: EHLO with the extensions a test asks for, AUTH PLAIN, optional
// STARTTLS, and DATA. It records what it received so a test can assert on the
// envelope as well as on the message.
type mockServer struct {
	ln            net.Listener
	offerStartTLS bool
	implicitTLS   bool
	requireAuth   bool
	authReject    bool
	user          string
	pass          string
	cert          tls.Certificate

	mu       sync.Mutex
	authSeen bool
	tlsSeen  bool
	from     string
	rcpts    []string
	msgs     []string

	wg   sync.WaitGroup
	once sync.Once
}

// mockOptions configures a relay before it starts serving. Everything the
// connection handler reads is set here, never after the listener is accepting.
type mockOptions struct {
	implicitTLS   bool
	offerStartTLS bool
	requireAuth   bool
	authReject    bool
	user          string
	pass          string
}

// startMock brings up a relay on a loopback port. implicitTLS wraps the
// connection before the greeting, the way port 465 does.
func startMock(t *testing.T, opts mockOptions) *mockServer {
	t.Helper()
	m := &mockServer{
		implicitTLS:   opts.implicitTLS,
		offerStartTLS: opts.offerStartTLS,
		requireAuth:   opts.requireAuth,
		authReject:    opts.authReject,
		user:          opts.user,
		pass:          opts.pass,
	}
	if opts.implicitTLS || opts.offerStartTLS {
		m.cert = selfSignedCert(t)
	}
	if opts.implicitTLS {
		// Port 465 is the implicit-TLS port, and the package decides on it by
		// port, so the test has to use it. Modern kernels let an unprivileged
		// process bind low ports; where they do not, the case is skipped.
		ln, err := net.Listen("tcp", "127.0.0.1:465")
		if err != nil {
			t.Skipf("cannot bind 127.0.0.1:465: %v", err)
		}
		m.ln = ln
	} else {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		m.ln = ln
	}
	t.Cleanup(m.close)
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		for {
			conn, err := m.ln.Accept()
			if err != nil {
				return
			}
			m.wg.Add(1)
			go func() {
				defer m.wg.Done()
				if m.implicitTLS {
					tlsConn := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{m.cert}})
					if err := tlsConn.Handshake(); err != nil {
						_ = conn.Close()
						return
					}
					m.serve(tlsConn, true)
					return
				}
				m.serve(conn, false)
			}()
		}
	}()
	return m
}

func (m *mockServer) close() {
	m.once.Do(func() { _ = m.ln.Close() })
	m.wg.Wait()
}

// host and port of the listening socket.
func (m *mockServer) hostPort(t *testing.T) (string, int) {
	t.Helper()
	addr, ok := m.ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("unexpected listener address %v", m.ln.Addr())
	}
	return addr.IP.String(), addr.Port
}

// config is a Config pointed at this relay.
func (m *mockServer) config(t *testing.T) Config {
	t.Helper()
	host, port := m.hostPort(t)
	return Config{
		Host:       host,
		Port:       port,
		From:       "Stainich <no-reply@stainich.test>",
		IgnoreCert: true,
	}
}

func (m *mockServer) snapshot() (from string, rcpts, msgs []string, authSeen, tlsSeen bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.from, append([]string(nil), m.rcpts...), append([]string(nil), m.msgs...), m.authSeen, m.tlsSeen
}

// serve runs one connection to completion.
func (m *mockServer) serve(conn net.Conn, tlsActive bool) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(conn)
	bw := bufio.NewWriter(conn)

	reply := func(line string) bool {
		if _, err := bw.WriteString(line + "\r\n"); err != nil {
			return false
		}
		return bw.Flush() == nil
	}
	if !reply("220 mock.stainich.test ESMTP ready") {
		return
	}

	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		verb, arg := line, ""
		if i := strings.IndexByte(line, ' '); i >= 0 {
			verb, arg = line[:i], line[i+1:]
		}

		switch strings.ToUpper(verb) {
		case "EHLO":
			ext := []string{"250-mock.stainich.test greets you"}
			if m.offerStartTLS && !tlsActive {
				ext = append(ext, "250-STARTTLS")
			}
			if m.user != "" {
				ext = append(ext, "250-AUTH PLAIN")
			}
			ext = append(ext, "250 SIZE 10485760")
			for _, l := range ext {
				if !reply(l) {
					return
				}
			}
		case "HELO":
			if !reply("250 mock.stainich.test") {
				return
			}
		case "STARTTLS":
			if !m.offerStartTLS || tlsActive {
				if !reply("454 4.7.0 TLS not available") {
					return
				}
				continue
			}
			if !reply("220 2.0.0 Ready to start TLS") {
				return
			}
			tlsConn := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{m.cert}})
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			conn = tlsConn
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			br, bw = bufio.NewReader(conn), bufio.NewWriter(conn)
			tlsActive = true
			m.mu.Lock()
			m.tlsSeen = true
			m.mu.Unlock()
		case "AUTH":
			if !m.handleAuth(br, reply, arg) {
				return
			}
		case "MAIL":
			if m.requireAuth && !m.sawAuth() {
				if !reply("530 5.7.0 Authentication required") {
					return
				}
				continue
			}
			m.mu.Lock()
			m.from = addressIn(arg)
			m.mu.Unlock()
			if !reply("250 2.1.0 Sender ok") {
				return
			}
		case "RCPT":
			if !reply("250 2.1.5 Recipient ok") {
				return
			}
			m.mu.Lock()
			m.rcpts = append(m.rcpts, addressIn(arg))
			m.mu.Unlock()
		case "DATA":
			if !reply("354 End data with <CR><LF>.<CR><LF>") {
				return
			}
			var body strings.Builder
			for {
				l, err := br.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" || l == ".\n" {
					break
				}
				// net/smtp dot-stuffs; the relay un-stuffs.
				if strings.HasPrefix(l, "..") {
					l = l[1:]
				}
				body.WriteString(l)
			}
			m.mu.Lock()
			m.msgs = append(m.msgs, body.String())
			m.mu.Unlock()
			if !reply("250 2.0.0 Ok: queued as 1") {
				return
			}
		case "RSET", "NOOP":
			if !reply("250 2.0.0 Ok") {
				return
			}
		case "QUIT":
			_ = reply("221 2.0.0 Bye")
			return
		default:
			if !reply("502 5.5.2 Command not recognized") {
				return
			}
		}
	}
}

// handleAuth completes one AUTH PLAIN exchange. It returns false when the
// connection is gone.
func (m *mockServer) handleAuth(br *bufio.Reader, reply func(string) bool, arg string) bool {
	fields := strings.Fields(arg)
	if len(fields) == 0 || !strings.EqualFold(fields[0], "PLAIN") {
		return reply("504 5.7.4 Unrecognized authentication type")
	}
	payload := ""
	if len(fields) > 1 {
		payload = fields[1]
	} else {
		if !reply("334 ") {
			return false
		}
		line, err := br.ReadString('\n')
		if err != nil {
			return false
		}
		payload = strings.TrimRight(line, "\r\n")
	}
	raw, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return reply("501 5.5.2 Cannot decode response")
	}
	if m.authReject || string(raw) != "\x00"+m.user+"\x00"+m.pass {
		return reply("535 5.7.8 Authentication credentials invalid")
	}
	m.mu.Lock()
	m.authSeen = true
	m.mu.Unlock()
	return reply("235 2.7.0 Authentication successful")
}

func (m *mockServer) sawAuth() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.authSeen
}

// addressIn pulls user@host out of "FROM:<user@host>" / "TO:<user@host>".
func addressIn(arg string) string {
	if i := strings.IndexByte(arg, '<'); i >= 0 {
		if j := strings.IndexByte(arg[i:], '>'); j > 0 {
			return arg[i+1 : i+j]
		}
	}
	return strings.TrimSpace(arg)
}

// selfSignedCert makes a throwaway server certificate for the TLS cases.
func selfSignedCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "stainich-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestEnabled(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		want bool
	}{
		{"empty", Config{}, false},
		{"host only", Config{Host: "relay.test"}, false},
		{"from only", Config{From: "a@b.test"}, false},
		{"blank host", Config{Host: "  ", From: "a@b.test"}, false},
		{"complete", Config{Host: "relay.test", From: "a@b.test"}, true},
	}
	for _, tc := range cases {
		if got := tc.cfg.Enabled(); got != tc.want {
			t.Errorf("%s: Enabled = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSendPlain(t *testing.T) {
	srv := startMock(t, mockOptions{})
	cfg := srv.config(t)

	body := "line one\n.leading dot\nlast"
	if err := cfg.Send(context.Background(), "ops@example.test", "Hello", body); err != nil {
		t.Fatalf("Send: %v", err)
	}

	from, rcpts, msgs, authSeen, tlsSeen := srv.snapshot()
	if from != "no-reply@stainich.test" {
		t.Fatalf("envelope sender = %q, want the bare address", from)
	}
	if len(rcpts) != 1 || rcpts[0] != "ops@example.test" {
		t.Fatalf("recipients = %q", rcpts)
	}
	if authSeen || tlsSeen {
		t.Fatalf("plain send negotiated auth=%v tls=%v", authSeen, tlsSeen)
	}
	if len(msgs) != 1 {
		t.Fatalf("relay received %d messages, want 1", len(msgs))
	}

	msg := msgs[0]
	for _, want := range []string{
		"From: Stainich <no-reply@stainich.test>\r\n",
		"To: ops@example.test\r\n",
		"Subject: Hello\r\n",
		"Date: ",
		"MIME-Version: 1.0\r\n",
		"Content-Type: text/plain; charset=UTF-8\r\n",
		"\r\nline one\r\n.leading dot\r\nlast\r\n",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("message missing %q:\n%s", want, msg)
		}
	}
	// Every line ending is CRLF, and the dot-stuffed line came back un-stuffed.
	if strings.Contains(strings.ReplaceAll(msg, "\r\n", ""), "\n") {
		t.Fatalf("message has a bare LF:\n%q", msg)
	}
	if strings.Contains(msg, "\r\n..leading dot") {
		t.Fatalf("relay did not un-stuff the body:\n%s", msg)
	}
	if !strings.HasSuffix(msg, "\r\n") {
		t.Fatalf("message does not end with CRLF: %q", msg)
	}

	// A second message on the same config reuses nothing stale.
	if err := cfg.Send(context.Background(), "second@example.test", "Second", "body"); err != nil {
		t.Fatalf("second Send: %v", err)
	}
	if _, rcpts, msgs, _, _ := srv.snapshot(); len(rcpts) != 2 || len(msgs) != 2 {
		t.Fatalf("after two sends: %d recipients, %d messages", len(rcpts), len(msgs))
	}
}

func TestSendTestMessage(t *testing.T) {
	srv := startMock(t, mockOptions{})
	if err := srv.config(t).SendTest(context.Background(), "ops@example.test"); err != nil {
		t.Fatalf("SendTest: %v", err)
	}
	_, _, msgs, _, _ := srv.snapshot()
	if len(msgs) != 1 {
		t.Fatalf("relay received %d messages, want 1", len(msgs))
	}
	if !strings.Contains(msgs[0], "Subject: Stainich test email\r\n") {
		t.Fatalf("test message subject:\n%s", msgs[0])
	}
	if !strings.Contains(msgs[0], "This is a test message from Stainich.") {
		t.Fatalf("test message body:\n%s", msgs[0])
	}
}

func TestSendAuthPlain(t *testing.T) {
	const user, pass = "stainich", "s3cret"
	srv := startMock(t, mockOptions{requireAuth: true, user: user, pass: pass})

	cfg := srv.config(t)
	cfg.Username = user
	cfg.Password = pass
	if err := cfg.Send(context.Background(), "ops@example.test", "Authed", "body"); err != nil {
		t.Fatalf("Send with AUTH PLAIN: %v", err)
	}
	if _, _, msgs, authSeen, _ := srv.snapshot(); !authSeen || len(msgs) != 1 {
		t.Fatalf("relay authSeen=%v messages=%d, want authenticated delivery", authSeen, len(msgs))
	}

	// The wrong password is refused by the relay and reported, not retried.
	bad := srv.config(t)
	bad.Username = user
	bad.Password = "wrong"
	err := bad.Send(context.Background(), "ops@example.test", "Authed", "body")
	if err == nil {
		t.Fatal("Send accepted the wrong password")
	}
	if !strings.Contains(err.Error(), "authenticate") {
		t.Fatalf("error does not name the failed authentication: %v", err)
	}
	if _, _, msgs, _, _ := srv.snapshot(); len(msgs) != 1 {
		t.Fatalf("relay received %d messages, want the one authenticated send", len(msgs))
	}
}

func TestSendStartTLS(t *testing.T) {
	srv := startMock(t, mockOptions{offerStartTLS: true})

	cfg := srv.config(t) // IgnoreCert: true, for the self-signed relay
	if err := cfg.Send(context.Background(), "ops@example.test", "Upgraded", "body"); err != nil {
		t.Fatalf("Send over STARTTLS: %v", err)
	}
	if _, _, msgs, _, tlsSeen := srv.snapshot(); !tlsSeen || len(msgs) != 1 {
		t.Fatalf("relay tlsSeen=%v messages=%d, want an upgraded delivery", tlsSeen, len(msgs))
	}

	// With verification on, the same self-signed relay is refused: the mail is
	// not handed to a server whose certificate cannot be checked. The name is
	// localhost so the failure is the missing authority and not a name mismatch.
	strict := cfg
	strict.Host = "localhost"
	strict.IgnoreCert = false
	if err := strict.Send(context.Background(), "ops@example.test", "Upgraded", "body"); err == nil {
		t.Fatal("Send accepted an unverifiable certificate")
	}
	if _, _, msgs, _, _ := srv.snapshot(); len(msgs) != 1 {
		t.Fatalf("relay received %d messages, want only the verified send", len(msgs))
	}
}

func TestSendImplicitTLS(t *testing.T) {
	srv := startMock(t, mockOptions{implicitTLS: true})
	cfg := srv.config(t)
	if cfg.Port != implicitTLSPort {
		t.Fatalf("mock is on port %d, want the implicit-TLS port", cfg.Port)
	}
	if err := cfg.Send(context.Background(), "ops@example.test", "Implicit", "body"); err != nil {
		t.Fatalf("Send over implicit TLS: %v", err)
	}
	if _, _, msgs, _, _ := srv.snapshot(); len(msgs) != 1 {
		t.Fatalf("relay received %d messages, want 1", len(msgs))
	}
}

func TestSendRejectsHeaderInjection(t *testing.T) {
	srv := startMock(t, mockOptions{})
	base := srv.config(t)

	cases := []struct {
		name    string
		to      string
		subject string
		mutate  func(*Config)
		want    error
	}{
		{name: "recipient with CRLF", to: "ops@example.test\r\nBcc: leak@example.test", want: ErrHeaderInjection},
		{name: "recipient with LF", to: "ops@example.test\nBcc: leak@example.test", want: ErrHeaderInjection},
		{name: "subject with CRLF", to: "ops@example.test", subject: "Hi\r\nBcc: leak@example.test", want: ErrHeaderInjection},
		{name: "subject with LF", to: "ops@example.test", subject: "Hi\nBcc: leak@example.test", want: ErrHeaderInjection},
		{
			name:   "sender with CRLF",
			to:     "ops@example.test",
			mutate: func(c *Config) { c.From = "no-reply@stainich.test\r\nBcc: leak@example.test" },
			want:   ErrHeaderInjection,
		},
		{name: "empty recipient", to: "   ", want: nil},
	}
	for _, tc := range cases {
		cfg := base
		if tc.mutate != nil {
			tc.mutate(&cfg)
		}
		err := cfg.Send(context.Background(), tc.to, tc.subject, "body")
		if err == nil {
			t.Fatalf("%s: Send accepted the message", tc.name)
		}
		if tc.want != nil && !errors.Is(err, tc.want) {
			t.Fatalf("%s: error = %v, want %v", tc.name, err, tc.want)
		}
	}
	if _, rcpts, msgs, _, _ := srv.snapshot(); len(rcpts) != 0 || len(msgs) != 0 {
		t.Fatalf("rejected messages reached the relay: %q %q", rcpts, msgs)
	}
}

func TestSendDisabled(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
	}{
		{"zero config", Config{}},
		{"no sender", Config{Host: "127.0.0.1", Port: 2525}},
		{"no host", Config{From: "no-reply@stainich.test"}},
	}
	for _, tc := range cases {
		err := tc.cfg.Send(context.Background(), "ops@example.test", "Subject", "body")
		if !errors.Is(err, ErrDisabled) {
			t.Fatalf("%s: error = %v, want ErrDisabled", tc.name, err)
		}
	}
}

func TestSendRespectsCancelledContext(t *testing.T) {
	srv := startMock(t, mockOptions{})
	cfg := srv.config(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := cfg.Send(ctx, "ops@example.test", "Cancelled", "body")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}

	// The same holds for a context that expires while the relay is being
	// greeted: a relay that never answers must not block the caller.
	ctx, cancel = context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	if err := cfg.Send(ctx, "ops@example.test", "Cancelled", "body"); err == nil {
		t.Fatal("Send ignored an expired context")
	}
	if _, _, msgs, _, _ := srv.snapshot(); len(msgs) != 0 {
		t.Fatalf("a cancelled send delivered %d messages", len(msgs))
	}
}

func TestPortAndAddrHelpers(t *testing.T) {
	cases := []struct {
		cfg      Config
		wantPort int
		wantAddr string
	}{
		{Config{Host: "relay.test"}, defaultPort, "relay.test:587"},
		{Config{Host: "relay.test", Port: implicitTLSPort}, implicitTLSPort, "relay.test:465"},
		{Config{Host: "127.0.0.1", Port: 2525}, 2525, "127.0.0.1:2525"},
		{Config{Host: "relay.test", Port: 70000}, defaultPort, "relay.test:587"},
		{Config{Host: " relay.test ", Port: 25}, 25, "relay.test:25"},
	}
	for _, tc := range cases {
		if got := tc.cfg.port(); got != tc.wantPort {
			t.Errorf("%+v: port = %d, want %d", tc.cfg, got, tc.wantPort)
		}
		if got := tc.cfg.addr(); got != tc.wantAddr {
			t.Errorf("%+v: addr = %q, want %q", tc.cfg, got, tc.wantAddr)
		}
	}
}

func TestTLSConfigServerName(t *testing.T) {
	named := Config{Host: "mail.example.test"}.tlsConfig("mail.example.test")
	if named.ServerName != "mail.example.test" {
		t.Fatalf("ServerName = %q for a hostname", named.ServerName)
	}
	if named.InsecureSkipVerify {
		t.Fatal("verification is off by default")
	}
	if named.MinVersion != tls.VersionTLS12 {
		t.Fatalf("MinVersion = %x, want TLS 1.2", named.MinVersion)
	}

	byAddr := Config{Host: "127.0.0.1"}.tlsConfig("127.0.0.1")
	if byAddr.ServerName != "" {
		t.Fatalf("ServerName = %q for an address, want the certificate verification path", byAddr.ServerName)
	}

	if !(Config{IgnoreCert: true}).tlsConfig("relay.test").InsecureSkipVerify {
		t.Fatal("IgnoreCert did not reach the TLS configuration")
	}
}

func TestEnvelopeSender(t *testing.T) {
	cases := map[string]string{
		"no-reply@stainich.test":            "no-reply@stainich.test",
		"Stainich <no-reply@stainich.test>": "no-reply@stainich.test",
		"  no-reply@stainich.test  ":        "no-reply@stainich.test",
	}
	for from, want := range cases {
		if got := (Config{From: from}).envelopeSender(); got != want {
			t.Errorf("envelopeSender(%q) = %q, want %q", from, got, want)
		}
	}
}

func TestMessageFraming(t *testing.T) {
	cfg := Config{From: "Stainich <no-reply@stainich.test>"}
	msg := string(cfg.message("ops@example.test", "Grüße aus dem Keller", "a\nb\r\nc"))

	if !strings.HasPrefix(msg, "From: ") {
		t.Fatalf("message does not start with a From header: %q", msg)
	}
	// A non-ASCII subject is header-encoded rather than emitted raw, which keeps
	// it inside one header line.
	if !strings.Contains(msg, "Subject: =?utf-8?q?Gr=C3=BC=C3=9Fe_aus_dem_Keller?=\r\n") {
		t.Fatalf("subject was not encoded:\n%s", msg)
	}
	if strings.Contains(msg, "Grüße") {
		t.Fatalf("raw non-ASCII reached the header:\n%s", msg)
	}
	if !strings.Contains(msg, "\r\n\r\na\r\nb\r\nc\r\n") {
		t.Fatalf("body line endings are not CRLF:\n%q", msg)
	}
	if got := strconv.Quote(msg[len(msg)-2:]); got != `"\r\n"` {
		t.Fatalf("message ends with %s, want CRLF", got)
	}

	// An empty body still produces a valid entity: headers, blank line, CRLF.
	empty := string(cfg.message("ops@example.test", "Empty", ""))
	if !strings.HasSuffix(empty, "\r\n\r\n") {
		t.Fatalf("empty body message ends with %q", empty[len(empty)-8:])
	}
}

func TestCRLF(t *testing.T) {
	cases := map[string]string{
		"a\nb":     "a\r\nb",
		"a\r\nb":   "a\r\nb",
		"a\n\nb":   "a\r\n\r\nb",
		"":         "",
		"a\r\n\nb": "a\r\n\r\nb",
	}
	for in, want := range cases {
		if got := crlf(in); got != want {
			t.Errorf("crlf(%q) = %q, want %q", in, got, want)
		}
	}
}
