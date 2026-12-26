package worker

import (
	"context"
	"os"
	"testing"
)

// A restart with the kernel still routing holds nothing; a boot without the
// rules holds. A replay that fails before the exits holds nothing either
// while the rules route.
func TestReplayStateHoldsOnlyWithoutRules(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s, _, _ := newMeshServer(t, dir, &pingFake{})
	if err := s.ApplyMesh(ctx, exitOnlySpec()); err != nil {
		t.Fatal(err)
	}
	s.Stop()

	s2, run, _ := newMeshServer(t, dir, &pingFake{})
	s2.cfg.Runner = ruleShow{run, suppressRule + tableRule, nil}
	if err := s2.replayState(ctx); err != nil {
		t.Fatal(err)
	}
	// the hold is the first write of a replay; a routed one starts with its
	// interface and chain work, and ends with the hold lifted
	if len(run.calls) > 1 && run.calls[1] == "iptables-restore -w 5 --noflush" || run.count(holdFlush) != 1 {
		t.Errorf("routed restart held or did not lift: %q", run.calls)
	}

	s3, run3, _ := newMeshServer(t, dir, &pingFake{})
	s3.cfg.Runner = ruleShow{run3, "0:\tfrom all lookup local\n", nil}
	if err := s3.replayState(ctx); err != nil {
		t.Fatal(err)
	}
	if len(run3.calls) < 2 || run3.calls[1] != "iptables-restore -w 5 --noflush" {
		t.Errorf("boot without rules did not hold: %q", run3.calls)
	}
	s3.Stop()
	s2.Stop()

	if err := os.WriteFile(s.statePath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	s4, run4, _ := newMeshServer(t, dir, &pingFake{})
	s4.cfg.Runner = ruleShow{run4, suppressRule + tableRule, nil}
	if err := s4.replayState(ctx); err == nil {
		t.Fatal("damaged state replayed")
	}
	if len(run4.calls) > 1 && run4.calls[1] == "iptables-restore -w 5 --noflush" {
		t.Errorf("failed replay with rules held: %q", run4.calls)
	}
}
