// fake-cloudflare is a stand-in for the Cloudflare v4 API, enough for
// stackr's Cloudflare connector: token verify, zones, DNS records (list and
// batch), the SSL setting and the public range list. Zones live in memory,
// persist as JSON and are rendered to a dnsmasq config after every write.
// A fake edge (-edge) forwards proxied names to the node over HTTPS.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type record struct {
	ID       string          `json:"id"`
	Name     string          `json:"name"`
	Type     string          `json:"type"`
	Content  string          `json:"content"`
	TTL      int             `json:"ttl"`
	Proxied  bool            `json:"proxied"`
	Priority *int            `json:"priority,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"`
}

type zone struct {
	ID      string   `json:"id"`
	SSL     string   `json:"ssl"`
	Records []record `json:"records"`
}

type state struct {
	Next  int              `json:"next"`
	Zones map[string]*zone `json:"zones"`
}

type server struct {
	mu        sync.Mutex
	dir       string
	reloadCmd string
	st        state

	edgeIP     string // "" = no edge: proxied names resolve to their own value
	originPort string // the node's HTTPS port, 443 outside tests
	fallback   string // origin host for a name with no A or AAAA record
	roots      func() (*x509.CertPool, error)

	// The address the two lookup endpoints answer with (GET /cdn-cgi/trace,
	// GET /ip), in memory only. Both are ordinary public addresses because
	// stackr refuses documentation ranges; nothing ever connects to them.
	ipFirst, ipSecond string // "" = answer 503
}

func main() {
	listen := flag.String("listen", "203.0.113.1:8081", "API listen address")
	dir := flag.String("state", "/var/lib/playground/cloudflare", "state directory")
	zones := flag.String("zones", "cf.test", "comma list of zones that exist")
	reload := flag.String("reload-cmd", "systemctl restart dnsmasq", "run after each write, empty disables")
	edge := flag.String("edge", "", "fake edge listen address (host:port); empty disables")
	cert := flag.String("cert", "", "edge certificate")
	key := flag.String("key", "", "edge key")
	origin := flag.String("origin", "203.0.113.1", "origin host for a name with no A record")
	rootsURL := flag.String("roots-url", "", "URL of the PEM root the node's certificates chain to (Pebble /roots/0)")
	rootsCA := flag.String("roots-ca", "", "PEM file trusted for -roots-url")
	flag.Parse()
	s, err := newServer(*dir, *reload, strings.Split(*zones, ","))
	if err != nil {
		log.Fatal(err)
	}
	s.fallback, s.roots = *origin, fetchRoots(*rootsURL, *rootsCA)
	if *edge != "" {
		host, _, err := net.SplitHostPort(*edge)
		if err != nil {
			log.Fatal(err)
		}
		s.edgeIP = host
		go func() {
			srv := &http.Server{Addr: *edge, Handler: s.edgeHandler(), TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12}}
			log.Fatal(srv.ListenAndServeTLS(*cert, *key))
		}()
	}
	if err := s.write(); err != nil { // dnsmasq.conf exists from the start
		log.Fatal(err)
	}
	log.Fatal(http.ListenAndServe(*listen, s.handler()))
}

func newServer(dir, reload string, names []string) (*server, error) {
	s := &server{dir: dir, reloadCmd: reload, originPort: "443", st: state{Zones: map[string]*zone{}},
		ipFirst: defaultIP, ipSecond: defaultIP}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if b, err := os.ReadFile(filepath.Join(dir, "zones.json")); err == nil {
		if err := json.Unmarshal(b, &s.st); err != nil {
			return nil, err
		}
	}
	for _, n := range names {
		if n = strings.ToLower(strings.TrimSpace(n)); n != "" && s.st.Zones[n] == nil {
			z := &zone{ID: "zone-" + strings.ReplaceAll(n, ".", "-"), SSL: "strict"}
			z.Records = []record{{ID: s.id(), Name: n, Type: "A", Content: "203.0.113.1", TTL: 1}}
			s.st.Zones[n] = z
		}
	}
	return s, nil
}

func (s *server) id() string {
	s.st.Next++
	return "rec-" + strconv.Itoa(s.st.Next)
}

func (s *server) handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("/client/v4/ips", s.ips)
	m.HandleFunc("/client/v4/", s.api)
	m.HandleFunc("/test/ssl", s.setSSL)
	m.HandleFunc("/test/proxied", s.setProxied)
	m.HandleFunc("/test/address", s.setAddress)
	m.HandleFunc("/cdn-cgi/trace", s.trace)
	m.HandleFunc("/ip", s.ip)
	return m
}

