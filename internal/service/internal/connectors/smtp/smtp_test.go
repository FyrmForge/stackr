package smtp_test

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
	"io"
	"math/big"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FyrmForge/hamr/pkg/email"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors/smtp"
)

// fake is an in-process SMTP server speaking just enough of the dialog.
type fake struct {
	ln       net.Listener
	cert     tls.Certificate
	pool     *x509.CertPool
	implicit bool   // TLS from the first byte
	noTLS    bool   // does not offer STARTTLS
	user     string // "" = no AUTH offered
	pass     string

	mu       sync.Mutex
	gotAuth  string
	gotTLS   bool
	gotFrom  string
	gotRcpts []string
	gotData  string
}

func newFake(t *testing.T, implicit bool) *fake {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "fake"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(der)
	f := &fake{implicit: implicit, cert: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool: x509.NewCertPool()}
	f.pool.AddCert(leaf)
	f.ln, err = net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.ln.Close() })
	go func() {
		for {
			c, err := f.ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	return f
}

func (f *fake) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	conf := &tls.Config{Certificates: []tls.Certificate{f.cert}}
	secure := false
	if f.implicit {
		c, secure = tls.Server(c, conf), true
	}
	r, w := bufio.NewReader(c), func(s string) { _, _ = io.WriteString(c, s+"\r\n") }
	w("220 fake ESMTP")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		verb := strings.ToUpper(strings.SplitN(line, " ", 2)[0])
		switch verb {
		case "EHLO":
			w("250-fake")
			if !secure && !f.noTLS {
				w("250-STARTTLS")
			}
			if f.user != "" {
				w("250-AUTH PLAIN")
			}
			w("250 8BITMIME")
		case "STARTTLS":
			w("220 go ahead")
			c, secure = tls.Server(c, conf), true
			r, w = bufio.NewReader(c), func(s string) { _, _ = io.WriteString(c, s+"\r\n") }
		case "AUTH":
			b, _ := base64.StdEncoding.DecodeString(strings.Fields(line)[2])
			parts := strings.Split(string(b), "\x00")
			if len(parts) != 3 || parts[1] != f.user || parts[2] != f.pass {
				w("535 no")
				continue
			}
			f.mu.Lock()
			f.gotAuth = parts[1]
			f.mu.Unlock()
			w("235 ok")
		case "MAIL":
			f.mu.Lock()
			f.gotFrom, f.gotTLS = line, secure
			f.mu.Unlock()
			w("250 ok")
		case "RCPT":
			f.mu.Lock()
			f.gotRcpts = append(f.gotRcpts, line)
			f.mu.Unlock()
			w("250 ok")
		case "DATA":
			w("354 go")
			var sb strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil || l == ".\r\n" {
					break
				}
				sb.WriteString(l)
			}
			f.mu.Lock()
			f.gotData = sb.String()
			f.mu.Unlock()
			w("250 queued")
		case "QUIT":
			w("221 bye")
			return
		default:
			w("250 ok")
		}
	}
}

func (f *fake) conn(t *testing.T, mode string) connectors.Conn {
	t.Helper()
	_, port, _ := net.SplitHostPort(f.ln.Addr().String())
	c := smtp.KindWith(&tls.Config{RootCAs: f.pool, MinVersion: tls.VersionTLS12}, 0).New()
	vals := map[string]string{
		"host": "127.0.0.1", "port": port, "tls": mode, "from_name": "stackr", "from_address": "panel@example.com",
		"username": f.user, "password": f.pass, "account_mail": "true",
	}
	if err := c.Setup(vals); err != nil {
		t.Fatal(err)
	}
	return c
}

func sender(t *testing.T, c connectors.Conn) email.Sender {
	t.Helper()
	s, ok := connectors.MailerOf(c)
	if !ok {
		t.Fatal("no send mail capability")
	}
	return s
}

func TestCapabilityAndFields(t *testing.T) {
	t.Parallel()
	k := smtp.Kind{}
	if got := connectors.Caps(k); len(got) != 1 || got[0] != connectors.CapSendMail {
		t.Errorf("caps = %v", got)
	}
	c := k.New()
	err := c.Setup(map[string]string{"host": "", "port": "0", "tls": "plain", "from_address": "x"})
	if len(errs.Invalids(err)) != 4 {
		t.Errorf("setup refusals = %v", err)
	}
}

