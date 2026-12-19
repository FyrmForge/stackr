// fake-tailscale is a stand-in for the Tailscale control API, enough for
// stackr's Tailscale connector: the OAuth token call, auth key minting and
// split DNS and device delete. Keys are real Headscale pre-auth keys (tags only), and split DNS
// is persisted and written into the Headscale config, which is then restarted
// (as the DNS fakes restart dnsmasq).
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

const tokenPrefix = "tskey-fake-token-"

type server struct {
	mu         sync.Mutex
	dir        string
	basePath   string // Headscale config without the split block (JSON)
	configPath string // the config Headscale runs with
	keyCmd     string // headscale command prefix; empty stubs the key
	restartCmd string // run after each split write; empty disables
	split      map[string][]string
	keys       int
	scopes     map[string]string // token to its scope
	devices    map[string]bool   // the stub's devices (without headscale-cmd); with it Headscale's nodes are the devices
}

// logf is the request log: methods, paths and domain names, never a token, key or secret.
func logf(format string, a ...any) { log.Printf("req "+format, a...) }

func main() {
	listen := flag.String("listen", "203.0.113.1:8082", "API listen address")
	dir := flag.String("state", "/var/lib/playground/tailscale", "state directory")
	base := flag.String("base", "", "Headscale base config (JSON)")
	config := flag.String("config", "", "Headscale config to write")
	keyCmd := flag.String("headscale-cmd", "", "headscale command, e.g. 'headscale -c /path'; empty stubs key minting")
	restart := flag.String("restart-cmd", "systemctl restart headscale", "run after each split write, empty disables")
	initOnly := flag.Bool("init", false, "write the Headscale config and exit")
	flag.Parse()
	s, err := newServer(*dir, *base, *config, *keyCmd, *restart)
	if err != nil {
		log.Fatal(err)
	}
	if err := s.writeConfig(); err != nil {
		log.Fatal(err)
	}
	if *initOnly {
		return
	}
	log.Fatal(http.ListenAndServe(*listen, s.handler()))
}

func newServer(dir, base, config, keyCmd, restart string) (*server, error) {
	s := &server{dir: dir, basePath: base, configPath: config, keyCmd: keyCmd, restartCmd: restart, split: map[string][]string{}, scopes: map[string]string{}, devices: map[string]bool{}}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if b, err := os.ReadFile(filepath.Join(dir, "split.json")); err == nil {
		if err := json.Unmarshal(b, &s.split); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *server) handler() http.Handler {
	m := http.NewServeMux()
	return logged(s.routes(m))
}

// logged writes one line per request: method and path only.
func logged(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logf("%s %s", r.Method, r.URL.Path)
		next.ServeHTTP(w, r)
	})
}

func (s *server) routes(m *http.ServeMux) http.Handler {
	m.HandleFunc("/api/v2/oauth/token", s.token)
	m.HandleFunc("/api/v2/tailnet/-/keys", s.mintKey)
	m.HandleFunc("/api/v2/tailnet/-/dns/split-dns", s.splitDNS)
	m.HandleFunc("/api/v2/device/", s.device)
	return m
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, msg string) {
	reply(w, status, map[string]string{"message": msg})
}

func authed(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer "+tokenPrefix) {
		fail(w, http.StatusUnauthorized, "invalid token")
		return false
	}
	return true
}

