package catalog

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
)

const header = "catalog: 1\nname: FyrmForge\nentries:\n"

var digest = "@sha256:" + strings.Repeat("e", 64)

var connector = `  - kind: connector
    name: tailscale
    label: Tailscale
    hint: Serves sites.
    publisher: FyrmForge
    source: https://example.com/x
    versions:
      - version: 0.8.74
        image: ghcr.io/fyrmforge/stackr-tailscale:0.8.74` + digest + `
        contract: 2
        stackr: ">=0.8.74"
`

func with(old, new string) string {
	if !strings.Contains(connector, old) {
		panic("test fixture has no " + old)
	}
	return header + strings.Replace(connector, old, new, 1)
}

func TestParse(t *testing.T) {
	dupVersion := with(`stackr: ">=0.8.74"`+"\n", `stackr: ">=0.8.74"`+"\n"+
		"      - version: v0.8.74\n        image: ghcr.io/fyrmforge/stackr-tailscale:0.8.74"+digest+"\n        contract: 2\n        stackr: \"\"\n")
	var many strings.Builder
	many.WriteString(header)
	for i := range 501 {
		fmt.Fprintf(&many, "  - kind: x\n    name: n%d\n", i)
	}
	tests := []struct {
		name string
		doc  string
		want string // substring of the refusal; "" = accepted
	}{
		{"good", header + connector, ""},
		{"wrong number", strings.Replace(header, "catalog: 1", "catalog: 2", 1) + connector, `must start with "catalog: 1"`},
		{"no catalog key", "name: x\nentries: []\n", `must start with "catalog: 1"`},
		{"catalog as float", "catalog: 1.0\nname: x\n", `must start with "catalog: 1"`},
		{"name missing", "catalog: 1\nentries: []\n", "name must be 1 to 40"},
		{"name too long", "catalog: 1\nname: " + strings.Repeat("a", 41) + "\nentries: []\n", "name must be 1 to 40"},
		{"unknown top field ignored", "catalog: 1\nname: x\nfuture: yes\nentries:\n" + connector, ""},
		{"unknown kind kept", "catalog: 1\nname: x\nentries:\n  - kind: operator\n    name: sagr\n    label: Sagr\n    versions:\n      - file: x\n        sha256: abc\n", ""},
		{"bad entry name", with("name: tailscale", "name: Tail_scale"), "Entry Tail_scale: use 1 to 32"},
		{"http source", with("https://example.com/x", "http://example.com/x"), "must be an https address"},
		{"empty label", with("label: Tailscale", `label: ""`), "label must be 1 to 40"},
		{"hint too long", with("hint: Serves sites.", "hint: "+strings.Repeat("a", 201)), "hint must be up to 200"},
		{"control character in hint", with("hint: Serves sites.", `hint: "a\tb"`), "control characters"},
		{"no versions", "catalog: 1\nname: x\nentries:\n  - kind: connector\n    name: nov\n    label: N\n    publisher: P\n    versions: []\n", "needs 1 to 50 versions"},
		{"version not semver", with("version: 0.8.74", "version: latest"), "is not a version such as 1.0.0"},
		{"version without digest", with(digest, ""), "has no image digest"},
		{"image name unreadable", with("ghcr.io/fyrmforge/stackr-tailscale:0.8.74", "ghcr.io/Bad Name:0.8.74"), "image name stackr cannot read"},
		{"duplicate version", dupVersion, "version v0.8.74 is listed twice"},
		{"image longer than 300 bytes", with("ghcr.io/fyrmforge/stackr-tailscale:0.8.74", "ghcr.io/fyrmforge/"+strings.Repeat("a", 60)+"/"+strings.Repeat("b", 60)+"/"+strings.Repeat("c", 60)+"/"+strings.Repeat("d", 60)+"/x:0.8.74"), "image name stackr cannot read"},
		{"contract zero", with("contract: 2", "contract: 0"), "contract of 1 or more"},
		{"bad stackr range", with(`stackr: ">=0.8.74"`, `stackr: ">~0.8.74"`), "stackr range that cannot be read"},
		{"stackr range without comparator", with(`stackr: ">=0.8.74"`, `stackr: "0.8.74"`), "stackr range that cannot be read"},
		{"duplicate entry", header + connector + connector, "Entry tailscale is listed twice"},
		{"entry not a mapping", header + "  - hello\n", "Entry 1 is not a mapping"},
		{"more than 500 entries", many.String(), "at most 500 entries"},
		{"broken yaml", "catalog: [1\n", "This is not a catalog"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.doc))
			if tt.want == "" {
				if err != nil {
					t.Fatalf("want accepted, got %v", err)
				}
				return
			}
			var r *Refusal
			if !errors.As(err, &r) || !strings.Contains(r.Msg, tt.want) {
				t.Fatalf("want refusal containing %q, got %v", tt.want, err)
			}
		})
	}
}

