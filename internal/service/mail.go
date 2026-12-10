package service

import (
	"context"
	"log/slog"
	"net/mail"
	"regexp"
	"slices"
	"strings"

	"github.com/FyrmForge/hamr/pkg/email"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/mailtmpl"
)

// mail.go is the panel's own mail: the server's one SMTP connector, the
// switch that turns account mail on, and the send path every mail goes
// through.

// panelLink is path on the panel's own address, the way the web builds its
// links: the panel_domain setting with the base URL's scheme and port.
func (o *Orchestrator) panelLink(ctx context.Context, path string) string {
	return o.appBase(ctx) + path
}

// mailer is the server's SMTP connection, opened; false when there is none.
func (o *Orchestrator) mailer(ctx context.Context) (connectors.Conn, bool) {
	cs, err := o.conns.ListOf(ctx, nil, CapSendMail, false)
	if err != nil || len(cs) == 0 {
		return nil, false
	}
	c, err := o.conns.Of(ctx, nil, cs[0].ID)
	if err != nil {
		return nil, false
	}
	_, conn, err := o.open(c)
	if err != nil {
		return nil, false
	}
	return conn, true
}

// openMail is the server's SMTP connection when account mail is on: the
// server has an SMTP connector, its Send account mail switch is on and the
// panel has an address for the links.
func (o *Orchestrator) openMail(ctx context.Context) (connectors.Conn, bool) {
	conn, ok := o.mailer(ctx)
	if !ok || !accountMail(conn) || o.appBase(ctx) == "" {
		return nil, false
	}
	return conn, true
}

// accountMail is the connection's Send account mail switch.
func accountMail(conn connectors.Conn) bool {
	v, ok := connectors.ValuerOf(conn)
	return ok && v.Values()["account_mail"] == "true"
}

// MailOn says the panel sends account mail.
func (o *Orchestrator) MailOn(ctx context.Context) bool {
	_, ok := o.openMail(ctx)
	return ok
}

// checkMailer refuses a second server SMTP connector and one whose
// settings do not work.
func (o *Orchestrator) checkMailer(ctx context.Context, org *string, conn connectors.Conn) error {
	if org != nil {
		return errs.ErrNotFound
	}
	if cs, err := o.conns.ListOf(ctx, nil, CapSendMail, true); err != nil {
		return err
	} else if len(cs) > 0 {
		return errs.Conflictf("The server already has a mail connector.")
	}
	if v, ok := connectors.ValidatorOf(conn); ok {
		return v.Validate(ctx)
	}
	return nil
}

// deliver sends one message through the mock transport when there is one,
// else through the connection.
func (o *Orchestrator) deliver(ctx context.Context, conn connectors.Conn, to email.Address, m mailtmpl.Mail) error {
	s, ok := connectors.MailerOf(conn)
	if !ok {
		return errs.ErrNotFound
	}
	if o.cfg.MailTransport != nil {
		s = o.cfg.MailTransport
	}
	html, text, err := mailtmpl.Render(m, o.appBase(ctx), o.panelHost(ctx))
	if err != nil {
		return err
	}
	msg := email.Message{To: []email.Address{to}, Subject: m.Subject, Text: text, HTML: html}
	if v, ok := connectors.ValuerOf(conn); ok {
		msg.From = email.Addr(v.Values()["from_name"], v.Values()["from_address"])
	}
	if _, err = s.Send(ctx, msg); err != nil {
		return err
	}
	o.clearProblem(ctx, mailAlertKey)
	return nil
}

const mailAlertKey = "alert.mail.failed"

// mailFailed opens the banner for a background send that failed: the kind
// of mail and the server's one-line error, never the address.
func (o *Orchestrator) mailFailed(ctx context.Context, kind string, err error) {
	slog.Warn("mail: not sent", "kind", kind, "err", err)
	msg := addrLike.ReplaceAllString(oneLine(err.Error()), "the recipient")
	o.openProblem(ctx, mailAlertKey, SevWarning, "Could not send the "+kind+" email: "+msg+".")
}

// addrLike matches an address a server reply may echo back.
var addrLike = regexp.MustCompile(`<?[^\s<>@]+@[^\s<>@]+>?`)

// deliverLogged is deliver for a send nobody waits on: a failure is logged
// and opens the mail problem. kind names the mail in its text.
func (o *Orchestrator) deliverLogged(ctx context.Context, conn connectors.Conn, to email.Address, kind string, m mailtmpl.Mail) {
	if err := o.deliver(ctx, conn, to, m); err != nil {
		o.mailFailed(ctx, kind, err)
	}
}

// sendMail sends m (a kind mail, e.g. "invite") to one address in the
// background and says whether it was queued; a failure is logged and opens
// the mail problem. It does nothing, and says false, while account mail is
// off.
func (o *Orchestrator) sendMail(ctx context.Context, to email.Address, kind string, m mailtmpl.Mail) bool {
	conn, ok := o.openMail(ctx)
	if !ok {
		if c, has := o.mailer(ctx); has && accountMail(c) && o.appBase(ctx) == "" {
			slog.Warn("mail: not sent, the panel has no address (set BASE_URL or the panel domain)")
		}
		return false
	}
	o.detach(ctx, func(bg context.Context) { o.deliverLogged(bg, conn, to, kind, m) })
	return true
}

// WaitMail returns once no background mail is being sent: tests read the
// outbox after it.
func (o *Orchestrator) WaitMail() { o.trustAsync.Wait() }

// SendServerTestMail sends a test message to one address now through the
// server's mail connector. Refused while there is none.
func (o *Orchestrator) SendServerTestMail(ctx context.Context, to string) error {
	st, err := o.MailState(ctx)
	if err != nil {
		return err
	}
	if st.Connector == "" {
		return errs.Refusedf("Add an SMTP connector first")
	}
	return o.SendTestMail(ctx, nil, st.Connector, to)
}

// SendTestMail sends a test message to one address now through connection
// connectorID of orgID (nil = the server's) and answers with the server's
// refusal. The connection must send mail. It works with the account mail
// switch off.
func (o *Orchestrator) SendTestMail(ctx context.Context, orgID *string, connectorID, to string) error {
	p, err := mail.ParseAddress(strings.TrimSpace(to))
	if err != nil {
		return errs.Invalidf("to", "Enter an email address")
	}
	if o.appBase(ctx) == "" {
		return errs.Refusedf("Set the panel address first, mail links need it.")
	}
	c, err := o.conns.Of(ctx, orgID, connectorID)
	if err != nil {
		return err
	}
	if !slices.Contains(c.Capabilities, CapSendMail) {
		return errs.ErrNotFound
	}
	_, conn, err := o.open(c)
	if err != nil {
		return err
	}
	return o.deliver(ctx, conn, email.Addr("", p.Address), o.testMail(ctx))
}

// MailStatus is what the mail settings show: whether a mail connector is
// set up, its id and name, and whether account mail is on.
type MailStatus struct {
	Connector string `json:"connector,omitempty"`
	Name      string `json:"name,omitempty"`
	On        bool   `json:"on"`
}

// MailState is the server's mail connector and switch.
func (o *Orchestrator) MailState(ctx context.Context) (MailStatus, error) {
	cs, err := o.conns.ListOf(ctx, nil, CapSendMail, false)
	if err != nil || len(cs) == 0 {
		return MailStatus{}, err
	}
	return MailStatus{Connector: cs[0].ID, Name: cs[0].Name, On: o.MailOn(ctx)}, nil
}
