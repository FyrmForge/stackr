package settings

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/FyrmForge/stackr/internal/service/errs"
)

// Settings is one level's overrides. nil = inherit; a pointer is what lets
// an explicit 0 survive the cascade and the JSON round trip.
type Settings struct {
	CPULimit        *float64 `json:"cpu_limit,omitempty"`
	MemLimitMB      *int     `json:"mem_limit_mb,omitempty"`
	Protect         *bool    `json:"protect,omitempty"`
	ProtectUser     *string  `json:"protect_user,omitempty"`
	ProtectPassword *string  `json:"protect_password,omitempty"`
	Internet        *string  `json:"internet,omitempty"` // open or none
}

// The two values of internet. A tile row or a rung that sets nothing holds
// "", which reads as open.
const (
	InternetOpen = "open"
	InternetNone = "none"
)

// Resolved is the cascaded result, every field concrete.
type Resolved struct {
	CPULimit        float64
	MemLimitMB      int
	Protect         bool
	ProtectUser     string
	ProtectPassword string
	Internet        string // "" = open
}

// noneOn turns "internet: none" on. It is off until the feature is
// rebuilt: every cut-off decision goes through Resolved.InternetNone, and the
// inputs refuse the value (NoneRefused). Only tests of the dormant code set it.
var noneOn atomic.Bool

// NoneOn reports the switch; SetNoneOn is for tests.
func NoneOn() bool { return noneOn.Load() }

// SetNoneOn flips the switch. Production never calls it.
func SetNoneOn(on bool) { noneOn.Store(on) }

// NoneOff is the refusal text for "none" while the switch is off.
const NoneOff = "internet: none is not available yet"

// NoneRefused is whether v is "none" while it is switched off.
func NoneRefused(v string) bool { return v == InternetNone && !NoneOn() }

// InternetNone is whether a tile whose own value is tile (the fifth rung,
// "" = inherit) is cut off from the internet under these levels. Always false
// while the switch is off: a stored "none" resolves as open.
func (r Resolved) InternetNone(tile string) bool {
	if !NoneOn() {
		return false
	}
	if tile != "" {
		return tile == InternetNone
	}
	return r.Internet == InternetNone
}

// Parse decodes a stored blob. Empty is no overrides; a corrupt blob is an
// error, never "sets nothing" (for Protect that would publish a URL).
func Parse(blob string) (Settings, error) {
	var s Settings
	if strings.TrimSpace(blob) == "" {
		return s, nil
	}
	if err := json.Unmarshal([]byte(blob), &s); err != nil {
		return s, fmt.Errorf("settings: %w", err)
	}
	return s, nil
}

func (s Settings) JSON() string {
	b, _ := json.Marshal(s)
	return string(b)
}

// capped is a lower rung's limit under its parent's: a parent with a limit
// is a ceiling, so a child may lower it but neither raise it nor lift it
// with 0 (unlimited). A parent of 0 is no ceiling.
func capped(child, parent float64) float64 {
	if parent > 0 && (child == 0 || child > parent) {
		return parent
	}
	return child
}

