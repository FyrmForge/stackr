package settings

import (
	"context"
	"encoding/json"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/robfig/cron/v3"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Leaf reads and writes the settings table: the flat knobs and the server
// rung of the cascade.
type Leaf struct {
	rows store.SettingStore
	boot map[string]string
}

// New takes the boot values from service.Config. Precedence, in this one
// place (DECIDE 15): a settings row wins, then a boot value, then the
// catalogue default.
func New(rows store.SettingStore, boot map[string]string) *Leaf {
	return &Leaf{rows: rows, boot: boot}
}

// Get returns a flat knob's effective value as text.
func (l *Leaf) Get(ctx context.Context, key string) (string, error) {
	k, ok := lookup(key)
	if !ok || k.Scopes != Flat {
		return "", unknown(key)
	}
	v, set, err := l.rows.Get(ctx, key)
	if err != nil || set {
		return v, err
	}
	if b, ok := l.boot[key]; ok {
		return b, nil
	}
	return k.Default, nil
}

// unknown is a key the catalogue has no flat knob for: a 400 that names it,
// never a 500. Internal bookkeeping rows (controller_logcap_version) answer
// this too, as they are not settings.
func unknown(key string) error { return errs.Invalidf("", "unknown setting %s", key) }

// Int is Get for an int knob.
func (l *Leaf) Int(ctx context.Context, key string) (int, error) {
	v, err := l.Get(ctx, key)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(v)
}

// Set writes a flat knob, refusing what does not parse (B24) and a read-only
// knob outright. The empty string removes the row, falling back to the boot
// value or default (an EmptyOff knob keeps it as empty).
func (l *Leaf) Set(ctx context.Context, key, raw string) error {
	if retired[key] {
		return nil
	}
	if err := Check(key, raw); err != nil {
		return err
	}
	if raw = strings.TrimSpace(raw); raw == "" {
		if k, _ := lookup(key); k.EmptyOff {
			return l.rows.Set(ctx, key, "")
		}
		return l.rows.Delete(ctx, key)
	}
	return l.rows.Set(ctx, key, raw)
}

// Check is everything Set refuses, without writing: a form with several
// knobs checks them all before saving any.
func Check(key, raw string) error {
	if retired[key] {
		return nil
	}
	k, ok := lookup(key)
	if !ok || k.Scopes != Flat {
		return unknown(key)
	}
	if k.ReadOnly {
		return invalid(k, "This comes from the installer and cannot be changed here.")
	}
	if raw = strings.TrimSpace(raw); raw == "" {
		return nil
	}
	if err := validate(k, raw); err != nil {
		if _, ok := errs.IsInvalid(err); ok {
			return err
		}
		return invalid(k, "%s", err.Error())
	}
	return nil
}

func validate(k Knob, raw string) error {
	if cronKnobs[k.Key] {
		if _, err := cron.ParseStandard(raw); err != nil {
			return invalid(k, "Not a cron schedule. Use five fields, like 0 3 * * * for 03:00 every day.")
		}
	}
	if k.Key == "panel_address" {
		if _, _, _, ok := ParsePanelAddress(raw); !ok {
			return invalid(k, "Use auto, self or an IP address.")
		}
	}
	if k.Key == "update_check" {
		if _, ok := UpdateCheckEvery(raw); !ok {
			return invalid(k, "Use off, 1h, 6h, daily or weekly.")
		}
	}
	if k.Key == "sites_through" && !slices.Contains(SitesThroughs, raw) {
		return invalid(k, "Use direct or proxy.")
	}
	if k.Key == "proxy_custom" {
		// ponytail: shape only; Caddy rejects a route it cannot load at the push.
		var rs []map[string]any
		if err := json.Unmarshal([]byte(raw), &rs); err != nil {
			return invalid(k, "Use a JSON array of Caddy route objects.\n%s", err)
		}
		if slices.ContainsFunc(rs, func(m map[string]any) bool { return m == nil }) {
			return invalid(k, "Use a JSON array of Caddy route objects, with no null in it.")
		}
	}
	switch k.Type {
	case TInt:
		v, err := strconv.Atoi(raw)
		if err != nil {
			return invalid(k, "Use a whole number, not %q.", raw)
		}
		if k.Key == "observe_max_memory" && v < 256 {
			return invalid(k, "Use 256 MB or more.")
		}
		return usable(k, v)
	case TFloat:
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return invalid(k, "Use a number, not %q.", raw)
		}
		return usable(k, v)
	case TBool:
		if _, err := strconv.ParseBool(raw); err != nil {
			return invalid(k, "Use true or false, not %q.", raw)
		}
	}
	return nil
}

// Defaults is the server rung of the cascade.
func (l *Leaf) Defaults(ctx context.Context) (Settings, error) {
	v, _, err := l.rows.Get(ctx, DefaultsKey)
	if err != nil {
		return Settings{}, err
	}
	return Parse(v)
}

// InternetNone is whether a tile with its own value tile ("" = inherit) has
// no internet under the server rung and the org, stack and env blobs given
// (in that order, the way the other cascade reads take them).
func (l *Leaf) InternetNone(ctx context.Context, tile string, blobs ...string) (bool, error) {
	d, err := l.Defaults(ctx)
	if err != nil {
		return false, err
	}
	levels := []Settings{d}
	for _, b := range blobs {
		s, err := Parse(b)
		if err != nil {
			return false, err
		}
		levels = append(levels, s)
	}
	return Resolve(levels...).InternetNone(tile), nil
}

// SetDefaults merges submitted values into the server rung.
func (l *Leaf) SetDefaults(ctx context.Context, vals map[string]string) error {
	cur, err := l.Defaults(ctx)
	if err != nil {
		return err
	}
	next, err := Merge(cur, vals, Server)
	if _, ok := errs.IsInvalid(err); err != nil && !ok {
		return errs.Invalidf("", "%s", err.Error())
	}
	if err != nil {
		return err
	}
	return l.rows.Set(ctx, DefaultsKey, next.JSON())
}

// MaskURL is scheme://host/… for a URL with a path or query: a webhook's
// path is often its token (alert_webhook_url).
func MaskURL(u string) string {
	p, err := url.Parse(u)
	if err != nil || p.Host == "" {
		return ""
	}
	m := p.Scheme + "://" + p.Host
	if (p.Path != "" && p.Path != "/") || p.RawQuery != "" {
		m += "/…"
	}
	return m
}
