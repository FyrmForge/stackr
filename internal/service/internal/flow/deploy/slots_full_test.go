package deploy

import "testing"

// The refusals name slices, never the engine's noun, and say why a kept slice
// still counts.
func TestSlotsFullWording(t *testing.T) {
	tests := []struct {
		name                    string
		limit, held, kept, adds int
		want                    string
	}{
		{"cache", 63, 20, 0, 50, "cache holds 63 slices at most, and this would make 70."},
		{"cache", 1, 0, 0, 2, "cache holds 1 slice at most, and this would make 2."},
		{"cache", 63, 63, 0, 1, "cache is full: it has 63 slices. Remove one first."},
		{"cache", 63, 63, 2, 1, "cache is full: it has 63 slices, 2 of them kept data that still holds its place. Remove one first."},
		{"cache", 1, 1, 1, 1, "cache is full: it has 1 slice, 1 of them kept data that still holds its place. Remove one first."},
	}
	for _, tc := range tests {
		err := slotsFull(tc.name, tc.limit, tc.held, tc.kept, tc.adds)
		if err == nil || err.Error() != tc.want {
			t.Errorf("slotsFull(%q, %d, %d, %d, %d) = %v, want %q", tc.name, tc.limit, tc.held, tc.kept, tc.adds, err, tc.want)
		}
	}
}
