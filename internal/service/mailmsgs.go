package service

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"slices"
	"time"

	"github.com/FyrmForge/hamr/pkg/email"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/org"
	"github.com/FyrmForge/stackr/internal/service/internal/mailtmpl"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// mailmsgs.go is the words of the panel's account mail.

// panelHost is the panel's host name, for copy.
func (o *Orchestrator) panelHost(ctx context.Context) string {
	base := o.appBase(ctx)
	if u, err := url.Parse(base); err == nil && u.Host != "" {
		return u.Hostname()
	}
	return base
}

// mailWhen is a time in UTC as the mail says it.
func mailWhen(t time.Time) string { return t.UTC().Format("02-01-2006 at 15:04 UTC") }

// mailDate is a date in UTC as the mail says it.
func mailDate(t time.Time) string { return t.UTC().Format("02-01-2006") }

// whoName is a user's name for copy, else their email.
func whoName(u store.User) string { return cmp.Or(u.Name, u.Email) }

func (o *Orchestrator) inviteMail(ctx context.Context, inviter, orgName string, i store.Invite) mailtmpl.Mail {
	who := "Someone"
	if inviter != "" {
		who = inviter
	}
	ignore := "If you do not know " + who + ", ignore this email."
	if inviter == "" {
		ignore = "If you do not know who invited you, ignore this email."
	}
	return mailtmpl.Mail{
		Subject:   who + " invited you to " + orgName + " on stackr",
		Preheader: fmt.Sprintf("Accept the invite to join %s. It expires in %d days.", orgName, int(org.InviteTTL/(24*time.Hour))),
		Heading:   "Join " + orgName + " on stackr",
		Paras: []string{
			fmt.Sprintf("%s invited you to join %s as a %s.", who, orgName, i.Role),
			"This invite expires on " + mailDate(i.ExpiresAt) + ".",
		},
		Button: "Accept invite",
		URL:    o.panelLink(ctx, "/invite/"+i.ID),
		After:  []string{ignore},
		Why:    "You got this because " + who + " invited this address to " + orgName + ".",
	}
}

func (o *Orchestrator) resetMail(ctx context.Context, token string) mailtmpl.Mail {
	return mailtmpl.Mail{
		Subject:   "Reset your stackr password",
		Preheader: "This link works once and is valid for 1 hour.",
		Heading:   "Reset your password",
		Paras: []string{
			"Someone asked to reset the password for your account on " + o.panelHost(ctx) + ".",
			"This link works once and is valid for 1 hour.",
		},
		Button: "Reset password",
		URL:    o.panelLink(ctx, "/login/reset/"+token),
		After:  []string{"If it was not you, ignore this email. Your password stays as it is."},
		Why:    "You got this because a password reset was requested for this address.",
	}
}

const passwordWhy = "You got this because the password for this account changed."

func (o *Orchestrator) changedByYouMail(ctx context.Context, at time.Time) mailtmpl.Mail {
	return mailtmpl.Mail{
		Subject:   "Your stackr password was changed",
		Preheader: "You changed your password on " + mailDate(at) + ".",
		Heading:   "Your password was changed",
		Paras: []string{
			"You changed your password on " + o.panelHost(ctx) + " on " + mailWhen(at) + ".",
			"You were signed out everywhere.",
			"If it was not you, reset your password now and tell an admin.",
		},
		Button: "Reset password",
		URL:    o.panelLink(ctx, "/login/forgot"),
		Why:    passwordWhy,
	}
}

func (o *Orchestrator) changedByAdminMail(ctx context.Context, admin string, at time.Time) mailtmpl.Mail {
	return mailtmpl.Mail{
		Subject:   "An admin changed your stackr password",
		Preheader: admin + " set a new password for your account.",
		Heading:   "An admin changed your password",
		Paras: []string{
			admin + ", an admin on " + o.panelHost(ctx) + ", set a new password for your account on " + mailWhen(at) + ".",
			"Log in with the password " + admin + " gave you, then change it.",
			"You were signed out everywhere.",
			"API keys still work. Revoke them on the API keys page if someone else may have had access.",
		},
		Button: "Log in",
		URL:    o.panelLink(ctx, "/login"),
		After:  []string{"If you did not expect this, contact " + admin + " or another admin."},
		Why:    passwordWhy,
	}
}

func (o *Orchestrator) afterResetMail(ctx context.Context, at time.Time) mailtmpl.Mail {
	return mailtmpl.Mail{
		Subject:   "Your stackr password was reset",
		Preheader: "Your password changed. You were signed out everywhere.",
		Heading:   "Your password was reset",
		Paras: []string{
			"You reset your password on " + o.panelHost(ctx) + " on " + mailWhen(at) + ".",
			"You were signed out everywhere.",
			"API keys still work. Revoke them on the API keys page if someone else may have had access.",
			"If it was not you, contact an admin now.",
		},
		Button: "Log in",
		URL:    o.panelLink(ctx, "/login"),
		Why:    passwordWhy,
	}
}

func (o *Orchestrator) testMail(ctx context.Context) mailtmpl.Mail {
	by := "Someone"
	if id, _ := store.ActorFrom(ctx); id != "" {
		if u, err := o.users.Get(ctx, id); err == nil {
			by = whoName(u)
		}
	}
	host := o.panelHost(ctx)
	return mailtmpl.Mail{
		Subject:   "Test email from " + host,
		Preheader: "If you can read this, mail works.",
		Heading:   "Mail works",
		Paras: []string{
			"This is a test email from the SMTP connector on " + host + ".",
			by + " sent it from the connector settings.",
		},
		Why: "You got this because someone sent a test email to this address from the connector settings.",
	}
}

// addressMail is the one mail about the server's public address; the
// subject and the paragraphs differ (an empty one is left out).
// The button opens path on the panel.
func (o *Orchestrator) addressMail(ctx context.Context, path, button, subject string, paras ...string) mailtmpl.Mail {
	paras = slices.DeleteFunc(paras, func(p string) bool { return p == "" })
	return mailtmpl.Mail{
		Subject:   subject,
		Preheader: paras[0],
		Heading:   subject,
		Paras:     paras,
		Button:    button,
		URL:       o.panelLink(ctx, path),
		Why:       "You got this because you are a server admin on " + o.panelHost(ctx) + ".",
	}
}

// mailAddr is a recipient; org.go's Invite has a parameter that hides the
// email package.
func mailAddr(name, addr string) email.Address { return email.Addr(name, addr) }
