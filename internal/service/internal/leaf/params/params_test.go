package params_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/params"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

var ctx = context.Background()

// Scope ids need no parent rows: params carry no foreign key (triggers clean up).
var (
	org   = params.Scope{Kind: "org", ID: "o1"}
	stack = params.Scope{Kind: "stack_pr", ID: "s1"}
	env   = params.Scope{Kind: "env", ID: "e1"}
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// B4: writing type param over a secret is refused at every scope, before any
// row is touched.
func TestNoDeclassify(t *testing.T) {
	l := params.New(servicetest.Store(t).Params)
	for _, s := range []params.Scope{org, stack, env} {
		must(t, l.Set(ctx, s, params.Entry{
			Collection: "email",
			Name:       "key",
			Kind:       params.Secret,
			Value:      "k",
		}))
		err := l.Merge(ctx, s, []params.Entry{
			{
				Collection: "email",
				Name:       "sender",
				Kind:       params.Param,
				Value:      "a@x.io",
			},
			{
				Collection: "email",
				Name:       "key",
				Kind:       params.Param,
				Value:      "open",
			},
		})
		if _, ok := errs.IsConflict(err); !ok {
			t.Errorf("%s: declassify = %v", s.Kind, err)
		}
		vals, _ := l.Values(ctx, s, true)
		if _, ok := vals["email.sender"]; ok || vals["email.key"].V != "k" {
			t.Errorf("%s: a refused merge touched rows: %v", s.Kind, vals)
		}
	}
	// Param → secret is allowed, one way.
	must(t, l.Set(ctx, env, params.Entry{
		Collection: "a",
		Name:       "b",
		Kind:       params.Param,
		Value:      "v",
	}))
	must(t, l.Set(ctx, env, params.Entry{
		Collection: "a",
		Name:       "b",
		Kind:       params.Secret,
		Value:      "v",
	}))
}

// B35: a merge next to a masked secret succeeds and keeps it.
func TestMergeKeepsSecret(t *testing.T) {
	l := params.New(servicetest.Store(t).Params)
	must(t, l.Set(ctx, stack, params.Entry{
		Collection: "db",
		Name:       "password",
		Kind:       params.Secret,
		Value:      "hunter2",
	}))
	must(t, l.Merge(ctx, stack, []params.Entry{
		{
			Collection: "db",
			Name:       "password",
			Kind:       params.Secret,
		}, // masked in the listing, sent back empty
		{
			Collection: "db",
			Name:       "user",
			Kind:       params.Param,
			Value:      "app",
		},
	}))
	vals, _ := l.Values(ctx, stack, true)
	if vals["db.password"].V != "hunter2" || vals["db.user"].V != "app" {
		t.Errorf("after merge: %v", vals)
	}
	if err := l.Set(ctx, stack, params.Entry{Collection: "Bad.Name", Name: "x", Kind: params.Param}); err == nil {
		t.Error("bad collection name accepted")
	}
}

// B37: a reader without the permission never has a secret loaded. The secret's
// ciphertext is corrupted: decrypting it would fail, so a clean list proves it
// was never read.
func TestSecretsNeverLoaded(t *testing.T) {
	st := servicetest.Store(t)
	l := params.New(st.Params)
	must(t, l.Set(ctx, env, params.Entry{
		Collection: "c",
		Name:       "s",
		Kind:       params.Secret,
		Value:      "x",
	}))
	must(t, l.Set(ctx, env, params.Entry{
		Collection: "c",
		Name:       "p",
		Kind:       params.Param,
		Value:      "y",
	}))
	if _, err := st.DB().Exec(`UPDATE params SET value = 'garbage' WHERE kind = 'secret'`); err != nil {
		t.Fatal(err)
	}
	ps, err := l.List(ctx, env, false)
	if err != nil || len(ps) != 1 || ps[0].Name != "p" {
		t.Errorf("list without secrets = %+v, %v", ps, err)
	}
	if _, err := l.List(ctx, env, true); err == nil {
		t.Error("the corrupted secret decrypted: the test proves nothing")
	}
}

// B37: Masked names a secret with its value blank, still never decrypting it.
func TestMaskedNeverLoadsSecrets(t *testing.T) {
	st := servicetest.Store(t)
	l := params.New(st.Params)
	must(t, l.Set(ctx, env, params.Entry{Collection: "c", Name: "s", Kind: params.Secret, Value: "x"}))
	must(t, l.Set(ctx, env, params.Entry{Collection: "c", Name: "p", Kind: params.Param, Value: "y"}))
	if _, err := st.DB().Exec(`UPDATE params SET value = 'garbage' WHERE kind = 'secret'`); err != nil {
		t.Fatal(err)
	}
	ps, err := l.Masked(ctx, env)
	if err != nil || len(ps) != 2 || ps[0].Value != "y" || ps[1].Name != "s" || ps[1].Value != "" {
		t.Errorf("masked = %+v, %v", ps, err)
	}
}

func snap() params.Snapshot {
	return params.Snapshot{
		EnvParams: map[string]params.Value{
			"email.sender": {V: "env@x.io"},
			"db.pass":      {V: "s3", Secret: true},
			"email.host":   {V: "smtp"},
			"domains.base": {V: "x.io"},
		},
		OrgParams: map[string]params.Value{"email.org_only": {V: "org"}},
		ServerParams: map[string]params.Value{
			"s3.secret_key": {V: "sk", Secret: true},
			"s3.region":     {V: "eu"},
		},
		Env:     "dev",
		Stackr:  map[string]string{params.ProxyIP: "10.0.0.1"},
		Backups: map[string]string{"s3-main": "s3://b"},
		Self:    params.Source{Outputs: map[string]string{"host": "api"}},
		Tiles: map[string]params.Source{
			"api-db": {
				Slice:    true,
				Attached: true,
				Network:  "net-pg",
				Outputs:  map[string]string{"url": "pg://api-db"},
			},
			"mq": {
				Slice:   true,
				Outputs: map[string]string{"url": "amqp://mq"},
			},
			"api": {
				Outputs: params.Endpoint{Alias: "api", Port: 80}.Outputs(),
			},
			"pg": {Operated: true},
		},
	}
}

// B5 plus the grammar: one row per ref shape, where it sits, and the answer.
func TestResolve(t *testing.T) {
	for _, c := range []struct {
		where params.Where
		in    string
		want  string // "" with err set
		err   string // substring; "unset" means errs.Unset
	}{
		{params.InEnv, "plain", "plain", ""},
		{params.InEnv, "${{ params.email.sender }}", "env@x.io", ""}, // B5
		{params.InEnv, "${{params.email.host}}", "smtp", ""},
		{params.InEnv, "${{ params.email.org_only }}", "", "unset"},   // B5: never reaches org
		{params.InEnv, "${{ org.params.email.org_only }}", "org", ""}, // deliberately
		{params.InEnv, "${{ params.email.nope }}", "", "unset"},
		{params.InEnv, "${{ self.host }}", "api", ""},
		{params.InEnv, "${{ tile.api-db.url }}", "pg://api-db", ""},
		{params.InEnv, "${{ tile.api-db.DATABASE_URL }}", "", `api-db publishes no output named "DATABASE_URL"; valid: url`},
		{params.InEnv, "${{ self.nope }}", "", "valid: host"},
		{params.InEnv, "${{ tile.mq.url }}", "", "slice mq is not bound to this tile"},
		{params.InEnv, "${{ tile.api-db.database-url }}", "", "not a valid name"},
		{params.InEnv, "${{ tile.api.url }}", "http://api:80", ""},
		{params.InEnv, "${{ tile.api.public_url }}", "", "no output"},
		{params.InEnv, "${{ tile.ghost.url }}", "", "no tile"},
		{params.InEnv, "${{ tile.pg.url }}", "", "pg is an operated tile; refs read a slice cut from it"},
		{params.InEnv, "${{ stack.cache.host }}", "", "stack.cache refs are gone; declare a slice tile, see DECIDE 194"},
		{params.InEnv, "${{ org.cache.host }}", "", "org.cache refs are gone; declare a slice tile, see DECIDE 194"},
		{params.InEnv, "${{ stackr.PROXY_IP }}", "10.0.0.1", ""},
		{params.InEnv, "${{ stackr.PROXY_CIDR }}", "", "only a tile with a domain"},
		{params.InEnv, "${{ stackr.HOME }}", "", "not a stackr value"},
		{params.InEnv, "${{ tile.params.url }}", "", "reserved"},
		{params.InEnv, "${{ env.x }}", "", "the only env ref"},
		{params.InEnv, "${{ env.name }}", "", "not allowed in env"},
		{params.InProvisionFrom, "infra:${{ env.name }}:pg-db", "infra:dev:pg-db", ""},
		{params.InProvisionFrom, "${{ params.email.host }}:dev:pg-db", "smtp:dev:pg-db", ""},
		{params.InProvisionFrom, "${{ tile.api.host }}:dev:pg-db", "", "not allowed in provision_from"},
		{params.InProvisionFrom, "${{ params.db.pass }}:dev:pg-db", "", "db.pass is a secret"},
		{params.InEnv, "${{ params.9mail.x }}", "", "not a valid collection"},
		{params.InEnv, "${{ org.backups.s3-main }}", "", "not allowed in env"},
		{params.InBackupDest, "${{ org.backups.s3-main }}", "s3://b", ""},
		{params.InBackupDest, "${{ params.email.host }}", "", "not allowed"},
		{params.InDomain, "api.${{ params.domains.base }}", "api.x.io", ""},
		{params.InDomain, "${{ params.db.pass }}", "", "is a secret"},
		{params.InDomain, "${{ tile.api.host }}", "", "not allowed in domain"},
		{params.InAllowList, "${{ params.email.host }}", "smtp", ""},
		{params.InAllowList, "${{ org.params.email.org_only }}", "org", ""},
		{params.InAllowList, "${{ params.db.pass }}", "", "is a secret"},
		{params.InAllowList, "${{ server.params.s3.region }}", "", "only in the server file"},
		{params.InAllowList, "${{ tile.api.host }}", "", "not allowed in allow_list"},
		// a gate login takes a secret or a variable, never a tile output
		{params.InGate, "${{ params.db.pass }}", "s3", ""},
		{params.InGate, "${{ params.email.sender }}", "env@x.io", ""},
		{params.InGate, "${{ tile.api.host }}", "", "not allowed in gate"},
		// server.params resolve in the server file and nowhere else
		{params.InServerFile, "${{ server.params.s3.secret_key }}", "sk", ""},
		{params.InServerFile, "a-${{server.params.s3.region}}", "a-eu", ""},
		{params.InServerFile, "${{ server.params.s3.nope }}", "", "unset"},
		{params.InServerFile, "${{ params.email.host }}", "", "not allowed in server_file"},
		{params.InServerFile, "${{ org.params.email.org_only }}", "", "not allowed in server_file"},
		{params.InServerFile, "${{ server.params.3s.x }}", "", "not a valid collection"},
		{params.InServerFile, "${{ server.s3.x }}", "", "want server.params"},
		{params.InEnv, "${{ server.params.s3.secret_key }}", "", "only in the server file"},
		{params.InCommand, "${{ server.params.s3.secret_key }}", "", "only in the server file"},
		{params.InDomain, "${{ server.params.s3.region }}", "", "only in the server file"},
		{params.InBackupDest, "${{ server.params.s3.region }}", "", "only in the server file"},
		{params.InProvisionFrom, "${{ server.params.s3.region }}", "", "only in the server file"},
		{params.InCommand, "run --db ${{ tile.api-db.url }} ${{ params.email.sender }}", "run --db pg://api-db env@x.io", ""},
		{params.InEnv, "${{ params.email.sender }}-${{ params.email.nope }}", "", "unset"}, // never half-expanded
	} {
		got, err := params.NewResolver(snap()).Expand(c.where, c.in)
		var unset errs.Unset
		switch {
		case c.err == "unset" && !errors.As(err, &unset):
			t.Errorf("%s %q = %q, %v; want unset", c.where, c.in, got, err)
		case c.err != "" && c.err != "unset" && (err == nil || !strings.Contains(err.Error(), c.err)):
			t.Errorf("%s %q = %q, %v; want error %q", c.where, c.in, got, err, c.err)
		case c.err == "" && (err != nil || got != c.want):
			t.Errorf("%s %q = %q, %v; want %q", c.where, c.in, got, err, c.want)
		case c.err != "" && got != "":
			t.Errorf("%s %q: an error still returned %q", c.where, c.in, got)
		}
	}
	rr := params.NewResolver(snap())
	_, _ = rr.Expand(params.InEnv, "${{ tile.api.host }} ${{ tile.api-db.url }}")
	if d, n := rr.Deps(), rr.Networks(); strings.Join(d, ",") != "api,api-db" || strings.Join(n, ",") != "net-pg" {
		t.Errorf("deps %v, networks %v", d, n)
	}
	var gone params.Removed
	if _, err := params.Parse("stack.cache.host"); !errors.As(err, &gone) || gone.Form != "stack.cache" {
		t.Errorf("stack ref = %v, want Removed", err)
	}
}

func TestExpandGatePlain(t *testing.T) {
	rr := params.NewResolver(params.Snapshot{EnvParams: map[string]params.Value{
		"db.pass": {V: "s3", Secret: true}, "email.sender": {V: "u"},
	}})
	for ref, plain := range map[string]bool{"${{ params.db.pass }}": false, "${{ params.email.sender }}": true} {
		if _, p, err := rr.ExpandGate(ref); err != nil || p != plain {
			t.Errorf("%s: plain %v, %v; want %v", ref, p, err, plain)
		}
	}
}

// The server file names the server params it reads; anything else is refused.
func TestServerRefs(t *testing.T) {
	keys, err := params.ServerRefs("${{ server.params.s3.secret_key }}:${{server.params.s3.region}}")
	if err != nil || strings.Join(keys, ",") != "s3.secret_key,s3.region" {
		t.Errorf("keys = %v, %v", keys, err)
	}
	if keys, err := params.ServerRefs("plain"); err != nil || len(keys) != 0 {
		t.Errorf("plain = %v, %v", keys, err)
	}
	for _, bad := range []string{
		"${{ params.s3.x }}", "${{ org.params.s3.x }}", "${{ server.params.3s.x }}", "${{ server.nope }}",
	} {
		if keys, err := params.ServerRefs(bad); err == nil || keys != nil {
			t.Errorf("%q = %v, %v; want a refusal", bad, keys, err)
		}
	}
}

// The server scope is a scope like the rest: its own rows, a secret masked.
func TestServerScope(t *testing.T) {
	l := params.New(servicetest.Store(t).Params)
	must(t, l.Merge(ctx, params.ServerScope, []params.Entry{
		{Collection: "s3", Name: "region", Kind: params.Param, Value: "eu"},
		{Collection: "s3", Name: "secret_key", Kind: params.Secret, Value: "sk"},
	}))
	must(t, l.Set(ctx, org, params.Entry{Collection: "s3", Name: "region", Kind: params.Param, Value: "us"}))
	ps, err := l.Masked(ctx, params.ServerScope)
	if err != nil || len(ps) != 2 {
		t.Fatalf("masked = %+v, %v", ps, err)
	}
	for _, p := range ps {
		if p.Kind == params.Secret && p.Value != "" {
			t.Errorf("masked secret carries %q", p.Value)
		}
	}
	vals, _ := l.Values(ctx, params.ServerScope, true)
	if vals["s3.region"].V != "eu" || vals["s3.secret_key"].V != "sk" {
		t.Errorf("server values = %v; the org row must not leak in", vals)
	}
	if orgVals, _ := l.Values(ctx, org, true); len(orgVals) != 1 {
		t.Errorf("org values = %v; a server row reached the org", orgVals)
	}
}

func TestGenerate(t *testing.T) {
	a, b := params.Generate(32), params.Generate(32)
	if len(a) != 32 || a == b ||
		strings.Trim(a, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789") != "" {
		t.Errorf("generate = %q, %q", a, b)
	}
}

func tierSnap() params.Snapshot {
	return params.Snapshot{
		Env: "dev", Tier: "dev",
		EnvParams: map[string]params.Value{"db.host": {V: "dev-db"}},
		OrgParams: map[string]params.Value{"db.pass": {V: "dev-pw", Secret: true}},
		Other: map[string]params.Block{
			"stack:prod": {Locked: true},
			"stack:test": {Values: map[string]params.Value{"db.host": {V: "test-db"}}},
			"stack:pr":   {Values: map[string]params.Value{"db.host": {V: "pr-db"}}},
			"org:prod":   {Locked: true},
			"org:test":   {Values: map[string]params.Value{"db.pass": {V: "test-pw", Secret: true}, "db.user": {V: "u"}}},
			"org:pr":     {Values: map[string]params.Value{"db.pass": {V: "pr-pw"}}},
		},
	}
}

func TestQualifiedParse(t *testing.T) {
	for _, c := range []struct {
		in   string
		kind params.Kind
		slug string
		env  string
		err  string
	}{
		{"params.db[prod].host", params.KindParam, "db", "prod", ""},
		{" org.params.db[pr].pass ", params.KindOrgParam, "db", "pr", ""},
		{"params.db.host", params.KindParam, "db", "", ""},
		{"params.db[].host", "", "", "", "want db[<env>]"},
		{"params.db[Prod].host", "", "", "", "want db[<env>]"},
		{"params.db[prod.host", "", "", "", "want db[<env>]"},
		{"params.db[a.b].host", "", "", "", "an [env] qualifier is only valid"},
		{"params.db.host[prod]", "", "", "", "not a valid name"},
		{"tile.api[prod].host", "", "", "", "an [env] qualifier is only valid"},
		{"self.host[prod]", "", "", "", "an [env] qualifier is only valid"},
		{"stackr.PROXY_IP[prod]", "", "", "", "an [env] qualifier is only valid"},
		{"org.backups.s3[prod]", "", "", "", "an [env] qualifier is only valid"},
		{"server.params.s3[prod].x", "", "", "", "an [env] qualifier is only valid"},
	} {
		r, err := params.Parse(c.in)
		switch {
		case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
			t.Errorf("%q = %+v, %v; want error %q", c.in, r, err, c.err)
		case c.err == "" && (err != nil || r.Kind != c.kind || r.Slug != c.slug || r.Env != c.env):
			t.Errorf("%q = %+v, %v", c.in, r, err)
		}
	}
	if got := params.Refs("a ${{ params.db[prod].host }} b ${{ org.params.db[pr].x }}"); len(got) != 2 || got[0] != "params.db[prod].host" {
		t.Errorf("Refs = %v", got)
	}
}

func TestQualifiedResolve(t *testing.T) {
	for _, c := range []struct {
		where params.Where
		in    string
		want  string
		err   string // substring; "unset:<param>" means errs.Unset
	}{
		{params.InEnv, "${{ params.db[dev].host }}", "dev-db", ""},       // own block
		{params.InEnv, "${{ org.params.db[dev].pass }}", "dev-pw", ""},   // own tier
		{params.InEnv, "${{ params.db[test].host }}", "test-db", ""},     // unlocked
		{params.InEnv, "${{ org.params.db[test].pass }}", "test-pw", ""}, // unlocked
		{params.InEnv, "${{ params.db[pr].host }}", "pr-db", ""},         // PR blocks
		{params.InEnv, "${{ org.params.db[pr].pass }}", "pr-pw", ""},     // PR blocks
		{params.InEnv, "${{ params.db[prod].host }}", "", "prod is locked; unlock it to read it from here"},
		{params.InEnv, "${{ org.params.db[prod].pass }}", "", "${{ org.params.db[prod].pass }}: prod is locked"},
		{params.InEnv, "${{ params.db[nope].host }}", "", "no env nope"},
		{params.InEnv, "${{ org.params.db[nope].pass }}", "", "no tier nope"},
		{params.InEnv, "${{ params.db[test].nope }}", "", "unset:db[test].nope"},
		{params.InEnv, "${{ org.params.db[test].nope }}", "", "unset:org.db[test].nope"},
		{params.InEnv, "${{ params.db[dev].nope }}", "", "unset:db[dev].nope"},
		{params.InDomain, "${{ org.params.db[test].pass }}", "", "is a secret"},
		{params.InDomain, "${{ org.params.db[test].user }}", "u", ""},
	} {
		got, err := params.NewResolver(tierSnap()).Expand(c.where, c.in)
		var unset errs.Unset
		switch {
		case strings.HasPrefix(c.err, "unset:"):
			if !errors.As(err, &unset) || unset.Param != strings.TrimPrefix(c.err, "unset:") {
				t.Errorf("%q = %q, %v; want unset %q", c.in, got, err, c.err)
			}
		case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
			t.Errorf("%q = %q, %v; want error %q", c.in, got, err, c.err)
		case c.err == "" && (err != nil || got != c.want):
			t.Errorf("%q = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
	// Off-tier: no own org block, so the tier name is looked up in Other.
	s := tierSnap()
	s.Tier = ""
	if _, err := params.NewResolver(s).Expand(params.InEnv, "${{ org.params.db[dev].pass }}"); err == nil || !strings.Contains(err.Error(), "no tier dev") {
		t.Errorf("off-tier own tier = %v", err)
	}
	// An own block is readable even when locked.
	s = tierSnap()
	s.Other["org:dev"] = params.Block{Locked: true}
	if got, err := params.NewResolver(s).Expand(params.InEnv, "${{ org.params.db[dev].pass }}"); err != nil || got != "dev-pw" {
		t.Errorf("own locked = %q, %v", got, err)
	}
}

// A slice's *_read outputs may need another network or host than the rest:
// a standby on the consumer's node (its network), or the primary's VIP under
// the read alias. The others keep the instance's own.
func TestReadOutputsHaveTheirOwnTarget(t *testing.T) {
	src := func(s params.Source) params.Snapshot {
		s.Slice, s.Attached = true, true
		s.Outputs = map[string]string{"url": "pg://db", "url_read": "pg://db-read", "host_read": "db-read"}
		return params.Snapshot{Tiles: map[string]params.Source{"db": s}}
	}
	for name, c := range map[string]struct {
		s           params.Source
		expr        string
		hosts, nets string
	}{
		"read on a standby's network": {params.Source{Host: "db:10.0.0.2", ReadNetwork: "net-pg"}, "${{ tile.db.url_read }}", "", "net-pg"},
		"read via the read alias":     {params.Source{Host: "db:10.0.0.2", ReadHost: "db-read:10.0.0.2"}, "${{ tile.db.host_read }}", "db-read:10.0.0.2", ""},
		"the rest keeps the primary":  {params.Source{Host: "db:10.0.0.2", ReadNetwork: "net-pg"}, "${{ tile.db.url }}", "db:10.0.0.2", ""},
		"same node: one network":      {params.Source{Network: "net-pg"}, "${{ tile.db.url_read }}", "", "net-pg"},
	} {
		rr := params.NewResolver(src(c.s))
		if _, err := rr.Expand(params.InEnv, c.expr); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if h, n := strings.Join(rr.Hosts(), ","), strings.Join(rr.Networks(), ","); h != c.hosts || n != c.nets {
			t.Errorf("%s: hosts %q networks %q, want %q %q", name, h, n, c.hosts, c.nets)
		}
	}
}

// The stamp changes on every write, so a parked job re-runs once a value lands.
func TestStampChangesOnWrite(t *testing.T) {
	l := params.New(servicetest.Store(t).Params)
	a, err := l.Stamp(ctx)
	must(t, err)
	must(t, l.Set(ctx, env, params.Entry{Collection: "app", Name: "k", Kind: params.Secret, Value: "v"}))
	b, err := l.Stamp(ctx)
	must(t, err)
	if a == b {
		t.Fatalf("stamp unchanged after a write: %q", a)
	}
}
