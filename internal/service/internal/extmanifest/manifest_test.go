package extmanifest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/registry"
)

func fixture(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("testdata/connector-manifest.yml")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func builtin(n string) bool { return n == "github" }

func TestGoodManifest(t *testing.T) {
	m, err := Parse([]byte(fixture(t)), builtin)
	if err != nil {
		t.Fatal(err)
	}
	if m.Name != "example-dns" || len(m.Setup[0].Fields) != 5 || m.TileIngress[0].RecordOptions["proxied"] != "true" || m.Run.Port != 8080 {
		t.Fatalf("parsed wrong: %+v", m)
	}
}

func TestPortDefault(t *testing.T) {
	m, err := Parse([]byte(strings.Replace(fixture(t), "  port: 8080\n", "", 1)), builtin)
	if err != nil || m.Run.Port != DefaultPort {
		t.Fatalf("port = %v, %v", m, err)
	}
}

func TestRefusals(t *testing.T) {
	base := fixture(t)
	cases := []struct{ name, from, to, want string }{
		{"contract", "contract: 1", "contract: 2", "contract:"},
		{"name case", "name: example-dns", "name: Example", "name:"},
		{"built in", "name: example-dns", "name: github", "name: github"},
		{"unknown top key", "jobs:", "icon: x\njobs:", `"icon"`},
		{"duplicate top key", "version: 1.0.0", "version: 1.0.0\nversion: 2", "version"},
		{"unknown nested key", "  cpu: 0.25", "  cpu: 0.25\n  gpu: 1", `"gpu"`},
		{"unknown job", "  - panel_ui", "  - mail", "jobs[2]"},
		{"direct is reserved", "name: proxy", "name: direct", "tile_ingress[0].name"},
		{"private needs depth 0", "    max_depth: 1\n", "    max_depth: 1\n    public_records: false\n", "max_depth"},
		{"private needs stackr_proxy", "    max_depth: 1\n", "    max_depth: 0\n    public_records: false\n", "stackr_proxy"},
		{"stackr_proxy and out", "  - out: api.example.com", "  - stackr_proxy: true\n    out: api.example.com", "network[0].stackr_proxy"},
		{"stackr_proxy twice", "  - out: api.example.com\n    reason: To call the provider API.\n", "  - stackr_proxy: true\n    reason: One.\n  - stackr_proxy: true\n    reason: Two.\n", "network[1].stackr_proxy"},
		{"stackr_proxy needs a reason", "  - out: api.example.com\n    reason: To call the provider API.\n", "  - stackr_proxy: true\n", "network[0].reason"},
		{"no setup", "setup:", "setupx:", `"setupx"`},
		{"field type", "type: switch", "type: color", "type"},
		{"field name", "name: token", "name: Token", "name"},
		{"choice without choices", "          - eu\n          - us\n", "", "choices"},
		{"lowest above highest", "lowest: 10", "lowest: 900", "lowest"},
		{"unknown permission", "addresses.read", "tiles.deploy", "permissions[0].name"},
		{"no reason", "    reason: To know which addresses need DNS records.\n", "", "permissions[0].reason"},
		{"private out", "  - out: api.example.com", "  - private_out: 10.0.0.1", "not supported yet"},
		{"host with scheme", "out: api.example.com", "out: https://api.example.com", "network[0].out"},
		{"host is ip", "out: api.example.com", "out: 1.2.3.4", "network[0].out"},
		{"memory", "memory_mb: 64", "memory_mb: 1", "run.memory_mb"},
		{"cpu missing", "  cpu: 0.25\n", "", "run.cpu"},
		{"port", "port: 8080", "port: 70000", "run.port"},
		{"two documents", "contract: 1", "contract: 1\n---\na: b", "more than one"},
		{"bad yaml", "contract: 1", "contract: [", "YAML"},
		{"wrong type", "memory_mb: 64", "memory_mb: lots", "line"},
	}
	for _, c := range cases {
		if !strings.Contains(base, c.from) {
			t.Fatalf("%s: fixture lacks %q", c.name, c.from)
		}
		_, err := Parse([]byte(strings.Replace(base, c.from, c.to, 1)), builtin)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
		if err != nil && strings.ContainsAny(err.Error(), "\n") {
			t.Errorf("%s: refusal is not one line: %q", c.name, err)
		}
	}
}

func TestSizeCapAndKeyEcho(t *testing.T) {
	if _, err := Parse([]byte(strings.Repeat("a", MaxSize+1)), builtin); err == nil || !strings.Contains(err.Error(), "64 KB") {
		t.Fatalf("big: %v", err)
	}
	_, err := Parse([]byte("contract: 1\n\"evil\\n\\x1b[31m"+strings.Repeat("k", 100)+"\": 1\n"), builtin)
	if err == nil || strings.ContainsAny(err.Error(), "\n\x1b") || len(err.Error()) > 200 {
		t.Fatalf("unsafe echo: %q", err)
	}
}

func TestPermissionList(t *testing.T) {
	if len(Permissions) != 3 {
		t.Fatalf("permissions = %d", len(Permissions))
	}
	for _, p := range Permissions {
		if p.Words == "" {
			t.Errorf("%s has no words", p.Name)
		}
	}
}

func TestReadFromRegistry(t *testing.T) {
	label := fixture(t)
	sum := func(b []byte) string { h := sha256.Sum256(b); return "sha256:" + hex.EncodeToString(h[:]) }
	cfgConn, _ := yamlJSON(label)
	cfgPlain := []byte(`{"config":{"Labels":{}}}`)
	manConn := []byte(`{"config":{"digest":"` + sum(cfgConn) + `"}}`)
	manPlain := []byte(`{"config":{"digest":"` + sum(cfgPlain) + `"}}`)
	cfgTile := bytes.Replace(cfgConn, []byte(`"Labels":{`), []byte(`"Labels":{"stackr.tile":"t1",`), 1)
	manTile := []byte(`{"config":{"digest":"` + sum(cfgTile) + `"}}`)
	dig, digPlain, digTile := sum(manConn), sum(manPlain), sum(manTile)
	var gotAuth bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			gotAuth = true
		}
		switch r.URL.Path {
		case "/v2/conn/manifests/" + dig:
			_, _ = w.Write(manConn)
		case "/v2/conn/blobs/" + sum(cfgConn):
			_, _ = w.Write(cfgConn)
		case "/v2/tile/manifests/" + digTile:
			_, _ = w.Write(manTile)
		case "/v2/tile/blobs/" + sum(cfgTile):
			_, _ = w.Write(cfgTile)
		case "/v2/plain/manifests/" + digPlain:
			_, _ = w.Write(manPlain)
		case "/v2/plain/blobs/" + sum(cfgPlain):
			_, _ = w.Write(cfgPlain)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	old := registry.HTTP
	registry.HTTP = srv.Client()
	t.Cleanup(func() { registry.HTTP = old })
	host := strings.TrimPrefix(srv.URL, "https://")
	ctx := context.Background()
	m, err := Read(ctx, host+"/conn:1@"+dig, "", "", "amd64", builtin)
	if err != nil || m.Name != "example-dns" {
		t.Fatalf("read: %v, %v", m, err)
	}
	if _, err := Read(ctx, host+"/conn:1", "", "", "amd64", builtin); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("no digest: %v", err)
	}
	if _, err := Read(ctx, host+"/plain:1@"+digPlain, "", "", "amd64", builtin); err == nil || !strings.Contains(err.Error(), LabelKey) {
		t.Fatalf("no label: %v", err)
	}
	if _, err := Read(ctx, host+"/tile:1@"+digTile, "", "", "amd64", builtin); err == nil || !strings.Contains(err.Error(), "stackr.") {
		t.Fatalf("an image with a stackr. label: %v", err)
	}
	if _, err := Read(ctx, host+"/gone:1@"+dig, "u", "secretpass", "amd64", builtin); err == nil || strings.Contains(err.Error(), "secretpass") {
		t.Fatalf("missing image: %v", err)
	}
	_ = gotAuth
}