func TestFits(t *testing.T) {
	tests := []struct {
		name    string
		v       Version
		running string
		maxC    int
		ok      bool
		why     string
	}{
		{"any range", Version{Contract: 2}, "0.8.74", 2, true, ""},
		{"dev suffix dropped", Version{Contract: 2, Stackr: ">=0.8.74"}, "0.8.74-dev.3", 2, true, ""},
		{"range not met", Version{Contract: 2, Stackr: ">=0.9.0"}, "0.8.74", 2, false, "Needs stackr >=0.9.0."},
		{"dev build below range", Version{Contract: 2, Stackr: ">=0.9.0"}, "0.8.74-dev.3", 2, false, "Needs stackr >=0.9.0."},
		{"dev is any version", Version{Contract: 2, Stackr: ">=0.9.0"}, "dev", 2, true, ""},
		{"commit is any version", Version{Contract: 2, Stackr: ">=9.9.9"}, "abc123", 2, true, ""},
		{"upper bound", Version{Contract: 2, Stackr: "<0.8.74"}, "0.8.74", 2, false, "Needs stackr <0.8.74."},
		{"two comparators", Version{Contract: 2, Stackr: ">=0.8.0 <0.9.0"}, "0.8.74", 2, true, ""},
		{"comma separated", Version{Contract: 2, Stackr: ">=0.8.0,<0.8.5"}, "0.8.74", 2, false, "Needs stackr >=0.8.0,<0.8.5."},
		{"contract too new", Version{Contract: 3}, "0.8.74", 2, false, "Needs a newer stackr."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ok, why := Fits(tt.v, tt.running, tt.maxC)
			if ok != tt.ok || why != tt.why {
				t.Fatalf("got %v %q, want %v %q", ok, why, tt.ok, tt.why)
			}
		})
	}
}

func TestBest(t *testing.T) {
	e := Entry{Versions: []Version{
		{Version: "0.8.74", Contract: 2, Stackr: ">=0.8.74"},
		{Version: "0.9.0", Contract: 2, Stackr: ">=0.9.0"},
		{Version: "0.10.0", Contract: 3, Stackr: ""},
	}}
	tests := []struct {
		name    string
		running string
		maxC    int
		want    string
		ok      bool
		why     string
	}{
		{"newest that fits", "0.9.1", 2, "0.9.0", true, ""},
		{"older when newest needs a newer contract", "0.8.74", 2, "0.8.74", true, ""},
		{"none fits gives newest and why", "0.8.0", 2, "0.10.0", false, "Needs a newer stackr."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v, ok, why := e.Best(tt.running, tt.maxC)
			if v.Version != tt.want || ok != tt.ok || why != tt.why {
				t.Fatalf("got %q %v %q, want %q %v %q", v.Version, ok, why, tt.want, tt.ok, tt.why)
			}
		})
	}
	if _, ok, _ := (Entry{}).Best("0.8.74", 2); ok {
		t.Fatal("entry with no versions fits")
	}
}

func TestNewerRepoDigest(t *testing.T) {
	if !Newer("1.2.0", "1.1.9") || Newer("v1.2.0", "1.2.0") || Newer("x", "1.0.0") || Newer("1.0.0", "x") {
		t.Fatal("Newer is wrong")
	}
	img := "ghcr.io/a/b:1.0@sha256:abc"
	if Repo(img) != "ghcr.io/a/b" || Repo("localhost:5000/a") != "localhost:5000/a" || Repo("ghcr.io/a/b@sha256:abc") != "ghcr.io/a/b" {
		t.Fatal("Repo is wrong")
	}
	if Digest(img) != "sha256:abc" || Digest("ghcr.io/a/b:1.0") != "" {
		t.Fatal("Digest is wrong")
	}
}

