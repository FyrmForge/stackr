package opfile_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/opfile"
)

// valkeyFile is operators/valkey.yml. This test lives under internal/ because
// the internal package rule does not let operators/ import opfile.
const valkeyFile = "../../../../operators/valkey.yml"

const dockerEnv = "STACKR_DOCKER_TEST"

func loadValkey(t *testing.T) *opfile.File {
	t.Helper()
	data, err := os.ReadFile(valkeyFile)
	if err != nil {
		t.Fatal(err)
	}
	f, err := opfile.Parse(data, nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return f
}

func TestValkeyFileParses(t *testing.T) {
	t.Parallel()
	f := loadValkey(t)
	if f.Name != "valkey" || f.Start == nil || f.Slices.Noun != "database" || f.Slices.First != 1 || f.Slices.Max != 63 {
		t.Fatalf("unexpected file: name %q slices %+v", f.Name, f.Slices)
	}
	for _, a := range []string{"ready", "slice_ensure", "slice_drop", "grant_ensure", "grant_drop", "observe"} {
		if _, ok := f.Actions[a]; !ok {
			t.Errorf("action %s missing", a)
		}
	}
	if got := f.ArgvSecrets(); len(got) != 0 {
		t.Errorf("actions that may put a secret on a command line: %v", got)
	}
	outs := f.Render(opfile.Values{User: "u1", Password: "pw", Host: "h", Port: 6379, Slot: 2, Slice: "s"})
	want := map[string]string{"url": "redis://u1:pw@h:6379/2", "host": "h", "port": "6379", "database": "2", "username": "u1", "password": "pw"}
	if len(outs) != len(want) {
		t.Fatalf("got %d outputs, want %d", len(outs), len(want))
	}
	for _, o := range outs {
		if want[o.Name] != o.Value {
			t.Errorf("output %s = %q, want %q", o.Name, o.Value, want[o.Name])
		}
		if o.Secret != (o.Name == "url" || o.Name == "password") {
			t.Errorf("output %s secret = %v", o.Name, o.Secret)
		}
	}
}

// ---- docker harness: runs only with STACKR_DOCKER_TEST=1 ----

type result struct {
	out, err string
	code     int
}

// dockerOut runs the docker CLI with vars added to its environment. Callers
// pass only the names of secret vars on the command line (-e NAME), so the
// value never shows in ps.
func dockerOut(t *testing.T, vars map[string]string, args ...string) (string, string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = os.Environ()
	for k, v := range vars {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return o.String(), e.String(), 0
	case errors.As(err, &ee):
		return o.String(), e.String(), ee.ExitCode()
	default:
		t.Fatalf("docker %s: %v", args[0], err)
		return "", "", -1
	}
}

func envArgs(vars map[string]string) []string {
	var out []string
	for k := range vars {
		out = append(out, "-e", k)
	}
	return out
}

type engine struct {
	t   *testing.T
	f   *opfile.File
	ctr string
	vol string
}

func newEngine(t *testing.T, f *opfile.File) *engine {
	t.Helper()
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	id := hex.EncodeToString(b)
	e := &engine{t: t, f: f, ctr: "stackr-vktest-c-" + id, vol: "stackr-vktest-v-" + id}
	t.Cleanup(func() {
		dockerOut(t, nil, "rm", "-f", e.ctr)
		dockerOut(t, nil, "volume", "rm", "-f", e.vol)
	})
	if _, se, c := dockerOut(t, nil, "volume", "create", e.vol); c != 0 {
		t.Fatalf("volume create: %s", se)
	}
	argv := f.Start.Argv()
	args := []string{"run", "-d", "--name", e.ctr, "-v", e.vol + ":/data", "--entrypoint", argv[0], f.Image}
	args = append(args, argv[1:]...)
	if _, se, c := dockerOut(t, nil, args...); c != 0 {
		t.Fatalf("docker run: %s", se)
	}
	e.waitReady()
	return e
}

func (e *engine) waitReady() {
	e.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		r := e.act("ready", nil)
		if r.code == 0 {
			return
		}
		if r.code != 10 || time.Now().After(deadline) {
			e.t.Fatalf("ready: exit %d: %s", r.code, r.err)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// act runs an action exactly as stackr does: sh -eu -c <script> in the container.
func (e *engine) act(name string, vars map[string]string) result {
	e.t.Helper()
	args := append([]string{"exec"}, envArgs(vars)...)
	args = append(args, e.ctr)
	args = append(args, e.f.Actions[name].Argv()...)
	o, se, c := dockerOut(e.t, vars, args...)
	return result{o, se, c}
}

func (e *engine) expect(what string, r result, code int) {
	e.t.Helper()
	if r.code != code {
		e.t.Fatalf("%s: exit %d, want %d: %s", what, r.code, code, r.err)
	}
}

// adminPW reads the admin password the start script wrote. It is only ever
// handed to valkey-cli through its environment.
func (e *engine) adminPW() string {
	e.t.Helper()
	o, se, c := dockerOut(e.t, nil, "exec", e.ctr, "sed", "-n", `s/^user admin on >\([0-9a-f]*\) .*/\1/p`, "/run/stackr/valkey.conf")
	pw := strings.TrimSpace(o)
	if c != 0 || len(pw) != 64 {
		e.t.Fatalf("admin password not found: %s", se)
	}
	return pw
}

// cli runs valkey-cli as user, with the password in its environment only.
// Output and error text come back together; err is set on a non-zero exit.
func (e *engine) cli(user, pw string, db int, args ...string) (string, error) {
	e.t.Helper()
	argv := []string{"exec", "-e", "VALKEYCLI_AUTH", e.ctr, "valkey-cli", "--user", user, "-e", "-n", strconv.Itoa(db)}
	argv = append(argv, args...)
	o, se, c := dockerOut(e.t, map[string]string{"VALKEYCLI_AUTH": pw}, argv...)
	if c != 0 {
		return o + se, fmt.Errorf("exit %d", c)
	}
	return o + se, nil
}

func (e *engine) admin(db int, args ...string) string {
	e.t.Helper()
	out, err := e.cli("admin", e.adminPW(), db, args...)
	if err != nil {
		e.t.Fatalf("admin %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(out)
}

// session is a long-lived valkey-cli on stdin, so a connection stays open
// across ACL changes. Commands and passwords travel on stdin, never argv.
type session struct {
	in    io.WriteCloser
	lines chan string
}

func (e *engine) open(user, pw string, db int) *session {
	e.t.Helper()
	cmd := exec.Command("docker", "exec", "-i", e.ctr, "valkey-cli")
	in, err := cmd.StdinPipe()
	if err != nil {
		e.t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		e.t.Fatal(err)
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	lines := make(chan string, 4096)
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			lines <- strings.TrimRight(sc.Text(), "\r")
		}
		close(lines)
	}()
	e.t.Cleanup(func() {
		in.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	s := &session{in: in, lines: lines}
	s.do("AUTH " + user + " " + pw)
	s.do("SELECT " + strconv.Itoa(db))
	return s
}

// do sends one command, then PING, and reads until the PONG. alive is false
// when the connection is gone, so a closed connection shows as no PONG.
func (s *session) do(cmd string) (replies []string, alive bool) {
	fmt.Fprintf(s.in, "%s\nPING\n", cmd)
	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case l, ok := <-s.lines:
			if !ok {
				return replies, false
			}
			if l == "PONG" {
				return replies, true
			}
			replies = append(replies, l)
		case <-timeout.C:
			return replies, false
		}
	}
}

// send writes one line without waiting for a reply, for SUBSCRIBE.
func (s *session) send(cmd string) {
	fmt.Fprintf(s.in, "%s\n", cmd)
}

// waitLine reads until a line equals want, or d passes.
func (s *session) waitLine(want string, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case l, ok := <-s.lines:
			if !ok {
				return false
			}
			if l == want {
				return true
			}
		case <-timer.C:
			return false
		}
	}
}

func hasLine(lines []string, sub string) bool {
	for _, l := range lines {
		if strings.Contains(l, sub) {
			return true
		}
	}
	return false
}

func mustNotContain(t *testing.T, what, text string, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if s != "" && strings.Contains(text, s) {
			t.Fatalf("%s shows a secret", what)
		}
	}
}

func slotVars(slot, id string) map[string]string {
	return map[string]string{"STACKR_SLOT": slot, "STACKR_SLICE_ID": id}
}

func grantVars(slot, id, user, access, pw string) map[string]string {
	v := slotVars(slot, id)
	v["STACKR_USER"] = user
	v["STACKR_ACCESS"] = access
	v["PASSWORD"] = pw
	return v
}

// fillDB writes n keys into database db as the admin, in one valkey-cli session.
func fillDB(t *testing.T, e *engine, db, n int) {
	t.Helper()
	var sb strings.Builder
	fmt.Fprintf(&sb, "SELECT %d\n", db)
	for i := 0; i < n; i++ {
		fmt.Fprintf(&sb, "SET key%d v\n", i)
	}
	cmd := exec.Command("docker", "exec", "-i", "-e", "VALKEYCLI_AUTH", e.ctr, "valkey-cli", "--user", "admin")
	cmd.Env = append(os.Environ(), "VALKEYCLI_AUTH="+e.adminPW())
	cmd.Stdin = strings.NewReader(sb.String())
	out, err := cmd.CombinedOutput()
	if err != nil || bytes.Contains(out, []byte("ERR")) {
		t.Fatalf("fill db %d: %v", db, err)
	}
}

func TestValkeyDocker(t *testing.T) {
	if os.Getenv(dockerEnv) != "1" {
		t.Skipf("set %s=1 to run against a real container", dockerEnv)
	}
	f := loadValkey(t)

	t.Run("actions", func(t *testing.T) {
		t.Parallel()
		e := newEngine(t, f)
		const pwA = "appA-secret-pass"
		for i := 0; i < 2; i++ {
			e.expect("ensure", e.act("slice_ensure", slotVars("1", "sliceA")), 0)
			e.expect("grant", e.act("grant_ensure", grantVars("1", "sliceA", "app1", "write", pwA)), 0)
			e.expect("observe", e.act("observe", nil), 0)
			e.expect("grant drop", e.act("grant_drop", grantVars("1", "sliceA", "app1", "", "")), 0)
			e.expect("slice drop", e.act("slice_drop", slotVars("1", "sliceA")), 0)
		}
		e.expect("ready", e.act("ready", nil), 0)

		// a used slot is refused for another id, and a bad slot is a failure
		e.expect("ensure", e.act("slice_ensure", slotVars("2", "sliceA")), 0)
		r := e.act("slice_ensure", slotVars("2", "sliceB"))
		e.expect("ensure other id", r, 20)
		if strings.TrimSpace(r.err) == "" || strings.Count(strings.TrimSpace(r.err), "\n") != 0 {
			t.Errorf("refusal reason is not one plain line: %q", r.err)
		}
		e.expect("grant other id", e.act("grant_ensure", grantVars("2", "sliceB", "app2", "read", "x-pass")), 20)
		e.expect("drop other id", e.act("slice_drop", slotVars("2", "sliceB")), 20)
		e.expect("slot 0", e.act("slice_ensure", slotVars("0", "sliceA")), 1)
		e.expect("slot 64", e.act("slice_ensure", slotVars("64", "sliceA")), 1)
		e.expect("reserved login", e.act("grant_ensure", grantVars("2", "sliceA", "admin", "read", "x-pass")), 20)

		// data with no owner is never taken
		e.admin(3, "SET", "orphan", "v")
		e.expect("ensure orphaned db", e.act("slice_ensure", slotVars("3", "sliceC")), 20)
		e.expect("drop orphaned db", e.act("slice_drop", slotVars("3", "sliceC")), 20)
		e.admin(3, "FLUSHDB")
		e.expect("drop slot 2", e.act("slice_drop", slotVars("2", "sliceA")), 0)

		// observe prints the three numbers
		o := e.act("observe", nil)
		e.expect("observe", o, 0)
		lines := strings.Split(strings.TrimSpace(o.out), "\n")
		if len(lines) > 20 {
			t.Errorf("observe prints %d lines", len(lines))
		}
		for _, l := range lines {
			if !regexp.MustCompile(`^[a-z][a-z0-9_]*=[0-9]+$`).MatchString(l) {
				t.Errorf("observe line %q is not NAME=number", l)
			}
		}
		for _, want := range []string{"used_memory=", "connected_clients=", "keys=", "evicted_keys=", "rdb_last_save_ok="} {
			if !hasLine(lines, want) {
				t.Errorf("observe lacks %s", want)
			}
		}
	})

	t.Run("isolation", func(t *testing.T) {
		t.Parallel()
		e := newEngine(t, f)
		const pwA, pwB = "appA-secret-pass", "appB-secret-pass"
		e.expect("ensure A", e.act("slice_ensure", slotVars("1", "sliceA")), 0)
		e.expect("ensure B", e.act("slice_ensure", slotVars("2", "sliceB")), 0)
		e.expect("grant A", e.act("grant_ensure", grantVars("1", "sliceA", "appa", "write", pwA)), 0)
		e.expect("grant B", e.act("grant_ensure", grantVars("2", "sliceB", "appb", "read", pwB)), 0)

		if _, err := e.cli("appa", pwA, 1, "SET", "k", "v1"); err != nil {
			t.Fatal("write login cannot write its own db")
		}
		// the two logins cannot reach each other's data
		if out, err := e.cli("appb", pwB, 1, "GET", "k"); err == nil || !strings.Contains(out, "NOPERM") {
			t.Errorf("B reads A's db: %q", out)
		}
		if out, err := e.cli("appb", pwB, 2, "SET", "x", "y"); err == nil || !strings.Contains(out, "NOPERM") {
			t.Errorf("read login writes: %q", out)
		}
		if out, err := e.cli("appa", pwA, 2, "GET", "k"); err == nil || !strings.Contains(out, "NOPERM") {
			t.Errorf("A reads B's db: %q", out)
		}
		if out, err := e.cli("appa", pwA, 0, "GET", "owner"); err == nil || !strings.Contains(out, "NOPERM") {
			t.Errorf("A reaches db 0: %q", out)
		}

		// access change on an open connection
		s := e.open("appa", pwA, 1)
		if r, _ := s.do("SET k v2"); !hasLine(r, "OK") {
			t.Fatalf("open write: %q", r)
		}
		e.expect("grant A read", e.act("grant_ensure", grantVars("1", "sliceA", "appa", "read", pwA)), 0)
		if r, alive := s.do("SET k v3"); !alive || !hasLine(r, "NOPERM") {
			t.Errorf("write after change to read: alive %v %q", alive, r)
		}
		if r, alive := s.do("GET k"); !alive || !hasLine(r, "v2") {
			t.Errorf("read after change: alive %v %q", alive, r)
		}

		// unbind closes an open connection
		b := e.open("appb", pwB, 2)
		if _, alive := b.do("GET x"); !alive {
			t.Fatal("open read connection dead before unbind")
		}
		e.expect("grant drop B", e.act("grant_drop", grantVars("2", "sliceB", "appb", "", "")), 0)
		if _, alive := b.do("GET x"); alive {
			t.Error("connection survived unbind")
		}
		e.expect("grant drop B again", e.act("grant_drop", grantVars("2", "sliceB", "appb", "", "")), 0)

		// drop leaves the other slice's data alone
		e.admin(2, "SET", "keep", "me")
		e.admin(2, "WAITAOF", "1", "0", "10000")
		e.expect("grant drop A", e.act("grant_drop", grantVars("1", "sliceA", "appa", "", "")), 0)
		e.expect("drop A", e.act("slice_drop", slotVars("1", "sliceA")), 0)
		if n := e.admin(1, "DBSIZE"); n != "0" {
			t.Errorf("db 1 after drop has %s keys", n)
		}
		if v := e.admin(2, "GET", "keep"); v != "me" {
			t.Errorf("B data after A drop: %q", v)
		}
		e.expect("ensure B again", e.act("slice_ensure", slotVars("2", "sliceB")), 0)
	})

	t.Run("forbidden", func(t *testing.T) {
		t.Parallel()
		e := newEngine(t, f)
		const pw, rpw = "appW-secret-pass", "appR-secret-pass"
		e.expect("ensure", e.act("slice_ensure", slotVars("1", "sliceA")), 0)
		e.expect("grant", e.act("grant_ensure", grantVars("1", "sliceA", "appw", "write", pw)), 0)
		e.expect("grant read", e.act("grant_ensure", grantVars("1", "sliceA", "appr", "read", rpw)), 0)
		e.admin(1, "SET", "k", "v")
		// blocked for both logins, whatever the database
		blocked := [][]string{
			{"FLUSHALL"}, {"FLUSHDB"}, {"CONFIG", "GET", "maxmemory"}, {"CONFIG", "SET", "maxmemory", "1"},
			{"ACL", "LIST"}, {"ACL", "SETUSER", "x"}, {"DEBUG", "SLEEP", "0"}, {"MODULE", "LIST"},
			{"SAVE"}, {"BGSAVE"}, {"BGREWRITEAOF"}, {"MIGRATE", "h", "1", "k", "0", "1"},
			{"SWAPDB", "0", "1"}, {"MOVE", "k", "0"}, {"CLUSTER", "INFO"}, {"MONITOR"},
			{"CLIENT", "KILL", "ID", "1"}, {"CLIENT", "LIST"}, {"CLIENT", "PAUSE", "1"},
			{"FUNCTION", "LOAD", "#!lua name=x\nredis.register_function('x', function() return 1 end)"},
			{"FUNCTION", "DELETE", "x"}, {"FUNCTION", "FLUSH"}, {"FUNCTION", "RESTORE", "x"},
			{"FUNCTION", "KILL"}, {"RESTORE", "x", "0", "x"}, {"RESTORE-ASKING", "x", "0", "x"},
			{"SCRIPT", "FLUSH"}, {"SCRIPT", "KILL"}, {"LATENCY", "LATEST"}, {"SLOWLOG", "GET"},
			{"SYNC"}, {"PSYNC", "?", "-1"}, {"REPLCONF", "listening-port", "1"},
			{"REPLICAOF", "NO", "ONE"}, {"SLAVEOF", "NO", "ONE"}, {"FAILOVER"}, {"SHUTDOWN", "NOSAVE"},
			{"SELECT", "2"}, {"COPY", "k", "k2", "DB", "2"},
		}
		for _, login := range []struct{ user, pw string }{{"appw", pw}, {"appr", rpw}} {
			var wg sync.WaitGroup
			for _, c := range blocked {
				wg.Add(1)
				go func() {
					defer wg.Done()
					out, err := e.cli(login.user, login.pw, 1, c...)
					if err == nil || !refused(out) {
						t.Errorf("%s: %v was not refused: %q", login.user, c[0], out)
					}
				}()
			}
			wg.Wait()
		}
		// what an app needs is allowed to the write login
		for _, c := range [][]string{{"PING"}, {"KEYS", "*"}, {"CLIENT", "SETNAME", "app"}, {"CLIENT", "ID"}, {"CLIENT", "GETNAME"},
			{"ACL", "WHOAMI"}, {"HELLO", "2"}, {"SCRIPT", "LOAD", "return 1"}, {"EVAL", "return 1", "0"},
			{"PUBLISH", "c", "m"}, {"PUBSUB", "NUMSUB", "c"}, {"COMMAND", "COUNT"}, {"INFO", "server"}, {"RESET"}} {
			if out, err := e.cli("appw", pw, 1, c...); err != nil {
				t.Errorf("write login refused %v: %q", c, out)
			}
		}
		// SORT and SORT_RO are allowed to the write login
		e.admin(1, "RPUSH", "srt", "3", "1", "2")
		if out, err := e.cli("appw", pw, 1, "SORT_RO", "srt"); err != nil || !strings.Contains(out, "1") {
			t.Errorf("SORT_RO: %v %q", err, out)
		}
		// the read login: reads, pub/sub without publish, and only EVAL_RO and FCALL_RO
		for _, c := range [][]string{{"GET", "k"}, {"KEYS", "*"}, {"SORT_RO", "srt"}, {"INFO", "server"}, {"COMMAND", "COUNT"}, {"PUBSUB", "CHANNELS"}, {"EVAL_RO", "return redis.call('GET', 'k')", "0"}} {
			if out, err := e.cli("appr", rpw, 1, c...); err != nil {
				t.Errorf("read login refused %v: %q", c, out)
			}
		}
		for _, c := range [][]string{{"SET", "k", "x"}, {"PUBLISH", "c", "m"}, {"EVAL", "return 1", "0"}, {"EVALSHA", "x", "0"}, {"SCRIPT", "LOAD", "return 1"}, {"FCALL", "x", "0"}, {"SORT", "srt", "STORE", "d"}} {
			if out, err := e.cli("appr", rpw, 1, c...); err == nil || !strings.Contains(out, "NOPERM") {
				t.Errorf("read login ran %v: %q", c, out)
			}
		}
	})

	t.Run("wall", func(t *testing.T) {
		t.Parallel()
		e := newEngine(t, f)
		const pwA, pwB, pwR = "appA-secret-pass", "appB-secret-pass", "appR-secret-pass"
		e.expect("ensure A", e.act("slice_ensure", slotVars("1", "sliceA")), 0)
		e.expect("ensure B", e.act("slice_ensure", slotVars("2", "sliceB")), 0)
		e.expect("grant A", e.act("grant_ensure", grantVars("1", "sliceA", "appa", "write", pwA)), 0)
		e.expect("grant B", e.act("grant_ensure", grantVars("2", "sliceB", "appb", "write", pwB)), 0)
		e.expect("grant R", e.act("grant_ensure", grantVars("1", "sliceA", "appr", "read", pwR)), 0)
		e.admin(2, "SET", "secret", "s")
		e.admin(1, "SET", "k", "v")
		e.admin(1, "SET", "w_1", "30")
		e.admin(1, "SET", "w_2", "10")
		e.admin(1, "SET", "w_3", "20")
		e.admin(1, "RPUSH", "l", "1", "2", "3")
		e.admin(1, "SET", "o_1", "one")
		e.admin(1, "SET", "o_2", "two")
		e.admin(1, "SET", "o_3", "three")

		// scripts: the same blocked calls, made from Lua
		for _, c := range []struct{ name, script string }{
			{"select", "return redis.pcall('SELECT', '2')"},
			{"copy", "return redis.pcall('COPY', 'k', 'k2', 'DB', '2')"},
			{"flushall", "return redis.pcall('FLUSHALL')"},
			{"config", "return redis.pcall('CONFIG', 'GET', 'maxmemory')"},
		} {
			out, _ := e.cli("appa", pwA, 1, "EVAL", c.script, "0")
			if !refused(out) {
				t.Errorf("script %s not refused: %q", c.name, out)
			}
		}
		// a key in db 2 is not there from db 1
		if out, err := e.cli("appa", pwA, 1, "EVAL", "return redis.pcall('GET', 'secret')", "0"); err != nil || strings.TrimSpace(out) != "" {
			t.Errorf("script read other db: %v %q", err, out)
		}
		// MULTI with the same calls
		multi := exec.Command("docker", "exec", "-i", "-e", "VALKEYCLI_AUTH", e.ctr, "valkey-cli", "--user", "appa", "-n", "1")
		multi.Env = append(os.Environ(), "VALKEYCLI_AUTH="+pwA)
		multi.Stdin = strings.NewReader("MULTI\nSELECT 2\nCOPY k k2 DB 2\nFLUSHALL\nCONFIG GET maxmemory\nEXEC\n")
		mo, _ := multi.CombinedOutput()
		if !refused(string(mo)) {
			t.Errorf("MULTI: %q", mo)
		}
		// FCALL: functions are shared, so the test loads them as admin
		lib := "#!lua name=vkwall\n" +
			"redis.register_function('try_select', function() return redis.pcall('SELECT', '2') end)\n" +
			"redis.register_function('try_flushall', function() return redis.pcall('FLUSHALL') end)\n" +
			"redis.register_function('try_config', function() return redis.pcall('CONFIG', 'GET', 'maxmemory') end)\n" +
			"redis.register_function('try_copy', function() return redis.pcall('COPY', 'k', 'k2', 'DB', '2') end)\n" +
			"redis.register_function('try_get_other', function() return redis.pcall('GET', 'secret') end)\n"
		e.admin(0, "FUNCTION", "LOAD", "REPLACE", lib)
		for _, fn := range []string{"try_select", "try_flushall", "try_config", "try_copy"} {
			if out, _ := e.cli("appa", pwA, 1, "FCALL", fn, "0"); !refused(out) {
				t.Errorf("fcall %s not refused: %q", fn, out)
			}
		}
		if out, err := e.cli("appa", pwA, 1, "FCALL", "try_get_other", "0"); err != nil || strings.TrimSpace(out) != "" {
			t.Errorf("fcall read other db: %v %q", err, out)
		}
		if got := e.admin(2, "GET", "secret"); got != "s" {
			t.Errorf("db 2 changed by the wall tests: %q", got)
		}
		if n := e.admin(2, "DBSIZE"); n != "1" {
			t.Errorf("db 2 has %s keys after the wall tests", n)
		}

		// read login: EVAL and FCALL are refused, EVAL_RO writes are refused
		if out, err := e.cli("appr", pwR, 1, "EVAL", "return 1", "0"); err == nil || !strings.Contains(out, "NOPERM") {
			t.Errorf("read login EVAL: %q", out)
		}
		if out, err := e.cli("appr", pwR, 1, "FCALL", "try_copy", "0"); err == nil || !strings.Contains(out, "NOPERM") {
			t.Errorf("read login FCALL: %q", out)
		}
		if out, err := e.cli("appr", pwR, 1, "EVAL_RO", "return redis.call('SET', 'x', 'y')", "0"); err == nil || strings.Contains(out, "OK") {
			t.Errorf("read login EVAL_RO wrote: %q", out)
		}
		if got := e.admin(1, "EXISTS", "x"); got != "0" {
			t.Errorf("EVAL_RO wrote a key: %s", got)
		}
		if out, err := e.cli("appr", pwR, 1, "EVAL_RO", "return redis.pcall('SELECT', '2')", "0"); err == nil || !refused(out) {
			t.Errorf("read login EVAL_RO select: %q", out)
		}

		// SORT with BY, GET and STORE stays in its database
		if out, err := e.cli("appa", pwA, 1, "SORT", "l", "BY", "w_*", "GET", "o_*", "STORE", "dst"); err != nil {
			t.Errorf("SORT: %v %q", err, out)
		}
		if got := e.admin(1, "LRANGE", "dst", "0", "-1"); got != "two\nthree\none" {
			t.Errorf("SORT STORE in db 1: %q", got)
		}
		if got := e.admin(2, "EXISTS", "dst"); got != "0" {
			t.Errorf("SORT STORE reached db 2: %s", got)
		}

		// one slice hears another slice's channel: known behaviour, locked here
		sub := e.open("appa", pwA, 1)
		sub.send("SUBSCRIBE bchan")
		if out, err := e.cli("appb", pwB, 2, "PUBLISH", "bchan", "hello"); err != nil || strings.TrimSpace(out) != "1" {
			t.Errorf("publish: %v %q", err, out)
		}
		if !sub.waitLine("hello", 5*time.Second) {
			t.Error("slice A did not hear slice B's channel")
		}
		// what the other slices can see: key counts per database, and channel names
		info, _ := e.cli("appa", pwA, 1, "INFO", "keyspace")
		t.Logf("INFO keyspace seen by a login: %s", strings.ReplaceAll(info, "\n", " | "))
		if !strings.Contains(info, "db2:keys=") {
			t.Errorf("INFO keyspace hides other databases: %q", info)
		}
		if chans, _ := e.cli("appa", pwA, 1, "PUBSUB", "CHANNELS"); !strings.Contains(chans, "bchan") {
			t.Errorf("PUBSUB CHANNELS hides another slice's channel: %q", chans)
		}
		// CLIENT INFO: appb holds a named connection open; appa's CLIENT INFO shows only appa's own
		held := e.open("appb", pwB, 2)
		held.send("CLIENT SETNAME secret-b")
		if list := e.admin(0, "CLIENT", "LIST"); !strings.Contains(list, "user=appb") {
			t.Fatalf("the held appb connection is not on the server: %q", list)
		}
		mine, _ := e.cli("appa", pwA, 1, "CLIENT", "INFO")
		if !strings.Contains(mine, "user=appa") || strings.Contains(mine, "appb") || strings.Contains(mine, "secret-b") {
			t.Errorf("CLIENT INFO for appa shows another login: %q", mine)
		}
		// keyspace notifications would tell other apps about keys: they stay off
		if got := e.admin(0, "CONFIG", "GET", "notify-keyspace-events"); got != "notify-keyspace-events" {
			t.Errorf("notify-keyspace-events is set: %q", got)
		}
	})

	t.Run("lifecycle", func(t *testing.T) {
		t.Parallel()
		e := newEngine(t, f)
		const pw = "appL-secret-pass"
		e.expect("ensure", e.act("slice_ensure", slotVars("1", "sliceA")), 0)
		e.expect("grant", e.act("grant_ensure", grantVars("1", "sliceA", "appl", "write", pw)), 0)
		e.admin(1, "SET", "k", "v")
		e.admin(1, "WAITAOF", "1", "0", "10000")
		if _, err := e.cli("appl", pw, 1, "GET", "k"); err != nil {
			t.Fatal("login not working before restart")
		}
		secrets := []string{pw, e.adminPW()}

		// no secret in inspect, the process list, logs or the server's environment
		inspect, _, _ := dockerOut(t, nil, "inspect", e.ctr)
		logs, _, _ := dockerOut(t, nil, "logs", e.ctr)
		ps, _, _ := dockerOut(t, nil, "exec", e.ctr, "ps", "-o", "pid,args")
		env, _, _ := dockerOut(t, nil, "exec", e.ctr, "cat", "/proc/1/environ")
		for name, text := range map[string]string{"inspect": inspect, "logs": logs, "ps": ps, "server env": env} {
			mustNotContain(t, name, text, secrets...)
		}

		for _, kind := range []string{"restart", "kill"} {
			old := e.adminPW()
			if kind == "restart" {
				dockerOut(t, nil, "restart", "-t", "5", e.ctr)
			} else {
				dockerOut(t, nil, "kill", e.ctr)
				dockerOut(t, nil, "start", e.ctr)
			}
			e.waitReady()
			if now := e.adminPW(); now == old {
				t.Errorf("%s: admin password did not change", kind)
			}
			if _, err := e.cli("appl", pw, 1, "GET", "k"); err == nil {
				t.Errorf("%s: login works before grant_ensure", kind)
			}
			if got := e.admin(1, "GET", "k"); got != "v" {
				t.Errorf("%s: data lost, got %q", kind, got)
			}
			e.expect("ensure after "+kind, e.act("slice_ensure", slotVars("1", "sliceA")), 0)
			e.expect("grant after "+kind, e.act("grant_ensure", grantVars("1", "sliceA", "appl", "write", pw)), 0)
			if _, err := e.cli("appl", pw, 1, "GET", "k"); err != nil {
				t.Errorf("%s: login not back after grant_ensure", kind)
			}
			e.admin(1, "WAITAOF", "1", "0", "10000")
		}

		// logins are never written to the data volume
		files, _, _ := dockerOut(t, nil, "exec", e.ctr, "find", "/data", "-name", "*acl*")
		if strings.TrimSpace(files) != "" {
			t.Errorf("ACL file in the data volume: %s", files)
		}

		dockerOut(t, nil, "stop", e.ctr)
		o, _, _ := dockerOut(t, nil, "inspect", "--format", "{{.State.ExitCode}}", e.ctr)
		if strings.TrimSpace(o) != "0" {
			t.Errorf("docker stop exit code %q, want 0", strings.TrimSpace(o))
		}
	})

	t.Run("allowlist", func(t *testing.T) {
		t.Parallel()
		e := newEngine(t, f)
		e.expect("ensure", e.act("slice_ensure", slotVars("1", "sliceA")), 0)
		e.expect("grant", e.act("grant_ensure", grantVars("1", "sliceA", "appw", "write", "w-pass")), 0)
		e.expect("grant read", e.act("grant_ensure", grantVars("1", "sliceA", "appr", "read", "r-pass")), 0)
		checkAllowlist(t, e, f)
	})

	t.Run("interrupted", func(t *testing.T) {
		t.Parallel()
		e := newEngine(t, f)
		const pw = "appK-secret-pass"
		// the drop's steps are FLUSHDB, then DEL of the record, then WAITAOF.
		// Each run below is cut off after one step, then the whole action runs again.
		cuts := []struct {
			name  string
			steps string
		}{
			{"after flush", "SELECT 5\nFLUSHDB\n"},
			{"after flush and record delete", "SELECT 5\nFLUSHDB\nSELECT 0\nDEL stackr:owner:5\n"},
		}
		for _, c := range cuts {
			e.expect("ensure", e.act("slice_ensure", slotVars("5", "sliceK")), 0)
			e.expect("grant", e.act("grant_ensure", grantVars("5", "sliceK", "appk", "write", pw)), 0)
			fillDB(t, e, 5, 1000)
			cut := exec.Command("docker", "exec", "-i", "-e", "VALKEYCLI_AUTH", e.ctr, "valkey-cli", "--user", "admin")
			cut.Env = append(os.Environ(), "VALKEYCLI_AUTH="+e.adminPW())
			cut.Stdin = strings.NewReader(c.steps)
			if out, err := cut.CombinedOutput(); err != nil || bytes.Contains(out, []byte("ERR")) {
				t.Fatalf("%s: cut steps: %v %s", c.name, err, out)
			}
			e.expect(c.name+": run again", e.act("slice_drop", slotVars("5", "sliceK")), 0)
			if n := e.admin(5, "DBSIZE"); n != "0" {
				t.Fatalf("%s: db 5 has %s keys", c.name, n)
			}
			if o := e.admin(0, "GET", "stackr:owner:5"); o != "" {
				t.Fatalf("%s: owner record left", c.name)
			}
			// the record is gone now, so the next run takes the empty-slot path
			e.expect(c.name+": third run", e.act("slice_drop", slotVars("5", "sliceK")), 0)
		}
	})
}

// checkAllowlist asks the server, command by command, what each login may run.
// ACL DRYRUN needs a login without a database selector, so the test makes probes
// with the same rules minus db=. Containers (config, client, ...) are judged by
// their subcommands. The write login refuses only blocked commands, each named
// with a reason in a comment. The read login runs only reads and the names it is
// given on purpose.
func checkAllowlist(t *testing.T, e *engine, f *opfile.File) {
	t.Helper()
	script := f.Actions["grant_ensure"].Script
	blocked := tokens(t, script, "blocked")
	comments := commentText(script)

	probe := func(name, login string) {
		for _, l := range strings.Split(e.admin(0, "ACL", "LIST"), "\n") {
			if !strings.HasPrefix(l, "user "+login+" ") {
				continue
			}
			args := []string{"ACL", "SETUSER", name, "reset", "on"}
			for _, w := range strings.Fields(l)[3:] {
				if !strings.HasPrefix(w, "db=") {
					args = append(args, w)
				}
			}
			e.admin(0, args...)
			return
		}
		t.Fatalf("login %s not on the server", login)
	}
	probe("probe_write", "appw")
	probe("probe_read", "appr")

	all := commandInfo(t, e)
	parents := map[string]bool{}
	for name := range all {
		if i := strings.Index(name, "|"); i >= 0 {
			parents[name[:i]] = true
		}
	}
	var leaves []string
	for name := range all {
		if strings.Contains(name, "|") || !parents[name] {
			leaves = append(leaves, name)
		}
	}
	sort.Strings(leaves)

	// one docker exec for every question: each answer ends at a PING reply
	var in strings.Builder
	for _, n := range leaves {
		words := strings.Split(n, "|")
		for len(words) < abs(all[n].arity) {
			words = append(words, "x")
		}
		if all[n].arity > 0 && len(words) > all[n].arity {
			words = words[:all[n].arity]
		}
		for _, u := range []string{"probe_write", "probe_read"} {
			in.WriteString("ACL DRYRUN " + u + " " + strings.Join(words, " ") + "\nPING\n")
		}
	}
	answers := dryrunAnswers(t, e, in.String())
	if len(answers) != 2*len(leaves) {
		t.Fatalf("got %d answers for %d questions", len(answers), 2*len(leaves))
	}

	for i, n := range leaves {
		wdeny := strings.Contains(answers[2*i], "no permissions to run")
		rdeny := strings.Contains(answers[2*i+1], "no permissions to run")
		top := strings.Split(n, "|")[0]
		// the connect calls are named by "client" in the blocked list, and allowed
		covered := coveredBy(n, blocked) && !connectCalls[n]
		if covered && !wdeny {
			t.Errorf("blocked %s is not refused for the write login", n)
		}
		if wdeny {
			if !covered {
				t.Errorf("write login refuses %s, which the file does not block", n)
			}
			if !regexp.MustCompile(`(^|[^a-z_|-])` + regexp.QuoteMeta(top) + `($|[^a-z_|-])`).MatchString(comments) {
				t.Errorf("%s is blocked but not named in a comment", n)
			}
		}
		if !rdeny {
			extra := isReadExtra(n)
			if !all[n].flags["readonly"] && !extra {
				t.Errorf("read login may run %s, which is not a read", n)
			}
			if all[n].flags["write"] && !extra {
				t.Errorf("read login may run %s, which can write", n)
			}
		}
	}
	t.Logf("checked %d leaf commands and subcommands", len(leaves))
}

// dryrunAnswers runs the ACL DRYRUN lines in one valkey-cli session and returns
// the reply text before each PING reply.
func dryrunAnswers(t *testing.T, e *engine, lines string) []string {
	t.Helper()
	cmd := exec.Command("docker", "exec", "-i", "-e", "VALKEYCLI_AUTH", e.ctr, "valkey-cli", "--user", "admin", "-n", "0")
	cmd.Env = append(os.Environ(), "VALKEYCLI_AUTH="+e.adminPW())
	cmd.Stdin = strings.NewReader(lines)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ACL DRYRUN batch: %v", err)
	}
	var answers []string
	var cur strings.Builder
	for _, l := range strings.Split(string(out), "\n") {
		if l == "PONG" {
			answers = append(answers, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteString(l + "\n")
	}
	return answers
}

// refused reports whether a script or command error says the login may not do it.
func refused(out string) bool {
	for _, s := range []string{"NOPERM", "No permissions", "ACL failure", "not allowed"} {
		if strings.Contains(out, s) {
			return true
		}
	}
	return false
}

// readExtra are the names the read login may run that are not reads: pub/sub
// without publish, the script calls EVAL_RO and FCALL_RO, the connect calls, and
// COMMAND's introspection.
func isReadExtra(name string) bool {
	if strings.HasPrefix(name, "command|") || strings.HasPrefix(name, "pubsub|") {
		return true
	}
	return map[string]bool{
		"eval_ro": true, "fcall_ro": true, "info": true, "command": true,
		"hello": true, "auth": true, "select": true, "ping": true, "echo": true,
		"quit": true, "reset": true, "acl|whoami": true,
		"client|setname": true, "client|setinfo": true, "client|getname": true, "client|id": true, "client|info": true,
		"subscribe": true, "psubscribe": true, "ssubscribe": true, "unsubscribe": true,
		"punsubscribe": true, "sunsubscribe": true,
	}[name]
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// connectCalls are the subcommands the blocked "client" word leaves open.
var connectCalls = map[string]bool{
	"client|setname": true, "client|setinfo": true, "client|getname": true, "client|id": true,
	"client|info": true, "acl|whoami": true,
}

// coveredBy reports whether a blocked name (or its top-level name, which covers
// every subcommand) is the command.
func coveredBy(name string, blocked []string) bool {
	top := strings.Split(name, "|")[0]
	for _, b := range blocked {
		if b == name || b == top {
			return true
		}
	}
	return false
}

// tokens reads the words of a shell variable such as blocked='-a -b' from the
// script, without the leading minus.
func tokens(t *testing.T, script, name string) []string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^\s*` + name + `='([^']*)'`).FindStringSubmatch(script)
	if m == nil {
		t.Fatalf("no %s in grant_ensure", name)
	}
	var out []string
	for _, w := range strings.Fields(m[1]) {
		out = append(out, strings.TrimPrefix(w, "-"))
	}
	return out
}

