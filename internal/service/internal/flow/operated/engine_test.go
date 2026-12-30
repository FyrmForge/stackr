package operated

import (
	"slices"
	"testing"
)

func TestDescribe(t *testing.T) {
	// not an exact list: servicetest may register test engines in this binary
	got := Names()
	if !slices.IsSorted(got) || !slices.Contains(got, "postgres") || !slices.Contains(got, "s3") {
		t.Fatalf("Names = %v", got)
	}
	for _, want := range []Info{
		{
			Name: "postgres",
			Noun: "database",
			Features: Features{
				Replicas:   true,
				Pooler:     true,
				Settings:   true,
				Extensions: true,
				Monitoring: true,
			},
			Versioned: true,
			PITR:      true,
			Seed:      true,
			Branch:    true,
		},
		{
			Name:     "s3",
			Noun:     "bucket",
			Features: Features{Buckets: true},
		},
	} {
		if got, ok := Describe(want.Name); !ok || got != want {
			t.Errorf("Describe(%q) = %+v, %v; want %+v", want.Name, got, ok, want)
		}
	}
	if _, ok := Describe("nope"); ok {
		t.Error("Describe of an unknown engine reported ok")
	}
	if _, ok := Describe(Default); !ok {
		t.Errorf("Default %q is not registered", Default)
	}
	// the code behind every extra is still postgres or s3 code, so no other
	// engine may claim one
	for _, n := range Names() {
		if n == "postgres" || n == "s3" {
			continue
		}
		if got, _ := Describe(n); got != (Info{Name: n, Noun: got.Noun}) {
			t.Errorf("Describe(%q) claims an extra: %+v", n, got)
		}
	}
}
