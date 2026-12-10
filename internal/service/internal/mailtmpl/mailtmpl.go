// Package mailtmpl renders the shared stackr account mail layout as HTML and plain text.
package mailtmpl

import (
	"bytes"
	"context"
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

const styleBlock = `<style>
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
</style>`

// Render returns the HTML and plain text bodies of m.
func Render(m Mail, panelURL, panelHost string) (html, text string, err error) {
	var b bytes.Buffer
	err = page(m, panelURL, panelHost).Render(context.Background(), &b)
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
