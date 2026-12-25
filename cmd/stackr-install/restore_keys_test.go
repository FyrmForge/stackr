package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/paneldb"
)

// A restore cut after its key decision is recorded keeps that decision when it
// runs again, and the next key it settles is written. Runs restore() end to
// end with a fake docker; the preflight seam skips root and Docker checks.
func TestRestoreKeepsKeyDecisionAndSettlesNextKey(t *testing.T) {
	ctx := context.Background()
	k := newKey(t)
	data := t.TempDir()
	in := panelIn(false)
	in.DataDir = data
	if err := installspec.Save(in); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(data, "keys"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, installspec.KeyFile), []byte("box\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	arch := filepath.Join(t.TempDir(), "panel.tar.gz.age")
	good := map[string]string{"stackr.db": "db", "keys/master.key": "k\n", "VERSION": "v0.1.0\n", "RECOVERY": "3\n", "MASTERGEN": "2\n", "INSTALLID": "b1195bbc\n"}
	if err := os.WriteFile(arch, archive(t, k, good).Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(recoveryKeyEnv, k.String())
	t.Setenv("STACKR_DATA_DIR", data)
	fakeDockerBin(t, "exit 0\n")
	oldPre := restorePreflight
	restorePreflight = func(context.Context, runner) error { return nil }
	t.Cleanup(func() { restorePreflight, restoreCrash = oldPre, nil })
	args := []string{"--image", "stackr:test", arch}

	restoreCrash = func(step string) error {
		if step == "installed" {
			return errors.New("cut")
		}
		return nil
	}
	if err := restore(ctx, args, io.Discard); err == nil {
		t.Fatal("the cut restore did not stop")
	}
	j, err := paneldb.ReadJournal(data)
	if err != nil {
		t.Fatal(err)
	}
	if !j.KeyDecided || !j.KeyReplaced || !j.KeyRotate {
		t.Fatalf("the key decision was not recorded: %+v", j)
	}

	restoreCrash = nil
	if err := restore(ctx, args, io.Discard); err != nil {
		t.Fatalf("the repeated restore: %v", err)
	}
	if _, err := os.Stat(filepath.Join(data, installspec.KeyNextFile)); err != nil {
		t.Errorf("the rotation was not settled: %v", err)
	}
}
