// Package mailer sends plain-text mail over SMTP with the standard library
// only.
//
// Stainich needs mail for exactly three things: a test message from the admin
// page, an alert when the scanner gives up on a file, and a weekly digest. All
// three are one short text body to one address, which is below the point where
// an SMTP library earns its dependency: net/smtp plus crypto/tls covers
// submission with STARTTLS, implicit TLS, and a local relay, and it costs no
// binary size on a host that is already close to its memory limit.
//
// The one thing the standard library does not do is stop header injection, so
// this package refuses any recipient, sender or subject that contains a line
// break instead of trusting the caller.
package mailer

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"strconv"
	"strings"
	"time"
)

const (
	// dialTimeout bounds the TCP connect. The context can shorten it.
	dialTimeout = 10 * time.Second
	// conversationTimeout bounds the whole SMTP conversation when the context
	// carries no deadline, so a relay that accepts the connection and then
	// says nothing cannot pin a scanner goroutine.
	conversationTimeout = 30 * time.Second
	// defaultPort is used when Config.Port is zero: submission, the port every
	// provider's documentation names first.
	defaultPort = 587
	// implicitTLSPort is the port that starts TLS before the SMTP greeting
	// instead of upgrading with STARTTLS.
	implicitTLSPort = 465
)

// Errors returned by Send and SendTest. They are exported so the API layer can
// tell "not configured" (expected, nothing to report) from "the relay refused
// us" (worth surfacing to an operator).
var (
	// ErrDisabled means the configuration is incomplete: no host or no sender.
	ErrDisabled = errors.New("mailer: smtp is not configured, set host and from")
	// ErrHeaderInjection means one of the header values carried a carriage
	// return or a line feed. Such a value could append headers or a body of the
	// caller's choosing, so it is refused rather than escaped.
	ErrHeaderInjection = errors.New("mailer: header value contains a line break")
)

// Config is the SMTP relay to send through.
type Config struct {
	// Host is the relay hostname or address.
	Host string
	// Port is the relay port. Zero means 587 (submission with STARTTLS); 465
	// means TLS from the first byte.
	Port int
	// Username and Password authenticate with AUTH PLAIN when Username is set.
	Username string
	Password string
	// From is the sender header, either a bare address or "Name <address>".
	From string
	// IgnoreCert skips verification of the relay's certificate. It exists for a
	// self-hosted relay with a self-signed certificate, and for tests.
	IgnoreCert bool
}

// Enabled reports whether the configuration names a relay and a sender. An API
// that finds it disabled hides the mail settings instead of failing a request.
func (c Config) Enabled() bool {
	return strings.TrimSpace(c.Host) != "" && strings.TrimSpace(c.From) != ""
}

// Send delivers one plain-text message. The subject and body are the caller's;
// the headers are built here so every message this project sends is a valid
// RFC 5322 text/plain entity with CRLF line endings.
//
// If ctx carries a deadline, the whole conversation is bounded by it; a
// cancelled ctx closes the connection and returns its error.
func (c Config) Send(ctx context.Context, to, subject, body string) error {
	if err := c.validate(to, subject); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	conn, err := c.dial(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// Every read and write after the dial is bounded, so a relay that goes
	// quiet mid-conversation cannot hold the caller open.
	_ = conn.SetDeadline(conversationDeadline(ctx))

	host := strings.TrimSpace(c.Host)
	var client *smtp.Client
	if c.port() == implicitTLSPort {
		// Implicit TLS: the TLS handshake comes before the SMTP greeting, which
		// is why it cannot be an upgrade net/smtp performs.
		tlsConn := tls.Client(conn, c.tlsConfig(host))
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return fmt.Errorf("mailer: tls handshake with %s: %w", c.addr(), err)
		}
		client, err = smtp.NewClient(tlsConn, host)
	} else {
		client, err = smtp.NewClient(conn, host)
	}
	if err != nil {
		return fmt.Errorf("mailer: greet %s: %w", c.addr(), err)
	}
	defer client.Close()

	// STARTTLS when the relay advertises it. A relay without it is a local
	// relay, or one that only accepts plaintext on a trusted network.
	if c.port() != implicitTLSPort {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(c.tlsConfig(host)); err != nil {
				return fmt.Errorf("mailer: starttls with %s: %w", c.addr(), err)
			}
		}
	}
	if c.Username != "" {
		auth := smtp.PlainAuth("", c.Username, c.Password, host)
		if err := client.Auth(auth); err != nil {
			return fmt.Errorf("mailer: authenticate %s as %q: %w", c.addr(), c.Username, err)
		}
	}

	if err := client.Mail(c.envelopeSender()); err != nil {
		// A relay that rejects the sender is the most common configuration
		// mistake, so the error names the value the operator set.
		return fmt.Errorf("mailer: MAIL FROM %q: %w", c.From, err)
	}
	if err := client.Rcpt(to); err != nil {
		return fmt.Errorf("mailer: RCPT TO %q: %w", to, err)
	}
	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("mailer: DATA: %w", err)
	}
	// net/smtp's data writer dot-stuffs and terminates the message; this package
	// only has to hand it a well-formed entity with CRLF line endings.
	if _, err := w.Write(c.message(to, subject, body)); err != nil {
		_ = w.Close()
		return fmt.Errorf("mailer: write message: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("mailer: finish message: %w", err)
	}
	// A relay that has already accepted the message has delivered it; a failed
	// QUIT says nothing about the message.
	_ = client.Quit()
	return nil
}

