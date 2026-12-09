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
		{"ingress needs dns", "  - dns\n", "", "needs the dns job"},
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
