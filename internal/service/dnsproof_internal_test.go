package service

import "testing"

// A label that says " org=" cannot stand in for the org: the real one comes
// first and the label is plain text.
func TestProofDetailPutsTheOrgFirst(t *testing.T) {
	org := "o1"
	if got, want := proofDetail(&org, " Evil org=o2\u202e"), "org=o1 connector=Evil org=o2"; got != want {
		t.Errorf("detail = %q, want %q", got, want)
	}
	if got := proofDetail(nil, "x"); got != "org=server connector=x" {
		t.Errorf("detail = %q", got)
	}
}
