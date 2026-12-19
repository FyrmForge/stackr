package backup_test

import (
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

func TestMoveArchivePinProtectsDestinationLocation(t *testing.T) {
	t.Parallel()
	st := servicetest.Store(t)
	l := leaf(st)
	org := seedOrg(t, st)
	volume := seedVolume(t, st, org)
	spec := s3("archives", true)
	before, err := l.Create(ctx, nil, spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	changed := spec
	changed.Bucket = "other"
	dest, err := l.Update(ctx, before, changed, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.StartMove(ctx, volume, "move-one", before); err == nil {
		t.Fatal("move reserved the destination using its previous location")
	}
	run, err := l.StartMove(ctx, volume, "move-one", dest)
	if err != nil || !backup.MovePinned(run) || run.ObjectKey != "" {
		t.Fatalf("move reservation = %+v, error = %v", run, err)
	}
	if _, err := l.Update(ctx, dest, spec, nil); err == nil {
		t.Fatal("destination location changed while a move run was still uploading")
	}
	changed.AccessKey = "new-access"
	changed.SecretKey = "new-secret"
	if _, err := l.Update(ctx, dest, changed, nil); err != nil {
		t.Fatalf("rotate credentials for an unchanged location: %v", err)
	}
}
