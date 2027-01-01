package service_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/service"
)

func TestImportedSliceWordsAndLogin(t *testing.T) {
	ctx := context.Background()
	r := newKVRig(t)
	sl, err := r.env.Store.Provisions.ListByInstance(ctx, r.m.ID)
	r.must(err)
	id := sl[0].TileID

	w, err := r.o.SliceWords(ctx, id)
	r.must(err)
	if w.Noun != "database 1" || w.Confirm != "" || len(w.Logins) != 1 {
		t.Fatalf("words = %+v", w)
	}
	nouns, err := r.o.InstanceNouns(ctx, r.inst.ID)
	r.must(err)
	if nouns[sl[0].DBName] != "database 1" {
		t.Errorf("nouns = %v", nouns)
	}

	admin := &service.Principal{
		User:   service.User{ID: "u-admin"},
		Access: authz.User{ID: "u-admin", Active: true, Admin: true},
	}
	if _, err := r.o.SliceCreds(ctx, admin, id); err == nil || err.Error() != "cut has no login of its own. Connect an app to it instead." {
		t.Errorf("slice creds = %v", err)
	}
}

// observe changes nothing: it does not wait for the instance lock and leaves
// the running action's id alone.
func TestImportedObserveDoesNotWait(t *testing.T) {
	ctx := context.Background()
	r := newKVRig(t)
	r.kv.Stats = "keys=3\n"
	r.must(r.env.Store.OperatedInstances.SetActionExec(ctx, r.m.ID, "other-exec"))
	mu := r.o.InstanceLock(r.m.ID)
	mu.Lock()
	defer mu.Unlock()

	got := make(chan []service.Observed, 1)
	go func() {
		v, _, err := r.o.Observe(ctx, r.inst.ID)
		if err != nil {
			t.Error(err)
		}
		got <- v
	}()
	select {
	case v := <-got:
		if len(v) != 1 || v[0].Name != "keys" || v[0].Value != "3" {
			t.Errorf("observed %v", v)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("observe waited for the instance lock")
	}
	m, err := r.env.Store.OperatedInstances.Get(ctx, r.m.ID)
	r.must(err)
	if m.ActionExec != "other-exec" {
		t.Errorf("action_exec = %q", m.ActionExec)
	}
}

// The backup taken before a drop does not restore once the slice is gone.
func TestImportedDroppedSliceBackupIsRefused(t *testing.T) {
	ctx := context.Background()
	r := newKVRig(t)
	ps, err := r.env.Store.Provisions.ListByInstance(ctx, r.m.ID)
	r.must(err)
	_, err = r.o.SetSliceOnRemove(ctx, ps[0].TileID, "drop")
	r.must(err)
	consumers, err := r.o.Bindings(ctx, ps[0].TileID)
	r.must(err)
	_, _, err = r.o.UpdateTile(ctx, consumers[0].ConsumerID, func(x *service.Tile) error { x.EnvJSON = `{}`; return nil })
	r.must(err)
	j, err := r.o.DeleteTile(ctx, ps[0].TileID)
	r.must(err)
	deployed(t, r.o, j)

	runs, err := r.o.BackupRuns(ctx, r.vol.ID)
	r.must(err)
	if len(runs) != 1 {
		t.Fatalf("runs %+v", runs)
	}
	_, err = r.o.RestoreBackup(ctx, nil, runs[0].ID, r.vol.ID, r.vol.ID)
	want := ps[0].DBName + " was in this backup and is gone or has moved, so its data would land in the wrong place. Nothing was restored."
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("restore = %v", err)
	}
	t.Log(err.Error())
}