func yamlJSON(label string) ([]byte, error) {
	q, err := json.Marshal(label)
	return []byte(`{"config":{"Labels":{"` + LabelKey + `":` + string(q) + `}}}`), err
}

// A bidi override or another format character in manifest text is refused.
func TestManifestTextRefusesFormatCharacters(t *testing.T) {
	for _, bad := range []string{"\u202e", "\u200b", "\u2028", "\u2029"} {
		src := strings.Replace(fixture(t), "label: Example DNS", "label: Example"+bad+"DNS", 1)
		if _, err := Parse([]byte(src), builtin); err == nil {
			t.Errorf("%q passed", bad)
		}
	}
}

// A label of a built in kind is refused, however it is cased or spaced.
func TestManifestRefusesBuiltinLabel(t *testing.T) {
	for _, l := range []string{"GitHub", "  github ", "GITHUB"} {
		src := strings.Replace(fixture(t), "label: Example DNS", "label: \""+l+"\"", 1)
		_, err := Parse([]byte(src), builtin)
		var r *Refusal
		if !errors.As(err, &r) || r.Key != "label" {
			t.Errorf("%q: %v", l, err)
		}
	}
}

// An ingress only manifest needs no dns job.
func TestIngressOnlyNeedsNoDNS(t *testing.T) {
	s := strings.Replace(fixture(t), "  - dns\n", "", 1)
	if _, err := Parse([]byte(s), builtin); err != nil {
		t.Fatal(err)
	}
}

