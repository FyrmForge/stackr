package smtp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/FyrmForge/hamr/pkg/email"

	"github.com/FyrmForge/stackr/internal/service/errs"
)

const (
	dialTimeout = 10 * time.Second
	// opTimeout bounds a whole check or send, the dial included; well under
	// the panel's request limit so the clear error gets back to the user.
	opTimeout = 20 * time.Second
)

var _ email.Sender = (*Conn)(nil)

// dial opens the server, secures it, signs in when asked, and returns the
// client: everything a check needs, and a send's start.
func (c *Conn) dial(ctx context.Context) (*smtp.Client, func(), error) {
	op := opTimeout
	if c.timeout > 0 {
		op = c.timeout
	}
	deadline := time.Now().Add(op)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	addr := net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
	nc, err := (&net.Dialer{Timeout: min(dialTimeout, op)}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, nil, errs.Refusedf("Could not reach %s: %v", addr, err)
	}
	stop := context.AfterFunc(ctx, func() { _ = nc.Close() })
	closeAll := func() { stop(); _ = nc.Close() }
	_ = nc.SetDeadline(deadline)
	conf := c.tlsConf.Clone()
	if conf == nil {
		conf = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	conf.ServerName = c.Host
	conn := net.Conn(nc)
	if c.TLS == ModeTLS {
		tc := tls.Client(nc, conf)
		if err := tc.HandshakeContext(ctx); err != nil {
			closeAll()
			return nil, nil, errs.Refusedf("TLS to %s failed: %v", addr, err)
		}
		conn = tc
	}
	cl, err := smtp.NewClient(conn, c.Host)
	if err != nil {
		closeAll()
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() || ctx.Err() != nil {
			return nil, nil, errs.Invalidf("tls", "No SMTP greeting from %s. Is the TLS mode right?", addr)
		}
		return nil, nil, errs.Refusedf("%s did not greet: %v", addr, err)
	}
	fail := func(err error) (*smtp.Client, func(), error) {
		closeAll()
		return nil, nil, err
	}
	// Say who we are before anything else; the client would say "localhost".
	if err := cl.Hello(c.FromAddress[strings.LastIndex(c.FromAddress, "@")+1:]); err != nil {
		return fail(errs.Refusedf("%s refused the greeting: %v", addr, err))
	}
	if c.TLS == ModeSTARTTLS {
		if ok, _ := cl.Extension("STARTTLS"); !ok {
			return fail(errs.Refusedf("%s does not offer STARTTLS", addr))
		}
		if err := cl.StartTLS(conf); err != nil {
			return fail(errs.Refusedf("STARTTLS with %s failed: %v", addr, err))
		}
	}
	if c.Username != "" {
		if err := cl.Auth(smtp.PlainAuth("", c.Username, c.Password, c.Host)); err != nil {
			return fail(errs.Invalidf("password", "The server refused the username or password: %v", err))
		}
	}
	return cl, closeAll, nil
}

// Validate dials the server and signs in, then quits: the saved settings
// work.
func (c *Conn) Validate(ctx context.Context) error {
	if c.offline {
		return nil
	}
	cl, closeAll, err := c.dial(ctx)
	if err != nil {
		return err
	}
	defer closeAll()
	_ = cl.Quit()
	return nil
}

// Send sends msg through the server. A message without From takes the
// connection's own.
func (c *Conn) Send(ctx context.Context, msg email.Message) (*email.Result, error) {
	if msg.From.Email == "" {
		msg.From = email.Addr(c.FromName, c.FromAddress)
	}
	raw, rcpts, id, err := build(msg, time.Now())
	if err != nil {
		return nil, err
	}
	cl, closeAll, err := c.dial(ctx)
	if err != nil {
		return nil, err
	}
	defer closeAll()
	from, _ := mail.ParseAddress(msg.From.Email)
	if err := cl.Mail(from.Address); err != nil {
		return nil, errs.Refusedf("The server refused the sender: %v", err)
	}
	for _, r := range rcpts {
		if err := cl.Rcpt(r); err != nil {
			return nil, errs.Refusedf("The server refused %s: %v", r, err)
		}
	}
	w, err := cl.Data()
	if err != nil {
		return nil, errs.Refusedf("The server refused the message: %v", err)
	}
	if _, err := w.Write(raw); err != nil {
		return nil, errs.Refusedf("Sending failed: %v", err)
	}
	if err := w.Close(); err != nil {
		return nil, errs.Refusedf("The server refused the message: %v", err)
	}
	_ = cl.Quit()
	return &email.Result{ID: id}, nil
}

// hdr strips CR, LF and NUL from a header value.
func hdr(s string) string { return clean(s) }

// mailbox is a as a header value; the address must parse.
func mailbox(a email.Address) (*mail.Address, error) {
	p, err := mail.ParseAddress(hdr(a.Email))
	if err != nil || p.Address != hdr(a.Email) {
		return nil, errs.Invalidf("to", "%q is not an email address", a.Email)
	}
	return &mail.Address{Name: hdr(a.Name), Address: p.Address}, nil
}

func mailboxes(as []email.Address) (hdrs string, plain []string, err error) {
	var parts []string
	for _, a := range as {
		m, err := mailbox(a)
		if err != nil {
			return "", nil, err
		}
		parts = append(parts, m.String())
		plain = append(plain, m.Address)
	}
	return strings.Join(parts, ", "), plain, nil
}

// reserved are headers build writes itself.
var reserved = map[string]bool{
	"from": true, "to": true, "cc": true, "bcc": true, "reply-to": true, "subject": true,
	"date": true, "message-id": true, "mime-version": true, "content-type": true,
	"content-transfer-encoding": true,
}

// build is msg as the bytes of an RFC 5322 message, its envelope
// recipients and its Message-ID.
func build(msg email.Message, now time.Time) (raw []byte, rcpts []string, id string, err error) {
	if len(msg.Attachments) > 0 || len(msg.Inline) > 0 {
		return nil, nil, "", errs.Refusedf("Attachments are not supported")
	}
	if len(msg.To) == 0 {
		return nil, nil, "", errs.Invalidf("to", "Enter an email address")
	}
	from, err := mailbox(msg.From)
	if err != nil {
		return nil, nil, "", err
	}
	to, toR, err := mailboxes(msg.To)
	if err != nil {
		return nil, nil, "", err
	}
	cc, ccR, err := mailboxes(msg.Cc)
	if err != nil {
		return nil, nil, "", err
	}
	_, bccR, err := mailboxes(msg.Bcc)
	if err != nil {
		return nil, nil, "", err
	}
	rcpts = append(append(toR, ccR...), bccR...)
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	domain := from.Address[strings.LastIndex(from.Address, "@")+1:]
	id = "<" + hex.EncodeToString(b) + "@" + domain + ">"

	var h bytes.Buffer
	put := func(k, v string) { fmt.Fprintf(&h, "%s: %s\r\n", k, v) }
	put("Date", now.UTC().Format(time.RFC1123Z))
	put("Message-ID", id)
	put("From", from.String())
	put("To", to)
	if cc != "" {
		put("Cc", cc)
	}
	if msg.ReplyTo != nil {
		r, err := mailbox(*msg.ReplyTo)
		if err != nil {
			return nil, nil, "", err
		}
		put("Reply-To", r.String())
	}
	put("Subject", mime.QEncoding.Encode("utf-8", hdr(msg.Subject)))
	put("MIME-Version", "1.0")
	keys := make([]string, 0, len(msg.Headers))
	for k := range msg.Headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if reserved[strings.ToLower(k)] || k == "" || textproto.TrimString(k) != k || strings.ContainsAny(k, ":\r\n \t") {
			continue
		}
		put(k, mime.QEncoding.Encode("utf-8", hdr(msg.Headers[k])))
	}

	var body bytes.Buffer
	switch {
	case msg.Text != "" && msg.HTML != "":
		mw := multipart.NewWriter(&body)
		put("Content-Type", "multipart/alternative; boundary="+mw.Boundary())
		for _, p := range []struct{ typ, text string }{{"text/plain", msg.Text}, {"text/html", msg.HTML}} {
			pw, err := mw.CreatePart(textproto.MIMEHeader{
				"Content-Type":              {p.typ + "; charset=utf-8"},
				"Content-Transfer-Encoding": {"quoted-printable"},
			})
			if err != nil {
				return nil, nil, "", err
			}
			qw := quotedprintable.NewWriter(pw)
			_, _ = qw.Write([]byte(p.text))
			_ = qw.Close()
		}
		_ = mw.Close()
	default:
		typ, text := "text/plain", msg.Text
		if msg.HTML != "" {
			typ, text = "text/html", msg.HTML
		}
		put("Content-Type", typ+"; charset=utf-8")
		put("Content-Transfer-Encoding", "quoted-printable")
		qw := quotedprintable.NewWriter(&body)
		_, _ = qw.Write([]byte(text))
		_ = qw.Close()
	}
	h.WriteString("\r\n")
	h.Write(body.Bytes())
	return h.Bytes(), rcpts, id, nil
}
