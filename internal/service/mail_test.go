package service_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/FyrmForge/hamr/pkg/email"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

// outbox is the mail transport of a test: it keeps what was sent.
type outbox struct {
	mu   sync.Mutex
	sent []email.Message
	fail error // when set, Send refuses with it
}

func (o *outbox) failWith(err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.fail = err
}

func (o *outbox) Send(_ context.Context, m email.Message) (*email.Result, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.fail != nil {
		return nil, o.fail
	}
	o.sent = append(o.sent, m)
	return &email.Result{}, nil
}

func mailRig(t *testing.T) (*servicetest.Env, *outbox) {
	t.Helper()
	box := &outbox{}
	env := servicetest.New(t, func(c *service.Config) {
		c.MailTransport = box
		c.BaseURL = "https://panel.example.com:8443"
	})
	return env, box
}

func smtpValues(on bool) map[string]string {
	v := map[string]string{
		"host": "smtp.example.com", "port": "587", "tls": "starttls",
		"from_name": "stackr", "from_address": "panel@example.com", "account_mail": "false",
	}
	if on {
		v["account_mail"] = "true"
	}
	return v
}

func TestMailOnNeedsConnectorAndSwitch(t *testing.T) {
	t.Parallel()
	env, _ := mailRig(t)
	ctx := context.Background()
	if env.Orch.MailOn(ctx) {
		t.Fatal("mail on with no connector")
	}
	a, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{Kind: "smtp", Values: smtpValues(false)})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(a.Connector.Capabilities, service.CapSendMail) {
		t.Fatalf("capabilities = %v", a.Connector.Capabilities)
	}
	if env.Orch.MailOn(ctx) {
		t.Fatal("mail on with the switch off")
	}
	if _, err := env.Orch.UpdateConnector(ctx, nil, a.Connector.ID, smtpValues(true)); err != nil {
		t.Fatal(err)
	}
	if !env.Orch.MailOn(ctx) {
		t.Fatal("mail off with the switch on")
	}
	st, err := env.Orch.MailState(ctx)
	if err != nil || !st.On || st.Connector != a.Connector.ID {
		t.Fatalf("state = %+v %v", st, err)
	}
}

func TestSMTPIsServerOnlyAndOne(t *testing.T) {
	t.Parallel()
	env, _ := mailRig(t)
	ctx := context.Background()
	org := "some-org"
	if slices.ContainsFunc(env.Orch.ConnectorKindsFor(context.Background(), &org, ""), func(k service.ConnectorKind) bool { return k.Name == "smtp" }) {
		t.Error("an org is offered smtp")
	}
	if !slices.ContainsFunc(env.Orch.ConnectorKindsFor(context.Background(), nil, ""), func(k service.ConnectorKind) bool { return k.Name == "smtp" }) {
		t.Error("the server is not offered smtp")
	}
	if _, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: &org, Kind: "smtp", Values: smtpValues(true)}); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("org add = %v", err)
	}
	if _, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{Kind: "smtp", Values: smtpValues(true)}); err != nil {
		t.Fatal(err)
	}
	_, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{Kind: "smtp", Values: smtpValues(true)})
	if _, ok := errs.IsConflict(err); !ok {
		t.Errorf("second row = %v", err)
	}
	bad := smtpValues(true)
	bad["port"], bad["from_address"] = "99999", "nobody"
	if _, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{Kind: "smtp", Values: bad}); err == nil {
		t.Error("bad values were accepted")
	}
}

func TestSendTestMail(t *testing.T) {
	t.Parallel()
	env, box := mailRig(t)
	ctx := context.Background()
	if err := env.Orch.SendTestMail(ctx, nil, "nope", "jo@example.com"); err == nil {
		t.Fatal("test mail sent with no connector")
	}
	add, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{Kind: "smtp", Values: smtpValues(false)})
	if err != nil {
		t.Fatal(err)
	}
	id := add.Connector.ID
	if err := env.Orch.SendTestMail(ctx, nil, id, "not an address"); err == nil {
		t.Error("a bad address was accepted")
	}
	other := "someorg"
	if err := env.Orch.SendTestMail(ctx, &other, id, "jo@example.com"); err == nil {
		t.Error("another scope reached the server connector")
	}
	if err := env.Orch.SendTestMail(ctx, nil, id, "Jo <jo@example.com>"); err != nil {
		t.Fatal(err) // works with the switch off
	}
	m := box.sent[0]
	if len(m.To) != 1 || m.To[0].Email != "jo@example.com" || m.From.Email != "panel@example.com" || m.From.Name != "stackr" ||
		m.HTML == "" || m.Text == "" || !strings.Contains(m.Text, "test") {
		t.Errorf("message = %+v", m)
	}
}