// A private entry with its stackr_proxy ask is accepted, and only a server
// level install may keep the ask.
func TestPrivateIngressWithStackrProxy(t *testing.T) {
	s := strings.Replace(fixture(t), "    max_depth: 1\n", "    max_depth: 0\n    public_records: false\n", 1)
	s = strings.Replace(s, "  - out: api.example.com", "  - stackr_proxy: true\n    reason: To hand visitors to the private listener.\n  - out: api.example.com", 1)
	if _, err := Parse([]byte(s), builtin); err == nil || !strings.Contains(err.Error(), "needs_public_ip") {
		t.Fatalf("private + needs_public_ip = %v", err)
	}
	s = strings.Replace(s, "    needs_public_ip: true\n", "", 1)
	m, err := Parse([]byte(s), builtin)
	if err != nil {
		t.Fatal(err)
	}
	if !m.TileIngress[0].Private() || len(m.Network) != 2 || !m.Network[0].StackrProxy {
		t.Fatalf("parsed wrong: %+v", m)
	}
	err = m.ServerOnly()
	var r *Refusal
	if !errors.As(err, &r) || r.Key != "network[0].stackr_proxy" {
		t.Fatalf("server only = %v", err)
	}
	plain, _ := Parse([]byte(fixture(t)), builtin)
	if plain.ServerOnly() != nil || plain.TileIngress[0].Private() {
		t.Fatal("a plain manifest is not server only or private")
	}
}

// The connector image's own manifest is a server level, ingress only, private
// ingress manifest that reaches the private listener.
func TestTailscaleManifestIsAccepted(t *testing.T) {
	b, err := os.ReadFile("../../../../cmd/stackr-tailscale/manifest.yml")
	if err != nil {
		t.Fatal(err)
	}
	m, err := Parse(b, builtin)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(m.Jobs, "dns") || !slices.Contains(m.Jobs, "tile_ingress") || len(m.TileIngress) != 1 {
		t.Fatalf("jobs = %v, ingress = %+v", m.Jobs, m.TileIngress)
	}
	if e := m.TileIngress[0]; e.Name != "tailscale" || !e.Private() || e.MaxDepth != 0 {
		t.Fatalf("entry = %+v", e)
	}
	if _, ok := m.StackrProxy(); !ok || m.ServerOnly() == nil {
		t.Fatal("the manifest does not ask for stackr_proxy")
	}
}

func TestWhen(t *testing.T) {
	const us = "          - us\n"
	add := func(field, equals string) string {
		return us + "      - name: eu_id\n        label: EU id\n        type: text\n        when:\n          field: " + field + "\n          equals: " + equals + "\n" +
			"    guides:\n      - title: How\n        steps:\n          - One.\n        when:\n          field: " + field + "\n          equals: " + equals + "\n"
	}
	try := func(field, equals string) error {
		_, err := Parse([]byte(strings.Replace(fixture(t), us, add(field, equals), 1)), builtin)
		return err
	}
	if err := try("region", "eu"); err != nil {
		t.Fatalf("good when refused: %v", err)
	}
	for _, c := range []struct{ field, equals, want string }{
		{"nope", "eu", "when.field"},
		{"account", "eu", "not a choice field"},
		{"region", "asia", "when.equals"},
	} {
		if err := try(c.field, c.equals); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("when %s=%s: err = %v, want %q", c.field, c.equals, err, c.want)
		}
	}
	// a field may only look at one that comes before it
	early := strings.Replace(fixture(t), "      - name: account\n", "      - name: account\n        when:\n          field: region\n          equals: eu\n", 1)
	if _, err := Parse([]byte(early), builtin); err == nil || !strings.Contains(err.Error(), "when.field") {
		t.Errorf("forward when: err = %v", err)
	}
}

