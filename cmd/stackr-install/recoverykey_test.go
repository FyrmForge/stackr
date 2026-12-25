package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/FyrmForge/stackr/internal/installspec"
)

// The install makes the recovery key pair once. The private half waits in
// keys/recovery.pending (mode 600) until the panel confirms it; the public
// half and generation 1 go to keys/recovery.pub. Every run until then hands
// back the same private half, and the panel's confirm ends the wait.
func TestRecoveryKeyMadeOnce(t *testing.T) {
	dir := t.TempDir()
	r := runner{out: io.Discard}
	key, err := r.recoveryKey(dir)
	if err != nil || !strings.HasPrefix(key, "AGE-SECRET-KEY-") {
		t.Fatalf("first run: private half made %v, err %v", key != "", err)
	}
	pub, gen, err := installspec.LoadRecovery(dir)
	if err != nil || pub == "" || gen != 1 {
		t.Fatalf("recovery.pub: gen %d, %v", gen, err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, installspec.RecoveryPubFile))
	if strings.Contains(string(b), key) {
		t.Error("the private half was written to recovery.pub")
	}
	p := filepath.Join(dir, installspec.RecoveryPendingFile)
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatalf("no pending file: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("pending file mode %v, want 0600", fi.Mode().Perm())
	}
	if pi, err := os.Stat(filepath.Join(dir, installspec.RecoveryPubFile)); err != nil || pi.Mode().Perm() != 0o600 {
		t.Errorf("recovery.pub mode, want 0600: %v", err)
	}
	if pb, _ := os.ReadFile(p); strings.TrimSpace(string(pb)) != key {
		t.Error("the pending file does not hold the returned private half")
	}
	if again, err := r.recoveryKey(dir); err != nil || again != key {
		t.Errorf("re-run: same private half %v, err %v", again == key, err)
	}
	// the panel's "I saved it" removes the pending file: then a re-run makes nothing
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if again, err := r.recoveryKey(dir); err != nil || again != "" {
		t.Errorf("after confirm: key returned %v, err %v", again != "", err)
	}
}

// A first install cut after the private half was written, before the public
// half, runs again with the same private half, and the public half fits it.
func TestRecoveryKeyCutFirstInstall(t *testing.T) {
	dir := t.TempDir()
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	if err := installspec.WriteKeyFile(filepath.Join(dir, installspec.RecoveryPendingFile), []byte(id.String()+"\n")); err != nil {
		t.Fatal(err)
	}
	key, err := runner{out: io.Discard}.recoveryKey(dir)
	if err != nil || key != id.String() {
		t.Fatalf("second run: same private half %v, err %v", key == id.String(), err)
	}
	pub, gen, err := installspec.LoadRecovery(dir)
	if err != nil || pub != id.Recipient().String() || gen != 1 {
		t.Errorf("recovery.pub does not fit the pending key: gen %d, %v", gen, err)
	}
}

// A dry run reads no key file: a damaged public half is not looked at.
func TestRecoveryKeyDryRunReadsNothing(t *testing.T) {
	dir := t.TempDir()
	put(t, filepath.Join(dir, installspec.RecoveryPubFile), "not a key\n")
	if _, err := (runner{out: io.Discard, dry: true}).recoveryKey(dir); err != nil {
		t.Errorf("dry run read the key file: %v", err)
	}
}

