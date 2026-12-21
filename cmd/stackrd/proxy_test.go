package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/caddyserver/caddy/v2"
	"golang.org/x/crypto/bcrypt"
)

// stackrd proxy comes up with its admin API off loopback and takes a push
// that keeps the admin listener, from a host name like stackr-proxy.
func TestProxyAcceptsPush(t *testing.T) {
	// Both paths are fixed at init from XDG_*; point them at the test.
	// Not t.TempDir: Caddy's async storage cleaner can still be writing
	// when the test ends, and a failed removal would fail the test.
	dir, err := os.MkdirTemp("", "stackr-proxy")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	caddy.ConfigAutosavePath = dir + "/autosave.json"
	caddy.DefaultStorage.Path = dir
	t.Setenv("XDG_DATA_HOME", dir)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	admin := "0.0.0.0:" + strconv.Itoa(port)
	if err := startProxy(admin); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = caddy.Stop() })

	cfg := `{"admin":{"listen":"` + admin + `"},"apps":{"http":{"servers":{"s":{"listen":["127.0.0.1:0"],"automatic_https":{"disable":true},` +
		`"routes":[{"match":[{"host":["a.test"]}],"handle":[{"handler":"static_response","body":"hi"}]}]}}}}}`
	req, _ := http.NewRequest(http.MethodPost, "http://127.0.0.1:"+strconv.Itoa(port)+"/load", strings.NewReader(cfg))
	req.Header.Set("Content-Type", "application/json")
	req.Host = "stackr-proxy:2019"
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("push: %s %s", res.Status, b)
	}
	get, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(port)+"/config/", nil)
	r, err := http.DefaultClient.Do(get)
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(r.Body)
	_ = r.Body.Close()
	if !strings.Contains(string(b), `"a.test"`) {
		t.Fatalf("read back: %s", b)
	}

	// A restart resumes the autosaved routes.
	must(t, caddy.Stop())
	must(t, startProxy(admin))
	if got, _ := caddy.ActiveContext().App("http"); got == nil {
		t.Error("restart lost the routes")
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Every config the domain builder emits loads with the modules compiled in.
func TestProxyModulesCoverBuilder(t *testing.T) {
	files, _ := filepath.Glob("../../internal/service/internal/leaf/domain/testdata/*.json")
	if len(files) == 0 {
		t.Fatal("no builder fixtures")
	}
	// The fixtures mask bcrypt hashes.
	hash, err := bcrypt.GenerateFromPassword([]byte("pw"), bcrypt.MinCost)
	must(t, err)
	for _, f := range files {
		raw, err := os.ReadFile(f)
		must(t, err)
		raw = bytes.ReplaceAll(raw, []byte("<bcrypt>"), hash)
		var cfg caddy.Config
		must(t, json.Unmarshal(raw, &cfg))
		if err := caddy.Validate(&cfg); err != nil {
			t.Errorf("%s: %v", filepath.Base(f), err)
		}
	}
}

// An autosave from before the admin socket must not bring its old listen
// address back.
func TestStartProxyOverridesAutosaveAdmin(t *testing.T) {
	dir, err := os.MkdirTemp("", "stackr-proxy")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	caddy.ConfigAutosavePath = dir + "/autosave.json"
	caddy.DefaultStorage.Path = dir
	t.Setenv("XDG_DATA_HOME", dir)
	must(t, os.WriteFile(caddy.ConfigAutosavePath, []byte(`{"admin":{"listen":"0.0.0.0:2019"}}`), 0o600))
	sock := dir + "/a.sock"
	must(t, startProxy("unix/"+sock))
	t.Cleanup(func() { _ = caddy.Stop() })
	if _, err := os.Stat(sock); err != nil {
		t.Fatalf("admin socket not served: %v", err)
	}
	if c, err := net.Dial("tcp", "127.0.0.1:2019"); err == nil {
		_ = c.Close()
		t.Fatal("old listen address came back")
	}
}

// An autosave whose private server cannot bind yet (the connector network is
// not on a recreated proxy) must not take the public sites down or lose the
// good autosave: the rest loads, the private server waits for the next push.
func TestStartProxyDropsUnbindablePrivateServer(t *testing.T) {
	dir, err := os.MkdirTemp("", "stackr-proxy")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	caddy.ConfigAutosavePath = dir + "/autosave.json"
	caddy.DefaultStorage.Path = dir
	t.Setenv("XDG_DATA_HOME", dir)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	_ = l.Close()
	sock := dir + "/a.sock"
	route := func(body string) string {
		return `[{"handle":[{"handler":"static_response","status_code":404,"body":"` + body + `"}]}]`
	}
	good := `{"admin":{"listen":"unix/` + sock + `"},"apps":{"http":{"servers":{` +
		`"https":{"listen":["127.0.0.1:` + port + `"],"automatic_https":{"disable":true},"routes":` + route("public") + `},` +
		`"private":{"listen":["tcp/192.0.2.77:9"],"automatic_https":{"disable":true},"routes":` + route("private") + `}}}}}`
	must(t, os.WriteFile(caddy.ConfigAutosavePath, []byte(good), 0o600))
	t.Cleanup(func() { _ = caddy.Stop() })

	for i := range 2 { // the second start finds the same autosave and comes up the same way
		must(t, startProxy("unix/"+sock))
		res, err := http.Get("http://127.0.0.1:" + port + "/")
		if err != nil {
			t.Fatalf("start %d: the public server is down: %v", i+1, err)
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if res.StatusCode != http.StatusNotFound || string(b) != "public" {
			t.Fatalf("start %d: public answer %d %q", i+1, res.StatusCode, b)
		}
		if got, _ := os.ReadFile(caddy.ConfigAutosavePath); string(got) != good {
			t.Fatalf("start %d: the good autosave was overwritten: %s", i+1, got)
		}
		must(t, caddy.Stop())
	}
}

// A broken autosave comes up bare and leaves the file alone.
func TestStartProxyBareKeepsAutosave(t *testing.T) {
	dir, err := os.MkdirTemp("", "stackr-proxy")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	caddy.ConfigAutosavePath = dir + "/autosave.json"
	caddy.DefaultStorage.Path = dir
	t.Setenv("XDG_DATA_HOME", dir)
	bad := `{"apps":{"http":{"servers":{"s":{"listen":["tcp/192.0.2.77:9"],"nope":1}}}}}`
	must(t, os.WriteFile(caddy.ConfigAutosavePath, []byte(bad), 0o600))
	sock := dir + "/a.sock"
	must(t, startProxy("unix/"+sock))
	t.Cleanup(func() { _ = caddy.Stop() })
	if _, err := os.Stat(sock); err != nil {
		t.Fatalf("admin socket not served: %v", err)
	}
	if got, _ := os.ReadFile(caddy.ConfigAutosavePath); string(got) != bad {
		t.Fatalf("the autosave was overwritten: %s", got)
	}
}
