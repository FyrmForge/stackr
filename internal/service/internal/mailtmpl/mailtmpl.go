// Package mailtmpl renders the shared stackr account mail layout as HTML and plain text.
package mailtmpl

import (
	"bytes"
	"html/template"
	"strings"
)

// Mail is the content of one mail. Button and URL are optional together.
type Mail struct {
	Subject, Preheader, Heading string
	Paras                       []string
	Button, URL                 string
	After                       []string
	Why                         string
}

const font = `-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif`

var page = template.Must(template.New("mail").Funcs(template.FuncMap{
	"font": func() template.CSS { return font },
}).Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><meta name="color-scheme" content="light dark"><meta name="supported-color-schemes" content="light dark"><title>{{.M.Subject}}</title>
<style>
@media (max-width:480px){.px{padding-left:24px !important;padding-right:24px !important}}
@media (prefers-color-scheme:dark){
.bg{background-color:#0E0E11 !important}
.card{background-color:#1A1A1F !important;border-color:#26262E !important}
.rule{border-color:#26262E !important}
.tx{color:#EDECF2 !important}
.mu{color:#9B98A8 !important}
.btn{background-color:#7D5BF2 !important}
.lk{color:#BBA8FF !important}
.mu a,a.mu{color:#9B98A8 !important}
}
</style></head>
<body class="bg" style="margin:0;padding:0;background-color:#E9E8EF;">
<div style="display:none;max-height:0;overflow:hidden;opacity:0;color:transparent;">{{.M.Preheader}}</div>
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0" class="bg" style="background-color:#E9E8EF;"><tr><td align="center" style="padding:40px 16px;">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0" class="card" style="max-width:600px;background-color:#FFFFFF;border:1px solid #E2E0EA;border-radius:12px;">
<tr><td class="px rule" style="padding:24px 40px;border-bottom:1px solid #E2E0EA;font:700 20px/1 {{font}};"><a href="{{.PanelURL}}" class="tx" style="color:#1B1A22;text-decoration:none;">stackr</a></td></tr>
<tr><td class="px" style="padding:36px 40px 16px;"><table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0">
{{- if .M.Heading}}<tr><td class="tx" style="padding:0 0 12px 0;font:700 22px/1.3 {{font}};color:#1B1A22;">{{.M.Heading}}</td></tr>{{end}}
{{- range .M.Paras}}<tr><td class="tx" style="padding:0 0 16px 0;font:400 16px/1.55 {{font}};color:#1B1A22;">{{.}}</td></tr>{{end}}
{{- if .M.Button}}<tr><td style="padding:8px 0 24px 0;"><table role="presentation" cellpadding="0" cellspacing="0" border="0"><tr><td class="btn" bgcolor="#6D4FE0" style="background-color:#6D4FE0;border-radius:8px;"><a href="{{.M.URL}}" style="display:inline-block;padding:13px 26px;font:700 16px/1 {{font}};color:#FFFFFF;text-decoration:none;border-radius:8px;">{{.M.Button}}</a></td></tr></table></td></tr>
<tr><td class="mu" style="padding:0 0 16px 0;font:400 13px/1.5 {{font}};color:#5E5B6D;">Button not working? Paste this link into your browser:<br><a href="{{.M.URL}}" class="lk" style="color:#5A3ED0;word-break:break-all;">{{.M.URL}}</a></td></tr>{{end}}
{{- range .M.After}}<tr><td class="tx" style="padding:0 0 16px 0;font:400 16px/1.55 {{font}};color:#1B1A22;">{{.}}</td></tr>{{end}}
</table></td></tr>
<tr><td class="px rule mu" style="padding:20px 40px 28px;border-top:1px solid #E2E0EA;font:400 12px/1.6 {{font}};color:#5E5B6D;">Sent by <a href="{{.PanelURL}}" class="mu" style="color:#5E5B6D;">{{.PanelHost}}</a>. {{.M.Why}}</td></tr>
</table></td></tr></table></body></html>
`))

// Render returns the HTML and plain text bodies of m.
func Render(m Mail, panelURL, panelHost string) (html, text string, err error) {
	var b bytes.Buffer
	err = page.Execute(&b, struct {
		M                   Mail
		PanelURL, PanelHost string
	}{m, panelURL, panelHost})
	if err != nil {
		return "", "", err
	}
	var t strings.Builder
	t.WriteString("stackr\n" + strings.Repeat("=", 60) + "\n\n")
	if m.Heading != "" {
		t.WriteString(m.Heading + "\n\n")
	}
	for _, p := range m.Paras {
		t.WriteString(p + "\n\n")
	}
	if m.Button != "" {
		t.WriteString(m.Button + ":\n" + m.URL + "\n\n")
	}
	for _, p := range m.After {
		t.WriteString(p + "\n\n")
	}
	t.WriteString("--\nSent by " + panelHost + " (" + panelURL + ").\n" + m.Why + "\n")
	return b.String(), t.String(), nil
}
