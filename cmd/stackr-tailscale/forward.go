package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pires/go-proxyproto"
)

// writeProxy sends a PROXY v2 header: the visitor as source, our address as destination.
func writeProxy(w io.Writer, src, dst net.Addr) error {
	h := proxyproto.HeaderProxyFromAddrs(2, src, dst)
	_, err := h.WriteTo(w)
	return err
}

// Forwarder copies a tailnet TCP stream, unopened, to the private listener behind a PROXY header.
type Forwarder struct {
	target atomic.Value // string ip:port
	dial   func(ctx context.Context, addr string) (net.Conn, error)
	roots  *x509.CertPool // probe trust, nil means the system roots

	// drain is how long the client's side may stay open after the upstream closed. There is no
	// idle limit: a quiet but living stream (a websocket) stays, and a dead peer is found by the
	// TCP keepalive netstack sets on every accepted connection (see keepalive.go).
	drain time.Duration

	mu    sync.Mutex
	conns map[net.Conn]struct{} // both ends of every stream in flight
	shut  bool                  // CloseConns ran and no Serve began since: nothing new is accepted
}

func NewForwarder() *Forwarder {
	d := &net.Dialer{Timeout: 5 * time.Second}
	return &Forwarder{
		dial:  func(ctx context.Context, a string) (net.Conn, error) { return d.DialContext(ctx, "tcp", a) },
		drain: 5 * time.Second,
	}
}

func (f *Forwarder) SetTarget(a string) { f.target.Store(a) }

func (f *Forwarder) Target() string {
	s, _ := f.target.Load().(string)
	return s
}

// track registers c; false when the forwarder was shut meanwhile (the caller ends the stream).
func (f *Forwarder) track(c net.Conn) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.shut {
		return false
	}
	if f.conns == nil {
		f.conns = map[net.Conn]struct{}{}
	}
	f.conns[c] = struct{}{}
	return true
}

func (f *Forwarder) untrack(c net.Conn) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.conns, c)
}

// CloseConns ends every stream in flight (the listener stopped serving).
func (f *Forwarder) CloseConns() {
	f.mu.Lock()
	f.shut = true // a connection accepted just before the stop registers after this: it is refused there
	cs := make([]net.Conn, 0, len(f.conns))
	for c := range f.conns {
		cs = append(cs, c)
	}
	f.mu.Unlock()
	for _, c := range cs {
		_ = c.Close()
	}
}

// Serve accepts until ln closes.
func (f *Forwarder) Serve(ln net.Listener) {
	f.mu.Lock()
	f.shut = false
	f.mu.Unlock()
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go f.handle(c)
	}
}

func (f *Forwarder) handle(c net.Conn) {
	defer func() { _ = c.Close() }()
	if !f.track(c) {
		return
	}
	defer f.untrack(c)
	t := f.Target()
	if t == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	up, err := f.dial(ctx, t)
	cancel()
	if err != nil {
		return
	}
	defer func() { _ = up.Close() }()
	if !f.track(up) {
		return
	}
	defer f.untrack(up)
	if err := writeProxy(up, c.RemoteAddr(), c.LocalAddr()); err != nil {
		return
	}
	done := make(chan bool, 2) // true: the upstream side ended
	cp := func(dst, src net.Conn, fromUp bool) {
		_, _ = io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite() // the half close: the other end sees the end of this direction only
		}
		done <- fromUp
	}
	go cp(up, c, false)
	go cp(c, up, true)
	if <-done {
		// the upstream is done: what the client still sends has nowhere to go, so it gets a short grace
		select {
		case <-done:
		case <-time.After(f.drain):
		}
		return
	}
	<-done // the client finished sending; the upstream may answer
}

// Probe dials the private listener the way the forwarder does and finishes a TLS
// handshake (no verification). It proves the listener is up and expects PROXY.
func (f *Forwarder) Probe(ctx context.Context, src, dst net.Addr, sni string) error {
	t := f.Target()
	if t == "" {
		return errors.New("no listener address")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	c, err := f.dial(ctx, t)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if err := writeProxy(c, src, dst); err != nil {
		return err
	}
	if sni == "" {
		return nil
	}
	tc := tls.Client(c, &tls.Config{ServerName: sni, InsecureSkipVerify: true})
	return tc.HandshakeContext(ctx)
}

// ProbeHost does what a visitor does: a PROXY header, a TLS handshake that
// verifies the chain and the name host, then HEAD / with Host: host. An answer
// of the app, or one the proxy gives on purpose (401, 403, 404, a redirect, an
// app's own 500), passes. 502, 503 and 504 do not: they are what the proxy says
// itself when the upstream is dead, a route is held or no replica runs, and a HEAD
// cannot tell them from an app that sends one itself. Such an app is not served
// to visitors either, so its address stays closed until it answers; the cutover
// says it waits, and changing the address back to its old ingress ends it. A
// closed connection, an abort or a TLS failure fail too.
func (f *Forwarder) ProbeHost(ctx context.Context, src, dst net.Addr, host string) error {
	code, err := f.probeResponse(ctx, src, dst, host, "/")
	if err != nil {
		return err
	}
	switch code {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return &probeStatusErr{code}
	}
	return nil
}

func (f *Forwarder) probeResponse(ctx context.Context, src, dst net.Addr, host, path string) (int, error) {
	t := f.Target()
	if t == "" {
		return 0, errors.New("no listener address")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	c, err := f.dial(ctx, t)
	if err != nil {
		return 0, err
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if err := writeProxy(c, src, dst); err != nil {
		return 0, err
	}
	tc := tls.Client(c, &tls.Config{ServerName: host, RootCAs: f.roots})
	if err := tc.HandshakeContext(ctx); err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, "https://"+host+path, nil)
	if err != nil {
		return 0, err
	}
	req.Close = true
	if err := req.Write(tc); err != nil {
		return 0, err
	}
	res, err := http.ReadResponse(bufio.NewReader(tc), req)
	if err != nil {
		return 0, err
	}
	_ = res.Body.Close()
	return res.StatusCode, nil
}

// probeStatusErr is a gateway answer that fails the probe.
type probeStatusErr struct{ code int }

func (e *probeStatusErr) Error() string { return fmt.Sprintf("the private route answered %d", e.code) }

// probeReason is a failed probe in plain words for the cutover's waiting text.
func probeReason(err error) string {
	var pe *probeStatusErr
	if errors.As(err, &pe) {
		return fmt.Sprintf("the site answers %d", pe.code)
	}
	return "the private path does not answer"
}

// RedirectHandler answers port 80 with a 308 to https.
func RedirectHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if host == "" || strings.ContainsAny(host, "/\\ ") {
			http.Error(w, "bad host", http.StatusBadRequest)
			return
		}
		http.Redirect(w, r, "https://"+host+r.URL.RequestURI(), http.StatusPermanentRedirect)
	})
}
