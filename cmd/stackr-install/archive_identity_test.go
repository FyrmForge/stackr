package main

import (
	"testing"

	"github.com/FyrmForge/stackr/internal/paneldb"
)

// The same archive from S3 and from a local copy keeps the first decision:
// a local copy has no S3 key, so only the size is compared. Another size decides fresh.
func TestKeyDecisionLocalCopyOfAnS3Archive(t *testing.T) {
	s3 := markerBody(42, "bucket/stackr/_panel/i1/manual/a.age")
	j := paneldb.Journal{KeyDecided: true, KeyReplaced: true, KeyRotate: true, Archive: s3}
	if r, rot := keyDecision(j, markerBody(42, "/x/a.age"), false, false); !r || !rot {
		t.Errorf("local copy dropped the decision: %v %v", r, rot)
	}
	j.Archive = markerBody(42, "/x/a.age")
	if r, rot := keyDecision(j, s3, false, false); !r || !rot {
		t.Errorf("S3 run dropped the local decision: %v %v", r, rot)
	}
	if r, rot := keyDecision(j, markerBody(43, "/x/a.age"), false, false); r || rot {
		t.Errorf("another size kept the journal's decision: %v %v", r, rot)
	}
}