// answer writes the envelope every call comes in.
func answer(w http.ResponseWriter, status int, result any, info map[string]int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	env := map[string]any{"success": status == http.StatusOK, "errors": []any{}, "messages": []any{}, "result": result}
	if info != nil {
		env["result_info"] = info
	}
	_ = json.NewEncoder(w).Encode(env)
}

func fail(w http.ResponseWriter, status, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success": false, "result": nil, "messages": []any{},
		"errors": []map[string]any{{"code": code, "message": msg}},
	})
}

// ips is public: no token.
func (s *server) ips(w http.ResponseWriter, r *http.Request) {
	v4 := []string{}
	if s.edgeIP != "" {
		v4 = append(v4, s.edgeIP+"/32")
	}
	answer(w, http.StatusOK, map[string]any{"ipv4_cidrs": v4, "ipv6_cidrs": []string{}, "etag": "fake"}, nil)
}

// paged is the slice of n items the page asks for, and the result_info.
func paged(r *http.Request, n int) (lo, hi int, info map[string]int) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	per, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
	if page < 1 {
		page = 1
	}
	if per < 1 {
		per = 20
	}
	lo = min((page-1)*per, n)
	hi = min(lo+per, n)
	return lo, hi, map[string]int{"page": page, "per_page": per, "count": hi - lo, "total_count": n, "total_pages": max(1, (n+per-1)/per)}
}

func (s *server) api(w http.ResponseWriter, r *http.Request) {
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if tok == "" || tok == "bad" {
		fail(w, http.StatusUnauthorized, 10000, "Authentication error")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/client/v4/"), "/"), "/")
	switch {
	case r.Method == http.MethodGet && len(p) == 3 && p[0] == "user" && p[1] == "tokens" && p[2] == "verify":
		answer(w, http.StatusOK, map[string]string{"id": "token", "status": "active"}, nil)
	case r.Method == http.MethodGet && len(p) == 1 && p[0] == "zones":
		names := s.zoneNames()
		if n := strings.ToLower(r.URL.Query().Get("name")); n != "" {
			names = filter(names, func(z string) bool { return z == n })
		}
		lo, hi, info := paged(r, len(names))
		out := []map[string]any{}
		for _, n := range names[lo:hi] {
			out = append(out, map[string]any{
				"id": s.st.Zones[n].ID, "name": n, "status": "active",
				"name_servers": []string{"ns1.cloudflare.test", "ns2.cloudflare.test"},
				"account":      map[string]string{"id": "acct", "name": "Playground"},
			})
		}
		answer(w, http.StatusOK, out, info)
	case len(p) >= 3 && p[0] == "zones":
		z := s.byID(p[1])
		if z == nil {
			fail(w, http.StatusNotFound, 1003, "Invalid zone identifier")
			return
		}
		s.zoneCall(w, r, z, p[2:])
	default:
		fail(w, http.StatusNotFound, 7000, "No route for that URI")
	}
}

func (s *server) zoneCall(w http.ResponseWriter, r *http.Request, z *zone, p []string) {
	switch {
	case r.Method == http.MethodGet && len(p) == 2 && p[0] == "settings" && p[1] == "ssl":
		answer(w, http.StatusOK, map[string]any{"id": "ssl", "value": z.SSL, "editable": true}, nil)
	case r.Method == http.MethodGet && len(p) == 1 && p[0] == "dns_records":
		lo, hi, info := paged(r, len(z.Records))
		answer(w, http.StatusOK, z.Records[lo:hi], info)
	case r.Method == http.MethodPost && len(p) == 2 && p[0] == "dns_records" && p[1] == "batch":
		var b struct {
			Deletes []struct {
				ID string `json:"id"`
			} `json:"deletes"`
			Posts []record `json:"posts"`
		}
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 16<<20))
		if err := json.Unmarshal(raw, &b); err != nil {
			fail(w, http.StatusBadRequest, 9207, "Request body is invalid")
			return
		}
		for _, d := range b.Deletes { // deletes run before posts
			z.Records = filter(z.Records, func(c record) bool { return c.ID != d.ID })
		}
		for _, c := range b.Posts {
			c.ID, c.Name = s.id(), strings.ToLower(c.Name)
			if c.Proxied {
				c.TTL = 1
			}
			z.Records = append(z.Records, c)
		}
		if err := s.write(); err != nil {
			log.Print(err)
			fail(w, http.StatusInternalServerError, 9000, "Internal error")
			return
		}
		answer(w, http.StatusOK, map[string]any{"deletes": []any{}, "posts": b.Posts}, nil)
	default:
		fail(w, http.StatusNotFound, 7000, "No route for that URI")
	}
}

