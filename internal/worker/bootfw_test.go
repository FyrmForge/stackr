package worker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSaveChainsKeepsRestAndIsPrivate(t *testing.T) {
	dir := t.TempDir()
	old, _ := json.Marshal(State{Routes: [][]string{{"route", "add"}}, Chains: "old"})
	if err := os.WriteFile(filepath.Join(dir, StateFile), old, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveChains(dir, "*filter\nCOMMIT\n"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, StateFile))
	if err != nil {
		t.Fatal(err)
	}
	var st State
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	if st.Chains != "*filter\nCOMMIT\n" || len(st.Routes) != 1 {
		t.Fatalf("state = %+v", st)
	}
	if fi, _ := os.Stat(filepath.Join(dir, StateFile)); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", fi.Mode().Perm())
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 2 { // applied.json and closed.txt
		t.Fatalf("temp file left behind: %v", ents)
	}
}

func TestFilterSection(t *testing.T) {
	got, found, err := FilterSection("*nat\n:X - [0:0]\n-A X -j DNAT --to-destination 1.2.3.4\nCOMMIT\n*filter\n:STACKR-FWD - [0:0]\n-A STACKR-FWD -j RETURN\nCOMMIT\n")
	if err != nil || !found {
		t.Fatal(found, err)
	}
	if want := "*filter\n:STACKR-FWD - [0:0]\n-A STACKR-FWD -j RETURN\nCOMMIT\n"; got != want {
		t.Fatalf("got %q", got)
	}
	// a truncated payload has no COMMIT: refused, not half-applied
	if _, _, err := FilterSection("*filter\n:STACKR-FWD - [0:0]\n-A STACKR-FWD -j RE"); err == nil {
		t.Fatal("truncated state accepted")
	}
	// no filter table at all: nothing to restore, not an error
	if _, found, err := FilterSection("*nat\nCOMMIT\n"); found || err != nil {
		t.Fatalf("found=%v err=%v", found, err)
	}
}

func TestBootFallback(t *testing.T) {
	got := BootFallback("10.208.0.0/12")
	for _, want := range []string{
		":STACKR-FWD - [0:0]\n",
		"-A STACKR-FWD -m conntrack ! --ctstate NEW -j RETURN\n",
		"-A STACKR-FWD -m conntrack --ctstate DNAT ! --ctorigdst 10.208.0.0/12 -j DROP\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("fallback lacks %q:\n%s", want, got)
		}
	}
}

func TestBootFallbackClosed(t *testing.T) {
	dir := t.TempDir()
	if got, err := LoadClosed(dir); len(got) != 0 || err != nil {
		t.Fatalf("missing file gave %v, %v", got, err)
	}
	chains := "*filter\n-A STACKR-FWD-OWN -s 10.213.4.192/26 -j DROP\n-A STACKR-FWD-OWN -s 10.213.5.192/26 -j DROP\n-A STACKR-FWD-OWN -d 1.2.3.4/32 -j DROP\nCOMMIT\n"
	if err := SaveChains(dir, chains); err != nil {
		t.Fatal(err)
	}
	good := mustRead(t, filepath.Join(dir, ClosedFile))
	if err := os.WriteFile(filepath.Join(dir, ClosedFile), append([]byte("junk\n"), good...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadClosed(dir); err == nil {
		t.Fatal("a bad line was read as no range")
	}
	if err := os.WriteFile(filepath.Join(dir, ClosedFile), good, 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadClosed(dir)
	if err != nil || len(c) != 2 || c[0].String() != "10.213.4.192/26" {
		t.Fatalf("LoadClosed = %v", c)
	}
	got := BootFallback("10.208.0.0/12", c...)
	for _, want := range []string{
		"-A STACKR-FWD -d 10.208.0.0/12 -j RETURN\n",
		"-A STACKR-FWD -d 10.207.255.0/24 -j RETURN\n",
		"-A STACKR-FWD -s 10.213.4.192/26 -j DROP\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("fallback lacks %q:\n%s", want, got)
		}
	}
	if !strings.Contains(got, "-s 10.213.5.192/26 -j DROP") {
		t.Error("second range missing")
	}
	if none, _ := LoadClosed(t.TempDir()); strings.Contains(BootFallback("10.208.0.0/12", none...), "-s ") {
		t.Error("no closed ranges, no closed drops")
	}
}

// A damaged applied.json is rewritten, not refused: the boot unit would
// otherwise fall back on every reboot.
func TestSaveChainsRewritesDamagedState(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, StateFile), []byte(`{"chains":"*fil`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveChains(dir, "*filter\nCOMMIT\n"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, StateFile))
	var st State
	if err := json.Unmarshal(b, &st); err != nil || st.Chains != "*filter\nCOMMIT\n" {
		t.Fatalf("state = %s, %v", b, err)
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
