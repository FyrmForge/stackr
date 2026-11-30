package settings

import (
	"reflect"
	"strings"
	"testing"
)

func ptr[T any](v T) *T { return &v }

func TestResolveCascade(t *testing.T) {
	server := Settings{MemLimitMB: ptr(1024), CPULimit: ptr(2.0)}
	org := Settings{MemLimitMB: ptr(512)}
	stack := Settings{}
	env := Settings{CPULimit: ptr(0.0), ProtectUser: ptr("u"), ProtectPassword: ptr("p")}
	tests := []struct {
		name   string
		levels []Settings
		want   Resolved
	}{
		{"nothing set is the default", nil, Resolved{}},
		{"server only", []Settings{server}, Resolved{CPULimit: 2, MemLimitMB: 1024}},
		{"org overrides server", []Settings{server, org}, Resolved{CPULimit: 2, MemLimitMB: 512}},
		{"empty stack inherits", []Settings{server, org, stack}, Resolved{CPULimit: 2, MemLimitMB: 512}},
		{"zero under a limited parent cannot lift it", []Settings{server, org, stack, env}, Resolved{
			CPULimit:        2,
			MemLimitMB:      512,
			ProtectUser:     "u",
			ProtectPassword: "p",
		}},
		{"a child cannot raise its parent's limit", []Settings{server, {CPULimit: ptr(8.0), MemLimitMB: ptr(64)}}, Resolved{CPULimit: 2, MemLimitMB: 64}},
		{"zero with no parent limit is unlimited", []Settings{{CPULimit: ptr(0.0)}}, Resolved{}},
		{"protect pair is one unit", []Settings{env, {ProtectUser: ptr("v")}}, Resolved{ProtectUser: "v"}},
	}
	for _, tt := range tests {
		if got := Resolve(tt.levels...); got != tt.want {
			t.Errorf("%s: %+v, want %+v", tt.name, got, tt.want)
		}
	}
	cpu, mem := Resolve(server).EffectiveLimits(0.5, 0)
	if cpu != 0.5 || mem != 1024 {
		t.Errorf("tile rung: %v %v, want 0.5 1024", cpu, mem)
	}
	if cpu, mem = Resolve(server).EffectiveLimits(16, 1<<20); cpu != 2 || mem != 1024 {
		t.Errorf("tile above its parents: %v %v, want 2 1024", cpu, mem)
	}
}

func TestExplicitZeroSurvivesJSON(t *testing.T) {
	s, err := Parse(Settings{CPULimit: ptr(0.0)}.JSON())
	if err != nil || s.CPULimit == nil || *s.CPULimit != 0 {
		t.Fatalf("round trip lost the zero: %+v %v", s, err)
	}
	if _, err := Parse("{not json"); err == nil {
		t.Error("corrupt blob read as no overrides")
	}
}

// B24: a typo is refused and the old value stays.
func TestMergeRefuses(t *testing.T) {
	cur := Settings{MemLimitMB: ptr(512), CPULimit: ptr(1.0)}
	tests := []struct {
		name string
		vals map[string]string
		at   Scope
	}{
		{"typo in a number", map[string]string{"mem_limit_mb": "51 2"}, Org},
		{"negative", map[string]string{"mem_limit_mb": "-1"}, Org},
		{"not a bool", map[string]string{"protect": "yes please"}, Org},
		{"not a float", map[string]string{"cpu_limit": "1,5"}, Org},
		{"half a pair", map[string]string{"protect_user": "u"}, Org},
		{"unknown key", map[string]string{"mem_limt_mb": "5"}, Org},
		{"install knob on an env", map[string]string{"workers": "4"}, Env},
		{"one bad value refuses all", map[string]string{"cpu_limit": "2", "mem_limit_mb": "x"}, Org},
	}
	for _, tt := range tests {
		got, err := Merge(cur, tt.vals, tt.at)
		if err == nil {
			t.Errorf("%s: accepted", tt.name)
		}
		if !reflect.DeepEqual(got, cur) {
			t.Errorf("%s: level changed to %+v", tt.name, got)
		}
	}
}

