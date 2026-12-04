package extconn

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/storetest"
)

func setup(t *testing.T) (*Leaf, *store.Store, store.ConnectorInstall) {
	t.Helper()
	st := storetest.Store(t)
	l := New(st.ConnectorInstalls, st.ConnectorGrants, st.ConnectorKV)
	in, err := l.Create(context.Background(), store.ConnectorInstall{
		Name: "demo", Label: "Demo", Image: "reg/demo", Digest: "sha256:aa", Manifest: "{}",
		NodeID: "n1", Port: 8080, MemoryMB: 64, CPULimit: 0.5,
	})
	if err != nil {
		t.Fatal(err)
	}
	return l, st, in
}

func count(t *testing.T, st *store.Store, table string) int {
	t.Helper()
	var n int
	if err := st.DB().Get(&n, "SELECT count(*) FROM "+table); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestTokenSealedAndLookup(t *testing.T) {
	ctx := context.Background()
	l, st, in := setup(t)
	if !strings.HasPrefix(in.Token, Prefix) || in.TokenHash != Hash(in.Token) {
		t.Fatal("token not minted")
	}
	var raw string
	if err := st.DB().Get(&raw, "SELECT token FROM connector_installs WHERE id = ?", in.ID); err != nil {
		t.Fatal(err)
	}
	if raw == in.Token || strings.Contains(raw, Prefix) {
		t.Fatal("token stored in the clear")
	}
	got, err := l.ByToken(ctx, in.Token)
	if err != nil || got.ID != in.ID || got.Token != in.Token {
		t.Fatalf("by token: %v", err)
	}
	for _, bad := range []string{"", "nope", Prefix + "fake", in.Token + "x", strings.ToUpper(in.Token)} {
		if _, err := l.ByToken(ctx, bad); !errors.Is(err, errs.ErrNotFound) {
			t.Fatalf("bad token %q: %v", bad, err)
		}
	}
}

func TestListsAndUpdate(t *testing.T) {
	ctx := context.Background()
	l, st, in := setup(t)
	org := "o1"
	if err := st.Orgs.Create(ctx, store.Org{ID: org, Name: "o", Slug: "o", EnvColors: "{}", Settings: "{}", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	in2, err := l.Create(ctx, store.ConnectorInstall{OrgID: &org, Name: "b", NodeID: "n2", Manifest: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	if r, _ := l.ListServer(ctx); len(r) != 1 || r[0].ID != in.ID {
		t.Fatalf("server list: %v", r)
	}
	if r, _ := l.ListByOrg(ctx, org); len(r) != 1 || r[0].ID != in2.ID {
		t.Fatalf("org list: %v", r)
	}
	if r, _ := l.ListByNode(ctx, "n2"); len(r) != 1 || r[0].ID != in2.ID {
		t.Fatalf("node list: %v", r)
	}
	if r, _ := l.ListAll(ctx); len(r) != 2 {
		t.Fatalf("all: %v", r)
	}
	up, err := l.Update(ctx, store.ConnectorInstall{ID: in.ID, Digest: "sha256:bb", NodeID: "n3", MemoryMB: 128, Name: "ignored"})
	if err != nil || up.Digest != "sha256:bb" || up.NodeID != "n3" || up.Name != "demo" {
		t.Fatalf("update: %+v %v", up, err)
	}
	if got, _ := l.ByToken(ctx, in.Token); got.Digest != "sha256:bb" {
		t.Fatal("token lost on update")
	}
	// Update never writes the subnet: a copy with one is ignored, and a copy
	// read before SetSubnet does not put the old one back
	up.Subnet = "10.208.9.0/24"
	if _, err := l.Update(ctx, up); err != nil {
		t.Fatal(err)
	}
	if got, _ := l.Get(ctx, in.ID); got.Subnet != "" {
		t.Fatalf("Update wrote the subnet: %q", got.Subnet)
	}
	if err := l.SetSubnet(ctx, in.ID, "10.208.3.0/24"); err != nil {
		t.Fatal(err)
	}
	up.Subnet = ""
	if _, err := l.Update(ctx, up); err != nil {
		t.Fatal(err)
	}
	if got, _ := l.Get(ctx, in.ID); got.Subnet != "10.208.3.0/24" {
		t.Fatalf("subnet overwritten by an old copy: %q", got.Subnet)
	}
}

func TestGateway(t *testing.T) {
	for in, want := range map[string]string{"10.208.3.0/24": "10.208.3.1", "10.208.3.77/24": "10.208.3.1", "10.209.0.0/20": "10.209.0.1"} {
		if g, err := Gateway(in); err != nil || g.String() != want {
			t.Errorf("%s: %v %v, want %s", in, g, err, want)
		}
	}
	for _, bad := range []string{"", "x", "10.0.0.0/31", "fd00::/64"} {
		if _, err := Gateway(bad); err == nil {
			t.Errorf("%q gave a gateway", bad)
		}
	}
}

func TestGrants(t *testing.T) {
	ctx := context.Background()
	l, _, in := setup(t)
	if ok, _ := l.HasGrant(ctx, in.ID, "nodes.read"); ok {
		t.Fatal("grant before set")
	}
	if err := l.SetGrants(ctx, in.ID, []store.ConnectorGrant{{Permission: "nodes.read", Reason: "r"}, {Permission: "warnings.write", Reason: "w"}}); err != nil {
		t.Fatal(err)
	}
	if ok, _ := l.HasGrant(ctx, in.ID, "nodes.read"); !ok {
		t.Fatal("no grant")
	}
	if err := l.SetGrants(ctx, in.ID, []store.ConnectorGrant{{Permission: "warnings.write", Reason: "w"}}); err != nil {
		t.Fatal(err)
	}
	if ok, _ := l.HasGrant(ctx, in.ID, "nodes.read"); ok {
		t.Fatal("grant survived replace")
	}
}

func TestDeleteCascades(t *testing.T) {
	ctx := context.Background()
	l, st, in := setup(t)
	_ = l.SetGrants(ctx, in.ID, []store.ConnectorGrant{{Permission: "nodes.read", Reason: "r"}})
	if err := l.KVPut(ctx, in.ID, "k", []byte("v")); err != nil {
		t.Fatal(err)
	}
	if err := l.Delete(ctx, in.ID); err != nil {
		t.Fatal(err)
	}
	for _, tb := range []string{"connector_installs", "connector_grants", "connector_kv"} {
		if n := count(t, st, tb); n != 0 {
			t.Fatalf("%s has %d rows after delete", tb, n)
		}
	}
}

func TestKV(t *testing.T) {
	ctx := context.Background()
	l, _, in := setup(t)
	if _, err := l.KVGet(ctx, in.ID, "a"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	for k, v := range map[string]string{"a/1": "x", "a/2": "y", "b/1": "z", "a%": "p"} {
		if err := l.KVPut(ctx, in.ID, k, []byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	_ = l.KVPut(ctx, in.ID, "a/1", []byte("xx"))
	if v, _ := l.KVGet(ctx, in.ID, "a/1"); string(v) != "xx" {
		t.Fatalf("replace: %q", v)
	}
	if ks, _ := l.KVList(ctx, in.ID, "a/"); strings.Join(ks, ",") != "a/1,a/2" {
		t.Fatalf("list: %v", ks)
	}
	if ks, _ := l.KVList(ctx, in.ID, "a%"); strings.Join(ks, ",") != "a%" {
		t.Fatalf("like char: %v", ks)
	}
	if ks, _ := l.KVList(ctx, in.ID, ""); len(ks) != 4 {
		t.Fatalf("all: %v", ks)
	}
	_ = l.KVDelete(ctx, in.ID, "a/1")
	_ = l.KVDelete(ctx, in.ID, "a/1")
	if _, err := l.KVGet(ctx, in.ID, "a/1"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("deleted: %v", err)
	}
}

func TestKVCaps(t *testing.T) {
	ctx := context.Background()
	l, _, in := setup(t)
	if err := l.KVPut(ctx, in.ID, strings.Repeat("é", MaxKey), []byte("v")); err != nil {
		t.Fatalf("key at the edge: %v", err)
	}
	if err := l.KVPut(ctx, in.ID, strings.Repeat("é", MaxKey+1), []byte("v")); !isInvalid(err) {
		t.Fatalf("long key: %v", err)
	}
	if err := l.KVPut(ctx, in.ID, "", []byte("v")); !isInvalid(err) {
		t.Fatalf("empty key: %v", err)
	}
	if err := l.KVPut(ctx, in.ID, "big", bytes.Repeat([]byte{1}, MaxValue)); err != nil {
		t.Fatalf("value at the edge: %v", err)
	}
	if err := l.KVPut(ctx, in.ID, "big", bytes.Repeat([]byte{1}, MaxValue+1)); !isTooLarge(err) {
		t.Fatalf("big value: %v", err)
	}
	// fill to the install cap: "big" (1 MB) + 8 more MB + the rest
	for i := range 8 {
		if err := l.KVPut(ctx, in.ID, "f"+string(rune('0'+i)), bytes.Repeat([]byte{1}, MaxValue)); err != nil {
			t.Fatal(err)
		}
	}
	// used: the sizes of the keys and values so far
	used := 2*MaxKey + 1 + len("big") + MaxValue + 8*(2+MaxValue)
	rest := MaxInstall - used - len("last")
	if err := l.KVPut(ctx, in.ID, "last", bytes.Repeat([]byte{1}, rest)); err != nil {
		t.Fatalf("install at the edge: %v", err)
	}
	if err := l.KVPut(ctx, in.ID, "over", []byte("x")); !isTooLarge(err) {
		t.Fatalf("install over: %v", err)
	}
	// replacing a key counts only the difference
	if err := l.KVPut(ctx, in.ID, "last", bytes.Repeat([]byte{2}, rest)); err != nil {
		t.Fatalf("replace at the cap: %v", err)
	}
	if err := l.KVPut(ctx, in.ID, "last", bytes.Repeat([]byte{2}, rest+1)); !isTooLarge(err) {
		t.Fatalf("replace over: %v", err)
	}
}

// A key counts as bytes too: empty values under long keys fill the box, and
// there are at most MaxKeys keys.
func TestKVKeysCountAsBytes(t *testing.T) {
	ctx := context.Background()
	l, st, in := setup(t)
	for i := range 9 {
		if err := l.KVPut(ctx, in.ID, "f"+string(rune('0'+i)), bytes.Repeat([]byte{1}, MaxValue)); err != nil {
			t.Fatal(err)
		}
	}
	// 9 MB + 18 bytes used; leave room for exactly three 256 byte keys
	left := MaxInstall - 9*(MaxValue+2)
	if err := l.KVPut(ctx, in.ID, "big", bytes.Repeat([]byte{1}, left-3*256-3)); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if err := l.KVPut(ctx, in.ID, strings.Repeat("k", 255)+string(rune('a'+i)), nil); err != nil {
			t.Fatalf("empty value %d: %v", i, err)
		}
	}
	if err := l.KVPut(ctx, in.ID, strings.Repeat("k", 255)+"z", nil); !isTooLarge(err) {
		t.Fatalf("an empty value under a long key was free: %v", err)
	}
	rows, err := st.ConnectorKV.List(ctx, in.ID, "f")
	if err != nil || len(rows) != 9 || rows[0].Value != nil || rows[0].Size != 2+MaxValue {
		t.Fatalf("list read values or sizes wrong: %d %v", len(rows), err)
	}
}

// The key list answer at its worst (every character escaped to 6 bytes) must
// fit the worker forward's 8 MB answer cap.
func TestKVKeyListFitsTheWorkerCap(t *testing.T) {
	if worst := MaxKeys * (MaxKey*6 + 3); worst >= 8<<20 {
		t.Fatalf("worst key list is %d bytes", worst)
	}
}

func TestKVKeyCountCap(t *testing.T) {
	ctx := context.Background()
	l, _, in := setup(t)
	for i := range MaxKeys {
		if err := l.KVPut(ctx, in.ID, fmt.Sprint("key", i), nil); err != nil {
			t.Fatalf("key %d: %v", i, err)
		}
	}
	if err := l.KVPut(ctx, in.ID, "one-more", nil); !isTooLarge(err) {
		t.Fatalf("over the key cap: %v", err)
	}
	if err := l.KVPut(ctx, in.ID, "key7", []byte("replaced")); err != nil {
		t.Fatalf("replacing a key at the cap: %v", err)
	}
	if err := l.KVDelete(ctx, in.ID, "key8"); err != nil {
		t.Fatal(err)
	}
	if err := l.KVPut(ctx, in.ID, "one-more", nil); err != nil {
		t.Fatalf("after a delete: %v", err)
	}
}

func isInvalid(err error) bool  { _, ok := errs.IsInvalid(err); return ok }
func isTooLarge(err error) bool { _, ok := errs.IsTooLarge(err); return ok }

func TestOrgDeleteRemovesInstall(t *testing.T) {
	ctx := context.Background()
	l, st, _ := setup(t)
	org := "o1"
	if err := st.Orgs.Create(ctx, store.Org{ID: org, Name: "o", Slug: "o", EnvColors: "{}", Settings: "{}", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	in, err := l.Create(ctx, store.ConnectorInstall{OrgID: &org, Name: "b", NodeID: "n", Manifest: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	_ = l.KVPut(ctx, in.ID, "k", []byte("v"))
	if err := st.Orgs.Delete(ctx, org); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Get(ctx, in.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("install survived its org: %v", err)
	}
	if n := count(t, st, "connector_kv"); n != 0 {
		t.Fatalf("kv rows left: %d", n)
	}
}

// A new token replaces the old one at once; the lookup is the same one, and
// an update can now move the image too.
func TestNewTokenAndImage(t *testing.T) {
	ctx := context.Background()
	l, _, in := setup(t)
	nt, err := l.NewToken(ctx, in.ID)
	if err != nil || nt.Token == in.Token || !strings.HasPrefix(nt.Token, Prefix) || nt.TokenHash != Hash(nt.Token) {
		t.Fatalf("new token: %+v %v", nt, err)
	}
	if _, err := l.ByToken(ctx, in.Token); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("the old token still works: %v", err)
	}
	if got, err := l.ByToken(ctx, nt.Token); err != nil || got.ID != in.ID || got.Digest != in.Digest {
		t.Fatalf("by the new token: %v", err)
	}
	if _, err := l.NewToken(ctx, "nope"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("unknown install: %v", err)
	}
	up, err := l.Update(ctx, store.ConnectorInstall{ID: in.ID, Image: "reg/other", Digest: "sha256:bb"})
	if err != nil || up.Image != "reg/other" || up.Token != nt.Token {
		t.Fatalf("update: %+v %v", up, err)
	}
	if up, err = l.Update(ctx, store.ConnectorInstall{ID: in.ID, Digest: "sha256:cc"}); err != nil || up.Image != "reg/other" {
		t.Fatalf("an update with no image keeps it: %+v %v", up, err)
	}
}

// SetSubnet writes the subnet only: a limits change made meanwhile stays.
func TestSetSubnetKeepsOtherColumns(t *testing.T) {
	ctx := context.Background()
	l, _, in := setup(t)
	moved := in
	moved.MemoryMB = 999
	if _, err := l.Update(ctx, moved); err != nil {
		t.Fatal(err)
	}
	if err := l.SetSubnet(ctx, in.ID, "10.250.1.0/24"); err != nil {
		t.Fatal(err)
	}
	got, _ := l.Get(ctx, in.ID)
	if got.Subnet != "10.250.1.0/24" || got.MemoryMB != 999 {
		t.Fatalf("subnet %q memory %d", got.Subnet, got.MemoryMB)
	}
	if err := l.SetSubnet(ctx, "nope", "x"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("missing install: %v", err)
	}
}

// A copy read before a SetSubnet or a NewToken never writes the old value back.
func TestUpdateKeepsSubnetAndToken(t *testing.T) {
	ctx := context.Background()
	l, st, in := setup(t)
	if err := l.SetSubnet(ctx, in.ID, "10.250.1.0/24"); err != nil {
		t.Fatal(err)
	}
	nt, err := l.NewToken(ctx, in.ID)
	if err != nil {
		t.Fatal(err)
	}
	stale := in
	stale.Label = "Renamed"
	if err := st.ConnectorInstalls.Update(ctx, stale); err != nil {
		t.Fatal(err)
	}
	got, err := l.Get(ctx, in.ID)
	if err != nil || got.Subnet != "10.250.1.0/24" || got.Token != nt.Token || got.TokenHash != nt.TokenHash || got.Label != "Renamed" {
		t.Fatalf("stale write: %+v %v", got, err)
	}
	if _, err := l.ByToken(ctx, nt.Token); err != nil {
		t.Fatalf("new token no longer works: %v", err)
	}
}

func TestUpdateWritesAnEmptySource(t *testing.T) {
	ctx := context.Background()
	l, _, in := setup(t)
	in.Source = "reg/demo:1"
	if _, err := l.Update(ctx, in); err != nil {
		t.Fatal(err)
	}
	in.Source = ""
	if got, err := l.Update(ctx, in); err != nil || got.Source != "" {
		t.Fatalf("source %q %v", got.Source, err)
	}
}

// The refusal names its real reason: the bytes when they are over, the key
// count only when the bytes fit.
func TestKVRefusalReason(t *testing.T) {
	ctx := context.Background()
	_, st, in := setup(t)
	put := func(key string, v []byte, maxBytes, maxKeys int) error {
		return st.ConnectorKV.PutWithin(ctx, in.ID, key, v, maxBytes, maxKeys)
	}
	if err := put("a", []byte("12345"), 100, 1); err != nil {
		t.Fatal(err)
	}
	if err := put("b", []byte("x"), 100, 1); !errors.Is(err, store.ErrTooManyKeys) {
		t.Fatalf("a second key with the bytes to spare: %v", err)
	}
	if err := put("b", bytes.Repeat([]byte{1}, 200), 100, 1); !errors.Is(err, store.ErrBoxFull) {
		t.Fatalf("over on bytes and on keys: %v", err)
	}
	if err := put("a", bytes.Repeat([]byte{1}, 200), 100, 1); !errors.Is(err, store.ErrBoxFull) {
		t.Fatalf("a replace over the bytes: %v", err)
	}
	if err := put("a", []byte("1"), 100, 1); err != nil {
		t.Fatalf("a replace that fits: %v", err)
	}
}

// SQLite's length() stops at a NUL, so a prefix with one matched nothing and
// said so with an empty list: keys and prefixes may not hold one.
func TestKVRefusesNul(t *testing.T) {
	ctx := context.Background()
	l, _, in := setup(t)
	if err := l.KVPut(ctx, in.ID, "a\x00b", []byte("v")); !isInvalid(err) {
		t.Fatalf("a key with a NUL: %v", err)
	}
	if _, err := l.KVList(ctx, in.ID, "a\x00"); !isInvalid(err) {
		t.Fatalf("a prefix with a NUL: %v", err)
	}
}
