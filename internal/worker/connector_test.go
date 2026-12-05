package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

const testInstall = "11111111-2222-3333-4444-555555555555"

// connDocker is a Docker socket that lists the given containers for any
// filter, as the daemon would after matching its labels.
func connDocker(t *testing.T, list string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "wc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/containers/json", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, list) })
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return sock
}

func ctrJSON(id, role string, extra map[string]string, ip string, port int) string {
	labels := map[string]string{"stackr.role": role, LabelConnector: id, LabelConnectorPort: strconv.Itoa(port)}
	for k, v := range extra {
		labels[k] = v
	}
	b, _ := json.Marshal([]any{map[string]any{
		"Names":           []string{"/" + ConnectorNetwork(id)},
		"Labels":          labels,
		"NetworkSettings": map[string]any{"Networks": map[string]any{ConnectorNetwork(id): map[string]string{"IPAddress": ip}}},
	}})
	return string(b)
}

func connSetup(t *testing.T, list func(ip string, port int) string) (*httptest.Server, *atomic.Int32, http.Handler) {
	t.Helper()
	old := connectorAddrOK
	connectorAddrOK = func(a netip.Addr) bool { return a.IsLoopback() }
	t.Cleanup(func() { connectorAddrOK = old })
	hits := new(atomic.Int32)
	conn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(r.Method + " " + r.URL.Path + " " + string(b)))
	}))
	t.Cleanup(conn.Close)
	host, ps, _ := net.SplitHostPort(strings.TrimPrefix(conn.URL, "http://"))
	port, _ := strconv.Atoi(ps)
	s := New(Config{DockerSock: connDocker(t, list(host, port)), StateDir: t.TempDir()})
	return conn, hits, s.Handler()
}

func do(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

// The pass through reaches its own container only, marks every answer, and
// refuses every id, path, method and address it should.
func TestConnectorPassThrough(t *testing.T) {
	_, hits, h := connSetup(t, func(ip string, port int) string { return ctrJSON(testInstall, "connector", nil, ip, port) })

	rec := do(h, "POST", ConnectorRoute+testInstall+"/v1/dns/zones", `{"a":1}`)
	if rec.Code != 200 || rec.Body.String() != `POST /v1/dns/zones {"a":1}` || rec.Header().Get(ConnectorHeader) != "1" || rec.Header().Get(ConnectorAnswerHeader) != "1" {
		t.Fatalf("call = %d %q %v", rec.Code, rec.Body.String(), rec.Header())
	}
	if rec = do(h, "GET", ConnectorRoute+testInstall, ""); rec.Code != 200 || rec.Body.String() != "GET / " {
		t.Fatalf("bare id = %d %q", rec.Code, rec.Body.String())
	}
	n := hits.Load()
	for name, c := range map[string]struct {
		method, path string
		want         int // 307: the mux cleaned the path and never reached the handler
	}{
		"other id":      {"GET", ConnectorRoute + "99999999-2222-3333-4444-555555555555/healthz", 404},
		"not an id":     {"GET", ConnectorRoute + "../etc/healthz", 307},
		"dot dot":       {"GET", ConnectorRoute + testInstall + "/a/../../x", 307},
		"double slash":  {"GET", ConnectorRoute + testInstall + "//x", 307},
		"host smuggle":  {"GET", ConnectorRoute + testInstall + "/%40evil.com", 400},
		"patch refused": {"PATCH", ConnectorRoute + testInstall + "/x", 405},
	} {
		rec := do(h, c.method, c.path, "")
		if rec.Code != c.want || (c.want != 307 && (rec.Header().Get(ConnectorHeader) != "1" || rec.Header().Get(ConnectorAnswerHeader) != "")) {
			t.Errorf("%s: %d, want %d", name, rec.Code, c.want)
		}
	}
	if hits.Load() != n {
		t.Fatal("a refused call reached the connector")
	}
}

// A container that is not the install's connector (a tile with the label, a
// wrong role, an address off the install's network) is never dialled.
func TestConnectorPassThroughRefusesOthers(t *testing.T) {
	for name, list := range map[string]func(ip string, port int) string{
		"tile label": func(ip string, port int) string {
			return ctrJSON(testInstall, "connector", map[string]string{"stackr.tile": "t1"}, ip, port)
		},
		"wrong role": func(ip string, port int) string { return ctrJSON(testInstall, "replica", nil, ip, port) },
		"other id label": func(ip string, port int) string {
			return ctrJSON("99999999-2222-3333-4444-555555555555", "connector", nil, ip, port)
		},
		"none": func(string, int) string { return `[]` },
		"two": func(ip string, port int) string {
			a := ctrJSON(testInstall, "connector", nil, ip, port)
			return "[" + a[1:len(a)-1] + "," + a[1:len(a)-1] + "]"
		},
		"no port": func(ip string, port int) string {
			return ctrJSON(testInstall, "connector", map[string]string{LabelConnectorPort: "x"}, ip, port)
		},
	} {
		_, hits, h := connSetup(t, list)
		if rec := do(h, "GET", ConnectorRoute+testInstall+"/healthz", ""); rec.Code != 404 {
			t.Errorf("%s: %d, want 404", name, rec.Code)
		}
		if hits.Load() != 0 {
			t.Errorf("%s: the connector was called", name)
		}
	}
}

// A container that has the labels but not the name is not the connector: an
// image can carry labels, not a name.
func TestConnectorPassThroughNeedsTheName(t *testing.T) {
	_, hits, h := connSetup(t, func(ip string, port int) string {
		return strings.Replace(ctrJSON(testInstall, "connector", nil, ip, port), `"/stackr-xconn-`, `"/other-`, 1)
	})
	if rec := do(h, "GET", ConnectorRoute+testInstall+"/healthz", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("a container with another name = %d", rec.Code)
	}
	if hits.Load() != 0 {
		t.Fatal("dialled")
	}
}

// A public or loopback address is never dialled, whatever the labels say.
func TestConnectorPassThroughRefusesPublicAddress(t *testing.T) {
	_, hits, h := connSetup(t, func(_ string, port int) string { return ctrJSON(testInstall, "connector", nil, "8.8.8.8", port) })
	if rec := do(h, "GET", ConnectorRoute+testInstall+"/healthz", ""); rec.Code != http.StatusBadGateway {
		t.Fatalf("public address = %d", rec.Code)
	}
	if hits.Load() != 0 {
		t.Fatal("dialled")
	}
}

func TestCallConnectorLimits(t *testing.T) {
	old := connectorAddrOK
	connectorAddrOK = func(a netip.Addr) bool { return a.IsLoopback() }
	t.Cleanup(func() { connectorAddrOK = old })
	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "http://169.254.169.254/", http.StatusFound)
			return
		}
		_, _ = w.Write(bytes.Repeat([]byte("x"), ConnectorMaxBody+1))
	}))
	t.Cleanup(big.Close)
	host, ps, _ := net.SplitHostPort(strings.TrimPrefix(big.URL, "http://"))
	port, _ := strconv.Atoi(ps)
	if _, _, _, err := CallConnector(context.Background(), host, port, "GET", "/x", nil); err != ErrConnectorAnswerTooLarge {
		t.Fatalf("oversized answer: %v", err)
	}
	st, _, _, err := CallConnector(context.Background(), host, port, "GET", "/redirect", nil)
	if err != nil || st != http.StatusFound {
		t.Fatalf("a redirect was followed or failed: %d %v", st, err)
	}
}