func TestSendMailAsyncAndGated(t *testing.T) {
	t.Parallel()
	env, box := mailRig(t)
	ctx := context.Background()
	env.Orch.SendMail(ctx, "a@example.com", "Hello", "Body") // no connector: nothing, no signal
	a, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{Kind: "smtp", Values: smtpValues(false)})
	if err != nil {
		t.Fatal(err)
	}
	env.Orch.SendMail(ctx, "a@example.com", "Hello", "Body") // switch off: nothing
	if _, err := env.Orch.UpdateConnector(ctx, nil, a.Connector.ID, smtpValues(true)); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(ctx)
	env.Orch.SendMail(cctx, "a@example.com", "Hello", "Body")
	cancel() // the request ends; the send does not
	env.WaitMail(t)
	box.mu.Lock()
	defer box.mu.Unlock()
	if len(box.sent) != 1 || box.sent[0].Subject != "Hello" {
		t.Fatalf("sent = %+v", box.sent)
	}
}

func TestPanelLinkKeepsPort(t *testing.T) {
	t.Parallel()
	env, _ := mailRig(t)
	if got := env.Orch.PanelLink(context.Background(), "/login/reset/x"); got != "https://panel.example.com:8443/login/reset/x" {
		t.Errorf("link = %s", got)
	}
}

// mailProblem is the open mail.failed problem's text; "" when there is none.
func mailProblem(t *testing.T, env *servicetest.Env) string {
	t.Helper()
	ps, err := env.Orch.Problems(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ps {
		if p.Key == "mail.failed" {
			if p.Severity != service.SevWarning {
				t.Errorf("severity = %q", p.Severity)
			}
			return p.Message
		}
	}
	return ""
}

func TestFailedBackgroundMailOpensProblem(t *testing.T) {
	t.Parallel()
	env, box := mailRig(t)
	mailOn(t, env)
	ctx := context.Background()
	org := env.Org(t, "acme")
	by := env.User(t, "sam@example.com", false)
	env.Member(t, org, by, "owner")
	box.failWith(errors.New("535 bad login\nfor smtp"))

	if _, err := env.Orch.Invite(ctx, org, "b@example.com", "viewer", by); err != nil {
		t.Fatal(err)
	}
	env.WaitMail(t)
	want := "Could not send the invite email: 535 bad login for smtp."
	if got := mailProblem(t, env); got != want {
		t.Fatalf("problem = %q, want %q", got, want)
	}

	// a later good send clears it
	box.failWith(nil)
	if _, err := env.Orch.Invite(ctx, org, "c@example.com", "viewer", by); err != nil {
		t.Fatal(err)
	}
	env.WaitMail(t)
	if got := mailProblem(t, env); got != "" {
		t.Fatalf("problem still open: %q", got)
	}
}

func TestFailedResetMailOpensProblem(t *testing.T) {
	t.Parallel()
	env, box := mailRig(t)
	mailOn(t, env)
	userWithPassword(t, env, "jo@example.com", "old password 1")
	box.failWith(errors.New("connection refused"))
	if err := env.Orch.RequestPasswordReset(context.Background(), "jo@example.com", service.RequestMeta{}); err != nil {
		t.Fatal(err)
	}
	env.WaitMail(t)
	got := mailProblem(t, env)
	if got != "Could not send the password reset email: connection refused." || strings.Contains(got, "jo@example.com") {
		t.Fatalf("problem = %q", got)
	}
}

func TestTestMailAndTheMailProblem(t *testing.T) {
	t.Parallel()
	env, box := mailRig(t)
	ctx := context.Background()
	add, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{Kind: "smtp", Values: smtpValues(false)})
	if err != nil {
		t.Fatal(err)
	}
	id := add.Connector.ID

	box.failWith(errors.New("refused"))
	if err := env.Orch.SendTestMail(ctx, nil, id, "jo@example.com"); err == nil {
		t.Fatal("test mail did not fail")
	}
	if got := mailProblem(t, env); got != "" {
		t.Fatalf("a failed test mail opened %q", got)
	}

	// a failed background send opens it, a good test mail clears it
	if _, err := env.Orch.UpdateConnector(ctx, nil, id, smtpValues(true)); err != nil {
		t.Fatal(err)
	}
	org := env.Org(t, "acme")
	by := env.User(t, "sam@example.com", false)
	env.Member(t, org, by, "owner")
	if _, err := env.Orch.Invite(ctx, org, "b@example.com", "viewer", by); err != nil {
		t.Fatal(err)
	}
	env.WaitMail(t)
	if mailProblem(t, env) == "" {
		t.Fatal("background failure left no problem")
	}
	box.failWith(nil)
	if err := env.Orch.SendTestMail(ctx, nil, id, "jo@example.com"); err != nil {
		t.Fatal(err)
	}
	if got := mailProblem(t, env); got != "" {
		t.Fatalf("problem still open: %q", got)
	}
}