// Resolve applies the levels in order (server, org, stack, env); a later
// level wins where set, unset falls through to the catalogue default.
func Resolve(levels ...Settings) Resolved {
	var r Resolved // every cascade default is the zero value
	for _, s := range levels {
		if s.CPULimit != nil {
			r.CPULimit = capped(*s.CPULimit, r.CPULimit)
		}
		if s.MemLimitMB != nil {
			r.MemLimitMB = int(capped(float64(*s.MemLimitMB), float64(r.MemLimitMB)))
		}
		if s.Protect != nil {
			r.Protect = *s.Protect
		}
		if s.Internet != nil && *s.Internet != "" {
			r.Internet = *s.Internet
		}
		// One unit: a user from one level must never pair with a password
		// from another, or nobody can log in.
		if s.ProtectUser != nil || s.ProtectPassword != nil {
			r.ProtectUser, r.ProtectPassword = deref(s.ProtectUser), deref(s.ProtectPassword)
		}
	}
	return r
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// EffectiveLimits folds a tile's own limits (the fifth rung) over the
// resolved ones; a tile's zero means inherit, and it cannot exceed them.
func (r Resolved) EffectiveLimits(cpu float64, memMB int) (float64, int) {
	cpu = capped(cpu, r.CPULimit)
	memMB = int(capped(float64(memMB), float64(r.MemLimitMB)))
	return cpu, memMB
}

// Set applies one submitted value to one field: the only string → field
// door. B24: a value that does not parse is refused, never read as unset.
// The empty string clears to inherit.
func Set(s *Settings, key, raw string) error {
	k, ok := lookup(key)
	if !ok || k.Scopes&Flat != 0 {
		return fmt.Errorf("no setting named %q", key)
	}
	raw = strings.TrimSpace(raw)
	var err error
	switch key {
	case "cpu_limit":
		s.CPULimit, err = parseNum(k, raw, parseFloat)
	case "mem_limit_mb":
		s.MemLimitMB, err = parseNum(k, raw, strconv.Atoi)
	case "protect":
		s.Protect, err = parseOpt(k, raw, strconv.ParseBool)
	case "protect_user":
		s.ProtectUser = str(raw)
	case "protect_password":
		s.ProtectPassword = str(raw)
	case "internet":
		if NoneRefused(raw) {
			return invalid(k, NoneOff)
		}
		if raw != "" && raw != InternetOpen && raw != InternetNone {
			return invalid(k, "Use open or none.")
		}
		s.Internet = str(raw)
	}
	return err
}

func parseFloat(s string) (float64, error) { return strconv.ParseFloat(s, 64) }

func str(raw string) *string {
	if raw == "" {
		return nil
	}
	return &raw
}

// parseOpt parses raw into a level's value: nil for empty (inherit), an
// error when it does not parse.
func parseOpt[T any](k Knob, raw string, parse func(string) (T, error)) (*T, error) {
	if raw == "" {
		return nil, nil
	}
	v, err := parse(raw)
	if err != nil {
		return nil, invalid(k, "Use %s, not %q.", typeWords[k.Type], raw)
	}
	return &v, nil
}

var typeWords = map[Type]string{TInt: "a whole number", TFloat: "a number", TBool: "true or false", TStr: "text"}

// invalid is a knob's refusal: Field is its key, for the form to put the
// message under, and the message names its label, never the key.
func invalid(k Knob, format string, a ...any) error {
	return errs.Invalid{Field: k.Key, Label: k.Label, Msg: fmt.Sprintf(format, a...)}
}

// parseNum is parseOpt plus the usable check, for the numeric knobs.
func parseNum[T int | float64](k Knob, raw string, parse func(string) (T, error)) (*T, error) {
	v, err := parseOpt(k, raw, parse)
	if err != nil || v == nil {
		return v, err
	}
	if err := usable(k, *v); err != nil {
		return nil, err
	}
	return v, nil
}

// usable refuses a negative number, and zero where the knob has no
// meaningful zero.
func usable[T int | float64](k Knob, v T) error {
	switch {
	case v < 0 && k.AllowZero:
		return invalid(k, "Use 0 or more.")
	case v < 1 && k.Type == TInt && !k.AllowZero:
		return invalid(k, "Use 1 or more.")
	case v <= 0 && !k.AllowZero:
		return invalid(k, "Use a number above 0.")
	}
	return nil
}

// Merge folds submitted values into a level. Keys not submitted are left
// alone; all-or-nothing, so a refused save never half-applies.
func Merge(s Settings, vals map[string]string, at Scope) (Settings, error) {
	out := s
	for _, k := range Catalogue {
		raw, ok := vals[k.Key]
		if !ok {
			continue
		}
		if k.Scopes&at == 0 {
			return s, invalid(k, "This cannot be set on a %s.", at)
		}
		if err := Set(&out, k.Key, raw); err != nil {
			return s, err
		}
	}
	for key := range vals {
		if _, ok := lookup(key); !ok {
			return s, fmt.Errorf("no setting named %q", key)
		}
	}
	if err := out.Check(); err != nil {
		return s, err
	}
	return out, nil
}

// CheckInternet refuses a value other than open, none or empty: the rung
// writes that take a raw blob go through it.
func (s Settings) CheckInternet() error {
	if s.Internet != nil && NoneRefused(*s.Internet) {
		return errs.Invalid{Field: "internet", Label: "Internet access", Msg: NoneOff}
	}
	if v := s.Internet; v != nil && *v != "" && *v != InternetOpen && *v != InternetNone {
		return errs.Invalid{Field: "internet", Label: "Internet access", Msg: "Use open or none."}
	}
	return nil
}

// Check refuses half a basic-auth pair: Resolve takes the pair as one unit.
func (s Settings) Check() error {
	if err := s.CheckInternet(); err != nil {
		return err
	}
	user := s.ProtectUser != nil && *s.ProtectUser != ""
	pass := s.ProtectPassword != nil && *s.ProtectPassword != ""
	switch {
	case user == pass:
		return nil
	case user:
		return errors.New("protection needs a password as well as a user")
	default:
		return errors.New("protection needs a user as well as a password")
	}
}
