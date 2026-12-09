package service_test

import (
	"context"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
)

// The manage's context ends at twice the proof's time and the request's
// cancel never reaches it; the one the request keeps has no end, so ending
// the work leaves the error page something to render on.
func TestDetachedProofContexts(t *testing.T) {
	t.Parallel()
	parent, stop := context.WithTimeout(context.Background(), 30*time.Second)
	rest, work, cancel := service.DetachedProof(parent)
	stop()
	if rest.Err() != nil || work.Err() != nil {
		t.Fatal("the request's end reached the manage")
	}
	if _, ok := rest.Deadline(); ok {
		t.Error("the request's context has a deadline")
	}
	dl, ok := work.Deadline()
	if !ok || time.Until(dl) < service.ProofTimeout || time.Until(dl) > 2*service.ProofTimeout {
		t.Errorf("the manage's deadline is %v away", time.Until(dl))
	}
	cancel()
	if rest.Err() != nil {
		t.Error("ending the work ended the request's context")
	}
}
