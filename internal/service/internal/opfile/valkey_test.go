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
			e.expect("observe", e.act("observe", slotVars("1", "sliceA")), 0)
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
		o := e.act("observe", slotVars("4", "sliceA"))
		e.expect("observe", o, 0)
		if !hasLine(strings.Split(o.out, "\n"), "keys=0") {
			t.Errorf("observe output %q", o.out)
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
		const pw = "appW-secret-pass"
		e.expect("ensure", e.act("slice_ensure", slotVars("1", "sliceA")), 0)
		e.expect("grant", e.act("grant_ensure", grantVars("1", "sliceA", "appw", "write", pw)), 0)
		e.admin(1, "SET", "k", "v")
		denied := [][]string{
			{"FLUSHALL"}, {"FLUSHDB"}, {"SWAPDB", "0", "1"}, {"MOVE", "k", "0"},
			{"COPY", "k", "k2", "DB", "2"}, {"KEYS", "*"}, {"CONFIG", "GET", "maxmemory"},
			{"CONFIG", "SET", "maxmemory", "1"}, {"ACL", "LIST"}, {"ACL", "SETUSER", "x"},
			{"CLIENT", "KILL", "ID", "1"}, {"CLIENT", "LIST"}, {"DEBUG", "SLEEP", "0"},
			{"MONITOR"}, {"EVAL", "return 1", "0"}, {"EVALSHA", "x", "0"}, {"FUNCTION", "LIST"},
			{"SCRIPT", "FLUSH"}, {"PUBLISH", "c", "m"}, {"SUBSCRIBE", "c"}, {"PSUBSCRIBE", "*"},
			{"SELECT", "0"}, {"SELECT", "2"}, {"BGSAVE"}, {"BGREWRITEAOF"}, {"SLAVEOF", "NO", "ONE"},
			{"REPLICAOF", "NO", "ONE"}, {"SAVE"}, {"SHUTDOWN", "NOSAVE"},
		}
		var wg sync.WaitGroup
		for _, c := range denied {
			wg.Add(1)
			go func() {
				defer wg.Done()
				out, err := e.cli("appw", pw, 1, c...)
				if err == nil || !(strings.Contains(out, "NOPERM") || strings.Contains(out, "DEBUG command not allowed")) {
					t.Errorf("%v was not refused: %q", c, out)
				}
			}()
		}
		wg.Wait()
		// what a client needs is allowed
		for _, c := range [][]string{{"PING"}, {"CLIENT", "SETNAME", "app"}, {"CLIENT", "SETINFO", "lib-name", "go"}, {"ACL", "WHOAMI"}, {"HELLO", "2"}} {
			if out, err := e.cli("appw", pw, 1, c...); err != nil {
				t.Errorf("%v refused: %q", c, out)
			}
		}
		s := e.open("appw", pw, 1)
		if r, alive := s.do("MULTI\nSET k2 v\nEXEC\nGET k2"); !alive || !hasLine(r, "v") || hasLine(r, "NOPERM") {
			t.Errorf("transaction: alive %v %q", alive, r)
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

// checkAllowlist compares the login allowlists in grant_ensure with the server:
// no dangerous, admin, scripting or pubsub command, the read list only has
// commands the server flags readonly, and every other read or write command
// the server knows is named as left out in a comment of the file.
func checkAllowlist(t *testing.T, e *engine, f *opfile.File) {
	t.Helper()
	script := f.Actions["grant_ensure"].Script
	reads := listFrom(t, script, "reads")
	writes := listFrom(t, script, "writes")

	cat := func(c string) map[string]bool {
		out := e.admin(0, "ACL", "CAT", c)
		set := map[string]bool{}
		for _, l := range strings.Split(out, "\n") {
			if l = strings.TrimSpace(l); l != "" {
				set[l] = true
			}
		}
		return set
	}
	bad := map[string]bool{}
	for _, c := range []string{"dangerous", "admin", "scripting", "pubsub"} {
		for n := range cat(c) {
			bad[n] = true
		}
	}
	for n := range reads {
		if bad[n] {
			t.Errorf("read list holds %s, a dangerous, admin, scripting or pubsub command", n)
		}
	}
	for n := range writes {
		if bad[n] {
			t.Errorf("write list holds %s, a dangerous, admin, scripting or pubsub command", n)
		}
	}
	for _, n := range []string{"move", "swapdb", "keys", "sort"} {
		if reads[n] || writes[n] {
			t.Errorf("%s must not be in the lists", n)
		}
	}

	// the read list may only hold commands the server says change nothing
	flags := commandFlags(t, e)
	for n := range reads {
		if n == "auth" || n == "hello" || n == "ping" || n == "echo" || n == "select" || n == "multi" ||
			n == "exec" || n == "discard" || n == "watch" || n == "unwatch" || strings.HasPrefix(n, "client|") || n == "acl|whoami" {
			continue
		}
		fl, ok := flags[n]
		if !ok {
			t.Errorf("read list holds %s, unknown to the server", n)
			continue
		}
		if !fl["readonly"] || fl["write"] {
			t.Errorf("read list holds %s, which is not readonly", n)
		}
	}
	for n := range writes {
		if _, ok := flags[n]; !ok {
			t.Errorf("write list holds %s, unknown to the server", n)
		}
	}

	// every command the server files as read or write is listed or named as left out
	comment := leftOutText(script)
	for _, c := range []string{"read", "write"} {
		for n := range cat(c) {
			if reads[n] || writes[n] {
				continue
			}
			if !regexp.MustCompile(`(^|[^a-z_|-])` + regexp.QuoteMeta(n) + `($|[^a-z_|-])`).MatchString(comment) {
				t.Errorf("%s is a %s command, not listed and not named as left out", n, c)
			}
		}
	}
}

// listFrom reads the words of reads='...' or writes='...' from the script.
func listFrom(t *testing.T, script, name string) map[string]bool {
	t.Helper()
	m := regexp.MustCompile("(?s)\\b" + name + "='([^']*)'").FindStringSubmatch(script)
	if m == nil {
		t.Fatalf("no %s list in grant_ensure", name)
	}
	out := map[string]bool{}
	for _, w := range strings.Fields(m[1]) {
		out[strings.TrimPrefix(w, "+")] = true
	}
	return out
}

func leftOutText(script string) string {
	var b strings.Builder
	for _, l := range strings.Split(script, "\n") {
		if t := strings.TrimSpace(l); strings.HasPrefix(t, "# left out:") || strings.HasPrefix(t, "# Write login:") {
			b.WriteString(t + "\n")
		}
	}
	return b.String()
}

// commandFlags is COMMAND from the server: flags of every command and subcommand.
func commandFlags(t *testing.T, e *engine) map[string]map[string]bool {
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
	out := map[string]map[string]bool{}
	add := func(entry []any) {
		name, _ := entry[0].(string)
		fl := map[string]bool{}
		if raw, ok := entry[2].([]any); ok {
			for _, x := range raw {
				s, _ := x.(string)
				fl[s] = true
			}
		}
		out[name] = fl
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