func TestTailscaleManifest(t *testing.T) {
	b, err := os.ReadFile("../../../../cmd/stackr-tailscale/manifest.yml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(b, builtin); err != nil {
		t.Fatal(err)
	}
}

// pattern, message, choice_labels, edit_only, busy and guide code parse, and
// a bad one is refused when the manifest loads, never later at a form.
func TestFormShapeKeys(t *testing.T) {
	base := fixture(t)
	good := strings.Replace(base, "        label: Account name\n        type: text\n",
		"        label: Account name\n        type: text\n        pattern: '^[a-z]+$'\n        message: Lowercase letters only.\n        edit_only: true\n", 1)
	good = strings.Replace(good, "          - eu\n          - us\n", "          - eu\n          - us\n        choice_labels:\n          eu: Europe\n          us: United States\n", 1)
	good = strings.Replace(good, "    hint: Make a token with read and edit rights on your zones.\n",
		"    hint: Make a token with read and edit rights on your zones.\n    busy: Joining...\n    guides:\n      - title: Rules\n        steps:\n          - 'Use {account|acme}.'\n        code:\n          - |\n            {\"account\": \"{account|acme}\"}\n", 1)
	m, err := Parse([]byte(good), builtin)
	if err != nil {
		t.Fatalf("good manifest refused: %v", err)
	}
	st := m.Setup[0]
	acc, reg := st.Fields[1], st.Fields[4]
	if acc.Pattern != "^[a-z]+$" || acc.Message != "Lowercase letters only." || !acc.EditOnly ||
		reg.ChoiceLabels["us"] != "United States" || st.Busy != "Joining..." || len(st.Guides[0].Code) != 1 {
		t.Fatalf("parsed wrong: %+v", st)
	}
	for _, c := range []struct{ name, from, to, want string }{
		{"bad regexp", "pattern: '^[a-z]+$'", "pattern: '^[a-z'", "pattern"},
		{"pattern without message", "        message: Lowercase letters only.\n", "", "pattern and message"},
		{"label of a missing choice", "          eu: Europe", "          asia: Asia", "choice_labels"},
		{"required and edit only", "        type: text\n        pattern", "        type: text\n        required: true\n        pattern", "edit_only"},
		{"placeholder names a secret", "'Use {account|acme}.'", "'Use {token|x}.'", "not a secret"},
		{"placeholder names nothing", "'Use {account|acme}.'", "'Use {nope|x}.'", "must name a field"},
	} {
		if !strings.Contains(good, c.from) {
			t.Fatalf("%s: fixture lacks %q", c.name, c.from)
		}
		if _, err := Parse([]byte(strings.Replace(good, c.from, c.to, 1)), builtin); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	// pattern on a non text field
	if _, err := Parse([]byte(strings.Replace(base, "        type: switch\n", "        type: switch\n        pattern: x\n        message: x.\n", 1)), builtin); err == nil || !strings.Contains(err.Error(), "text fields only") {
		t.Errorf("pattern on a switch: %v", err)
	}
}

func TestNotPatternAndLowercaseKeys(t *testing.T) {
	base := fixture(t)
	add := func(extra string) string {
		return strings.Replace(base, "        label: Account name\n        type: text\n", "        label: Account name\n        type: text\n"+extra, 1)
	}
	m, err := Parse([]byte(add("        lowercase: true\n        not_pattern: '(?i)^tskey-'\n        not_message: This is the secret.\n")), builtin)
	if err != nil || !m.Setup[0].Fields[1].Lowercase || m.Setup[0].Fields[1].NotPattern != "(?i)^tskey-" {
		t.Fatalf("good: %v", err)
	}
	for name, c := range map[string]struct{ extra, want string }{
		"not_pattern alone": {"        not_pattern: x\n", "not_pattern and not_message"},
		"bad regexp":        {"        not_pattern: '['\n        not_message: No.\n", "not_pattern"},
	} {
		if _, err := Parse([]byte(add(c.extra)), builtin); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := Parse([]byte(strings.Replace(base, "        type: switch\n", "        type: switch\n        lowercase: true\n", 1)), builtin); err == nil {
		t.Error("lowercase on a switch accepted")
	}
}
