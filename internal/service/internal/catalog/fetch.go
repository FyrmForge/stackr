package catalog

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/FyrmForge/stackr/internal/service/internal/registry"
)

// MaxSize is the most bytes of catalog stackr reads.
const MaxSize = 512 << 10

const (
	fetchTimeout = 10 * time.Second
	maxAddress   = 500
)

var errUnreachable = &Refusal{Msg: "Could not reach that address."}

// CheckURL trims and checks a catalog address: https only, no login, no
// fragment, at most 500 characters. It returns the address as it is kept.
func CheckURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", refuse("Give the address of the catalog.")
	}
	if utf8.RuneCountInString(s) > maxAddress || !printable(s) {
		return "", refuse("The address must be at most %d characters, with no control characters.", maxAddress)
	}
	if strings.Contains(s, "#") {
		return "", refuse("The catalog address must not hold a fragment.")
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", refuse("The catalog address is not a valid address.")
	}
	if u.Scheme != "https" {
		return "", refuse("The catalog address must start with https://.")
	}
	if u.Host == "" {
		return "", refuse("The catalog address has no host.")
	}
	if u.User != nil {
		return "", refuse("The catalog address must not hold a login.")
	}
	u.Host = strings.ToLower(u.Host)
	return u.String(), nil
}

// Fetch reads and checks the catalog at raw. client must be the registry's
// guarded client (registry.HTTP) outside tests: it refuses private addresses.
// On failure the error is a *Refusal and the body is nil.
func Fetch(ctx context.Context, client *http.Client, raw string) ([]byte, *Catalog, error) {
	addr, err := CheckURL(raw)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
	if err != nil {
		return nil, nil, errUnreachable
	}
	resp, err := client.Do(req)
	if errors.Is(err, registry.ErrNotPublic) {
		return nil, nil, refuse("That address is private. A catalog must be on a public one.")
	}
	if err != nil {
		return nil, nil, errUnreachable
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
			return nil, nil, refuse("There is no file at that address.")
		}
		return nil, nil, refuse("That address answered with an error (%d).", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxSize+1))
	if err != nil {
		return nil, nil, errUnreachable
	}
	if len(body) > MaxSize {
		return nil, nil, refuse("The catalog is larger than %d KB.", MaxSize>>10)
	}
	c, err := Parse(body)
	if err != nil {
		return nil, nil, err
	}
	return body, c, nil
}
