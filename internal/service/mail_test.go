package service_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FyrmForge/hamr/pkg/email"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

// outbox is the mail transport of a test: it keeps what was sent and
// signals each async send's end.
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

func mailRig(t *testing.T) (*servicetest.Env, *outbox) {
	t.Helper()
	box := &outbox{done: make(chan struct{}, 8)}
	env := servicetest.New(t, func(c *service.Config) {
		c.MailTransport = box
		c.MailDone = func() { box.done <- struct{}{} }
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
	box.wait(t)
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
