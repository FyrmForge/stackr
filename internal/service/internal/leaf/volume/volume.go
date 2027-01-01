// Package volume owns volumes: the row and the Docker volume. A volume is
// scoped (env, or the scope of the operated instance that owns it) and is
// never removed by a deploy, rollback, promote or tile delete. It is orphaned
// (row and data stay) when its entry leaves the stack file or its instance
// goes; declaring the same slug again, or Restore, takes it back. A delete
// from the panel, API or CLI removes row and data at once; an orphan's data
// goes with the orphan job after the retention window.
package volume

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/slug"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type Docker interface {
	CreateVolume(ctx context.Context, name, driver string, opts, labels map[string]string) error
	RemoveVolume(ctx context.Context, name string) error
	ListVolumes(ctx context.Context, labels map[string]string) ([]docker.VolumeInfo, error)
	InspectVolume(ctx context.Context, name string) (docker.VolumeInfo, error)
	VolumeDevice(ctx context.Context, name string) (found bool, device string, err error)
	EnsureTool(ctx context.Context) error
	TarVolume(ctx context.Context, name string, w io.Writer, live bool) error
	UntarVolume(ctx context.Context, name string, src io.Reader) error
}

// Scope is where a volume lives: env, stack or org, and that row's id.
type Scope struct{ Kind, ID string }

type Leaf struct {
	volumes store.VolumeStore
	shares  store.ShareStore // nil until WithShares; network shares live in share.go
	docker  Docker
	disk    Disk // nil until WithDisk: every node is then DiskNone
	// Node, when set, is the node a scope's volumes live on: an env's own
	// node; "" (a stack, an org, a share) is the controller.
	Node func(ctx context.Context, scopeKind, scopeID string) (nodeID string, err error)
	// Server, when set, names a node for a refusal; gone = it was forgotten.
	// Unset, the node id is the name.
	Server func(ctx context.Context, nodeID string) (name string, gone bool, err error)
	// Moving, when set, says an env is moving to another server.
	Moving func(ctx context.Context, envID string) (bool, error)
	// Created, when set, is called with each volume Declare makes new (never
	// an adopted orphan). The service uses it to give the volume its default
	// backup schedule; a failure there never fails the declare.
	Created func(ctx context.Context, v store.Volume)

	// ghosts remembers what the last route decision found per node and name,
	// so a drawer can say "two copies" without asking Docker (see GhostSeen).
	ghosts *sync.Map

	// orphanMu orders the orphan job's data removal against anything that
	// takes an orphan back (Restore, a re-declare); a pointer, so InTx copies share it.
	// ponytail: one lock for all volumes; the hold is one data removal, per-volume keys if that ever queues.
	orphanMu *sync.Mutex
}

// WithNode sets how the leaf finds the node a scope's volumes live on.
func (l *Leaf) WithNode(f func(ctx context.Context, scopeKind, scopeID string) (string, error)) *Leaf {
	l.Node = f
	return l
}

// WithServers sets how the leaf names a node in a refusal.
func (l *Leaf) WithServers(f func(ctx context.Context, nodeID string) (string, bool, error)) *Leaf {
	l.Server = f
	return l
}

// WithMoving sets how the leaf knows that an env is moving to another server.
func (l *Leaf) WithMoving(f func(ctx context.Context, envID string) (bool, error)) *Leaf {
	l.Moving = f
	return l
}

// CheckHere refuses to take back a kept env volume whose data is on another
// server than the env runs on: it would come back empty. So would one taken
// back during a move, which does not carry it.
func (l *Leaf) CheckHere(ctx context.Context, v store.Volume) error {
	if v.OrphanedAt == nil || v.ScopeKind != "env" {
		return nil
	}
	if l.Moving != nil {
		if on, err := l.Moving(ctx, v.ScopeID); err != nil {
			return err
		} else if on {
			return errs.Conflictf("%s cannot be added back while the environment moves. Try again when the move is done.", v.Slug)
		}
	}
	if v.NodeID == "" || l.Node == nil {
		return nil
	}
	here, err := l.Node(ctx, v.ScopeKind, v.ScopeID)
	if err != nil || here == v.NodeID {
		return err
	}
	name := func(id string) (string, bool, error) {
		if l.Server == nil {
			return id, false, nil
		}
		return l.Server(ctx, id)
	}
	kept, gone, err := name(v.NodeID)
	if err != nil {
		return err
	}
	if gone {
		return errs.Conflictf("%s: Server %s is gone. Delete the kept volume.", v.Slug, kept)
	}
	runs, _, err := name(here)
	if err != nil {
		return err
	}
	return errs.Conflictf("%s is kept on server %s. This environment now runs on %s. Move the environment back, or delete the kept volume.", v.Slug, kept, runs)
}