// commentText is the comment lines of grant_ensure, where each block has its reason.
func commentText(script string) string {
	var b strings.Builder
	for _, l := range strings.Split(script, "\n") {
		if t := strings.TrimSpace(l); strings.HasPrefix(t, "#") {
			b.WriteString(t + "\n")
		}
	}
	return b.String()
}

type cmdInfo struct {
	arity int
	flags map[string]bool
}

// commandInfo is COMMAND from the server: arity and flags of every command and
// subcommand, keyed by "name" or "name|sub".
func commandInfo(t *testing.T, e *engine) map[string]cmdInfo {
	t.Helper()
	argv := []string{"exec", "-e", "VALKEYCLI_AUTH", e.ctr, "valkey-cli", "--json", "--user", "admin", "-n", "0", "COMMAND"}
	o, se, c := dockerOut(t, map[string]string{"VALKEYCLI_AUTH": e.adminPW()}, argv...)
	if c != 0 {
		t.Fatalf("COMMAND: %s", se)
	}
	var top []any
	if err := json.Unmarshal([]byte(o), &top); err != nil {
		t.Fatalf("COMMAND json: %v", err)
	}
	out := map[string]cmdInfo{}
	add := func(entry []any) {
		name, _ := entry[0].(string)
		ar, _ := entry[1].(float64)
		fl := map[string]bool{}
		if raw, ok := entry[2].([]any); ok {
			for _, x := range raw {
				s, _ := x.(string)
				fl[s] = true
			}
		}
		out[name] = cmdInfo{arity: int(ar), flags: fl}
	}
	for _, c := range top {
		entry := c.([]any)
		add(entry)
		if len(entry) > 9 {
			if subs, ok := entry[9].([]any); ok {
				for _, s := range subs {
					add(s.([]any))
				}
			}
		}
	}
	return out
}