func TestMergeApplies(t *testing.T) {
	cur := Settings{MemLimitMB: ptr(512), CPULimit: ptr(1.0)}
	got, err := Merge(cur, map[string]string{"cpu_limit": " 0 ", "mem_limit_mb": ""}, Stack)
	if err != nil {
		t.Fatal(err)
	}
	if got.CPULimit == nil || *got.CPULimit != 0 || got.MemLimitMB != nil {
		t.Errorf("merge = %+v, want cpu 0 and mem cleared", got)
	}
}

// Every cascade knob has a Settings field and a Set case.
// switchNoneOn switches "internet: none" on for one sequential test.
func switchNoneOn(t *testing.T) {
	t.Helper()
	SetNoneOn(true)
	t.Cleanup(func() { SetNoneOn(false) })
}

func TestCatalogueMatchesSettings(t *testing.T) {
	switchNoneOn(t)
	n := 0
	for _, k := range Catalogue {
		if k.Scopes&Flat != 0 {
			continue
		}
		n++
		var s Settings
		raw := map[Type]string{
			TInt:   "1",
			TFloat: "1.5",
			TBool:  "true",
			TStr:   "x",
		}[k.Type]
		if k.Key == "internet" {
			raw = InternetNone
		}
		if err := Set(&s, k.Key, raw); err != nil {
			t.Errorf("Set(%s): %v", k.Key, err)
		}
		if reflect.DeepEqual(s, Settings{}) {
			t.Errorf("Set(%s) wrote no field", k.Key)
		}
	}
	if f := reflect.TypeFor[Settings]().NumField(); f != n {
		t.Errorf("Settings has %d fields, catalogue %d cascade knobs", f, n)
	}
}

func TestInternetCascade(t *testing.T) {
	switchNoneOn(t)
	none, open := ptr(InternetNone), ptr(InternetOpen)
	tests := []struct {
		name   string
		levels []Settings
		tile   string
		want   bool
	}{
		{"nothing set reads as open", nil, "", false},
		{"server none", []Settings{{Internet: none}}, "", true},
		{"a lower rung opens it", []Settings{{Internet: none}, {Internet: open}}, "", false},
		{"an empty rung inherits", []Settings{{Internet: none}, {Internet: ptr("")}}, "", true},
		{"the tile beats the rungs", []Settings{{Internet: none}}, InternetOpen, false},
		{"the tile closes an open default", []Settings{{Internet: open}}, InternetNone, true},
	}
	for _, tt := range tests {
		if got := Resolve(tt.levels...).InternetNone(tt.tile); got != tt.want {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
	var s Settings
	if err := Set(&s, "internet", "closed"); err == nil {
		t.Error("a bad value was accepted")
	}
	if err := Set(&s, "internet", ""); err != nil || s.Internet != nil {
		t.Errorf("empty must clear: %v %v", err, s.Internet)
	}
	if err := (Settings{Internet: ptr("x")}).Check(); err == nil {
		t.Error("Check let a blob with a bad value through")
	}
}

// While none is off a stored "none" resolves open, and every input refuses it.
func TestNoneOff(t *testing.T) {
	r := Resolve(Settings{Internet: str("none")})
	if r.InternetNone("") || r.InternetNone("none") {
		t.Fatal("a stored none cut a tile off while none is off")
	}
	if _, err := Merge(Settings{}, map[string]string{"internet": "none"}, Server); err == nil || !strings.Contains(err.Error(), NoneOff) {
		t.Fatalf("knob none = %v", err)
	}
	none := "none"
	if err := (Settings{Internet: &none}).CheckInternet(); err == nil || !strings.Contains(err.Error(), NoneOff) {
		t.Fatalf("rung none = %v", err)
	}
	for _, v := range []string{"", "open"} {
		if err := (Settings{Internet: &v}).CheckInternet(); err != nil {
			t.Fatalf("%q refused: %v", v, err)
		}
		if _, err := Merge(Settings{}, map[string]string{"internet": v}, Server); err != nil {
			t.Fatalf("knob %q refused: %v", v, err)
		}
	}
}
