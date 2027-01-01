package db_test

import (
	"slices"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

type stmt struct {
	sql  string
	args []any
}

func execAll(t *testing.T, db *sqlx.DB, stmts []stmt) {
	t.Helper()
	for _, q := range stmts {
		if _, err := db.Exec(q.sql, q.args...); err != nil {
			t.Fatalf("%s: %v", q.sql, err)
		}
	}
}

func count(t *testing.T, db *sqlx.DB, table string) int {
	t.Helper()
	var n int
	if err := db.Get(&n, "SELECT count(*) FROM "+table); err != nil {
		t.Fatal(err)
	}
	return n
}

// tileWithDomains is tile api in shop/dev with two domains: one named by the
// stack's resource, one by the org's.
func tileWithDomains(now time.Time) []stmt {
	return []stmt{
		{`INSERT INTO domain_resources VALUES ('dr0','instance',NULL,NULL,'example.com',0,'',0,?)`, []any{now}},
		{`INSERT INTO domain_resources VALUES ('dr1','org','o1',NULL,'acme.example.com',0,'',1,?)`, []any{now}},
		{`INSERT INTO domain_resources VALUES ('dr2','stack',NULL,'s1','shop.io',0,'',1,?)`, []any{now}},
		{`INSERT INTO tiles VALUES ('t1','s1','e1','api','api','image','','','nginx:1','','','','{}','','','',80,'','','','',0,0,0,0,0,0,'',0,0,'','','','','',1,'manual','','','',0,0,NULL,NULL,NULL,'[]',?,?,'',0,NULL,NULL,NULL,NULL,'[]',NULL,'[]',0,0,0,0,'','','','')`, []any{now, now}},
		{`INSERT INTO domains VALUES ('dm1','t1','api.shop.io','/',80,1,0,'',1,'dr2',0,'{}','',?,'[]','')`, []any{now}},
		{`INSERT INTO domains VALUES ('dm2','t1','api.shop.acme.example.com','/',80,1,0,'',1,'dr1',1,'{}','',?,'[]','')`, []any{now}},
	}
}

// An org delete removes everything under it through SQL alone: FK cascades
// for real parent ids, triggers for the polymorphic scopes.
func TestOrgDeleteCascades(t *testing.T) {
	t.Parallel()
	db := servicetest.Store(t).DB()
	now := time.Now()
	execAll(t, db, []stmt{
		{`INSERT INTO users VALUES ('u1','a@b.c','h','n','user',1,'','system',?,?,'')`, []any{now, now}},
		{`INSERT INTO orgs VALUES ('o1','Acme','acme','','','{}',NULL,'',?,'','','','',0,NULL,'')`, []any{now}},
		{`INSERT INTO org_members VALUES ('m1','o1','u1','owner',?)`, []any{now}},
		{`INSERT INTO invites VALUES ('i1','o1','x@y.z','owner','u1',?,?,NULL)`, []any{now, now}},
		{`INSERT INTO api_keys (id, user_id, org_id, name, token_hash, created_at) VALUES ('k1','u1','o1','ci','hash',?)`, []any{now}},
		{`INSERT INTO stacks VALUES ('s1','o1','Shop','shop','','{}','','','','',?,NULL)`, []any{now}},
		{`INSERT INTO environments VALUES ('e1','s1','Dev','dev','static',NULL,'{}','',0,'net',NULL,'branch','main',1,?,1,'','','',NULL)`, []any{now}},
		{`INSERT INTO params VALUES ('p1','org','o1','email','key','secret','enc1:x',?,?)`, []any{now, now}},
		{`INSERT INTO params VALUES ('p3','env','e1','email','key','secret','enc1:x',?,?)`, []any{now, now}},
		{`INSERT INTO tiers VALUES ('ti1','o1','prod',0,1,?,'',NULL)`, []any{now}},
		{`INSERT INTO params VALUES ('p4','tier','ti1','email','key','secret','enc1:x',?,?)`, []any{now, now}},
		{`INSERT INTO params VALUES ('p5','org_pr','o1','email','key','secret','enc1:x',?,?)`, []any{now, now}},
		{`INSERT INTO params VALUES ('p6','stack_pr','s1','email','key','secret','enc1:x',?,?)`, []any{now, now}},
		{`INSERT INTO volumes VALUES ('v1','env','e1',NULL,'pgdata','vol',NULL,?,'',NULL,0,'')`, []any{now}},
		{`INSERT INTO positions VALUES ('org','o1','stack:s1',0,0), ('stack','s1','env:e1',0,0), ('env','e1','tile:api',0,0)`, nil},
		{`INSERT INTO annotations VALUES ('a1','org','o1','note',0,0,160,60,'hi',?), ('a2','env','e1','box',0,0,90,90,'',?)`, []any{now, now}},
		{`INSERT INTO credentials VALUES ('c1','o1','hub','https://r','u','enc1:x',?)`, []any{now}},
		{`INSERT INTO connectors (id, org_id, kind, name, host, settings, created_at, share_all, capabilities, checked_at, check_error) VALUES ('g1','o1','github','gh','github.com','enc1:x',?,0,'["git"]',NULL,'')`, []any{now}},
		{`INSERT INTO backup_destinations VALUES ('d1','o1','s3','b','e','r','b','a','enc1:x','enc1:y',0,?,'','','','')`, []any{now}},
		{`INSERT INTO org_config_plans VALUES ('op1','o1','abc','no changes','{}','clean','',?,NULL,'[]',0)`, []any{now}},
	})
	execAll(t, db, tileWithDomains(now))

	if _, err := db.Exec(`DELETE FROM orgs WHERE id = 'o1'`); err != nil {
		t.Fatal(err)
	}

	for _, table := range []string{
		"org_members",
		"invites",
		"api_keys",
		"stacks",
		"environments",
		"tiers",
		"tiles",
		"domains",
		"params",
		"credentials",
		"connectors",
		"backup_destinations",
		"positions",
		"annotations",
		"org_config_plans",
	} {
		if n := count(t, db, table); n != 0 {
			t.Errorf("%s: %d rows left after org delete", table, n)
		}
	}
	if n := count(t, db, "volumes"); n != 1 {
		t.Errorf("volumes = %d after org delete, want the env volume kept as an orphan", n)
	}
	if n := count(t, db, "volumes WHERE orphaned_at IS NOT NULL"); n != 1 {
		t.Errorf("the surviving volume is not marked orphaned")
	}
	if n := count(t, db, "domain_resources"); n != 1 {
		t.Errorf("domain_resources = %d after org delete, want the instance row alone", n)
	}
	if n := count(t, db, "users"); n != 1 {
		t.Errorf("users = %d; an org delete must not remove its members' accounts", n)
	}
}

// A stack delete takes its own resource and its tiles' domains, even one
// named by the org's resource, and leaves the org's resource standing.
func TestStackDeleteCascades(t *testing.T) {
	t.Parallel()
	db := servicetest.Store(t).DB()
	now := time.Now()
	execAll(t, db, []stmt{
		{`INSERT INTO orgs VALUES ('o1','Acme','acme','','','{}',NULL,'',?,'','','','',0,NULL,'')`, []any{now}},
		{`INSERT INTO stacks VALUES ('s1','o1','Shop','shop','','{}','','','','',?,NULL)`, []any{now}},
		{`INSERT INTO environments VALUES ('e1','s1','Dev','dev','static',NULL,'{}','',0,'net',NULL,'branch','main',1,?,1,'','','',NULL)`, []any{now}},
	})
	execAll(t, db, tileWithDomains(now))

	if _, err := db.Exec(`DELETE FROM stacks WHERE id = 's1'`); err != nil {
		t.Fatal(err)
	}

	for _, table := range []string{"environments", "tiles", "domains"} {
		if n := count(t, db, table); n != 0 {
			t.Errorf("%s: %d rows left after stack delete", table, n)
		}
	}
	var left []string
	if err := db.Select(&left, `SELECT id FROM domain_resources ORDER BY id`); err != nil {
		t.Fatal(err)
	}
	if len(left) != 2 || left[0] != "dr0" || left[1] != "dr1" {
		t.Errorf("domain_resources after stack delete = %v, want [dr0 dr1]", left)
	}
}

// A resource a domain names cannot go; the level must match the owner.
func TestDomainResourceGuards(t *testing.T) {
	t.Parallel()
	db := servicetest.Store(t).DB()
	now := time.Now()
	execAll(t, db, []stmt{
		{`INSERT INTO orgs VALUES ('o1','Acme','acme','','','{}',NULL,'',?,'','','','',0,NULL,'')`, []any{now}},
		{`INSERT INTO stacks VALUES ('s1','o1','Shop','shop','','{}','','','','',?,NULL)`, []any{now}},
		{`INSERT INTO environments VALUES ('e1','s1','Dev','dev','static',NULL,'{}','',0,'net',NULL,'branch','main',1,?,1,'','','',NULL)`, []any{now}},
	})
	execAll(t, db, tileWithDomains(now))

	if _, err := db.Exec(`DELETE FROM domain_resources WHERE id = 'dr1'`); err == nil {
		t.Error("deleted a resource a domain names")
	}
	if _, err := db.Exec(`DELETE FROM domain_resources WHERE id = 'dr0'`); err != nil {
		t.Errorf("an unnamed resource: %v", err)
	}

	for _, bad := range []string{
		`INSERT INTO domain_resources VALUES ('x1','instance','o1',NULL,'x1.io',0,'',1,?)`,
		`INSERT INTO domain_resources VALUES ('x2','org',NULL,NULL,'x2.io',0,'',1,?)`,
		`INSERT INTO domain_resources VALUES ('x3','org','o1','s1','x3.io',0,'',1,?)`,
		`INSERT INTO domain_resources VALUES ('x4','stack','o1',NULL,'x4.io',0,'',1,?)`,
		`INSERT INTO domain_resources VALUES ('x5','zone',NULL,NULL,'x5.io',0,'',1,?)`,
		`INSERT INTO domain_resources VALUES ('x6','stack',NULL,'s1','shop.io',0,'',1,?)`,
	} {
		if _, err := db.Exec(bad, now); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

// tileRow is a tiles row in shop/dev named id; from and access are the
// slice columns (nil = NULL); on_remove is NULL.
func tileRow(id, kind string, from, access any, now time.Time) stmt {
	return stmt{
		`INSERT INTO tiles VALUES (?,'s1','e1',?,?,?,'','','','','','','{}','','','',0,'','','','',0,0,0,0,0,0,'',0,0,'','','','','',1,'manual','','','',0,0,?,?,NULL,'[]',?,?,'',0,NULL,NULL,NULL,NULL,'[]',NULL,'[]',0,0,0,0,'','','','')`,
		[]any{id, id, id, kind, from, access, now, now},
	}
}

// sliceWorld is shop/dev with instance tile pg, slice tile api-db on it,
// and consumers api (write) and reporter (read) bound to the slice.
func sliceWorld(t *testing.T) *sqlx.DB {
	t.Helper()
	db := servicetest.Store(t).DB()
	now := time.Now()
	execAll(t, db, []stmt{
		{`INSERT INTO orgs VALUES ('o1','Acme','acme','','','{}',NULL,'',?,'','','','',0,NULL,'')`, []any{now}},
		{`INSERT INTO stacks VALUES ('s1','o1','Shop','shop','','{}','','','','',?,NULL)`, []any{now}},
		{`INSERT INTO environments VALUES ('e1','s1','Dev','dev','static',NULL,'{}','',0,'net',NULL,'branch','main',1,?,1,'','','',NULL)`, []any{now}},
		tileRow("pg", "operated", nil, nil, now),
		tileRow("api-db", "slice", "infra:${{ env.name }}:pg", "write", now),
		tileRow("api", "image", nil, nil, now),
		tileRow("reporter", "cron", nil, nil, now),
		{`INSERT INTO operated_instances (id, tile_id, engine, allow, env_pairs, admin_user, admin_password, endpoint, created_at, pitr_days, settings, major, pooler_password, repl_password, prefer_sync, sync_limit_ms, sync_required, archive_epoch, preload, extensions, ext_build) VALUES ('mi1','pg','postgres','["acme:shop:*"]','{"dev":"dev"}','stackr','x','',?,0,'{}',0,'','',0,10,0,0,'[]','[]','{}')`, []any{now}},
		{`INSERT INTO provisions (id, tile_id, instance_id, db_name, db_user, db_password, public, created_at) VALUES ('pr1','api-db','mi1','api_db','api_db','x',0,?)`, []any{now}},
		{`INSERT INTO bindings (id, provision_id, consumer_tile_id, access, db_user, db_password, outputs, created_at) VALUES ('b1','pr1','api','write','api_db_api','x','{}',?)`, []any{now}},
		{`INSERT INTO bindings (id, provision_id, consumer_tile_id, access, db_user, db_password, outputs, created_at) VALUES ('b2','pr1','reporter','read','api_db_reporter','x','{}',?)`, []any{now}},
	})
	return db
}

func ids(t *testing.T, db *sqlx.DB, table string) []string {
	t.Helper()
	var out []string
	if err := db.Select(&out, "SELECT id FROM "+table+" ORDER BY id"); err != nil {
		t.Fatal(err)
	}
	return out
}

// A slice's rows go with whatever they hang off: a consumer takes its own
// binding, the slice tile its provision and every binding, the instance (or
// its tile, or the org) everything cut from it.
func TestSliceCascades(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		del        string
		provisions []string
		bindings   []string
	}{
		{"consumer tile", `DELETE FROM tiles WHERE id = 'reporter'`, []string{"pr1"}, []string{"b1"}},
		{"slice tile", `DELETE FROM tiles WHERE id = 'api-db'`, nil, nil},
		{"instance", `DELETE FROM operated_instances WHERE id = 'mi1'`, nil, nil},
		{"instance tile", `DELETE FROM tiles WHERE id = 'pg'`, nil, nil},
		{"org", `DELETE FROM orgs WHERE id = 'o1'`, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := sliceWorld(t)
			if _, err := db.Exec(tc.del); err != nil {
				t.Fatal(err)
			}
			if got := ids(t, db, "provisions"); !slices.Equal(got, tc.provisions) {
				t.Errorf("provisions = %v, want %v", got, tc.provisions)
			}
			if got := ids(t, db, "bindings"); !slices.Equal(got, tc.bindings) {
				t.Errorf("bindings = %v, want %v", got, tc.bindings)
			}
		})
	}
}

// The slice schema refuses what it can: a second provision on one slice
// tile, a second binding per consumer, access outside read and write.
func TestSliceGuards(t *testing.T) {
	t.Parallel()
	db := sliceWorld(t)
	now := time.Now()
	for _, bad := range []stmt{
		{`INSERT INTO provisions (id, tile_id, instance_id, db_name, db_user, db_password, public, created_at) VALUES ('pr2','api-db','mi1','x','x','x',0,?)`, []any{now}},
		{`INSERT INTO bindings (id, provision_id, consumer_tile_id, access, db_user, db_password, outputs, created_at) VALUES ('b3','pr1','api','read','u','x','{}',?)`, []any{now}},
		{`INSERT INTO bindings (id, provision_id, consumer_tile_id, access, db_user, db_password, outputs, created_at) VALUES ('b4','pr1','pg','admin','u','x','{}',?)`, []any{now}},
		tileRow("bad", "slice", "infra:dev:pg", "admin", now),
	} {
		if _, err := db.Exec(bad.sql, bad.args...); err == nil {
			t.Errorf("accepted %s %v", bad.sql, bad.args)
		}
	}
}
