package service

import (
	"context"

	"github.com/FyrmForge/hamr/pkg/email"

	"github.com/FyrmForge/stackr/internal/service/internal/mailtmpl"
)

// SendMail is sendMail for the external tests, one paragraph of body.
func (o *Orchestrator) SendMail(ctx context.Context, to, subject, para string) {
	o.sendMail(ctx, email.Addr("", to), "test", mailtmpl.Mail{Subject: subject, Heading: subject, Paras: []string{para}})
}

// PanelLink is panelLink for the external tests.
func (o *Orchestrator) PanelLink(ctx context.Context, path string) string {
	return o.panelLink(ctx, path)
}