// takeBack writes v's row as live again, under the orphan lock and on a fresh
// read of where the data is. A live volume names no node: it follows its env.
// The orphan lock does not cover a node change, so the write does.
func (l *Leaf) takeBack(ctx context.Context, v *store.Volume, set func(*store.Volume)) error {
	l.orphanMu.Lock()
	defer l.orphanMu.Unlock()
	cur, err := l.volumes.Get(ctx, v.ID)
	if err != nil {
		return err
	}
	if err := l.CheckHere(ctx, cur); err != nil {
		return err
	}
	read := cur
	if cur.OrphanedAt != nil && cur.ScopeKind == "env" && l.Node != nil {
		cur.NodeID = ""
	}
	cur.OrphanedAt = nil
	set(&cur)
	*v = cur
	if read.OrphanedAt == nil {
		return l.volumes.Update(ctx, cur)
	}
	ok, err := l.volumes.TakeBack(ctx, read, cur)
	if err == nil && !ok {
		*v = read
		err = errs.Conflictf("%s changed while it was added back. Try again.", read.Slug)
	}
	return err
}

// at is ctx for Docker calls on the node v lives on, and that node's id ("" when
// unknown). A NodeID wins over the scope lookup: an orphan's env row is gone,
// and a volume with no row at all (a move leftover) only knows its node.
func (l *Leaf) at(ctx context.Context, v store.Volume) (context.Context, string, error) {
	if v.NodeID != "" {
		return docker.WithNode(ctx, v.NodeID), v.NodeID, nil
	}
	if l.Node == nil {
		return ctx, "", nil
	}
	id, err := l.Node(ctx, v.ScopeKind, v.ScopeID)
	if err != nil {
		return ctx, "", err
	}
	return docker.WithNode(ctx, id), id, nil
}

// orController keeps the node ctx already names, else the controller's: a
// share belongs to an org, its volumes to whichever node mounts them;
// deploys create them on the env's node via ctx, ReconcileShares walks nodes.
func (l *Leaf) orController(ctx context.Context) (context.Context, error) {
	if l.Node == nil {
		return ctx, nil
	}
	if _, ok := docker.NodeFrom(ctx); ok {
		return ctx, nil
	}
	id, err := l.Node(ctx, "", "")
	if err != nil {
		return ctx, err
	}
	return docker.WithNode(ctx, id), nil
}

func New(volumes store.VolumeStore, d Docker) *Leaf {
	return &Leaf{volumes: volumes, docker: d, ghosts: new(sync.Map), orphanMu: new(sync.Mutex)}
}

func (l *Leaf) Get(ctx context.Context, id string) (store.Volume, error) {
	return l.volumes.Get(ctx, id)
}

func (l *Leaf) List(ctx context.Context, s Scope) ([]store.Volume, error) {
	return l.volumes.ListByScope(ctx, s.Kind, s.ID)
}

func (l *Leaf) BySlug(ctx context.Context, s Scope, sl string) (store.Volume, error) {
	vs, err := l.List(ctx, s)
	if err != nil {
		return store.Volume{}, err
	}
	i := slices.IndexFunc(vs, func(v store.Volume) bool { return v.Slug == sl })
	if i < 0 {
		return store.Volume{}, errs.ErrNotFound
	}
	return vs[i], nil
}

// MaxName caps a volume name: the panel shows it in narrow rows.
const MaxName = 40

