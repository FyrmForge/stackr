package operated

import (
	"fmt"
	"strings"
	"testing"
)

func TestParseObserved(t *testing.T) {
	got, ok := parseObserved("keys=12\nused_mb=1.5\nlag_1=-3\n")
	if !ok || fmt.Sprint(got) != "[{keys 12} {used_mb 1.5} {lag_1 -3}]" {
		t.Fatalf("parsed %v %v", got, ok)
	}
	for _, bad := range []string{
		"", "\n", "keys=12\n\nx=1", "Keys=1", "keys = 1", "keys=", "keys=1e9", "keys=NaN", "keys=1 ", "keys=1\r\n",
		strings.Repeat("a", 41) + "=1", strings.Repeat("a=1\n", 21), "keys=1\nsecret=abc",
	} {
		if got, ok := parseObserved(bad); ok {
			t.Errorf("%q parsed as %v", bad, got)
		}
	}
}