// setSSL is a test switch: POST /test/ssl?zone=cf.test&mode=flexible.
func (s *server) setSSL(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	z := s.st.Zones[strings.ToLower(r.FormValue("zone"))]
	mode := r.FormValue("mode")
	if z == nil || mode == "" {
		http.Error(w, "need a known zone and a mode", http.StatusBadRequest)
		return
	}
	z.SSL = mode
	s.reply(w)
}

// setProxied is a test switch: POST /test/proxied?name=app.cf.test&proxied=false.
func (s *server) setProxied(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name, on := strings.ToLower(r.FormValue("name")), r.FormValue("proxied") == "true"
	hit := 0
	for _, z := range s.st.Zones {
		for i := range z.Records {
			if c := &z.Records[i]; c.Name == name && (c.Type == "A" || c.Type == "AAAA" || c.Type == "CNAME") {
				c.Proxied, hit = on, hit+1
				if on {
					c.TTL = 1
				}
			}
		}
	}
	if hit == 0 {
		http.Error(w, "no such record", http.StatusNotFound)
		return
	}
	s.reply(w)
}

// defaultIP is what the lookup endpoints answer until /test/address changes it.
const defaultIP = "185.88.10.1"

// setAddress is a test switch: POST /test/address?ip=A[&second=B]. The trace
// answers A and /ip answers B (A when second is empty). An empty ip makes both
// answer 503.
func (s *server) setAddress(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ip, second := r.FormValue("ip"), r.FormValue("second")
	if second == "" {
		second = ip
	}
	for _, a := range []string{ip, second} {
		if a != "" && net.ParseIP(a) == nil {
			http.Error(w, "not an address: "+a, http.StatusBadRequest)
			return
		}
	}
	s.ipFirst, s.ipSecond = ip, second
	_, _ = io.WriteString(w, "ok\n")
}

