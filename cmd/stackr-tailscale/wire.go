package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Server is the connector wire, contract 1: JSON POSTs under /v1/ plus GET /healthz.
type Server struct {
	RT  *Runtime
	API *TSAPI
	HC  *http.Client // headscale reachability check

	Budget time.Duration // whole setup budget; zero means setupBudget
}

type wireReq struct {
	Settings json.RawMessage   `json:"settings"`
	Values   map[string]string `json:"values"`
	Ingress  string            `json:"ingress"`
}

type fieldErr struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

type wireErr struct {
	kind   string
	status int
	msg    string
	fields []fieldErr
}

func (e *wireErr) Error() string { return e.msg }

func invalid(field, msg string) error {
	return &wireErr{kind: "invalid", status: 400, fields: []fieldErr{{field, msg}}, msg: msg}
}
func refused(msg string) error { return &wireErr{kind: "refused", status: 403, msg: msg} }
func retry(msg string) error   { return &wireErr{kind: "retry", status: 503, msg: msg} }

func send(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func sendErr(w http.ResponseWriter, err error) {
	var we *wireErr
	if !errors.As(err, &we) {
		we = &wireErr{kind: "refused", status: 403, msg: errText(err)}
	}
	body := map[string]any{"kind": we.kind}
	if we.msg != "" {
		body["message"] = we.msg
	}
	if len(we.fields) > 0 {
		body["fields"] = we.fields
	}
	send(w, we.status, map[string]any{"error": body})
}

func (s *Server) Handler() http.Handler {
	routes := map[string]func(context.Context, wireReq) (any, error){
		"/v1/setup": s.setup, "/v1/validate": s.validate, "/v1/show": s.show,
		"/v1/tile-ingress/trusted": func(context.Context, wireReq) (any, error) {
			return map[string]any{"ranges": []string{}}, nil
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" && r.Method == http.MethodGet {
			send(w, 200, map[string]int{"contract": 1})
			return
		}
		h, ok := routes[r.URL.Path]
		if !ok || r.Method != http.MethodPost {
			sendErr(w, &wireErr{kind: "refused", status: 404, msg: "no such question"})
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
		var req wireReq
		if err != nil || json.Unmarshal(raw, &req) != nil {
			sendErr(w, &wireErr{kind: "refused", status: 400, msg: "the request is not the JSON this wire takes"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		out, err := h(ctx, req)
		if err != nil {
			sendErr(w, err)
			return
		}
		send(w, 200, out)
	})
}

const setupBudget = 25 * time.Second // inside the adapter's 30s write timeout

const timeoutMsg = "Did not join in time. Check the address and try again."

var (
	bareTagRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	keyErrRe  = regexp.MustCompile(`invalid key|unauthorized|expired|already used|used already|auth ?key|pre-?auth`)
)

func apiStatus(err error) int {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Status
	}
	return 0
}

// refusal is a real "no" from Tailscale, not a transport error, 5xx or rate limit.
func refusal(err error) bool {
	st := apiStatus(err)
	return st >= 400 && st < 500 && st != 429
}

// said appends Tailscale's own reason, when it gave one.
func said(msg string, err error) string {
	var ae *APIError
	if errors.As(err, &ae) && ae.Msg != "" {
		return msg + " Tailscale said: " + ae.Msg
	}
	return msg
}

var errUnreachable = retry("Could not reach Tailscale. Try again.")

func (s *Server) setup(ctx context.Context, req wireReq) (any, error) {
	budget := s.Budget
	if budget <= 0 {
		budget = setupBudget
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	timedOut := func(mode string) error {
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil
		}
		if mode == modeHeadscale {
			return invalid("control_url", timeoutMsg)
		}
		return retry(timeoutMsg)
	}
	v := req.Values
	old, hadOld := parseSettings(req.Settings)
	pick := func(name, prev string) string {
		if x := strings.TrimSpace(v[name]); x != "" {
			return x
		}
		return prev
	}
	cur := Settings{
		Mode: pick("mode", old.Mode), Tag: strings.ToLower(pick("tag", firstNonEmpty(old.Tag, "tag:stackr"))),
		DeviceName: pick("device_name", firstNonEmpty(old.DeviceName, "stackr")),
	}
	if cur.Mode == "" {
		cur.Mode = modeTailscale
	}
	reenrol := v["reenrol"] == "true"
	var bad []fieldErr
	add := func(f, m string) { bad = append(bad, fieldErr{f, m}) }
	if cur.Mode != modeTailscale && cur.Mode != modeHeadscale {
		add("mode", "Choose Tailscale or Headscale.")
	}
	switch {
	case tagRe.MatchString(cur.Tag):
	case !strings.HasPrefix(cur.Tag, "tag:") && bareTagRe.MatchString(cur.Tag):
		add("tag", "Did you mean tag:"+cur.Tag+"?")
	default:
		add("tag", "Enter a tag that starts with tag:, like tag:stackr.")
	}
	if !deviceRe.MatchString(cur.DeviceName) {
		add("device_name", "Use lowercase letters, digits and hyphens.")
	}
	authKey := strings.TrimSpace(v["preauth_key"])
	switch cur.Mode {
	case modeTailscale:
		cur.OAuthClientID, cur.OAuthSecret = pick("oauth_client_id", old.OAuthClientID), pick("oauth_secret", old.OAuthSecret)
		if cur.OAuthClientID == "" {
			add("oauth_client_id", "Enter the OAuth client ID.")
		} else if strings.HasPrefix(strings.ToLower(cur.OAuthClientID), "tskey-") {
			add("oauth_client_id", "This is the secret. Paste the client ID.")
		}
		if cur.OAuthSecret == "" {
			add("oauth_secret", "Enter the OAuth client secret.")
		}
	case modeHeadscale:
		if u, ok := cleanControlURL(pick("control_url", old.ControlURL)); ok {
			cur.ControlURL = u
		} else {
			add("control_url", "Starts with https://, then the host. No path.")
		}
	}
	sameIdentity := hadOld && old.identity() == cur.identity()
	if hadOld && !sameIdentity && !reenrol && len(bad) == 0 {
		add(identityField(old, cur), "This makes a new device. Turn on Join again to apply it.")
	}
	needJoin := !sameIdentity || reenrol
	if cur.Mode == modeHeadscale {
		switch {
		case authKey != "" && !needJoin:
			add("preauth_key", "Turn on Join again to use this key.")
		case authKey == "" && needJoin:
			add("preauth_key", "Paste a pre-auth key made with --tags "+cur.Tag+".")
		}
	}
	if len(bad) > 0 {
		return nil, &wireErr{kind: "invalid", status: 400, fields: bad, msg: "Some values are wrong."}
	}
	if cur.Mode == modeTailscale {
		tok, scope, err := s.API.TokenScope(ctx, cur.OAuthClientID, cur.OAuthSecret)
		if err != nil {
			if te := timedOut(cur.Mode); te != nil {
				return nil, te
			}
			if refusal(err) {
				return nil, invalid("oauth_secret", said("Tailscale refused this OAuth client. Check the ID and secret.", err))
			}
			return nil, errUnreachable
		}
		if msg := scopeMsg(scope, cur.Tag); msg != "" {
			return nil, refused(msg)
		}
		// DNS write is proved by an empty PATCH, which changes nothing. Only 401/403 blocks;
		// any other answer proves nothing and the sync checks again.
		if err := s.API.PatchSplit(ctx, tok, nil, nil); err != nil {
			if te := timedOut(cur.Mode); te != nil {
				return nil, te
			}
			if st := apiStatus(err); st == 401 || st == 403 {
				return nil, invalid("oauth_secret", scopeMsg("auth_keys", cur.Tag))
			}
		}
		if needJoin {
			authKey, err = s.API.MintKey(ctx, tok, cur.Tag)
			if err != nil {
				if te := timedOut(cur.Mode); te != nil {
					return nil, te
				}
				var ae *APIError
				switch {
				case !refusal(err):
					return nil, errUnreachable
				case errors.As(err, &ae) && ae.Status == 404:
					// Tailscale answers 404, not 403, when the client lacks the auth_keys scope.
					return nil, refused(scopeMsg("dns", cur.Tag))
				case errors.As(err, &ae) && (ae.Status == 401 || ae.Status == 403) && !mentionsTag(ae.Msg):
					return nil, invalid("oauth_secret", said(scopeMsg("dns", cur.Tag), err))
				case errors.As(err, &ae) && !mentionsTag(ae.Msg):
					return nil, refused("Tailscale refused this: " + ae.Msg)
				}
				if cur.Mode == modeTailscale && strings.TrimSpace(v["tag"]) == "" {
					// The default tag was used: the field is empty, so the error is not its.
					return nil, refused(said(tagMsg(cur.Mode, cur.Tag), err))
				}
				return nil, invalid("tag", said(tagMsg(cur.Mode, cur.Tag), err))
			}
		}
	} else if needJoin {
		if err := s.reachable(ctx, cur.ControlURL); err != nil {
			if te := timedOut(cur.Mode); te != nil {
				return nil, te
			}
			return nil, invalid("control_url", controlDownMsg(ctx, cur.ControlURL))
		}
	}
	if needJoin {
		if err := s.RT.Enrol(ctx, cur, authKey); err != nil {
			if te := timedOut(cur.Mode); te != nil {
				return nil, te
			}
			return nil, joinErr(cur, err)
		}
	}
	b, _ := json.Marshal(cur)
	return map[string]any{"settings": json.RawMessage(b), "name": displayName(cur)}, nil
}

func mentionsTag(msg string) bool { return strings.Contains(strings.ToLower(msg), "tag") }

// hasScope is true when the token scope holds want or all. Empty scope is not asked.
func hasScope(scope, want string) bool {
	for _, f := range strings.Fields(scope) {
		if f == want || f == "all" {
			return true
		}
	}
	return false
}

// scopeMsg names the write scopes the token lacks, with the tag the client needs. Empty scope (older API) skips the check.
func scopeMsg(scope, tag string) string {
	if strings.TrimSpace(scope) == "" {
		return ""
	}
	keys, dns := "Auth Keys Write. Make a new one with Keys > Auth Keys > Write and "+tag+".", "DNS Write. Make a new one with General > DNS > Write."
	noKeys, noDNS := !hasScope(scope, "auth_keys"), !hasScope(scope, "dns")
	switch {
	case noKeys && noDNS:
		return "This OAuth client is missing Auth Keys Write and DNS Write. Make a new one with Keys > Auth Keys > Write, " + tag + " and General > DNS > Write."
	case noKeys:
		return "This OAuth client is missing " + keys
	case noDNS:
		return "This OAuth client is missing " + dns
	}
	return ""
}

// identityField is the first form field whose change alters the device identity.
func identityField(old, cur Settings) string {
	switch {
	case old.Mode != cur.Mode:
		return "mode"
	case old.OAuthClientID != cur.OAuthClientID:
		return "oauth_client_id"
	case old.Tag != cur.Tag:
		return "tag"
	case old.DeviceName != cur.DeviceName:
		return "device_name"
	}
	return "control_url"
}

func joinErr(s Settings, err error) error {
	m := strings.ToLower(err.Error())
	switch {
	case errors.Is(err, context.DeadlineExceeded) || strings.Contains(m, "context deadline"):
		if s.Mode == modeHeadscale {
			return invalid("control_url", timeoutMsg)
		}
		return retry(timeoutMsg)
	case errors.Is(err, errNoTag):
		return invalid("preauth_key", noTagMsg(s.Tag))
	case strings.Contains(m, "tag"):
		return invalid("tag", tagMsg(s.Mode, s.Tag))
	case keyErrRe.MatchString(m):
		if s.Mode == modeHeadscale {
			return invalid("preauth_key", "Headscale refused this key: it is invalid, expired or already used.")
		}
		return retry("Tailscale could not join with the new key. Try again.")
	case strings.Contains(m, "client version") || strings.Contains(m, "too old") || strings.Contains(m, "unsupported"):
		return refused("The control server refused this client as too old. Update stackr.")
	}
	return refused("The device could not join: " + errText(err))
}

// controlDownMsg says why the control server did not answer: an address that is
// private (a literal one, or a name that only resolves to private addresses)
// cannot work from here; any other is down or wrong.
func controlDownMsg(ctx context.Context, base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return "Can't reach Headscale. Check the address."
	}
	host := u.Hostname()
	private := func(ip netip.Addr) bool {
		return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || netip.MustParsePrefix("100.64.0.0/10").Contains(ip)
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if private(ip.Unmap()) {
			return "Headscale must be reachable from the internet. A private address will not work."
		}
	} else {
		lctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if ips, err := net.DefaultResolver.LookupNetIP(lctx, "ip", host); err == nil && len(ips) > 0 {
			all := true
			for _, ip := range ips {
				all = all && private(ip.Unmap())
			}
			if all {
				return "Headscale must be reachable from the internet. A private address will not work."
			}
		}
	}
	return "Can't reach Headscale at " + host + ". Check it is running."
}

func (s *Server) reachable(ctx context.Context, base string) error {
	u, err := url.JoinPath(base, "health")
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	hc := s.HC
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	res, err := hc.Do(req)
	if err != nil {
		return err
	}
	_ = res.Body.Close()
	if res.StatusCode/100 != 2 {
		return errors.New("not healthy")
	}
	return nil
}

func displayName(s Settings) string {
	if s.Mode == modeHeadscale {
		return "Headscale"
	}
	return "Tailscale"
}

func (s *Server) validate(ctx context.Context, req wireReq) (any, error) {
	cur, ok := parseSettings(req.Settings)
	if !ok {
		return nil, refused("no settings")
	}
	if msg := s.RT.ControlLost(); msg != "" {
		return nil, refused(msg)
	}
	if cur.Mode == modeTailscale {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if _, err := s.API.Token(ctx, cur.OAuthClientID, cur.OAuthSecret); err != nil {
			if refusal(err) {
				return nil, refused("Tailscale refused the OAuth client.")
			}
			return nil, errUnreachable
		}
	}
	return map[string]any{}, nil
}

func (s *Server) show(_ context.Context, req wireReq) (any, error) {
	cur, ok := parseSettings(req.Settings)
	if !ok {
		return nil, refused("no settings")
	}
	vals := map[string]string{"mode": cur.Mode, "tag": cur.Tag, "device_name": cur.DeviceName}
	if cur.OAuthClientID != "" {
		vals["oauth_client_id"] = cur.OAuthClientID
	}
	if cur.ControlURL != "" {
		vals["control_url"] = cur.ControlURL
	}
	return map[string]any{"name": displayName(cur), "values": vals}, nil
}