// SendTest sends the message the admin page's "send test email" button sends.
func (c Config) SendTest(ctx context.Context, to string) error {
	body := "This is a test message from Stainich.\n\n" +
		"Mail delivery works: scanner alerts and the weekly digest will reach this address.\n\n" +
		"If you did not ask for this message, ignore it; no further mail is sent unless an\n" +
		"administrator enables it.\n"
	return c.Send(ctx, to, "Stainich test email", body)
}

// validate rejects an incomplete configuration and any header value that could
// break out of its header.
func (c Config) validate(to, subject string) error {
	if !c.Enabled() {
		return ErrDisabled
	}
	if strings.TrimSpace(to) == "" {
		return errors.New("mailer: recipient is empty")
	}
	for _, field := range []struct {
		name  string
		value string
	}{
		{"recipient", to},
		{"sender", c.From},
		{"subject", subject},
	} {
		if strings.ContainsAny(field.value, "\r\n") {
			return fmt.Errorf("%w: %s %q", ErrHeaderInjection, field.name, field.value)
		}
	}
	return nil
}

// addr is the dial target.
func (c Config) addr() string {
	return net.JoinHostPort(strings.TrimSpace(c.Host), strconv.Itoa(c.port()))
}

func (c Config) port() int {
	if c.Port == 0 {
		return defaultPort
	}
	if c.Port < 0 || c.Port > 65535 {
		return defaultPort
	}
	return c.Port
}

// tlsConfig is the client configuration for both the implicit-TLS and STARTTLS
// paths. ServerName is set only for a hostname, because a certificate names
// names and not addresses.
func (c Config) tlsConfig(host string) *tls.Config {
	cfg := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: c.IgnoreCert, //nolint:gosec // self-signed relay, see IgnoreCert
	}
	if net.ParseIP(host) == nil {
		cfg.ServerName = host
	}
	return cfg
}

// dial opens the TCP connection under the 10 second dial timeout and the
// caller's context.
func (c Config) dial(ctx context.Context) (net.Conn, error) {
	d := &net.Dialer{Timeout: dialTimeout}
	conn, err := d.DialContext(ctx, "tcp", c.addr())
	if err != nil {
		return nil, fmt.Errorf("mailer: dial %s: %w", c.addr(), err)
	}
	return conn, nil
}

// conversationDeadline is the ctx deadline when it has one, and a fixed bound
// otherwise.
func conversationDeadline(ctx context.Context) time.Time {
	if deadline, ok := ctx.Deadline(); ok {
		return deadline
	}
	return time.Now().Add(conversationTimeout)
}

// envelopeSender is the bare address in MAIL FROM. The From header may carry a
// display name; the envelope may not.
func (c Config) envelopeSender() string {
	from := strings.TrimSpace(c.From)
	if addr, err := mail.ParseAddress(from); err == nil {
		return addr.Address
	}
	return from
}

// message renders the RFC 5322 entity. The header block is fixed except for the
// three values validate has already cleared of line breaks.
func (c Config) message(to, subject, body string) []byte {
	var b strings.Builder
	b.Grow(len(body) + 256)
	writeHeader(&b, "From", strings.TrimSpace(c.From))
	writeHeader(&b, "To", strings.TrimSpace(to))
	// The subject is the only value that may be non-ASCII; RFC 2047 encoding
	// keeps a German or Japanese subject header legal without letting it end the
	// line.
	writeHeader(&b, "Subject", mime.QEncoding.Encode("utf-8", subject))
	writeHeader(&b, "Date", time.Now().Format(time.RFC1123Z))
	writeHeader(&b, "MIME-Version", "1.0")
	writeHeader(&b, "Content-Type", "text/plain; charset=UTF-8")
	writeHeader(&b, "Content-Transfer-Encoding", "8bit")
	b.WriteString("\r\n")
	text := crlf(body)
	b.WriteString(text)
	if !strings.HasSuffix(text, "\r\n") {
		b.WriteString("\r\n")
	}
	return []byte(b.String())
}

func writeHeader(b *strings.Builder, name, value string) {
	b.WriteString(name)
	b.WriteString(": ")
	b.WriteString(value)
	b.WriteString("\r\n")
}

// crlf converts every line ending in body to CRLF. A body that already uses
// CRLF is left alone; a bare LF is converted, never doubled.
func crlf(body string) string {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	return strings.ReplaceAll(body, "\n", "\r\n")
}