// CheckName refuses a volume name that is not a slug or runs past MaxName.
func CheckName(sl string) error {
	switch {
	case sl == "":
		return errs.Invalidf("volume", "Enter a name.")
	case len(sl) > MaxName:
		return errs.Invalidf("volume", "Keep the name to %d characters or fewer.", MaxName)
	case !slug.Valid(sl):
		return errs.Invalidf("volume", "Use lower-case letters, digits and single hyphens.")
	}
	return nil
}

// Declare is the row for a volume the stack file (or an instance) names.
// An orphan with the same slug in the same scope is re-adopted, data and
// all; adopted says so. instanceID is the owning operated instance, if any.
func (l *Leaf) Declare(
	ctx context.Context,
	s Scope,
	sl string,
	instanceID *string,
) (v store.Volume, adopted bool, err error) {
	if err := CheckName(sl); err != nil {
		return v, false, err
	}
	v, err = l.BySlug(ctx, s, sl)
	switch {
	case errors.Is(err, errs.ErrNotFound):
		id := uuid.NewString()
		v = store.Volume{
			ID:         id,
			ScopeKind:  s.Kind,
			ScopeID:    s.ID,
			InstanceID: instanceID,
			Slug:       sl,
			Name:       "stackr-vol-" + id,
			CreatedAt:  time.Now().UTC(),
		}
		if err := l.volumes.Create(ctx, v); err != nil {
			return v, false, err
		}
		if l.Created != nil {
			l.Created(ctx, v)
		}
		return v, false, nil
	case err != nil:
		return v, false, err
	}
	adopted = v.OrphanedAt != nil
	err = l.takeBack(ctx, &v, func(cur *store.Volume) {
		cur.InstanceID, cur.FromInstance = instanceID, false
	})
	return v, adopted, err
}

// Ensure makes the Docker volume; an existing one is fine. Returns its name.
// ponytail: no size cap; the local driver has no quota.
func (l *Leaf) Ensure(ctx context.Context, v store.Volume) (string, error) {
	ctx, node, err := l.at(ctx, v)
	if err != nil {
		return v.Name, err
	}
	return v.Name, l.EnsureNamed(ctx, node, v.Name, map[string]string{"stackr.volume": v.ID})
}

// OldCopy is whether an orphaned volume is a disk move's old copy, held until
// the deploy proves the new one, or released to the orphan job after it. A
// move names the row after the moved volume plus its own id's first 8
// characters (and holds it at year 9999), a mark no stack-file removal
// carries. No column: the name rule is the record.
func OldCopy(v store.Volume) bool {
	if v.OrphanedAt == nil {
		return false
	}
	return v.OrphanedAt.Year() >= 9999 || (len(v.ID) >= 8 && strings.HasSuffix(v.Slug, "-"+v.ID[:8]))
}

// Orphan flags the volume; row and data stay. Idempotent: the first
// timestamp is the one retention counts from.
func (l *Leaf) Orphan(ctx context.Context, v store.Volume) (store.Volume, error) {
	if v.OrphanedAt != nil {
		return v, nil
	}
	now := time.Now().UTC()
	v.OrphanedAt = &now
	v.FromInstance = v.FromInstance || v.InstanceID != nil
	return v, l.volumes.Update(ctx, v)
}

// SetKeptSlots records on v what its removed instance kept; "" clears it.
func (l *Leaf) SetKeptSlots(ctx context.Context, v store.Volume, kept string) error {
	return l.volumes.SetKeptSlots(ctx, v.ID, kept)
}

// Expired are the orphans older than retention: the daily job backs each up
// (when HoldsData) and then deletes it.
func (l *Leaf) Expired(ctx context.Context, retention time.Duration, now time.Time) ([]store.Volume, error) {
	vs, err := l.volumes.ListOrphaned(ctx)
	out := vs[:0]
	for _, v := range vs {
		if v.OrphanedAt.Add(retention).Before(now) {
			out = append(out, v)
		}
	}
	return out, err
}

// Contents is what a volume holds: nothing, data, or unknown when the read
// failed or Docker cannot size it. Unknown is neither empty nor data.
type Contents int