func (s *server) answerIP(w http.ResponseWriter, pick func() string, format string) {
	s.mu.Lock()
	ip := pick()
	s.mu.Unlock()
	if ip == "" {
		http.Error(w, "no address", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/plain")
	_, _ = fmt.Fprintf(w, format, ip)
}

// trace is Cloudflare's /cdn-cgi/trace: key=value lines with ip= among them.
func (s *server) trace(w http.ResponseWriter, _ *http.Request) {
	s.answerIP(w, func() string { return s.ipFirst }, "fl=0f0\nip=%s\nloc=XX\n")
}

func (s *server) ip(w http.ResponseWriter, _ *http.Request) {
	s.answerIP(w, func() string { return s.ipSecond }, "%s\n")
}

func (s *server) reply(w http.ResponseWriter) {
	if err := s.write(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_, _ = io.WriteString(w, "ok\n")
}

func (s *server) zoneNames() []string {
	names := make([]string, 0, len(s.st.Zones))
	for n := range s.st.Zones {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func (s *server) byID(id string) *zone {
	for _, z := range s.st.Zones {
		if z.ID == id {
			return z
		}
	}
	return nil
}

func filter[T any](in []T, keep func(T) bool) []T {
	out := make([]T, 0, len(in))
	for _, v := range in {
		if keep(v) {
			out = append(out, v)
		}
	}
	return out
}

// write persists the zones, renders dnsmasq.conf and reloads dnsmasq.
func (s *server) write() error {
	b, err := json.MarshalIndent(s.st, "", " ")
	if err != nil {
		return err
	}
	if err := atomic(filepath.Join(s.dir, "zones.json"), b); err != nil {
		return err
	}
	if err := atomic(filepath.Join(s.dir, "dnsmasq.conf"), []byte(s.render())); err != nil {
		return err
	}
	if s.reloadCmd == "" {
		return nil
	}
	f := strings.Fields(s.reloadCmd)
	if out, err := exec.Command(f[0], f[1:]...).CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %v: %s", s.reloadCmd, err, out)
	}
	return nil
}

func atomic(path string, b []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// render is every zone in dnsmasq syntax. A proxied name answers the edge's
// address, as Cloudflare answers its own; any other name its own value.
func (s *server) render() string {
	var b strings.Builder
	for _, d := range s.zoneNames() {
		for _, c := range s.st.Zones[d].Records {
			addr := strings.TrimSuffix(c.Content, ".")
			switch c.Type {
			case "A", "AAAA", "CNAME":
				ip := c.Content
				if c.Proxied && s.edgeIP != "" {
					ip = s.edgeIP
				}
				switch {
				case c.Type == "CNAME" && ip == c.Content:
					fmt.Fprintf(&b, "cname=%s,%s\n", c.Name, addr)
				case strings.HasPrefix(c.Name, "*."):
					fmt.Fprintf(&b, "address=/%s/%s\n", c.Name[2:], ip)
				default:
					fmt.Fprintf(&b, "host-record=%s,%s\n", c.Name, ip)
				}
			case "TXT":
				v := strings.Trim(c.Content, `"`)
				fmt.Fprintf(&b, "txt-record=%s,\"%s\"\n", c.Name, strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(v))
			case "MX":
				pref := 10
				if c.Priority != nil {
					pref = *c.Priority
				}
				fmt.Fprintf(&b, "mx-host=%s,%s,%d\n", c.Name, addr, pref)
			case "CAA":
				var d struct {
					Flags int    `json:"flags"`
					Tag   string `json:"tag"`
					Value string `json:"value"`
				}
				if json.Unmarshal(c.Data, &d) != nil || d.Tag == "" {
					continue
				}
				wire := append([]byte{byte(d.Flags), byte(len(d.Tag))}, d.Tag+d.Value...)
				fmt.Fprintf(&b, "dns-rr=%s,257,%s\n", c.Name, hex.EncodeToString(wire))
			}
		}
	}
	return b.String()
}

// originOf is the node address a name points at: its own A or AAAA record,
// else the name's wildcard, else the fallback.
func (s *server) originOf(host string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	host = strings.ToLower(host)
	wild := ""
	if i := strings.Index(host, "."); i > 0 {
		wild = "*" + host[i:]
	}
	var got string
	for _, z := range s.st.Zones {
		for _, c := range z.Records {
			if c.Type != "A" && c.Type != "AAAA" {
				continue
			}
			if c.Name == host {
				return c.Content
			}
			if c.Name == wild {
				got = c.Content
			}
		}
	}
	if got != "" {
		return got
	}
	return s.fallback
}

// edgeHandler is the fake edge: it passes each request to the node over
// HTTPS under the same host name (Host header and SNI) and appends the
// visitor's address to X-Forwarded-For. It dials from the edge's own address
// so the node sees the address /ips lists.
func (s *server) edgeHandler() http.Handler {
	var local net.Addr
	if ip := net.ParseIP(s.edgeIP); ip != nil {
		local = &net.TCPAddr{IP: ip}
	}
	tr := &http.Transport{
		DisableKeepAlives: true,
		DialTLSContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			host, _, _ := net.SplitHostPort(addr)
			roots, err := s.roots()
			if err != nil {
				return nil, err
			}
			d := &net.Dialer{LocalAddr: local, Timeout: 10 * time.Second}
			c, err := (&tls.Dialer{NetDialer: d, Config: &tls.Config{ServerName: host, RootCAs: roots, MinVersion: tls.VersionTLS12}}).
				DialContext(ctx, "tcp", net.JoinHostPort(s.originOf(host), s.originPort))
			return c, err
		},
	}
	return &httputil.ReverseProxy{
		Transport: tr,
		Rewrite: func(pr *httputil.ProxyRequest) {
			host := pr.In.Host
			if h, _, err := net.SplitHostPort(host); err == nil {
				host = h
			}
			pr.Out.URL = &url.URL{Scheme: "https", Host: host, Path: pr.In.URL.Path, RawPath: pr.In.URL.RawPath, RawQuery: pr.In.URL.RawQuery}
			pr.Out.Host = host
			if v, ok := pr.In.Header["X-Forwarded-For"]; ok {
				pr.Out.Header["X-Forwarded-For"] = v
			}
			pr.SetXForwarded()
		},
	}
}

// fetchRoots reads the node's root from Pebble on every new origin
// connection, as Pebble's roots change when it restarts. With no URL the
// system roots are used.
func fetchRoots(rootsURL, ca string) func() (*x509.CertPool, error) {
	return func() (*x509.CertPool, error) {
		if rootsURL == "" {
			return x509.SystemCertPool()
		}
		api := x509.NewCertPool()
		if ca != "" {
			b, err := os.ReadFile(ca)
			if err != nil {
				return nil, err
			}
			api.AppendCertsFromPEM(b)
		}
		c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: api}}}
		resp, err := c.Get(rootsURL)
		if err != nil {
			return nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(b) {
			return nil, fmt.Errorf("no certificate at %s", rootsURL)
		}
		return pool, nil
	}
}
