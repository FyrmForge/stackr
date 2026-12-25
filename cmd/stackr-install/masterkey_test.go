package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/paneldb"
)

// Restoring an archive that carries another master key than the box runs on
// warns, and names the key that replaced it once the box has rotated.
func TestMasterKeyChangeWarnsOnOlderKey(t *testing.T) {
	data, stage := t.TempDir(), t.TempDir()
	put := func(dir, name, body string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put(data, installspec.KeyFile, "new\n")
	put(stage, installspec.KeyFile, "new\n")
	if w := masterKeyChange(data, stage, 0); w != "" {
		t.Errorf("same key warned: %q", w)
	}
	put(stage, installspec.KeyFile, "old\n")
	if w := masterKeyChange(data, stage, 0); !strings.Contains(w, "replaces the key this box was installed with") {
		t.Errorf("warning = %q", w)
	}
	put(data, "keys/master.gen", "3\n2026-10-20T10:00:00Z\n")
	want := "This backup uses an older master key; key 3 replaced it on 2026-10-20; restoring brings the old key back."
	if w := masterKeyChange(data, stage, 0); w != want {
		t.Errorf("warning = %q", w)
	}
	want = "This backup uses master key 2; key 3 replaced it on 2026-10-20; restoring brings key 2 back."
	if w := masterKeyChange(data, stage, 2); w != want {
		t.Errorf("stamped warning = %q", w)
	}
}

// The generation note follows the restored key: 1 is no note, 0 leaves it.
func TestWriteMasterGen(t *testing.T) {
	data := t.TempDir()
	p := filepath.Join(data, "keys/master.gen")
	if err := writeMasterGen(data, 2); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); !strings.HasPrefix(string(b), "2\n") {
		t.Errorf("gen 2 note = %q", b)
	}
	if err := writeMasterGen(data, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Error("an unstamped archive dropped the note")
	}
	if err := writeMasterGen(data, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); err == nil {
		t.Error("gen 1 kept a note")
	}
}

// A restore that died after it wrote master.key.next is run again: its journal
// of the same archive keeps the decision it recorded, so the rerun still
// rotates, even though the moves already put the archive's key in place.
func TestKeyDecisionCutAfterNextWritten(t *testing.T) {
	dir := t.TempDir()
	if err := beginRestore(dir, "20261126T101500"); err != nil {
		t.Fatal(err)
	}
	if err := recordKeyDecision(dir, "archive 10", true, true); err != nil {
		t.Fatal(err)
	}
	j, err := paneldb.ReadJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	replaced, rotate := keyDecision(j, "archive 10", false, false)
	if !replaced || !rotate {
		t.Errorf("rerun decided replaced %v, rotate %v; want both kept", replaced, rotate)
	}
}

// A rerun with other rotation flags keeps the first run's decision.
func TestKeyDecisionOtherFlagsKeepFirst(t *testing.T) {
	dir := t.TempDir()
	if err := beginRestore(dir, "20261126T101500"); err != nil {
		t.Fatal(err)
	}
	if err := recordKeyDecision(dir, "archive 10", true, false); err != nil {
		t.Fatal(err)
	}
	j, err := paneldb.ReadJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	replaced, rotate := keyDecision(j, "archive 10", true, true)
	if !replaced || rotate {
		t.Errorf("rerun decided replaced %v, rotate %v; want replaced true, rotate false", replaced, rotate)
	}
}

// Another archive is a new restore and decides fresh.
func TestKeyDecisionOtherArchiveDecidesFresh(t *testing.T) {
	dir := t.TempDir()
	if err := beginRestore(dir, "20261126T101500"); err != nil {
		t.Fatal(err)
	}
	if err := recordKeyDecision(dir, "archive 10", true, true); err != nil {
		t.Fatal(err)
	}
	j, err := paneldb.ReadJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	replaced, rotate := keyDecision(j, "archive 11", false, false)
	if replaced || rotate {
		t.Errorf("another archive kept the old decision: replaced %v, rotate %v", replaced, rotate)
	}
}

// A journal from before the decision was recorded decides fresh.
func TestKeyDecisionOldJournalDecidesFresh(t *testing.T) {
	dir := t.TempDir()
	if err := beginRestore(dir, "20261126T101500"); err != nil {
		t.Fatal(err)
	}
	j, err := paneldb.ReadJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	replaced, rotate := keyDecision(j, "archive 10", true, false)
	if !replaced || rotate {
		t.Errorf("old journal: replaced %v, rotate %v; want this run's decision", replaced, rotate)
	}
}

// The journal holds the decision and the archive identity, never key material.
func TestRecordKeyDecisionHoldsNoKey(t *testing.T) {
	dir := t.TempDir()
	if err := beginRestore(dir, "20261126T101500"); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(dir, installspec.KeyFile), "0123456789abcdef\n")
	if err := recordKeyDecision(dir, "archive 10", true, true); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, paneldb.JournalName))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"key_decided":true`, `"key_replaced":true`, `"key_rotate":true`, `"archive":"archive 10"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("journal lacks %s", want)
		}
	}
	if strings.Contains(string(b), "0123456789abcdef") {
		t.Error("the journal holds key material")
	}
}

// After the journal was cleared and the marker is there, the restore already
// passed its moves: a next key it kept stays.
func TestSettleNextKeyKeepsKeyAfterMarker(t *testing.T) {
	dir := t.TempDir()
	put(t, filepath.Join(dir, installspec.KeyNextFile), "kept\n")
	put(t, filepath.Join(dir, installspec.RestoredMarker), "1\n\n")
	if err := settleNextKey(dir, false, false); err != nil {
		t.Fatal(err)
	}
	if got := get(filepath.Join(dir, installspec.KeyNextFile)); got != "kept\n" {
		t.Error("the next key kept past the marker was dropped")
	}
}

// Without a marker a restore drops a stale next key; with a rotation it writes
// a fresh one.
func TestSettleNextKeyRotates(t *testing.T) {
	dir := t.TempDir()
	next := filepath.Join(dir, installspec.KeyNextFile)
	put(t, next, "stale\n")
	if err := settleNextKey(dir, false, false); err != nil {
		t.Fatal(err)
	}
	if exists(next) {
		t.Error("a stale next key was kept without a rotation")
	}
	put(t, next, "stale\n")
	if err := settleNextKey(dir, true, true); err != nil {
		t.Fatal(err)
	}
	if got := get(next); got == "" || got == "stale\n" {
		t.Error("a rotation did not write a fresh next key")
	}
}

// A key that cannot be read is an error, a box with no key yet is not.
func TestMasterKeyReadable(t *testing.T) {
	dir, stage := t.TempDir(), t.TempDir()
	put(t, filepath.Join(stage, installspec.KeyFile), "new\n")
	if err := masterKeyReadable(dir, stage); err != nil {
		t.Errorf("no box key yet: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "keys"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, installspec.KeyFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := masterKeyReadable(dir, stage); err == nil {
		t.Error("an unreadable box key was taken as no change")
	}
}