// A container that only carries the labels of an image (another name) neither
// hides the install's real container nor stands in for it.
func TestConnectorAddrFiltersByNameFirst(t *testing.T) {
	_, hits, h := connSetup(t, func(ip string, port int) string {
		var real, fake []map[string]any
		_ = json.Unmarshal([]byte(ctrJSON(testInstall, "connector", nil, ip, port)), &real)
		_ = json.Unmarshal([]byte(ctrJSON(testInstall, "connector", nil, "10.9.9.9", port)), &fake)
		fake[0]["Names"] = []string{"/some-image-clone"}
		b, _ := json.Marshal(append(fake, real...))
		return string(b)
	})
	if rec := do(h, "GET", ConnectorRoute+testInstall+"/healthz", ""); rec.Code != 200 || hits.Load() != 1 {
		t.Fatalf("the real container was hidden by a lookalike: %d, %d hits", rec.Code, hits.Load())
	}
}

// A connector that answers with a status line like "HTTP/1.1 099" is passed
// on as a 502, not handed to WriteHeader (which panics on it).
func TestConnectorOddStatusIsABadGateway(t *testing.T) {
	old := connectorAddrOK
	connectorAddrOK = func(a netip.Addr) bool { return a.IsLoopback() }
	defer func() { connectorAddrOK = old }()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 4096)
			_, _ = c.Read(buf)
			_, _ = c.Write([]byte("HTTP/1.1 099 Odd\r\nContent-Length: 0\r\n\r\n"))
			_ = c.Close()
		}
	}()
	host, ps, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(ps)
	if st, _, _, err := CallConnector(context.Background(), host, port, "GET", "/healthz", nil); err != nil || st != http.StatusBadGateway {
		t.Fatalf("CallConnector: %d %v", st, err)
	}
	s := New(Config{DockerSock: connDocker(t, ctrJSON(testInstall, "connector", nil, host, port)), StateDir: t.TempDir()})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", ConnectorRoute+testInstall+"/healthz", nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("pass through: %d", rec.Code)
	}
}