func TestSTARTTLSWithAuth(t *testing.T) {
	t.Parallel()
	f := newFake(t, false)
	f.user, f.pass = "jo", "secret"
	c := f.conn(t, smtp.ModeSTARTTLS)
	if err := c.(connectors.Validator).Validate(context.Background()); err != nil {
		t.Fatal(err)
	}
	res, err := sender(t, c).Send(context.Background(), email.Message{
		To:      []email.Address{email.Addr("Ann", "ann@example.com")},
		Subject: "Hi",
		Text:    "plain body é",
		HTML:    "<p>html body</p>",
	})
	if err != nil || res.ID == "" {
		t.Fatalf("send = %v %v", res, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.gotAuth != "jo" || !f.gotTLS || !strings.Contains(f.gotFrom, "<panel@example.com>") || len(f.gotRcpts) != 1 || !strings.Contains(f.gotRcpts[0], "<ann@example.com>") {
		t.Fatalf("server saw auth=%q tls=%v from=%q rcpts=%v", f.gotAuth, f.gotTLS, f.gotFrom, f.gotRcpts)
	}
	m, err := mail.ReadMessage(strings.NewReader(f.gotData))
	if err != nil {
		t.Fatal(err)
	}
	if m.Header.Get("From") != `"stackr" <panel@example.com>` || m.Header.Get("Subject") != "Hi" || m.Header.Get("Date") == "" || m.Header.Get("Message-ID") != res.ID {
		t.Errorf("headers = %v", m.Header)
	}
	mt, params, err := mime.ParseMediaType(m.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/alternative" {
		t.Fatalf("content type %q %v", mt, err)
	}
	mr := multipart.NewReader(m.Body, params["boundary"])
	var types, bodies []string
	for {
		p, err := mr.NextPart()
		if err != nil {
			break
		}
		b, _ := io.ReadAll(quotedprintable.NewReader(p))
		types = append(types, p.Header.Get("Content-Type"))
		bodies = append(bodies, string(b))
	}
	if len(types) != 2 || !strings.HasPrefix(types[0], "text/plain") || !strings.HasPrefix(types[1], "text/html") ||
		strings.TrimSpace(bodies[0]) != "plain body é" || strings.TrimSpace(bodies[1]) != "<p>html body</p>" {
		t.Errorf("parts = %v %q", types, bodies)
	}
}

func TestImplicitTLS(t *testing.T) {
	t.Parallel()
	f := newFake(t, true)
	c := f.conn(t, smtp.ModeTLS)
	if _, err := sender(t, c).Send(context.Background(), email.Message{To: []email.Address{email.Addr("", "ann@example.com")}, Subject: "Hi", Text: "x"}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.gotTLS || f.gotAuth != "" {
		t.Errorf("tls=%v auth=%q", f.gotTLS, f.gotAuth)
	}
	if !strings.Contains(f.gotData, "Content-Type: text/plain; charset=utf-8") {
		t.Errorf("data = %q", f.gotData)
	}
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	f := newFake(t, false)
	f.user, f.pass = "jo", "secret"
	c := f.conn(t, smtp.ModeSTARTTLS)
	if err := c.Setup(map[string]string{"host": "127.0.0.1", "port": strconv.Itoa(portOf(f)), "tls": "starttls", "username": "jo", "password": "wrong", "from_address": "a@example.com"}); err != nil {
		t.Fatal(err)
	}
	err := c.(connectors.Validator).Validate(context.Background())
	if inv, ok := errs.IsInvalid(err); !ok || inv.Field != "password" {
		t.Errorf("bad password = %v", err)
	}
	if err != nil && strings.Contains(err.Error(), "wrong") {
		t.Error("the refusal repeats the password")
	}
	n := newFake(t, false)
	n.noTLS = true
	if err := n.conn(t, smtp.ModeSTARTTLS).(connectors.Validator).Validate(context.Background()); err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Errorf("no STARTTLS offered = %v", err)
	}
	// a server that does not trust: the default roots refuse the fake's cert
	d := smtp.Kind{}.New()
	_ = d.Setup(map[string]string{"host": "127.0.0.1", "port": strconv.Itoa(portOf(f)), "tls": "starttls", "from_address": "a@example.com"})
	if err := d.(connectors.Validator).Validate(context.Background()); err == nil {
		t.Error("an untrusted certificate was accepted")
	}
}

func portOf(f *fake) int { return f.ln.Addr().(*net.TCPAddr).Port }

func TestHeaderInjectionStripped(t *testing.T) {
	t.Parallel()
	f := newFake(t, false)
	c := f.conn(t, smtp.ModeSTARTTLS)
	_, err := sender(t, c).Send(context.Background(), email.Message{
		From:    email.Addr("Evil\r\nBcc: x@evil.test", "panel@example.com"),
		To:      []email.Address{email.Addr("Ann\r\nBcc: y@evil.test", "ann@example.com")},
		Subject: "Hi\r\nBcc: z@evil.test",
		Text:    "x",
		Headers: map[string]string{"X-Note": "a\r\nBcc: w@evil.test", "Bcc": "q@evil.test", "Bad\r\nKey": "v"},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	head, _, _ := strings.Cut(f.gotData, "\r\n\r\n")
	for _, l := range strings.Split(head, "\r\n") {
		if strings.HasPrefix(strings.ToLower(l), "bcc:") {
			t.Errorf("an injected header line: %q", l)
		}
	}
	m, err := mail.ReadMessage(strings.NewReader(f.gotData))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.gotRcpts) != 1 || m.Header.Get("X-Note") == "" {
		t.Errorf("rcpts = %v, note %q", f.gotRcpts, m.Header.Get("X-Note"))
	}
	// an address with a line break is no address
	_, err = sender(t, c).Send(context.Background(), email.Message{To: []email.Address{email.Addr("", "a@example.com\r\nRCPT TO:<b@evil.test>")}, Text: "x"})
	if err == nil {
		t.Error("a line break in an address was sent")
	}
}

// A server that never greets (STARTTLS chosen on an implicit TLS port) is a
// field error naming the TLS mode, not a hang.
func TestSilentServerIsAGreetingError(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = c.Close() }()
		}
	}()
	c := smtp.KindWith(nil, 200*time.Millisecond).New()
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	if err := c.Setup(map[string]string{"host": "127.0.0.1", "port": port, "tls": "starttls", "from_address": "a@example.com"}); err != nil {
		t.Fatal(err)
	}
	err = c.(connectors.Validator).Validate(context.Background())
	if inv, ok := errs.IsInvalid(err); !ok || inv.Field != "tls" || !strings.Contains(err.Error(), "No SMTP greeting") {
		t.Errorf("silent server = %v", err)
	}
}