const (
	ContentsEmpty Contents = iota
	ContentsData
	ContentsUnknown
)

// ReadContents reads what v holds. Unknown comes with the reason: the read
// that failed, or a *MissingError or *GhostError. A disk volume is never
// measured by Docker: only the disk's own answer can say empty.
func (l *Leaf) ReadContents(ctx context.Context, v store.Volume) (Contents, error) {
	ctx, node, err := l.at(ctx, v)
	if err != nil {
		return ContentsUnknown, err
	}
	st, err := l.state(ctx, node)
	if err != nil {
		return ContentsUnknown, err
	}
	if st != DiskNone {
		p, err := l.resolve(ctx, node, v.Name, st)
		if err != nil {
			return ContentsUnknown, err
		}
		switch p.rt {
		case RouteMissing:
			return ContentsUnknown, &MissingError{Node: node}
		case RouteGhost:
			return ContentsUnknown, &GhostError{Name: v.Name, Device: p.obj.Device}
		case RouteDisk:
			if !p.hasRow && !p.obj.Found {
				return ContentsEmpty, nil // nothing was ever made
			}
			use, err := l.disk.Usage(ctx, node, UseEmpty, v.Name)
			if err != nil {
				return ContentsUnknown, err
			}
			switch u, ok := use[v.Name]; {
			case !ok:
				return ContentsUnknown, fmt.Errorf("the disk gave no answer for %s", v.Name)
			case u.Missing:
				return ContentsUnknown, &MissingError{Node: node}
			case !u.Empty:
				return ContentsData, nil
			}
			return ContentsEmpty, nil
		}
	}
	info, err := l.docker.InspectVolume(ctx, v.Name)
	switch {
	case errors.Is(err, docker.ErrNotFound):
		return ContentsEmpty, nil
	case err != nil:
		return ContentsUnknown, err
	case info.SizeBytes < 0:
		return ContentsUnknown, fmt.Errorf("docker cannot size %s", v.Name)
	case info.SizeBytes > 0:
		return ContentsData, nil
	}
	return ContentsEmpty, nil
}

// HoldsData is the one answer to "is there anything to lose". Fails safe: only
// a volume that is gone or verified empty does not hold data.
func (l *Leaf) HoldsData(ctx context.Context, v store.Volume) bool {
	c, _ := l.ReadContents(ctx, v)
	return c != ContentsEmpty
}

// Delete removes the Docker volume and the row: explicit, from the UI or
// CLI, or the orphan job after its backup. For a disk volume the folder goes
// between the two, and a latched disk, a ghost or a failed state lookup fails
// the delete and keeps the row. mountedBy are the slugs of the tiles whose
// volumes lines still name it.
func (l *Leaf) Delete(ctx context.Context, v store.Volume, mountedBy []string) error {
	if err := detached(mountedBy); err != nil {
		return err
	}
	ctx, node, err := l.at(ctx, v)
	if err != nil {
		return err
	}
	if err := l.RemoveNamed(ctx, node, v.Name); err != nil {
		return err
	}
	return l.volumes.Delete(ctx, v.ID)
}

