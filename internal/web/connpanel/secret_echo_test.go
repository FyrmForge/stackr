package connpanel

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/ui/connectors"
)

// A refused form never carries a typed secret back: password and multiline
// come back empty with a hint, anywhere in the body, errors kept.
func TestRefusedFormNeverEchoesASecret(t *testing.T) {
	const marker = "MARKER-s3cret-value-123"
	fs := []service.ConnectorField{
		{Name: "host", Label: "Host", Type: service.FieldText},
		{Name: "pass", Label: "Password", Type: service.FieldSecret, Secret: true, Help: "From the provider."},
		{Name: "key", Label: "Key", Type: service.FieldSecret, Secret: true, Multiline: true},
		{Name: "other", Label: "Other", Type: service.FieldSecret, Secret: true},
	}
	e := echo.New()
	c := e.NewContext(httptest.NewRequest(http.MethodPost, "/", nil), httptest.NewRecorder())
	vals := map[string]string{"host": "example.com", "pass": marker, "key": marker, "other": ""}
	errs := map[string]string{"pass": "Wrong password.", "general": "Refused."}
	v := connectors.SetupView{Post: "/x", Errors: errs, Connect: "Connect", Total: 1,
		Steps: []connectors.Step{{Title: "Connect", Fields: Panel{}.fieldsOf(c, fs, vals, errs, "/x/validate/")}}}
	var b bytes.Buffer
	if err := connectors.Setup(v).Render(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	body := b.String()
	if strings.Contains(body, marker) {
		t.Fatal("the typed secret is in the response")
	}
	if got := strings.Count(body, "Type it again."); got != 2 {
		t.Errorf("hint count %d, want 2 (typed fields only)", got)
	}
	// the first field with an error takes focus, only that one
	if strings.Count(body, "autofocus") != 1 {
		t.Errorf("focus: %d autofocus", strings.Count(body, "autofocus"))
	}
	if !strings.Contains(body, "Wrong password.") || !strings.Contains(body, "From the provider.") || !strings.Contains(body, "example.com") {
		t.Errorf("error, help or plain value dropped")
	}
}

// The edit form after a refused save: an untouched stored secret has no hint, a typed one does.
func TestRefusedCredentialsRetypeHint(t *testing.T) {
	fs := []service.ConnectorField{{Name: "pass", Label: "Password", Secret: true}, {Name: "key", Label: "Key", Secret: true, Multiline: true}}
	e := echo.New()
	c := e.NewContext(httptest.NewRequest(http.MethodPost, "/", nil), httptest.NewRecorder())
	c.Set(retypeKey, map[string]bool{"pass": true, "key": false})
	out := Panel{}.fieldsOf(c, fs, map[string]string{}, nil, "")
	if !out[0].Retype || out[1].Retype || !out[0].Stored || out[0].Value != "" {
		t.Fatalf("%+v", out)
	}
	var b bytes.Buffer
	_ = connectors.Setup(connectors.SetupView{Total: 1, Steps: []connectors.Step{{Fields: out}}}).Render(context.Background(), &b)
	if strings.Count(b.String(), "Type it again.") != 1 || strings.Count(b.String(), "Stored.") != 1 || strings.Count(b.String(), "••••••••••••") != 1 {
		t.Error(b.String())
	}
}

// A value refused as a secret (not_pattern) never comes back, whatever the field's type.
func TestRefusedAsSecretNeverEchoes(t *testing.T) {
	const marker = "tskey-MARKER-s3cret-value-123"
	fs := []service.ConnectorField{{Name: "id", Label: "Client ID", Type: service.FieldText, NotPattern: "(?i)^tskey-", NotMessage: "This is the secret. Paste the client ID."}}
	e := echo.New()
	c := e.NewContext(httptest.NewRequest(http.MethodPost, "/", nil), httptest.NewRecorder())
	errs := map[string]string{"id": fs[0].Check(marker)}
	out := Panel{}.fieldsOf(c, fs, map[string]string{"id": marker}, errs, "/x/validate/")
	var b bytes.Buffer
	_ = connectors.Setup(connectors.SetupView{Total: 1, Errors: errs, Steps: []connectors.Step{{Fields: out}}}).Render(context.Background(), &b)
	if strings.Contains(b.String(), "MARKER") || !strings.Contains(b.String(), "Paste the client ID.") {
		t.Error("the refused secret is in the response, or the error is gone")
	}
}
