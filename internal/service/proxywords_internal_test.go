package service

import (
	"errors"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
)

// What Caddy said is told in a few plain words, never its own text.
func TestRefusalWhyIsPlain(t *testing.T) {
	for in, want := range map[string]string{
		`caddy POST /load: 400: {"error":"loading handler modules: position 0: loading module 'nonesuch': unknown module: http.handlers.nonesuch"}`:                       "the proxy does not know the handler nonesuch",
		`caddy POST /load: 400: {"error":"provision http.matchers.host: converting hostname 'xn--z.example.net' to ASCII: idna: invalid label \"z\""}`:                       "the proxy cannot read the host name xn--z.example.net",
		`caddy POST /load: 400: {"error":"provision http.matchers.client_ip: parsing CIDR expression 'bad/range': netip.ParsePrefix(\"bad/range\"): unable to parse IP"}`: "bad/range is not an address range",
		`something else entirely`: "the proxy would not load it",
	} {
		if got := refusalWhy(errors.New(in)); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// A row the proxy refused says why, and its address once, in lower case.
func TestRefusedRowSaysWhy(t *testing.T) {
	r := newRefuseRig()
	raw := `{"match":[{"host":["px-raw.tsdemo.test"]}],"handle":[{"handler":"nonesuch"}]}`
	r.build(t, domRow("raw", "px-raw.tsdemo.test", raw))
	row := domain.RouteRow{ID: "raw", Sig: domain.RowSig(domRow("raw", "px-raw.tsdemo.test", raw), domain.TileRoute{TileID: "t1", Upstreams: []string{"app1"}})}
	r.o.refused.add(row, errors.New(`unknown module: http.handlers.nonesuch`))
	r.build(t, domRow("raw", "px-raw.tsdemo.test", raw))
	if len(r.seen) != 1 {
		t.Fatalf("held: %+v", r.seen)
	}
	h := r.seen[0]
	if !strings.Contains(h.Why, "the proxy does not know the handler nonesuch") {
		t.Errorf("why: %s", h.Why)
	}
	for _, many := range []bool{false, true} {
		h.Why = whySentence(h.Addr, h.Why)
		text := heldText([]domain.Held{h}, many)
		if strings.HasPrefix(text, "Px-") || strings.Count(text, "px-raw.tsdemo.test") != 1 {
			t.Errorf("many=%v: %s", many, text)
		}
	}
}

func TestHeldTextNamesAddressOnce(t *testing.T) {
	h := domain.Held{Addr: "px-db1.tsdemo.test/admin", Why: whySentence("px-db1.tsdemo.test/admin", "px-db1.tsdemo.test/admin: "+errs.Invalid{Msg: "bad"}.Msg)}
	if got := heldText([]domain.Held{h}, true); got != "px-db1.tsdemo.test/admin: bad." {
		t.Error(got)
	}
	g := domain.Held{Addr: "a.test", Why: "Sentence."}
	if got := heldText([]domain.Held{g}, true); got != "Domain a.test: Sentence." {
		t.Error(got)
	}
}
