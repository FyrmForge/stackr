package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The connector pass through: the controller asks a node to call the
// container of an installed connector it hosts. Only the container found by
// the install label, at its address on its own network, is ever dialled.
const (
	// ConnectorRoute is the prefix of the route, then <install id>/<path>.
	ConnectorRoute = "/v1/connector/"
	// ConnectorListenRoute is the prefix of the route that makes the node look
	// for an install's network now, then <install id>.
	ConnectorListenRoute = "/v1/connector-listen/"
	// ConnectorHeader is on every answer of the route. A worker that has no
	// such route sends the Docker API's own answer, without it.
	ConnectorHeader = "X-Stackr-Connector"
	// ConnectorAnswerHeader is only on an answer the connector itself gave.
	// One without it (a 404 "not run here", a 502) is the node's own.
	ConnectorAnswerHeader = "X-Stackr-Connector-Answer"
	// LabelConnector carries the install id on its container and network.
	LabelConnector = "stackr.connector"
	// LabelConnectorPort carries the port the container listens on.
	LabelConnectorPort = "stackr.connector.port"
	// ConnectorRole is the value of the stackr.role label.
	ConnectorRole = "connector"
	// ConnectorMaxBody caps what is sent to and read from a connector.
	ConnectorMaxBody = 4 << 20
	// ConnectorTimeout caps one call.
	ConnectorTimeout = 35 * time.Second
)

// ErrConnectorAnswerTooLarge is a connector answering more than ConnectorMaxBody.
var ErrConnectorAnswerTooLarge = errors.New("connector answer is too large")

var (
	installIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	// connPathRe is a path of letters, digits and . _ ~ - /, no dot segments
	// (checked apart): enough for the wire and no way to smuggle a host.
	connPathRe = regexp.MustCompile(`^/[A-Za-z0-9._~/-]*$`)
)

// connectorAddrOK is the address check; a test lets loopback through.
var connectorAddrOK = func(a netip.Addr) bool { return a.Is4() && a.IsPrivate() }

// ConnectorNetwork is the name of an install's own network.
func ConnectorNetwork(installID string) string { return "stackr-xconn-" + installID }

// ValidInstallID says id has the shape of an install id.
func ValidInstallID(id string) bool { return installIDRe.MatchString(id) }

// ValidConnectorPath says path is one the pass through forwards.
func ValidConnectorPath(path string) bool {
	if !connPathRe.MatchString(path) || strings.Contains(path, "//") {
		return false
	}
	for _, seg := range strings.Split(path, "/") {
		if seg == ".." || seg == "." {
			return false
		}
	}
	return true
}

// CallConnector sends one request to a connector container at ip:port and
// returns its status, content type and answer. It never follows a redirect,
// never uses a proxy, and gives up after ConnectorTimeout.
func CallConnector(ctx context.Context, ip string, port int, method, path string, body []byte) (status int, ctype string, out []byte, err error) {
	a, err := netip.ParseAddr(ip)
	if err != nil || !connectorAddrOK(a) || port < 1 || port > 65535 {
		return 0, "", nil, errors.New("connector address is not usable")
	}
	if !ValidConnectorPath(path) {
		return 0, "", nil, errors.New("connector path is not allowed")
	}
	ctx, cancel := context.WithTimeout(ctx, ConnectorTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, "http://"+net.JoinHostPort(ip, strconv.Itoa(port))+path, bytes.NewReader(body))
	if err != nil {
		return 0, "", nil, err
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	hc := &http.Client{
		Transport: &http.Transport{
			Proxy:             nil,
			DisableKeepAlives: true,
			DialContext:       (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, "", nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	out, err = io.ReadAll(io.LimitReader(resp.Body, ConnectorMaxBody+1))
	if err != nil {
		return 0, "", nil, err
	}
	if len(out) > ConnectorMaxBody {
		return 0, "", nil, ErrConnectorAnswerTooLarge
	}
	status = resp.StatusCode
	if status < 200 || status > 599 { // an image's own odd status line: WriteHeader panics on it
		status = http.StatusBadGateway
	}
	return status, resp.Header.Get("Content-Type"), out, nil
}

// connectorAddr finds the one running container of an install on this node
// and its address on the install's own network.
func (s *Server) connectorAddr(ctx context.Context, id string) (ip string, port int, ok bool) {
	hc := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", s.cfg.DockerSock)
		}}}
	defer hc.CloseIdleConnections()
	f := `{"label":["` + labelRole + `=` + ConnectorRole + `","` + LabelConnector + `=` + id + `"],"status":["running"]}`
	req, err := http.NewRequestWithContext(ctx, "GET", "http://local/containers/json?filters="+url.QueryEscape(f), nil)
	if err != nil {
		return "", 0, false
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", 0, false
	}
	defer func() { _ = resp.Body.Close() }()
	type listed struct {
		Names           []string
		Labels          map[string]string
		NetworkSettings struct {
			Networks map[string]struct{ IPAddress string }
		}
	}
	var cs []listed
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&cs) != nil {
		return "", 0, false
	}
	// A container inherits the labels of its image, a name it cannot: so by
	// name first, then exactly one (an image's labels must not hide the real
	// container, nor stand in for it).
	cs = slices.DeleteFunc(cs, func(c listed) bool {
		return !slices.Contains(c.Names, "/"+ConnectorNetwork(id))
	})
	if len(cs) != 1 {
		return "", 0, false
	}
	c := cs[0]
	// Docker's filter is a match on the label, so the values are read again.
	if c.Labels[labelRole] != ConnectorRole || c.Labels[LabelConnector] != id || c.Labels[labelTile] != "" {
		return "", 0, false
	}
	n, found := c.NetworkSettings.Networks[ConnectorNetwork(id)]
	port, err = strconv.Atoi(c.Labels[LabelConnectorPort])
	if !found || n.IPAddress == "" || err != nil {
		return "", 0, false
	}
	return n.IPAddress, port, true
}

// connector is the pass through: /v1/connector/<install id>/<path>.
func (s *Server) connector(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(ConnectorHeader, "1")
	fail := func(code int, msg string) { http.Error(w, msg, code) }
	id := r.PathValue("id")
	if !installIDRe.MatchString(id) {
		fail(http.StatusBadRequest, "not an install id")
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete:
	default:
		fail(http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	path := "/" + r.PathValue("rest")
	if !ValidConnectorPath(path) {
		fail(http.StatusBadRequest, "path not allowed")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, ConnectorMaxBody))
	if err != nil {
		fail(http.StatusRequestEntityTooLarge, "body too large")
		return
	}
	ip, port, ok := s.connectorAddr(r.Context(), id)
	if !ok {
		fail(http.StatusNotFound, "this node does not run that connector")
		return
	}
	status, ctype, out, err := CallConnector(r.Context(), ip, port, r.Method, path, body)
	if err != nil {
		msg := "connector call failed"
		if errors.Is(err, ErrConnectorAnswerTooLarge) {
			msg = ErrConnectorAnswerTooLarge.Error()
		}
		fail(http.StatusBadGateway, msg)
		return
	}
	if ctype != "" {
		w.Header().Set("Content-Type", ctype)
	}
	w.Header().Set(ConnectorAnswerHeader, "1")
	w.WriteHeader(status)
	_, _ = w.Write(out)
}