// token is the OAuth client-credentials grant. The secret "bad" is refused.
func (s *server) token(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id, secret, ok := r.BasicAuth()
	if !ok {
		_ = r.ParseForm()
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	if id == "" || secret == "" || secret == "bad" {
		reply(w, http.StatusBadRequest, map[string]string{"error": "invalid_client"})
		return
	}
	// a client with the secret "nodevices" has no devices scope
	scope := "auth_keys dns devices:core"
	if secret == "nodevices" {
		scope = "auth_keys dns"
	}
	tok := fmt.Sprintf("%s%d", tokenPrefix, time.Now().UnixNano())
	s.mu.Lock()
	s.scopes[tok] = scope
	s.mu.Unlock()
	reply(w, http.StatusOK, map[string]any{
		"access_token": tok,
		"token_type":   "Bearer",
		"expires_in":   3600,
		"scope":        scope,
	})
}

// device answers DELETE /api/v2/device/{id} like the real API: 200 and the
// device gone, 404 with a message for an unknown id, 403 without the devices
// scope. The id is a node id or the numeric id; behind Headscale it is the node's id.
func (s *server) device(w http.ResponseWriter, r *http.Request) {
	if !authed(w, r) {
		return
	}
	if r.Method != http.MethodDelete {
		fail(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/v2/device/")
	s.mu.Lock()
	defer s.mu.Unlock()
	scope := s.scopes[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	if !slices.Contains(strings.Fields(scope), "devices:core") && !slices.Contains(strings.Fields(scope), "all") {
		fail(w, http.StatusForbidden, "calling actor does not have enough permissions to perform this function")
		return
	}
	known, err := s.hasDevice(id)
	if err != nil {
		log.Print(err)
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !known {
		fail(w, http.StatusNotFound, "device not found")
		return
	}
	if err := s.removeDevice(id); err != nil {
		log.Print(err)
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.WriteHeader(http.StatusOK)
}

// hasDevice asks Headscale's node list, or the stub's own.
func (s *server) hasDevice(id string) (bool, error) {
	if s.keyCmd == "" {
		return s.devices[id], nil
	}
	args := append(strings.Fields(s.keyCmd), "nodes", "list", "-o", "json")
	out, err := exec.Command(args[0], args[1:]...).Output()
	if err != nil {
		return false, fmt.Errorf("headscale nodes list: %v", err)
	}
	var nodes []struct {
		ID json.Number `json:"id"`
	}
	if err := json.Unmarshal(out, &nodes); err != nil {
		return false, fmt.Errorf("headscale nodes list: %v", err)
	}
	for _, n := range nodes {
		if n.ID.String() == id {
			return true, nil
		}
	}
	return false, nil
}

func (s *server) removeDevice(id string) error {
	if s.keyCmd == "" {
		delete(s.devices, id)
		return nil
	}
	args := append(strings.Fields(s.keyCmd), "nodes", "delete", "-i", id, "--force")
	if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
		return fmt.Errorf("headscale nodes delete: %v: %s", err, out)
	}
	return nil
}

type keyRequest struct {
	Capabilities struct {
		Devices struct {
			Create struct {
				Reusable      bool     `json:"reusable"`
				Ephemeral     bool     `json:"ephemeral"`
				Preauthorized bool     `json:"preauthorized"`
				Tags          []string `json:"tags"`
			} `json:"create"`
		} `json:"devices"`
	} `json:"capabilities"`
	ExpirySeconds int    `json:"expirySeconds"`
	Description   string `json:"description"`
}

// mintKey makes a real Headscale pre-auth key. Keys are tags only, as in a
// tagged OAuth client.
func (s *server) mintKey(w http.ResponseWriter, r *http.Request) {
	if !authed(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		fail(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req keyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "bad body")
		return
	}
	c := req.Capabilities.Devices.Create
	if len(c.Tags) == 0 {
		fail(w, http.StatusBadRequest, "tags are required")
		return
	}
	if req.ExpirySeconds <= 0 {
		req.ExpirySeconds = 3600
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key, err := s.preauthKey(c.Tags, c.Reusable, c.Ephemeral, req.ExpirySeconds)
	if err != nil {
		log.Print(err)
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.keys++
	now := time.Now().UTC()
	reply(w, http.StatusOK, map[string]any{
		"id":           fmt.Sprintf("k%d", s.keys),
		"key":          key,
		"created":      now.Format(time.RFC3339),
		"expires":      now.Add(time.Duration(req.ExpirySeconds) * time.Second).Format(time.RFC3339),
		"description":  req.Description,
		"capabilities": req.Capabilities,
	})
}

func (s *server) preauthKey(tags []string, reusable, ephemeral bool, secs int) (string, error) {
	if s.keyCmd == "" {
		return fmt.Sprintf("hskey-auth-stub-%d", s.keys+1), nil
	}
	args := append(strings.Fields(s.keyCmd), "preauthkeys", "create", "-o", "json",
		"--tags", strings.Join(tags, ","), "-e", fmt.Sprintf("%ds", secs))
	if reusable {
		args = append(args, "--reusable")
	}
	if ephemeral {
		args = append(args, "--ephemeral")
	}
	var out, errb bytes.Buffer
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("headscale preauthkeys create: %v: %s", err, errb.String())
	}
	var res struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(out.Bytes(), &res); err != nil || res.Key == "" {
		return "", fmt.Errorf("headscale preauthkeys create: no key in %q", out.String())
	}
	return res.Key, nil
}

// splitDNS: GET reads, PUT replaces, PATCH merges (a null or empty list
// removes a domain). Writes persist and reach Headscale.
func (s *server) splitDNS(w http.ResponseWriter, r *http.Request) {
	if !authed(w, r) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch r.Method {
	case http.MethodGet:
	case http.MethodPut, http.MethodPatch:
		var in map[string][]string
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			fail(w, http.StatusBadRequest, "bad body")
			return
		}
		var set, null []string
		for k, v := range in {
			if len(v) == 0 {
				null = append(null, k)
			} else {
				set = append(set, k)
			}
		}
		sort.Strings(set)
		sort.Strings(null)
		logf("split-dns %s set=%v null=%v", r.Method, set, null)
		next := map[string][]string{}
		if r.Method == http.MethodPatch {
			for k, v := range s.split {
				next[k] = v
			}
		}
		for k, v := range in {
			if len(v) == 0 {
				delete(next, k)
			} else {
				next[strings.ToLower(k)] = v
			}
		}
		s.split = next
		if err := s.persist(); err != nil {
			log.Print(err)
			fail(w, http.StatusInternalServerError, err.Error())
			return
		}
	default:
		fail(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	reply(w, http.StatusOK, s.split)
}

func (s *server) persist() error {
	b, err := json.MarshalIndent(s.split, "", " ")
	if err != nil {
		return err
	}
	if err := atomic(filepath.Join(s.dir, "split.json"), b); err != nil {
		return err
	}
	if err := s.writeConfig(); err != nil {
		return err
	}
	if s.restartCmd == "" {
		return nil
	}
	f := strings.Fields(s.restartCmd)
	if out, err := exec.Command(f[0], f[1:]...).CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %v: %s", s.restartCmd, err, out)
	}
	return nil
}

// writeConfig is the base config with dns.nameservers.split set. No-op when
// no base is given (tests).
func (s *server) writeConfig() error {
	if s.basePath == "" {
		return nil
	}
	b, err := os.ReadFile(s.basePath)
	if err != nil {
		return err
	}
	var cfg map[string]any
	if err := json.Unmarshal(b, &cfg); err != nil {
		return err
	}
	dns, _ := cfg["dns"].(map[string]any)
	if dns == nil {
		dns = map[string]any{}
		cfg["dns"] = dns
	}
	ns, _ := dns["nameservers"].(map[string]any)
	if ns == nil {
		ns = map[string]any{}
		dns["nameservers"] = ns
	}
	ns["split"] = s.split
	out, err := json.MarshalIndent(cfg, "", " ")
	if err != nil {
		return err
	}
	return atomic(s.configPath, out)
}

func atomic(path string, b []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
