// Package job owns the jobs table: the states, what they mean, and the lock
// set. flow/jobs is the only caller that moves a row between states.
package job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

const (
	Queued     = "queued"
	Running    = "running"
	Waiting    = "waiting" // parked on an unset param; resumes itself
	Done       = "done"
	Failed     = "failed"
	Superseded = "superseded" // a newer job took over; not a failure
	Cancelled  = "cancelled"  // someone pressed stop
	Skipped    = "skipped"    // a schedule fired while its node was offline; it never ran
)

const (
	Normal = store.JobLaneNormal
	System = store.JobLaneSystem
)

// Live is "still going to happen". A parked job is live.
func Live(state string) bool {
	switch state {
	case Queued, Running, Waiting:
		return true
	}
	return false
}

// Terminal is the exact complement of Live, never its own list.
func Terminal(state string) bool {
	return !Live(state)
}

// Cancellable without touching a running context.
func Cancellable(state string) bool {
	return state == Queued || state == Waiting
}

// LockSet sorts and deduplicates the exact keys of the work a job does.
func LockSet(tileIDs ...string) []string {
	s := slices.Clone(tileIDs)
	slices.Sort(s)
	return slices.Compact(s)
}

// All is the lock key that overlaps every job, an empty lock set included:
// the panel upgrade and the worker rollout take it, so they wait for the
// jobs ahead of them and every job queued after them waits for them.
const All = "*"

// WorkerRollout is the worker rollout's kind: the All holder Waits names
// apart from the panel upgrade.
const WorkerRollout = "worker-rollout"

// VolumeToDisk uses its environment lock for config and claims its volume
// and mounting tiles separately.
const VolumeToDisk = "volume-to-disk"

// Ahead is the live jobs queued job j waits behind, in the runner's order:
// every running job and every older queued one whose lock overlaps j's.
// A parked job holds no lock. live is any slice of jobs; j itself is skipped.
func Ahead(j store.Job, live []store.Job) []store.Job {
	var out []store.Job
	for _, o := range live {
		if o.ID == j.ID || !JobsOverlap(j, o) {
			continue
		}
		if o.State == Running || (o.State == Queued && o.CreatedAt.Before(j.CreatedAt)) {
			out = append(out, o)
		}
	}
	return out
}

// RunningAhead counts the running jobs queued job j waits for. Older queued
// ones ahead of it are not counted: they run first, and count then.
func RunningAhead(j store.Job, live []store.Job) int {
	n := 0
	for _, o := range Ahead(j, live) {
		if o.State == Running {
			n++
		}
	}
	return n
}

// RunningJobs is "1 running job" or "N running jobs".
func RunningJobs(n int) string {
	if n == 1 {
		return "1 running job"
	}
	return fmt.Sprintf("%d running jobs", n)
}

// Waits is why queued job j has not started, for the jobs lists: an All
// job counts the jobs it waits for, any other job names an All job ahead
// of it (the worker rollout, else the panel upgrade). "" = nothing to say (not queued, or a plain tile wait).
// held: the runner holds the queue while the upgraded panel takes over.
func Waits(j store.Job, live []store.Job, held bool) string {
	if j.State != Queued {
		return ""
	}
	ahead := Ahead(j, live)
	switch {
	case held: // every kind, a worker rollout too
		return "Waits for the panel upgrade"
	case slices.Contains(Keys(j), All):
		if n := RunningAhead(j, live); n > 0 {
			return "Waits for " + RunningJobs(n)
		}
		return ""
	}
	if i := slices.IndexFunc(ahead, func(o store.Job) bool { return slices.Contains(Keys(o), All) }); i >= 0 {
		if ahead[i].Kind == WorkerRollout {
			return "Waits for the worker upgrade"
		}
		return "Waits for the panel upgrade"
	}
	return ""
}

// Supersedes reports whether a newer job of the same kind and lane redoes
// every exact resource of the older one (DECIDE 16). System steps never
// supersede one another.
func Supersedes(newer, older store.Job) bool {
	lane := func(j store.Job) string {
		if j.Lane == "" {
			return Normal
		}
		return j.Lane
	}
	if newer.Kind != older.Kind || lane(newer) != lane(older) || lane(newer) == System {
		return false
	}
	newKeys := slices.Concat(newer.LockSet, newer.Claims)
	newPaths := claimPaths(newer.Claims)
	for _, key := range older.LockSet {
		if !slices.Contains(newKeys, key) &&
			!slices.ContainsFunc(newPaths, func(path []string) bool { return legacyKey(path[0]) == key }) {
			return false
		}
	}
	for _, key := range older.Claims {
		if slices.Contains(newKeys, key) {
			continue
		}
		path := decodeClaim(key)
		if len(path) == 0 {
			return false
		}
		id := path[0]
		if !slices.Contains(newer.LockSet, legacyKey(id)) &&
			!slices.ContainsFunc(newPaths, func(path []string) bool { return path[0] == id }) {
			return false
		}
	}
	return true
}

