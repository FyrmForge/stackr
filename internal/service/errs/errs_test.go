package errs

import (
	"errors"
	"fmt"
	"testing"
)

func TestIs(t *testing.T) {
	wrap := func(err error) error { return fmt.Errorf("outer: %w", err) }
	tests := []struct {
		name   string
		err    error
		target error
		want   bool
	}{
		{"refused with reason is ErrRefused", wrap(Refusedf("key has no org")), ErrRefused, true},
		{"bare refused", wrap(ErrRefused), ErrRefused, true},
		{"refused is not not-found", Refusedf("x"), ErrNotFound, false},
		{"not found", wrap(ErrNotFound), ErrNotFound, true},
		{"busy", wrap(ErrBusy), ErrBusy, true},
		{"conflict is not refused", Conflictf("x"), ErrRefused, false},
	}
	for _, tt := range tests {
		if got := errors.Is(tt.err, tt.target); got != tt.want {
			t.Errorf("%s: errors.Is = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestAs(t *testing.T) {
	err := fmt.Errorf("saving tile: %w", Invalidf("replicas", "must be at least %d", 1))
	if v, ok := IsInvalid(err); !ok || v.Field != "replicas" || v.Error() != "replicas: must be at least 1" {
		t.Errorf("IsInvalid = %+v, %v", v, ok)
	}
	if _, ok := IsConflict(err); ok {
		t.Error("an Invalid read as a Conflict")
	}
	if v, ok := IsConflict(fmt.Errorf("x: %w", Conflictf("stack is config-managed"))); !ok ||
		v.Msg != "stack is config-managed" {
		t.Errorf("IsConflict = %+v, %v", v, ok)
	}
	if v, ok := IsUnset(fmt.Errorf("x: %w", Unset{Param: "db/password"})); !ok || v.Param != "db/password" {
		t.Errorf("IsUnset = %+v, %v", v, ok)
	}
	if v := (Invalid{Msg: "bad body"}); v.Error() != "bad body" {
		t.Errorf("Invalid without field = %q", v.Error())
	}
}

func TestInvalids(t *testing.T) {
	err := fmt.Errorf("save: %w", errors.Join(Invalidf("cpu", "a"), errors.New("x"), fmt.Errorf("w: %w", Invalidf("mem", "b"))))
	got := Invalids(err)
	if len(got) != 2 || got[0].Field != "cpu" || got[1].Field != "mem" {
		t.Errorf("Invalids = %+v, want cpu then mem", got)
	}
	if Invalids(nil) != nil {
		t.Error("Invalids(nil) not empty")
	}
}

// A forward auth ask reads as what it approves; the stored What is untouched.
func TestNeedsApprovalShowsForwardAuth(t *testing.T) {
	n := NeedsApproval{What: "elevated access: web fwdauth:auth.qa.test@172.30.133.12:80, web privileged"}
	want := "waiting: elevated access: web: forward auth, any path on 172.30.133.12:80 (auth.qa.test), web privileged; a server admin approves it on the stack"
	if n.Error() != want {
		t.Errorf("text = %q", n.Error())
	}
	n.Granted = true
	if got := n.Error(); got != "elevated access: web: forward auth, any path on 172.30.133.12:80 (auth.qa.test), web privileged; approved by you as a server admin, the job resumes" {
		t.Errorf("granted text = %q", got)
	}
	if n.What != "elevated access: web fwdauth:auth.qa.test@172.30.133.12:80, web privileged" {
		t.Error("What changed")
	}
}

func TestAskShown(t *testing.T) {
	if got := AskShown("elevated access: web fwdauth:auth.qa.test@172.30.133.12:80"); got != "elevated access: web: forward auth, any path on 172.30.133.12:80 (auth.qa.test)" {
		t.Errorf("shown = %q", got)
	}
	if got := AskShown("param app.token"); got != "param app.token" {
		t.Errorf("other text changed: %q", got)
	}
}

func TestAskShownHidesTheImageFingerprint(t *testing.T) {
	if got := AskShown("elevated access: mnt host:/srv:/srv:ro, mnt src:6ad7bac19ab3"); got != "elevated access: mnt host:/srv:/srv:ro" {
		t.Errorf("shown = %q", got)
	}
	if got := AskShown("elevated access: web src:6ad7bac19ab3"); got != "elevated access: web: a changed image or command" {
		t.Errorf("shown = %q", got)
	}
}