// The same repository under each name the registry reads it by is one
// repository, so an install from one name is matched by a list's other name.
func TestRepoIsOneRepository(t *testing.T) {
	for _, names := range [][]string{
		{"acme/conn", "docker.io/acme/conn", "index.docker.io/acme/conn:1.0@sha256:abc"},
		{"nginx", "docker.io/library/nginx:1.27", "index.docker.io/library/nginx"},
	} {
		for _, n := range names[1:] {
			if Repo(n) != Repo(names[0]) {
				t.Errorf("Repo(%q) = %q, want %q", n, Repo(n), Repo(names[0]))
			}
		}
	}
}

func TestDefault(t *testing.T) {
	c := Default()
	if c.Name != "FyrmForge" || len(c.Entries) != 1 {
		t.Fatalf("default list: %+v", c)
	}
	for _, running := range []string{"0.8.74", "dev"} {
		v, ok, why := c.Entries[0].Best(running, 2)
		if !ok {
			t.Fatalf("running %s: got %q, nothing fits: %q", running, v.Version, why)
		}
	}
}

// Skipped unless STACKR_CATALOG_FILE names a catalog file, such as the one in
// the connectors repository. STACKR_RELEASE is the release it ships in ("" =
// dev): the Tailscale connector must fit that.
func TestCatalogFile(t *testing.T) {
	path := os.Getenv("STACKR_CATALOG_FILE")
	if path == "" {
		t.Skip("STACKR_CATALOG_FILE not set")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	c, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	release := os.Getenv("STACKR_RELEASE")
	if release == "" {
		release = "dev"
	}
	// the release gate: the list must offer Tailscale to this release
	for _, e := range c.Entries {
		if e.Kind == "connector" && e.Name == "tailscale" {
			if _, ok, why := e.Best(release, extmanifest.LifecycleContract); !ok {
				t.Fatalf("tailscale: no version fits %s: %s", release, why)
			}
			return
		}
	}
	t.Fatal("no connector named tailscale")
}

// Hostile files are refused fast: a flat mapping with many keys, and many
// entries that merge one big anchor. Each must fail well inside the limit.
func TestParseRefusesHostileFilesFast(t *testing.T) {
	var flat strings.Builder
	flat.WriteString("catalog:\n")
	for i := range 40000 {
		fmt.Fprintf(&flat, "  k%05d: v\n", i)
	}
	var merged strings.Builder
	merged.WriteString("catalog: 1\nname: Acme\nbig: &big\n")
	for i := range 3000 {
		fmt.Fprintf(&merged, "  k%d: v\n", i)
	}
	merged.WriteString("entries:\n")
	for i := range 300 {
		fmt.Fprintf(&merged, "  - <<: *big\n    kind: tool\n    name: t%d\n", i)
	}
	for name, data := range map[string]string{"flat": flat.String(), "merged": merged.String()} {
		done := make(chan error, 1)
		go func() {
			_, err := Parse([]byte(data))
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Errorf("%s: accepted", name)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: not refused within 2 seconds", name)
		}
	}
	if Default() == nil {
		t.Fatal("the built-in list does not parse")
	}
}

// A message that quotes list text never carries a control character to the
// terminal: the text is cut to what is printable.
func TestRefusalQuotesNoControlCharacters(t *testing.T) {
	// the escapes are written as YAML escapes, so the text reaches the message
	data := "catalog: 1\nname: Acme\nentries:\n  - kind: connector\n    name: tool\n    label: Tool\n    publisher: Acme\n    versions:\n      - version: \"1.0\\e[31m\\a\\x9b\"\n        image: ghcr.io/acme/tool@" + "sha256:" + strings.Repeat("a", 64) + "\n        contract: 1\n        stackr: \"\"\n"
	_, err := Parse([]byte(data))
	if err == nil {
		t.Fatal("accepted a version that is not semver")
	}
	for _, r := range err.Error() {
		if r == 0x1b || r == 0x07 || (r >= 0x80 && r < 0xa0) {
			t.Fatalf("control character in %q", err.Error())
		}
	}
}