type Leaf struct{ jobs store.JobStore }

func New(jobs store.JobStore) *Leaf {
	return &Leaf{jobs: jobs}
}

func (l *Leaf) Get(ctx context.Context, id string) (store.Job, error) {
	return l.jobs.Get(ctx, id)
}

func (l *Leaf) List(ctx context.Context, states ...string) ([]store.Job, error) {
	js, err := l.jobs.ListByState(ctx, states...)
	slices.SortFunc(js, func(a, b store.Job) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return js, err
}

// Recent is the newest jobs in the given states (none = all), newest first,
// at most limit (0 = no cap).
func (l *Leaf) Recent(ctx context.Context, limit int, states ...string) ([]store.Job, error) {
	return l.jobs.ListRecent(ctx, limit, states...)
}

// Create writes a queued job; logPath names its output file.
func (l *Leaf) Create(
	ctx context.Context,
	kind string,
	lock []string,
	payload string,
	releaseID *string,
	logDir string,
) (store.Job, error) {
	j := NewQueued(ctx, kind, lock, payload, releaseID, logDir)
	return j, l.Insert(ctx, j)
}

// NewQueued builds a job row without persisting it so a caller can write
// the row and its queue metadata together.
func NewQueued(ctx context.Context, kind string, lock []string, payload string, releaseID *string, logDir string) store.Job {
	id := uuid.NewString()
	actor, key := store.ActorFrom(ctx)
	return store.Job{
		ID:         id,
		Kind:       kind,
		State:      Queued,
		Lane:       Normal,
		ReleaseID:  releaseID,
		LockSet:    LockSet(lock...),
		Payload:    payload,
		LogPath:    logDir + "/" + id + ".log",
		CreatedAt:  time.Now().UTC(),
		ActorID:    actor,
		ActorKeyID: key,
	}
}

// Insert persists a prepared job row.
func (l *Leaf) Insert(ctx context.Context, j store.Job) error { return l.jobs.Create(ctx, j) }

// Start marks a job running.
func (l *Leaf) Start(ctx context.Context, j store.Job) (store.Job, error) {
	now := time.Now().UTC()
	j.State = Running
	j.StartedAt = &now
	j.WaitingParam = nil
	j.Error = ""
	j.DispatchReview = ""
	return j, l.jobs.Update(ctx, j)
}

// SetLock writes j's row, for a lock set that grew while it ran.
func (l *Leaf) SetLock(ctx context.Context, j store.Job) error { return l.jobs.Update(ctx, j) }

// SaveDispatchReview remembers the pre-pause revision of a waiting job.
func (l *Leaf) SaveDispatchReview(ctx context.Context, j store.Job) error {
	return l.jobs.Update(ctx, j)
}

// Finish writes a terminal state, with the reason when there is one.
func (l *Leaf) Finish(ctx context.Context, j store.Job, state, reason string) error {
	now := time.Now().UTC()
	j.State, j.Error, j.FinishedAt = state, reason, &now
	return l.jobs.Update(ctx, j)
}

// Park sets a running job waiting on a param, with j's payload. A row no
// longer running (cancelled while the handler returned) stays as it is.
func (l *Leaf) Park(ctx context.Context, j store.Job, param string) error {
	return l.jobs.ParkIfRunning(ctx, j.ID, param, j.Payload, j.DispatchReview)
}

// Requeue puts a waiting job back in line, at its original age, in one
// conditional write: one cancelled or superseded since j was read stays so.
func (l *Leaf) Requeue(ctx context.Context, j store.Job) error {
	return l.jobs.RequeueIfWaiting(ctx, j.ID)
}

// History is the newest jobs touching any of tileIDs (one tile, or every
// tile of an env), newest first, at most limit.
func (l *Leaf) History(ctx context.Context, tileIDs []string, limit int) ([]store.Job, error) {
	return l.jobs.ListTouching(ctx, tileIDs, "", limit)
}

// Last is the newest job touching the tile, in any state, except a restore:
// what the orchestrator layers over tile.State (DECIDE 8). A restore is read
// on its own (liveJob, LastShown), so it is skipped here.
// ponytail: looks at the newest 20; a tile with 20 restores in a row reads as
// having none. Restores are pressed by hand, so backups never fill it.
// ok=false: none yet.
func (l *Leaf) Last(ctx context.Context, tileID string) (store.Job, bool, error) {
	js, err := l.jobs.ListTouching(ctx, []string{tileID}, "", 20)
	if err != nil {
		return store.Job{}, false, err
	}
	for _, j := range js {
		if j.Kind != store.JobKindRestore {
			return j, true, nil
		}
	}
	return store.Job{}, false, nil
}

// LastShown is Last for display: the node-wide disk jobs lock every tile on
// the node but are none of the tile's own, so they are skipped. Liveness
// checks use Last, which still sees them.
// ponytail: looks at the newest 20; a tile under 20 disk jobs in a row reads
// as having none.
func (l *Leaf) LastShown(ctx context.Context, tileID string) (store.Job, bool, error) {
	js, err := l.jobs.ListTouching(ctx, []string{tileID}, "", 20)
	if err != nil {
		return store.Job{}, false, err
	}
	for _, j := range js {
		if !strings.HasPrefix(j.Kind, "disk-") {
			return j, true, nil
		}
	}
	return store.Job{}, false, nil
}

// LastDone is the tile's newest finished job of kind; with the deploy kind
// that is "what does this tile run" (its release_id).
// ponytail: scans the newest 100 of that kind; a tile with 100 failures in a
// row reads as never deployed. Push the state into the query if that bites.
func (l *Leaf) LastDone(ctx context.Context, tileID, kind string) (store.Job, bool, error) {
	js, err := l.jobs.ListTouching(ctx, []string{tileID}, kind, 100)
	i := slices.IndexFunc(js, func(j store.Job) bool { return j.State == Done })
	if i < 0 {
		return store.Job{}, false, err
	}
	return js[i], true, err
}

// HalfWrittenKey is the payload mark a restore job carries from before it
// writes its volume until the data is good again. A wipe puts its own time
// there instead of the true.
const HalfWrittenKey = "half_written"

// HalfWritten says restore job j ended with its volume left half written.
func HalfWritten(j store.Job) bool {
	half, ok := halfMark(j)
	return Terminal(j.State) && ok && half // done too: it put half written data back
}

// wrote says restore job j ended with good data in place, app up or not.
func wrote(j store.Job) bool {
	half, ok := halfMark(j)
	return Terminal(j.State) && (ok && !half || !ok && j.State == Done)
}

func halfMark(j store.Job) (half, ok bool) {
	half, ok = markValue(j).(bool)
	return half, ok
}

func markValue(j store.Job) any {
	var p map[string]any
	_ = json.Unmarshal([]byte(j.Payload), &p) // unreadable = no mark
	return p[HalfWrittenKey]
}

// HalfWrittenAt says the volume was half written at t, by the restores that had
// ended by then.
func (l *Leaf) HalfWrittenAt(ctx context.Context, volumeID string, t time.Time) (bool, error) {
	js, err := l.jobs.ListTouching(ctx, []string{"volume:" + volumeID}, store.JobKindRestore, 20)
	for _, j := range js { // newest first
		if j.FinishedAt == nil || j.FinishedAt.After(t) {
			continue
		}
		if s, ok := markValue(j).(string); ok { // wiped since: half written until then
			wiped, perr := time.Parse(time.RFC3339Nano, s)
			return t.Before(wiped), errors.Join(err, perr)
		}
		if HalfWritten(j) || wrote(j) {
			return HalfWritten(j), err
		}
	}
	return false, err
}

// Restores are the volume's restores that are running or left it half written,
// newest first. One that got good data in place clears the older ones.
// ponytail: looks at the newest 20 rows.
func (l *Leaf) Restores(ctx context.Context, volumeID string) ([]store.Job, error) {
	js, err := l.jobs.ListTouching(ctx, []string{"volume:" + volumeID}, store.JobKindRestore, 20)
	if i := slices.IndexFunc(js, wrote); i >= 0 {
		js = js[:i]
	}
	return slices.DeleteFunc(js, func(j store.Job) bool { return j.State != Running && !HalfWritten(j) }), err
}

// MaxChunk caps one poll's slice of the log.
const MaxChunk = 64 << 10

// Log is one poll's slice of a job's log. Next is the offset to ask for
// next; End means the job is terminal and the whole log has been read, so
// the client can stop polling.
// NoLog is the log of a finished job with no log file on this box.
const NoLog = "(no log on this box for this job)\n"

type Log struct {
	Chunk []byte `json:"chunk"` // base64 in JSON
	Next  int64  `json:"next"`
	End   bool   `json:"end"`
}

// Poll is the job row plus its log from offset (B25: every job is a row to
// poll). A log that does not exist yet reads as empty; a finished job with
// none (it never ran, or its log is not on this box, as after a restore)
// says so in one line.
func (l *Leaf) Poll(ctx context.Context, id string, offset int64) (store.Job, Log, error) {
	j, err := l.jobs.Get(ctx, id)
	if err != nil {
		return j, Log{}, err
	}
	out := Log{Next: offset}
	f, err := os.Open(j.LogPath)
	if errors.Is(err, fs.ErrNotExist) {
		out.End = Terminal(j.State)
		if out.End && offset == 0 {
			out.Chunk = []byte(NoLog)
			out.Next = int64(len(NoLog))
		}
		return j, out, nil
	}
	if err != nil {
		return j, out, err
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, MaxChunk)
	n, err := f.ReadAt(buf, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return j, out, err
	}
	out.Chunk, out.Next = buf[:n], offset+int64(n)
	// The state was read before the file: a terminal job has written its last line.
	out.End = Terminal(j.State) && errors.Is(err, io.EOF)
	return j, out, nil
}