// DeleteOrphan is Delete for the orphan job. Under the lock a Restore takes,
// it re-reads the row and only goes on while it is still orphaned since
// v.OrphanedAt (a Restore that landed meanwhile keeps the volume: false).
// The data goes before the row: a failed removal leaves the row, its
// schedules and its backup history as they were, for the next run.
func (l *Leaf) DeleteOrphan(ctx context.Context, v store.Volume) (bool, error) {
	if v.OrphanedAt == nil {
		return false, nil
	}
	l.orphanMu.Lock()
	defer l.orphanMu.Unlock()
	cur, err := l.volumes.Get(ctx, v.ID)
	if errors.Is(err, errs.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if cur.OrphanedAt == nil || !cur.OrphanedAt.Truncate(time.Second).Equal(v.OrphanedAt.Truncate(time.Second)) {
		return false, nil
	}
	// the node comes from the row read under the lock: a move may have noted it
	ctx, node, err := l.at(ctx, cur)
	if err != nil {
		return false, err
	}
	if err := l.RemoveNamed(ctx, node, v.Name); err != nil {
		return true, err
	}
	ok, err := l.volumes.DeleteIfOrphaned(ctx, v.ID, *v.OrphanedAt)
	return ok, err
}

// DeleteRow is Delete for a volume whose node is gone: the row only. The
// folder cannot be reached, so it stays on the disk with its folder row.
func (l *Leaf) DeleteRow(ctx context.Context, v store.Volume, mountedBy []string) error {
	if err := detached(mountedBy); err != nil {
		return err
	}
	return l.volumes.Delete(ctx, v.ID)
}

// CheckDetached is the refusal a delete gets while tiles still mount the
// volume; the service asks it before it queues anything.
func CheckDetached(mountedBy []string) error { return detached(mountedBy) }

func detached(mountedBy []string) error {
	if len(mountedBy) > 0 {
		return errs.Conflictf("detach the volume from %s before deleting it", strings.Join(mountedBy, ", "))
	}
	return nil
}

// SizeBytes is the volume's uncompressed size; -1 when Docker cannot tell. A
// disk volume's size comes from the disk's cache.
func (l *Leaf) SizeBytes(ctx context.Context, v store.Volume) int64 {
	return l.sizeBytes(ctx, v, UseCached)
}

// SizeBytesFresh is SizeBytes for a planning decision: a disk volume is
// measured by a helper run now, never read from the cache.
func (l *Leaf) SizeBytesFresh(ctx context.Context, v store.Volume) int64 {
	return l.sizeBytes(ctx, v, UseFresh)
}

func (l *Leaf) sizeBytes(ctx context.Context, v store.Volume, mode UseMode) int64 {
	ctx, node, err := l.at(ctx, v)
	if err != nil {
		return -1
	}
	st, err := l.state(ctx, node)
	if err != nil {
		return -1
	}
	if st != DiskNone {
		p, err := l.resolve(ctx, node, v.Name, st)
		if err != nil || p.rt == RouteMissing || p.rt == RouteGhost {
			return -1
		}
		if p.rt == RouteDisk {
			return l.diskSizes(ctx, node, mode, v.Name)[v.Name]
		}
	}
	info, err := l.docker.InspectVolume(ctx, v.Name)
	if err != nil {
		return -1
	}
	return info.SizeBytes
}

// diskSizes is the usage of names in mode, -1 for any the disk cannot tell.
func (l *Leaf) diskSizes(ctx context.Context, node string, mode UseMode, names ...string) map[string]int64 {
	out := map[string]int64{}
	use, err := l.disk.Usage(ctx, node, mode, names...)
	for _, n := range names {
		out[n] = -1
		if u, ok := use[n]; ok && err == nil && !u.Missing {
			out[n] = u.Bytes
		}
	}
	return out
}

// Sizes is each of vs' sizes by id; -1 = cannot tell. Volumes are grouped by
// the node each lives on (a failover relocation can split a scope); a node
// gets one Docker read for its plain volumes and one cached disk read for
// the ones on its disk.
// ponytail: still one disk-usage scan per call; load it lazily if a big
// volume makes the caller's page slow.
func (l *Leaf) Sizes(ctx context.Context, vs []store.Volume) map[string]int64 {
	return l.sizes(ctx, vs, UseCached)
}

// SizesFresh is Sizes for a planning decision: a node's disk volumes are
// measured by one helper run now, never read from the cache.
func (l *Leaf) SizesFresh(ctx context.Context, vs []store.Volume) map[string]int64 {
	return l.sizes(ctx, vs, UseFresh)
}

func (l *Leaf) sizes(ctx context.Context, vs []store.Volume, mode UseMode) map[string]int64 {
	out := map[string]int64{}
	byNode := map[string][]store.Volume{}
	var order []string
	for _, v := range vs {
		out[v.ID] = -1
		_, node, err := l.at(ctx, v)
		if err != nil {
			continue
		}
		if _, ok := byNode[node]; !ok {
			order = append(order, node)
		}
		byNode[node] = append(byNode[node], v)
	}
	for _, node := range order {
		l.nodeSizes(ctx, node, byNode[node], mode, out)
	}
	return out
}

func (l *Leaf) nodeSizes(ctx context.Context, node string, vs []store.Volume, mode UseMode, out map[string]int64) {
	ctx, _, err := l.at(ctx, vs[0])
	if err != nil {
		return
	}
	st, err := l.state(ctx, node)
	if err != nil {
		return
	}
	var plain, disk []store.Volume
	for _, v := range vs {
		if st == DiskNone {
			plain = append(plain, v)
			continue
		}
		p, err := l.resolve(ctx, node, v.Name, st)
		switch {
		case err != nil || p.rt == RouteMissing || p.rt == RouteGhost:
		case p.rt == RouteDisk:
			disk = append(disk, v)
		default:
			plain = append(plain, v)
		}
	}
	if len(disk) > 0 {
		names := make([]string, len(disk))
		for i, v := range disk {
			names[i] = v.Name
		}
		sizes := l.diskSizes(ctx, node, mode, names...)
		for _, v := range disk {
			out[v.ID] = sizes[v.Name]
		}
	}
	if len(plain) == 0 {
		return
	}
	infos, err := l.docker.ListVolumes(ctx, nil)
	if err != nil {
		return
	}
	for _, v := range plain {
		if i := slices.IndexFunc(infos, func(x docker.VolumeInfo) bool { return x.Name == v.Name }); i >= 0 {
			out[v.ID] = infos[i].SizeBytes
		}
	}
}

// EnsureTool pulls the tar helper on the volume's node; call it before freezing anything.
func (l *Leaf) EnsureTool(ctx context.Context, v store.Volume) error {
	ctx, _, err := l.at(ctx, v)
	if err != nil {
		return err
	}
	return l.docker.EnsureTool(ctx)
}

// Tar streams a gzipped tar of the volume into w. On a node with a disk row
// the volume is ensured first, so a missing Docker object is rebound to its
// folder and never auto-created empty; a node with no row makes today's call.
func (l *Leaf) Tar(ctx context.Context, v store.Volume, w io.Writer, live bool) error {
	ctx, err := l.ensureOnDisk(ctx, v)
	if err != nil {
		return err
	}
	return l.docker.TarVolume(ctx, v.Name, w, live)
}

// Untar WIPES the volume and extracts src into it. The caller verifies the
// archive first: there is no way back from the wipe. Ensured first like Tar.
func (l *Leaf) Untar(ctx context.Context, v store.Volume, src io.Reader) error {
	ctx, err := l.ensureOnDisk(ctx, v)
	if err != nil {
		return err
	}
	return l.docker.UntarVolume(ctx, v.Name, src)
}

// Wipe empties the volume and keeps it: its row, mounts, cap and Docker
// object stay. Same container, node and disk folder as Untar.
// ponytail: an empty archive through the restore container; a WipeVolume on the Docker interface if busybox tar ever refuses it
func (l *Leaf) Wipe(ctx context.Context, v store.Volume) error {
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	_, _ = zw.Write(make([]byte, 1024)) // the two zero blocks that end a tar
	if err := zw.Close(); err != nil {
		return err
	}
	return l.Untar(ctx, v, &b)
}

// Restore takes an orphan back: it is live again with its data. Re-declaring
// the same slug does the same.
func (l *Leaf) Restore(ctx context.Context, v store.Volume) (store.Volume, error) {
	err := l.takeBack(ctx, &v, func(*store.Volume) {})
	return v, err
}

// ensureOnDisk is at, plus EnsureNamed when the node has a disk row (or the
// lookup fails: that error stops the verb).
func (l *Leaf) ensureOnDisk(ctx context.Context, v store.Volume) (context.Context, error) {
	ctx, node, err := l.at(ctx, v)
	if err != nil {
		return ctx, err
	}
	st, err := l.state(ctx, node)
	if err != nil || st == DiskNone {
		return ctx, err
	}
	return ctx, l.EnsureNamed(ctx, node, v.Name, map[string]string{"stackr.volume": v.ID})
}
