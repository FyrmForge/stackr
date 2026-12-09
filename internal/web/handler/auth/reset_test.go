package auth_test

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FyrmForge/hamr/pkg/email"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

type outbox struct {
	mu   sync.Mutex
	sent []email.Message
	done chan struct{}
}

func (o *outbox) Send(_ context.Context, m email.Message) (*email.Result, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.sent = append(o.sent, m)
	return &email.Result{}, nil
}

// wait blocks until one async send ends, failing the test after 5s.
func (o *outbox) wait(t *testing.T) {
	t.Helper()
	select {
	case <-o.done:
	case <-time.After(5 * time.Second):
		t.Fatal("no mail send ended in 5s")
	}
}

// mailSite is a site whose mail goes to the returned outbox; the SMTP
// connector is added when on.
func mailSite(t *testing.T, on bool) (*webtest.Site, *outbox) {
	t.Helper()
	box := &outbox{done: make(chan struct{}, 16)}
	s := webtest.NewWith(t, nil, func(c *service.Config) {
		c.MailTransport = box
		c.MailDone = func() { box.done <- struct{}{} }
		c.BaseURL = "https://panel.example.com"
	})
	if on {
		_, err := s.Orch.AddConnector(context.Background(), service.ConnectorAdd{Kind: "smtp", Values: map[string]string{
			"host": "smtp.example.com", "port": "587", "tls": "starttls",
			"from_name": "stackr", "from_address": "panel@example.com", "account_mail": "true",
		}})
		if err != nil {
			t.Fatal(err)
		}
	}
	return s, box
}

var link = regexp.MustCompile(`/login/reset/([0-9a-f]{64})`)

func ask(t *testing.T, s *webtest.Site, addr string) *http.Response {
	t.Helper()
	rec := s.As(t, "", "POST", "/login/forgot", url.Values{"email": {addr}})
	return rec.Result()
}

func body(t *testing.T, s *webtest.Site, session, method, path string, form url.Values) (int, string, http.Header) {
	t.Helper()
	rec := s.As(t, session, method, path, form)
	return rec.Code, rec.Body.String(), rec.Header()
}

func TestForgotPasswordNeedsMail(t *testing.T) {
	s, _ := mailSite(t, false)
	for _, r := range [][2]string{{"GET", "/login/forgot"}, {"POST", "/login/forgot"}, {"GET", "/login/reset/abc"}, {"POST", "/login/reset/abc"}} {
		if code, _, _ := body(t, s, "", r[0], r[1], url.Values{"email": {"a@b.c"}}); code != http.StatusNotFound {
			t.Errorf("%s %s with mail off = %d, want 404", r[0], r[1], code)
		}
	}
	if _, b, _ := body(t, s, "", "GET", "/login", nil); strings.Contains(b, "Forgot password?") {
		t.Error("login shows Forgot password? with mail off")
	}
}

