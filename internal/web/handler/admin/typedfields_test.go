package admin_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// Each field type has its control, a hostile label or hint is escaped, a
// refused value shows under its field, and the connector's own check says
// its refusal as the connection's problem.
func TestTypedSetupFields(t *testing.T) {
	s := webtest.NewWith(t, []service.Option{service.WithKinds(servicetest.TypedKind{})})
	root := s.Session(t, s.User(t, "root@x.test", true))
	const base = "/-/admin/connectors/new/typed"

	body := s.As(t, root, "GET", base, nil).Body.String()
	for _, want := range []string{
		`type="number"`, `min="1"`, `max="10"`,
		`type="checkbox" id="debug" name="debug" value="true"`, `<input type="hidden" name="debug" value="false">`,
		`<input type="radio" name="mode" value="live" checked`, `<input type="radio" name="mode" value="revoked" class`,
		`&lt;img src=x onerror=alert(1)&gt;`, `&lt;b&gt;x&lt;/b&gt;`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("form lacks %q\n%s", want, body)
		}
	}
	if strings.Contains(body, "<img src=x") || strings.Contains(body, "<b>x</b>") {
		t.Errorf("a hostile label or hint is raw HTML\n%s", body)
	}

	// the blur check says what the submit says, through the real route
	if r := s.As(t, root, "POST", base+"/validate/count", url.Values{"count": {"11"}}); r.Code != http.StatusUnprocessableEntity || !strings.Contains(r.Body.String(), "Must be at most 10.") {
		t.Errorf("blur check of a bad value = %d\n%s", r.Code, r.Body)
	}
	if r := s.As(t, root, "POST", base+"/validate/count", url.Values{"count": {"3"}}); r.Code != http.StatusOK {
		t.Errorf("blur check of a good value = %d\n%s", r.Code, r.Body)
	}

	rec := s.As(t, root, "POST", base, url.Values{"name": {"a"}, "count": {"11"}, "debug": {"false"}, "mode": {"other"}})
	got := rec.Body.String()
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(got, "Must be at most 10.") || !strings.Contains(got, "Pick one of the choices.") {
		t.Fatalf("bad values = %d\n%s", rec.Code, got)
	}
	rec = s.As(t, root, "POST", base, url.Values{"name": {"a"}, "count": {"3"}, "debug": {"false", "true"}, "mode": {"revoked"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("good values = %d\n%s", rec.Code, rec.Body)
	}
	cs, _ := s.Orch.ConnectorsAt(t.Context(), nil)
	if len(cs) != 1 {
		t.Fatalf("connectors = %v", cs)
	}
	c, err := s.Orch.CheckConnector(t.Context(), nil, cs[0].ID)
	if err != nil || !strings.Contains(c.CheckError, "The key was revoked (debug on)") {
		t.Fatalf("check = %q, %v", c.CheckError, err)
	}
}