// A pending file that cannot be read is an error only while the box has no
// public half. With one, it is ignored, as the panel ignores it, and the file
// stays where it is.
func TestRecoveryKeyUnreadablePending(t *testing.T) {
	r := runner{out: io.Discard}
	p := func(dir string) string { return filepath.Join(dir, installspec.RecoveryPendingFile) }
	swapForDir := func(dir string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p(dir)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(p(dir)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if err := os.Mkdir(p(dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	withPub := t.TempDir()
	if _, err := r.recoveryKey(withPub); err != nil {
		t.Fatal(err)
	}
	swapForDir(withPub)
	if key, err := r.recoveryKey(withPub); err != nil || key != "" {
		t.Errorf("box with a public half: key returned %v, err %v", key != "", err)
	}
	if fi, err := os.Stat(p(withPub)); err != nil || !fi.IsDir() {
		t.Error("the unreadable pending file was touched")
	}

	noPub := t.TempDir()
	swapForDir(noPub)
	if _, err := r.recoveryKey(noPub); err == nil {
		t.Error("an unreadable pending file was taken as no key")
	}
	if fi, err := os.Stat(p(noPub)); err != nil || !fi.IsDir() {
		t.Error("the unreadable pending file was overwritten")
	}
}

// A pending key that does not fit recovery.pub is not unsaved on a box that
// has a public half (a panel cut in a rotation leaves one): nothing is
// returned, no error, and the file is left alone.
func TestRecoveryKeyPendingNotFittingIsIgnored(t *testing.T) {
	dir := t.TempDir()
	r := runner{out: io.Discard}
	if _, err := r.recoveryKey(dir); err != nil {
		t.Fatal(err)
	}
	other, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, installspec.RecoveryPendingFile)
	if err := installspec.WriteKeyFile(p, []byte(other.String()+"\n")); err != nil {
		t.Fatal(err)
	}
	if key, err := r.recoveryKey(dir); err != nil || key != "" {
		t.Errorf("mismatched pending key: returned %v, err %v", key != "", err)
	}
	if pb, _ := os.ReadFile(p); strings.TrimSpace(string(pb)) != other.String() {
		t.Error("the mismatched pending file was changed")
	}
}

// A garbage pending file is no key: with a public half it is ignored, without
// one it is replaced by a new pair that fits the public half.
func TestRecoveryKeyGarbagePending(t *testing.T) {
	r := runner{out: io.Discard}
	p := func(dir string) string { return filepath.Join(dir, installspec.RecoveryPendingFile) }

	withPub := t.TempDir()
	if _, err := r.recoveryKey(withPub); err != nil {
		t.Fatal(err)
	}
	put(t, p(withPub), "not a key\n")
	if key, err := r.recoveryKey(withPub); err != nil || key != "" {
		t.Errorf("garbage with a public half: returned %v, err %v", key != "", err)
	}

	noPub := t.TempDir()
	put(t, p(noPub), "not a key\n")
	key, err := r.recoveryKey(noPub)
	if err != nil || !strings.HasPrefix(key, "AGE-SECRET-KEY-") {
		t.Fatalf("garbage without a public half: new pair %v, err %v", key != "", err)
	}
	if pb, _ := os.ReadFile(p(noPub)); strings.TrimSpace(string(pb)) != key {
		t.Error("the garbage pending file was not replaced by the new pair")
	}
	pub, gen, err := installspec.LoadRecovery(noPub)
	if err != nil || gen != 1 {
		t.Fatalf("recovery.pub: gen %d, %v", gen, err)
	}
	id, err := age.ParseX25519Identity(key)
	if err != nil || id.Recipient().String() != pub {
		t.Error("the new pending key does not fit recovery.pub")
	}
}

// The private half stays on the box until the panel confirms it, even when
// nothing printed it: a run that lost its output can run again.
func TestRecoveryKeyKeptUntilConfirmed(t *testing.T) {
	dir := t.TempDir()
	r := runner{out: io.Discard}
	key, err := r.recoveryKey(dir)
	if err != nil || key == "" {
		t.Fatalf("first run: %v", err)
	}
	// the output is lost: nothing prints the key, the run is over
	if again, err := r.recoveryKey(dir); err != nil || again != key {
		t.Errorf("the unsaved key was not kept: same %v, err %v", again == key, err)
	}
}

// A run whose output fails still leaves the pending private half on the box
// and hands the same one back on the next run.
func TestRecoveryKeyOutputFails(t *testing.T) {
	dir := t.TempDir()
	r := runner{out: brokenWriter{}}
	key, err := r.recoveryKey(dir)
	if err != nil || !strings.HasPrefix(key, "AGE-SECRET-KEY-") {
		t.Fatalf("first run: private half made %v, err %v", key != "", err)
	}
	pb, err := os.ReadFile(filepath.Join(dir, installspec.RecoveryPendingFile))
	if err != nil || strings.TrimSpace(string(pb)) != key {
		t.Fatalf("the pending file does not hold the key after a failed output: %v", err)
	}
	if again, err := (runner{out: io.Discard}).recoveryKey(dir); err != nil || again != key {
		t.Errorf("re-run: same private half %v, err %v", again == key, err)
	}
}

// brokenWriter is an output that refuses every write.
type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("output closed") }

// Only a first install (fresh or no panel yet) shows the unsaved key. Any
// other run says it waits in the panel and shows nothing.
func TestUnsavedShown(t *testing.T) {
	if shown, waiting := unsavedShown("AGE-SECRET-KEY-X", true); shown != "AGE-SECRET-KEY-X" || waiting {
		t.Errorf("first install: shown %v, waiting %v", shown != "", waiting)
	}
	if shown, waiting := unsavedShown("AGE-SECRET-KEY-X", false); shown != "" || !waiting {
		t.Errorf("box with a panel: shown %v, waiting %v", shown != "", waiting)
	}
	if shown, waiting := unsavedShown("", false); shown != "" || waiting {
		t.Errorf("nothing unsaved: shown %v, waiting %v", shown != "", waiting)
	}
}