func TestForgotPasswordFlow(t *testing.T) {
	s, box := mailSite(t, true)
	if _, b, _ := body(t, s, "", "GET", "/login", nil); !strings.Contains(b, "Forgot password?") || !strings.Contains(b, "/login/forgot") {
		t.Error("login hides Forgot password? with mail on")
	}
	if code, b, _ := body(t, s, "", "GET", "/login/forgot", nil); code != 200 || !strings.Contains(b, "Send link") {
		t.Errorf("forgot page = %d", code)
	}
	const neutral = "If that email has an account, we sent a link. It works once, for 1 hour."
	unknown := ask(t, s, "nobody@acme.test")
	if unknown.StatusCode != 200 {
		t.Fatalf("unknown = %d", unknown.StatusCode)
	}
	rec := s.As(t, "", "POST", "/login/forgot", url.Values{"email": {"nobody@acme.test"}})
	if !strings.Contains(rec.Body.String(), neutral) {
		t.Errorf("unknown answer = %q", rec.Body.String())
	}
	box.wait(t) // both detached lookups ended, with nothing to send
	box.wait(t)
	box.mu.Lock()
	n := len(box.sent)
	box.mu.Unlock()
	if n != 0 {
		t.Fatal("mail to an unknown address")
	}
	rec = s.As(t, "", "POST", "/login/forgot", url.Values{"email": {"owner@acme.test"}})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), neutral) {
		t.Errorf("known answer = %d %q", rec.Code, rec.Body.String())
	}
	box.wait(t)
	tok := link.FindStringSubmatch(box.sent[0].Text)
	if tok == nil {
		t.Fatalf("no link in %q", box.sent[0].Text)
	}
	path := "/login/reset/" + tok[1]
	for range 2 {
		if code, b, _ := body(t, s, "", "GET", path, nil); code != 200 || !strings.Contains(b, "Set password") {
			t.Fatalf("GET reset = %d", code)
		}
	}
	if code, b, _ := body(t, s, "", "POST", path, url.Values{"password": {"new password 2"}, "confirm_password": {"other"}}); code != 422 || !strings.Contains(b, "do not match") {
		t.Errorf("mismatch = %d", code)
	}
	if code, b, _ := body(t, s, "", "POST", path, url.Values{"password": {"short"}, "confirm_password": {"short"}}); code != 422 || !strings.Contains(b, "at least 8") {
		t.Errorf("weak = %d", code)
	}
	code, _, h := body(t, s, "", "POST", path, url.Values{"password": {"new password 2"}, "confirm_password": {"new password 2"}})
	if code >= 400 || (h.Get("HX-Redirect") != "/login" && h.Get("Location") != "/login") {
		t.Errorf("reset = %d %v", code, h)
	}
	box.wait(t)
	if code, b, _ := body(t, s, "", "GET", path, nil); code != 404 || !strings.Contains(b, "This link has expired. ") || !strings.Contains(b, "/login/forgot") {
		t.Errorf("used link = %d %q", code, b)
	}
	if code, b, _ := body(t, s, "", "POST", path, url.Values{"password": {"third password 3"}, "confirm_password": {"third password 3"}}); code != 422 || !strings.Contains(b, "This link has expired.") {
		t.Errorf("used POST = %d %q", code, b)
	}
	if code, b, _ := body(t, s, "", "GET", "/login/reset/"+strings.Repeat("0", 64), nil); code != 404 || !strings.Contains(b, "This link has expired.") {
		t.Errorf("bad link = %d", code)
	}
}

// Past 3 asks an hour for one address the answer is the same and nothing is
// mailed; only the first limited ask is logged.
func TestForgotPasswordLimitPerEmail(t *testing.T) {
	s, box := mailSite(t, true)
	for range 5 {
		rec := s.As(t, "", "POST", "/login/forgot", url.Values{"email": {"Owner@acme.test"}})
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "we sent a link") {
			t.Fatalf("answer = %d %q", rec.Code, rec.Body.String())
		}
	}
	for range 3 {
		box.wait(t)
	}
	box.mu.Lock()
	n := len(box.sent)
	box.mu.Unlock()
	if n != 3 {
		t.Errorf("mails = %d, want 3", n)
	}
	es, err := s.Orch.SecurityLog(context.Background(), service.SecurityFilter{Action: "password.reset_ask"})
	if err != nil {
		t.Fatal(err)
	}
	limited := 0
	for _, e := range es {
		if e.Detail == "limited" {
			limited++
		}
	}
	if len(es) != 4 || limited != 1 {
		t.Errorf("ask rows = %d, limited = %d, want 4 and 1", len(es), limited)
	}
	// another address is not held back by it
	if rec := s.As(t, "", "POST", "/login/forgot", url.Values{"email": {"nobody@acme.test"}}); rec.Code != 200 {
		t.Errorf("other address = %d", rec.Code)
	}
}

func TestInviteNoteSaysSent(t *testing.T) {
	s, box := mailSite(t, true)
	rec := s.Do(t, "POST", "/acme/-/drawer/invite", url.Values{"email": {"new@acme.test"}, "role": {"member"}})
	box.wait(t)
	if b := rec.Body.String(); !strings.Contains(b, "Invite email on its way to new@acme.test.") || !strings.Contains(b, "/invite/") {
		t.Errorf("note = %q", b)
	}
	if len(box.sent) != 1 || !strings.Contains(box.sent[0].Subject, "invited you to acme") {
		t.Errorf("sent = %+v", box.sent)
	}
}

// During an upgrade's trial a reset would be undone by a rollback, so both
// POSTs wait, even though /login is exempt from the hold by prefix.
func TestResetHeldDuringUpgrade(t *testing.T) {
	s, box := mailSite(t, true)
	s.Orch.SetUpgradeHeld(true)
	for _, p := range []string{"/login/forgot", "/login/reset/abc"} {
		if code, _, _ := body(t, s, "", "POST", p, url.Values{"email": {"owner@acme.test"}}); code != http.StatusServiceUnavailable {
			t.Errorf("POST %s during an upgrade = %d, want 503", p, code)
		}
	}
	box.mu.Lock()
	defer box.mu.Unlock()
	if len(box.sent) != 0 {
		t.Error("mail sent during an upgrade")
	}
}
