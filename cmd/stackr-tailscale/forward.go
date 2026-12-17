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

	// idle is how long a stream may carry no byte in either direction; drain is how long
	// the client's side may stay open after the upstream closed.
	idle, drain time.Duration

	mu    sync.Mutex
	conns map[net.Conn]struct{} // both ends of every stream in flight
}

func NewForwarder() *Forwarder {
	d := &net.Dialer{Timeout: 5 * time.Second}
	return &Forwarder{
		dial: func(ctx context.Context, a string) (net.Conn, error) { return d.DialContext(ctx, "tcp", a) },
		idle: 15 * time.Minute, drain: 5 * time.Second,
	}
}

func (f *Forwarder) SetTarget(a string) { f.target.Store(a) }

func (f *Forwarder) Target() string {
	s, _ := f.target.Load().(string)
	return s
}

func (f *Forwarder) track(c net.Conn) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.conns == nil {
		f.conns = map[net.Conn]struct{}{}
	}
	f.conns[c] = struct{}{}
}

func (f *Forwarder) untrack(c net.Conn) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.conns, c)
}

// CloseConns ends every stream in flight (the listener stopped serving).
func (f *Forwarder) CloseConns() {
	f.mu.Lock()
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
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go f.handle(c)
	}
}

// activity stamps the last byte that moved on a stream, in either direction.
type activity struct {
	last atomic.Int64
}

func (a *activity) touch() { a.last.Store(time.Now().UnixNano()) }

type touchWriter struct {
	io.Writer
	a *activity
}

func (w touchWriter) Write(p []byte) (int, error) {
	w.a.touch()
	return w.Writer.Write(p)
}

func (f *Forwarder) handle(c net.Conn) {
	f.track(c)
	defer f.untrack(c)
	defer func() { _ = c.Close() }()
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
	f.track(up)
	defer f.untrack(up)
	defer func() { _ = up.Close() }()
	if err := writeProxy(up, c.RemoteAddr(), c.LocalAddr()); err != nil {
		return
	}
	var act activity
	act.touch()
	stop := make(chan struct{})
	defer close(stop)
	go func() { // one idle limit for the stream: a quiet direction is fine while the other moves
		tk := time.NewTicker(max(f.idle/4, time.Millisecond))
		defer tk.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tk.C:
				if time.Since(time.Unix(0, act.last.Load())) > f.idle {
					_ = c.Close()
					_ = up.Close()
					return
				}
			}
		}
	}()
	done := make(chan bool, 2) // true: the upstream side ended
	cp := func(dst, src net.Conn, fromUp bool) {
		_, _ = io.Copy(touchWriter{dst, &act}, src)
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
	<-done // the client finished sending; the upstream may answer for as long as the stream is not idle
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
	tc := tls.Client(c, &tls.Config{ServerName: host, RootCAs: f.roots})
	if err := tc.HandshakeContext(ctx); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, "https://"+host+"/", nil)
	if err != nil {
		return err
	}
	req.Close = true
	if err := req.Write(tc); err != nil {
		return err
	}
	res, err := http.ReadResponse(bufio.NewReader(tc), req)
	if err != nil {
		return err
	}
	_ = res.Body.Close()
	switch res.StatusCode {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return fmt.Errorf("the private route answered %d", res.StatusCode)
	}
	return nil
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
