// Package errs is the one error vocabulary the service layer speaks. The
// mapping to an HTTP status happens once, at the edge, in the middleware —
// never in a service and never in a handler. Nothing branches on a string.
//
//	ErrNotFound → 404  not yours, or not there; one answer on purpose, so a
//	                   probe cannot tell them apart
//	Refused     → 403  yours, but at the wrong level
//	Conflict    → 409  something else owns it; Msg says what
//	Invalid     → 400  the request is wrong; Field names which part
//	Unset       → 409  a param ref has no value yet (a job parks on it)
//	ErrBusy     → 503  this server cannot do that right now; retry
//
// It imports nothing but the standard library.
package errs

import (
	"errors"
	"fmt"
	"strings"
)

// Sentinels carry no detail: neither answer may explain itself.
var (
	ErrNotFound = errors.New("not found")
	ErrRefused  = errors.New("refused")
	ErrBusy     = errors.New("unavailable")
)

// Conflict is a refusal whose reason the user needs to act on. Msg is a whole
// sentence: both surfaces render it verbatim.
type Conflict struct{ Msg string }

func (e Conflict) Error() string {
	return e.Msg
}

// Refused is a refusal that may say why. Use bare ErrRefused whenever the
// reason would confirm something the caller should not know exists.
type Refused struct{ Msg string }

func (e Refused) Error() string {
	return e.Msg
}

// Is makes errors.Is(err, ErrRefused) true for a Refused as well.
func (e Refused) Is(target error) bool {
	return target == ErrRefused
}

// Invalid is a rejected input. Field is the request key the caller can fix,
// empty when the fault is the request as a whole.
// Label, when set, is how a person knows the field ("Retention (days)"):
// the message says it in place of Field.
// Line, when set, is the line of a list field (1-based, blanks not
// counted) the reason is about, so a form marks that row alone.
type Invalid struct {
	Field string
	Label string
	Msg   string
	Line  int
}

func (e Invalid) Error() string {
	switch {
	case e.Label != "":
		return e.Label + ": " + e.Msg
	case e.Field == "":
		return e.Msg
	}
	return e.Field + ": " + e.Msg
}

// Unset is a param ref with no value in any scope. A job that meets it waits
// on Param instead of failing. Via is the job of another tile that waits on
// it, when this job waits only because of that one ("" = it reads Param).
type Unset struct{ Param, Via string }

func (e Unset) Error() string {
	return "param " + e.Param + " is not set"
}

// NeedsApproval is a change that waits on a server admin: host access a
// stack has not been granted. A job that meets it parks with What instead of
// failing; approving the grant requeues it.
// Granted is set when the asking user is a server admin and the grant was
// made on the spot: the job still parks once, then resumes.
type NeedsApproval struct {
	Stack, What string
	Granted     bool
}

func (e NeedsApproval) Error() string {
	if e.Granted {
		return e.shown() + "; approved by you as a server admin, the job resumes"
	}
	return "waiting: " + e.shown() + "; a server admin approves it on the stack"
}

// shown is What as a person reads it (AskShown); What itself is the stored
// ask and never changes.
func (e NeedsApproval) shown() string { return AskShown(e.What) }

// AskShown is an approval ask ("elevated access: web fwdauth:h@1.2.3.4:80, ...")
// as a person reads it: a forward auth item says what it approves, and the
// image fingerprint ("web src:6ad7bac19ab3") is dropped when the tile has
// another item, else it says the image or command changed. Any other text
// comes back as it is. The stored ask keeps every line.
func AskShown(what string) string {
	pre, rest, ok := strings.Cut(what, ": ")
	if !ok || !strings.Contains(rest, " fwdauth:") && !strings.Contains(rest, " src:") {
		return what
	}
	items := strings.Split(rest, ", ")
	slugs := map[string]int{}
	for _, it := range items {
		if slug, _, ok := strings.Cut(it, " "); ok {
			slugs[slug]++
		}
	}
	out := items[:0:0]
	for _, it := range items {
		if slug, perm, ok := strings.Cut(it, " fwdauth:"); ok {
			host, addr, _ := strings.Cut(perm, "@")
			it = slug + ": forward auth, any path on " + addr + " (" + host + ")"
		} else if slug, _, ok := strings.Cut(it, " src:"); ok {
			if slugs[slug] > 1 {
				continue
			}
			it = slug + ": a changed image or command"
		}
		out = append(out, it)
	}
	return pre + ": " + strings.Join(out, ", ")
}

func Refusedf(format string, a ...any) error {
	return Refused{Msg: fmt.Sprintf(format, a...)}
}

func Conflictf(format string, a ...any) error {
	return Conflict{Msg: fmt.Sprintf(format, a...)}
}

func Invalidf(field, format string, a ...any) error {
	return Invalid{Field: field, Msg: fmt.Sprintf(format, a...)}
}

// IsInvalid, IsConflict, IsUnset and IsNeedsApproval unwrap through wrapping.
func IsInvalid(err error) (Invalid, bool) {
	var v Invalid
	return v, errors.As(err, &v)
}

// Invalids is every Invalid in err, through wrapping and errors.Join, in
// order: a save refused on several fields says all of them at once.
func Invalids(err error) []Invalid {
	var out []Invalid
	var walk func(error)
	walk = func(e error) {
		if v, ok := e.(Invalid); ok {
			out = append(out, v)
			return
		}
		switch x := e.(type) {
		case interface{ Unwrap() []error }:
			for _, c := range x.Unwrap() {
				walk(c)
			}
		case interface{ Unwrap() error }:
			walk(x.Unwrap())
		}
	}
	walk(err)
	return out
}

// TooLarge is an upload past what this server takes (413).
type TooLarge struct{ Msg string }

func (e TooLarge) Error() string { return e.Msg }

func IsTooLarge(err error) (TooLarge, bool) {
	var v TooLarge
	return v, errors.As(err, &v)
}

func IsConflict(err error) (Conflict, bool) {
	var v Conflict
	return v, errors.As(err, &v)
}

func IsUnset(err error) (Unset, bool) {
	var v Unset
	return v, errors.As(err, &v)
}

func IsNeedsApproval(err error) (NeedsApproval, bool) {
	var v NeedsApproval
	return v, errors.As(err, &v)
}
