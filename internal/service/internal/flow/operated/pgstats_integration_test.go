//go:build integration

// Role passwords never show in the top statements: the ones stackr runs are
// not recorded, and ones recorded before are hidden and then cleared. Real
// postgres, oldest and newest supported majors.
package operated

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestTopStatementsHoldNoPassword(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("no docker")
	}
	for _, r := range []PGRelease{PGReleases[0], PGReleases[len(PGReleases)-1]} {
		major := fmt.Sprint(r.Major)
		t.Run("pg"+major, func(t *testing.T) { topPasswordCheck(t, major, true) })
		t.Run("pg"+major+"-not-loaded", func(t *testing.T) { topPasswordCheck(t, major, false) })
	}
}

func topPasswordCheck(t *testing.T, major string, loaded bool) {
	name := fmt.Sprintf("stkr-it-top-%s-%d", major, time.Now().UnixNano())
	args := []string{"run", "-d", "--name", name,
		"-e", "POSTGRES_USER=stackr", "-e", "POSTGRES_PASSWORD=admin", "postgres:" + major}
	if loaded {
		args = append(args, "-c", "shared_preload_libraries=pg_stat_statements",
			// a user's own log settings, at their most talkative
			"-c", "log_statement=all", "-c", "log_min_duration_statement=0",
			"-c", "log_min_duration_sample=0", "-c", "log_transaction_sample_rate=1")
	}
	if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
		t.Skipf("no postgres:%s container: %v %s", major, err, out)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "-v", name).Run() })
	i := Instance{AdminUser: "stackr", AdminPassword: "admin", AdminDB: "postgres"}
	run := func(argv []string, in ...string) (string, error) {
		cmd := exec.Command("docker", append([]string{"exec", "-i", name}, argv...)...)
		cmd.Stdin = strings.NewReader(strings.Join(in, ""))
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		if err := cmd.Run(); err != nil {
			return out.String(), fmt.Errorf("%w: %s", err, errb.String())
		}
		return out.String(), nil
	}
	x := Tools{
		Exec:   func(_ context.Context, argv []string) (string, error) { return run(argv) },
		ExecIn: func(_ context.Context, argv []string, in string) (string, error) { return run(argv, in) },
	}
	ctx := context.Background()
	for end := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
		if _, err := run([]string{"env", "PGPASSWORD=admin", "psql", "-h", "127.0.0.1", "-U", "stackr", "-d", "postgres", "-c", "SELECT 1"}); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("postgres never came up")
		}
	}
	// plain psql, without the session settings stackr adds
	raw := func(db, sql string) string {
		t.Helper()
		out, err := run([]string{"psql", "-U", "stackr", "-d", db, "-v", "ON_ERROR_STOP=1", "-tA", "-c", sql})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	s := Slice{Name: "own_db", User: "own_db", Password: "own-secret"}
	app := Grant{User: "own_app", Password: "app-secret", Access: "write"}
	if loaded {
		raw("postgres", `CREATE ROLE seed_admin LOGIN PASSWORD 'seeded-admin-secret'`)
	}
	if err := (pg{}).Provision(ctx, i, s, x); err != nil {
		t.Fatal(err)
	}
	if !loaded {
		if err := (pg{}).Bind(ctx, i, s, app, "", nil, x); err != nil {
			t.Fatal(err)
		}
		return
	}
	raw(s.Name, "create user seed_user\n password\t'seeded-slice-secret'")
	raw(s.Name, `DO $$ BEGIN ALTER ROLE seed_user WITH ENCRYPTED PASSWORD 'seeded-do-secret'; END $$`)
	raw(s.Name, `CREATE TABLE app_users (email text, password text)`)
	raw(s.Name, `INSERT INTO app_users VALUES ('a@b.c', 'x')`)
	normal := `/* create user */ SELECT email, password, pg_sleep(0.3) FROM app_users WHERE password = 'x'`
	raw(s.Name, normal)
	if err := (pg{}).Bind(ctx, i, s, app, "", nil, x); err != nil {
		t.Fatal(err)
	}

	all := `SELECT coalesce(string_agg(query, E'\n'), '') FROM pg_stat_statements`
	noSecret := func(when, text string) {
		t.Helper()
		for _, secret := range []string{"seeded-admin-secret", "seeded-slice-secret", "seeded-do-secret", "own-secret", "app-secret"} {
			if strings.Contains(text, secret) {
				t.Errorf("%s: holds %s", when, secret)
			}
		}
	}
	top := func(when string) {
		t.Helper()
		var text []string
		for _, q := range ParsePGTop(raw(s.Name, fmt.Sprintf(PGStatsTopSQL, "'own_db'"))) {
			text = append(text, q.Text)
		}
		joined := strings.Join(text, "\n")
		noSecret(when, joined)
		if !strings.Contains(joined, "pg_sleep") {
			t.Errorf("%s: the app's query is not listed:\n%s", when, joined)
		}
	}
	// recorded by an older stackr: hidden at once
	if got := raw(s.Name, all); !strings.Contains(got, "seeded-do-secret") {
		t.Fatalf("the leak was not seeded:\n%s", got)
	}
	top("before a deploy")
	// and gone after the next provision, nothing else with it
	if err := (pg{}).Provision(ctx, i, s, x); err != nil {
		t.Fatal(err)
	}
	if err := (pg{}).Bind(ctx, i, s, app, "write", nil, x); err != nil {
		t.Fatal(err)
	}
	noSecret("pg_stat_statements after a deploy", raw(s.Name, all))
	top("after a deploy")
	// a restore replays the roles with their password hashes, unrecorded
	dump, err := run(pg{}.Backup("dump", i))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dump, "SCRAM-SHA-256") {
		t.Fatal("the dump holds no password hash")
	}
	if _, err := run(pg{}.Restore("dump", "postgres", i), dump); err != nil {
		t.Fatal(err)
	}
	if got := raw("postgres", `CREATE EXTENSION IF NOT EXISTS pg_stat_statements; `+all); strings.Contains(got, "SCRAM-SHA-256") {
		t.Errorf("the restore recorded a password hash:\n%s", got)
	}
	log, err := exec.Command("docker", "logs", name).CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "seeded-do-secret") {
		t.Fatal("the server log is not talkative: this proves nothing")
	}
	for _, secret := range []string{"own-secret", "app-secret", "SCRAM-SHA-256"} {
		if strings.Contains(string(log), secret) {
			t.Errorf("the server log holds %s", secret)
		}
	}
}
