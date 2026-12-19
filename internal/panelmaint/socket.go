// Package panelmaint carries installer requests over a root-only Unix socket.
// The local transport opens a narrow path to the normal authenticated API.
package panelmaint

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
)

const (
	SocketEnv  = "STACKR_MAINTENANCE_SOCKET"
	Origin     = "http://stackr-maintenance"
	healthPath = "/api/health"
)

func SocketPath(dataDir string) string {
	return filepath.Join(dataDir, ".panel", "http")
}

type connectionKey struct{}

// Local reports whether a request arrived through the filesystem-protected
// listener. HTTP headers, hostnames and source IPs cannot set this marker.
func Local(ctx context.Context) bool {
	return ctx.Value(connectionKey{}) == true
}

// Listen starts the local API on an installed controller. It serves only once
// the panel's TCP listener is bound. The caller closes it when that server ends.
func Listen(dataDir string, ready <-chan struct{}, api http.Handler) (*http.Server, error) {
	path := SocketPath(dataDir)
	dir := filepath.Dir(path)
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	if err := checkDirectory(dir); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 || !ownedByProcess(info) {
			return nil, fmt.Errorf("maintenance path %s must be a socket owned by the current user", path)
		}
		conn, err := net.DialTimeout("unix", path, time.Second)
		if err == nil {
			_ = conn.Close()
			return nil, fmt.Errorf("maintenance socket %s is already serving", path)
		}
		if !unavailable(err) {
			return nil, err
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		_ = listener.Close()
		return nil, err
	}
	server := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Host != strings.TrimPrefix(Origin, "http://") || !allowed(r) {
				http.NotFound(w, r)
				return
			}
			select {
			case <-ready:
			default:
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			api.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), connectionKey{}, true)))
		}),
	}
	go func() {
		_ = server.Serve(listener)
	}()
	return server, nil
}

func allowed(r *http.Request) bool {
	if r.URL.RawPath != "" {
		return false
	}
	switch r.Method {
	case http.MethodPost:
		return r.URL.Path == "/api/v1/admin/panel-backups" || r.URL.Path == "/api/v1/admin/upgrade/workers"
	case http.MethodGet:
		if r.URL.Path == healthPath {
			return true
		}
		job, ok := strings.CutPrefix(r.URL.Path, "/api/v1/admin/jobs/")
		if !ok {
			return false
		}
		job, ok = strings.CutSuffix(job, "/events")
		id, err := uuid.Parse(job)
		return ok && err == nil && id.String() == job
	default:
		return false
	}
}

// Client dials the socket exclusively, with no proxies or redirects.
func Client(path string, headerTimeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				if err := checkDirectory(filepath.Dir(path)); err != nil {
					return nil, err
				}
				info, err := os.Lstat(path)
				if err != nil {
					return nil, err
				}
				if info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0600 || !ownedByProcess(info) {
					return nil, fmt.Errorf("maintenance path %s must be a socket with mode 0600 owned by the current user", path)
				}
				return dialer.DialContext(ctx, "unix", path)
			},
			ResponseHeaderTimeout: headerTimeout,
		},
		CheckRedirect: stopRedirect,
	}
}

func checkDirectory(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 || !ownedByProcess(info) {
		return fmt.Errorf("maintenance directory %s must have mode 0700 and be owned by the current user", dir)
	}
	return nil
}

func stopRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func unavailable(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)
}
