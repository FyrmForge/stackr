package store_test

import (
	"testing"

	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

// A row that is not there is a zero value: an empty revision id that is not
// nil would break the foreign key of a row made from it.
func TestMissingRowIsZero(t *testing.T) {
	s := servicetest.Store(t)
	m, err := s.OperatedInstances.GetByTile(t.Context(), "none")
	if err == nil {
		t.Fatal("found a row")
	}
	if m.OperatorRevisionID != nil {
		t.Errorf("revision id %q, want nil", *m.OperatorRevisionID)
	}
}
