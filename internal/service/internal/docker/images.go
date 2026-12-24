package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
)

// Pull pulls ref (repo@digest or repo:tag) with auth, the base64 blob the
// API's X-Registry-Auth header wants; "" = anonymous. Per call, never `docker
// login`: the daemon config is shared by every org on the node. A cluster
// registry ref (localhost:5000/...) is never pulled: it is loaded from what
// the cluster source reads (load).
func (d *Client) Pull(ctx context.Context, ref, auth string, log io.Writer) error {
	if repo, at, ok := clusterRef(ref); ok {
		return d.load(ctx, ref, repo, at, log)
	}
	rc, err := d.cli.ImagePull(ctx, ref, image.PullOptions{RegistryAuth: auth})
	if err != nil {
		return wrap(err)
	}
	defer func() { _ = rc.Close() }()
	return drainProgress(rc, log)
}

// cluster asks the cluster source for repo at at, for this daemon's CPU type.
func (d *Client) cluster(ctx context.Context, repo, at string) (ClusterImage, error) {
	if d.src == nil {
		return ClusterImage{}, fmt.Errorf("%s%s: this node has no cluster registry source", ClusterPrefix, repo)
	}
	info, err := d.cli.Info(ctx)
	if err != nil {
		return ClusterImage{}, wrap(err)
	}
	return d.src(ctx, repo, at, Arch(info.Architecture))
}

// Arch is Docker's Architecture as the CPU type images name (x86_64 is
// amd64, aarch64 is arm64).
func Arch(a string) string {
	switch a = strings.ToLower(a); a {
	case "x86_64", "amd64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	case "armv7l", "armhf", "arm":
		return "arm"
	case "i386", "i686", "x86":
		return "386"
	}
	return a // ppc64le, s390x, riscv64 are named the same in both
}

// localID is the id of the image named name here, "" when there is none.
func (d *Client) localID(ctx context.Context, name string) (string, error) {
	info, err := d.cli.ImageInspect(ctx, name)
	if cerrdefs.IsNotFound(err) {
		return "", nil
	}
	return info.ID, wrap(err)
}

// load makes the cluster image ref present under its local name: kept when
// the image there already has an id the registry's copy gives, else loaded,
// and the loaded id checked against the registry's. A tag here is never
// trusted on its own: anything could have tagged another image so.
func (d *Client) load(ctx context.Context, ref, repo, at string, log io.Writer) error {
	img, err := d.cluster(ctx, repo, at)
	if err != nil {
		return fmt.Errorf("pull %s: %w", ref, err)
	}
	name := localName(ref)
	if id, err := d.localID(ctx, name); err != nil {
		return err
	} else if slices.Contains(img.IDs, id) {
		return nil
	}
	if log != nil {
		_, _ = fmt.Fprintf(log, "%s is %s, loading it\n", ref, img.Digest)
	}
	pr, pw := io.Pipe()
	wrote := make(chan error, 1)
	go func() {
		err := img.Write(pw, name)
		_ = pw.CloseWithError(err)
		wrote <- err
	}()
	res, err := d.cli.ImageLoad(ctx, pr, client.ImageLoadWithQuiet(true))
	if err == nil {
		err = drainProgress(res.Body, io.Discard)
		_ = res.Body.Close()
	}
	_ = pr.CloseWithError(errors.New("load ended"))
	if werr := <-wrote; err == nil && werr != nil && !errors.Is(werr, io.ErrClosedPipe) {
		err = werr
	}
	if err != nil {
		return fmt.Errorf("load %s: %w", ref, wrap(err))
	}
	id, err := d.localID(ctx, name)
	if err != nil {
		return err
	}
	if !slices.Contains(img.IDs, id) {
		_ = d.RemoveImage(context.WithoutCancel(ctx), name)
		return fmt.Errorf("load %s: the loaded image is %q, the registry's is %s", ref, id, img.Digest)
	}
	return nil
}

// runImage is what a container of ref is created from. A digest ref of the
// cluster registry is the loaded image's id, checked against the registry's
// now: its local name is a tag, which anything may retag between the load
// and the create. Any other ref is itself.
func (d *Client) runImage(ctx context.Context, ref string) (string, error) {
	repo, at, ok := clusterRef(ref)
	if !ok || !strings.HasPrefix(at, "sha256:") {
		return ref, nil
	}
	id, err := d.localID(ctx, localName(ref))
	if err != nil {
		return "", err
	}
	img, err := d.cluster(ctx, repo, at)
	if err != nil {
		return "", err
	}
	if id == "" || !slices.Contains(img.IDs, id) {
		return "", fmt.Errorf("%w: %s here is not the registry's %s", ErrNotFound, ref, img.Digest)
	}
	return id, nil
}

// Save writes ref from this daemon as docker save does.
func (d *Client) Save(ctx context.Context, ref string, w io.Writer) error {
	rc, err := d.cli.ImageSave(ctx, []string{ref})
	if err != nil {
		return fmt.Errorf("save %s: %w", ref, wrap(err))
	}
	defer func() { _ = rc.Close() }()
	if _, err := io.Copy(w, rc); err != nil {
		return fmt.Errorf("save %s: %w", ref, err)
	}
	return nil
}

// Load is a direct ImageLoad of the docker save tar in r, then a check that
// ref is present on this daemon. It is not a wrapper over load: that one asks
// the cluster registry first, and this path exists for when the registry copy
// is gone (V8). A cluster digest ref is looked for under its local name, the
// one a load of the registry's copy gives it.
func (d *Client) Load(ctx context.Context, ref string, r io.Reader) error {
	res, err := d.cli.ImageLoad(ctx, r, client.ImageLoadWithQuiet(true))
	if err == nil {
		err = drainProgress(res.Body, io.Discard)
		_ = res.Body.Close()
	}
	if err != nil {
		return fmt.Errorf("load %s: %w", ref, wrap(err))
	}
	id, err := d.localID(ctx, localName(ref))
	if err != nil {
		return err
	}
	if id == "" {
		return fmt.Errorf("load %s: the saved image does not hold it: %w", ref, ErrNotFound)
	}
	return nil
}

type progressLine struct {
	Status      string `json:"status"`
	Progress    string `json:"progress"`
	ID          string `json:"id"`
	ErrorDetail *struct {
		Message string `json:"message"`
	} `json:"errorDetail"`
}

// drainProgress decodes the JSON progress stream to EOF, printing "<id>:
// <status>" and skipping the per-layer progress bars. The error the STREAM
// reports is the only signal: the HTTP call succeeds even when the pull fails.
func drainProgress(r io.Reader, log io.Writer) error {
	dec := json.NewDecoder(r)
	var streamErr error
	for {
		var l progressLine
		if err := dec.Decode(&l); err != nil {
			if errors.Is(err, io.EOF) {
				return streamErr
			}
			return err
		}
		switch {
		case l.ErrorDetail != nil:
			if streamErr == nil {
				streamErr = errors.New(l.ErrorDetail.Message)
			}
		case l.Progress != "":
		case l.ID != "":
			_, _ = fmt.Fprintf(log, "%s: %s\n", l.ID, l.Status)
		case l.Status != "":
			_, _ = fmt.Fprintln(log, l.Status)
		}
	}
}

// LocalDigest returns the registry digest the local image for ref was pulled
// from, "" when it was built locally or never pulled. A cluster image is
// asked of the cluster source and counts only when its id is the registry
// copy's; any other is ErrNotFound.
func (d *Client) LocalDigest(ctx context.Context, ref string) (string, error) {
	if repo, at, ok := clusterRef(ref); ok {
		id, err := d.localID(ctx, localName(ref))
		if err != nil {
			return "", err
		}
		if id == "" {
			return "", fmt.Errorf("%w: %s", ErrNotFound, ref)
		}
		img, err := d.cluster(ctx, repo, at)
		if err != nil {
			return "", err
		}
		if !slices.Contains(img.IDs, id) {
			return "", fmt.Errorf("%w: %s here is not the registry's %s", ErrNotFound, ref, img.Digest)
		}
		return img.Digest, nil
	}
	info, err := d.cli.ImageInspect(ctx, ref)
	if err != nil {
		return "", wrap(err)
	}
	return pickDigest(ref, info.RepoDigests), nil
}

// pickDigest matches RepoDigests against ref with the tag stripped (the tag is
// after the LAST ":" only when that is after the last "/", or a registry port
// becomes the tag), falling back to any digest: the image may be tagged into
// another repo locally, and a pulled digest beats none.
func pickDigest(ref string, repoDigests []string) string {
	repo := ref
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		repo = ref[:i]
	}
	for _, rd := range repoDigests {
		if name, dg, ok := strings.Cut(rd, "@"); ok && name == repo {
			return dg
		}
	}
	for _, rd := range repoDigests {
		if _, dg, ok := strings.Cut(rd, "@"); ok {
			return dg
		}
	}
	return ""
}

func (d *Client) Tag(ctx context.Context, src, dst string) error {
	return wrap(d.cli.ImageTag(ctx, src, dst))
}

// RemoveImage removes ref without force, so an in-use image survives.
func (d *Client) RemoveImage(ctx context.Context, ref string) error {
	_, err := d.cli.ImageRemove(ctx, ref, image.RemoveOptions{})
	return wrap(err)
}

// ListImages returns the local images carrying all of labels.
func (d *Client) ListImages(ctx context.Context, labels map[string]string) ([]Image, error) {
	ims, err := d.cli.ImageList(ctx, image.ListOptions{Filters: labelFilter(labels)})
	if err != nil {
		return nil, err
	}
	out := make([]Image, 0, len(ims))
	for _, im := range ims {
		out = append(out, Image{ID: im.ID, Tags: im.RepoTags, Digests: im.RepoDigests, Labels: im.Labels, Size: im.Size})
	}
	return out, nil
}

// PruneImages removes every image carrying labels unless its id or one of its
// tags is in keep. Which images to keep is the caller's; an image still used
// by a container is skipped. Returns the ids of the images actually removed
// (an untagged-only or conflicted one is not) and their size, which can
// overstate what frees: layers are shared.
func (d *Client) PruneImages(
	ctx context.Context,
	labels map[string]string,
	keep []string,
) ([]string, int64, error) {
	ims, err := d.ListImages(ctx, labels)
	if err != nil {
		return nil, 0, err
	}
	var removed []string
	var freed int64
	var errs []error
	for _, im := range ims {
		if slices.Contains(keep, im.ID) ||
			slices.ContainsFunc(im.Tags, func(t string) bool { return slices.Contains(keep, t) }) {
			continue
		}
		refs := im.Tags // untag each; the last one deletes the image
		if len(refs) == 0 {
			refs = []string{im.ID}
		}
		for _, ref := range refs {
			switch err := d.RemoveImage(ctx, ref); {
			case err == nil:
				if ref == refs[len(refs)-1] {
					removed = append(removed, im.ID)
					freed += im.Size
				}
			case cerrdefs.IsConflict(err), errors.Is(err, ErrNotFound):
			default:
				errs = append(errs, err)
			}
		}
	}
	return removed, freed, errors.Join(errs...)
}

// PruneDangling removes untagged, unused images carrying labels; images of
// other tools have none of ours and stay. Returns how many and their size.
func (d *Client) PruneDangling(ctx context.Context, labels map[string]string) (int, int64, error) {
	f := labelFilter(labels)
	f.Add("dangling", "true")
	rep, err := d.cli.ImagesPrune(ctx, f)
	if err != nil {
		return 0, 0, wrap(err)
	}
	return len(rep.ImagesDeleted), int64(rep.SpaceReclaimed), nil //nolint:gosec // a size, never near the limit
}

// BuildCachePrune drops build cache older than olderThan from builder, the
// buildx builder the builds run in (the daemon's own cache is not used).
// Returns how many entries went and the "Total" line buildx prints. Shells
// out: buildx has no API.
func (d *Client) BuildCachePrune(ctx context.Context, builder string, olderThan time.Duration) (int, string, error) {
	name := d.builderName(builder)
	// Bootstrap can create a container. Never provision a builder on a
	// node that hasn't used it just because the nightly sweep ran.
	if _, err := d.cli.ContainerInspect(ctx, "buildx_buildkit_"+name+"0"); err != nil {
		if cerrdefs.IsNotFound(err) {
			return 0, "", nil
		}
		return 0, "", wrap(err)
	}
	defer d.useBuilder(ctx, name)()
	// Unlike build, prune does not start a stopped BuildKit daemon.
	boot, closeBoot, err := d.command(ctx, "buildx", "inspect", "--bootstrap", name)
	if err != nil {
		return 0, "", err
	}
	defer closeBoot()
	if out, err := boot.CombinedOutput(); err != nil {
		return 0, "", fmt.Errorf("buildx inspect --bootstrap: %w: %s", err, strings.TrimSpace(string(out)))
	}
	cmd, done, err := d.command(ctx, "buildx", "prune", "--builder", name, "--force",
		"--filter", "until="+olderThan.String())
	if err != nil {
		return 0, "", err
	}
	defer done()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	return buildCacheResult(string(out), stderr.String(), err)
}

// buildCacheResult turns one buildx prune run into its answer. No builder is
// 0 removed: a box that never built has nothing to prune.
func buildCacheResult(out, errOut string, runErr error) (int, string, error) {
	if runErr != nil {
		if strings.Contains(errOut, "no builder") {
			return 0, "", nil
		}
		return 0, "", fmt.Errorf("buildx prune: %w: %s", runErr, strings.TrimSpace(errOut))
	}
	return parsePrune(out)
}

// Buildx prints either bare IDs or a table with a RECLAIMABLE column.
func parsePrune(out string) (int, string, error) {
	n, total := 0, ""
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		l = strings.TrimSpace(l)
		fields := strings.Fields(l)
		switch {
		case l == "":
		case strings.HasPrefix(l, "Total:"):
			total = strings.TrimSpace(strings.TrimPrefix(l, "Total:"))
		case len(fields) == 1 && !strings.HasSuffix(l, ":"):
			n++
		case len(fields) >= 3 && (fields[1] == "true" || fields[1] == "false"):
			n++
		}
	}
	return n, total, nil
}

// BuilderNetwork is the bridge network the buildx builder runs on, alone. A
// build step is a tenant's code: on the default bridge it would reach every
// other container there with no auth, the registry once among them.
const BuilderNetwork = "stackr-builder-net"

// ensureBuilderNetwork creates BuilderNetwork unless it is there. Docker
// picks its subnet from the daemon's pool.
func (d *Client) ensureBuilderNetwork(ctx context.Context) error {
	nets, err := d.cli.NetworkList(ctx, network.ListOptions{})
	if err != nil {
		return wrap(err)
	}
	if slices.ContainsFunc(nets, func(n network.Summary) bool { return n.Name == BuilderNetwork }) {
		return nil
	}
	_, err = d.cli.NetworkCreate(ctx, BuilderNetwork, network.CreateOptions{
		Driver: "bridge", Labels: map[string]string{LabelManaged: "true"},
	})
	if err != nil && !cerrdefs.IsConflict(err) { // a concurrent build made it
		return wrap(err)
	}
	return nil
}

// BuilderPrefix starts every buildx builder name: one builder per org per
// node (BuilderPrefix-<org id>), so BuildKit's shared cache mounts and layer
// cache never cross orgs.
const BuilderPrefix = "stackr-builder"

var (
	buildsMu     sync.Mutex
	buildsActive = map[string]int{} // builder name -> active builds and prunes
	legacyGone   sync.Map           // builder name of the old shared builder -> removed
)

// idleStopTimeout bounds the idle `buildx stop`.
var idleStopTimeout = 30 * time.Second

// dropLegacyBuilder removes the old shared builder (it holds every org's
// mixed cache), once per process per daemon. Best effort.
func (d *Client) dropLegacyBuilder(ctx context.Context) {
	old := d.builderName(BuilderPrefix)
	if _, done := legacyGone.LoadOrStore(old, true); done {
		return
	}
	_ = d.removeBuilder(ctx, old)
}

// removeBuilder is `buildx rm` of the exact (already mapped) name, state and
// cache included. A missing builder is fine. The CLI's builder registry is a
// client-side file that can be lost, so the daemon's objects (the buildkit
// container and its state volume, named by buildx from the builder name and
// its first node "0") go through the API too.
func (d *Client) removeBuilder(ctx context.Context, name string) error {
	var errs []error
	cmd, done, err := d.command(ctx, "buildx", "rm", name)
	if err != nil {
		return err
	}
	defer done()
	if out, err := cmd.CombinedOutput(); err != nil && !strings.Contains(string(out), "no builder") {
		errs = append(errs, fmt.Errorf("buildx rm: %w: %s", err, strings.TrimSpace(string(out))))
	}
	ctr := "buildx_buildkit_" + name + "0"
	if err := d.cli.ContainerRemove(ctx, ctr, container.RemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
		errs = append(errs, wrap(err))
	}
	if err := d.RemoveVolume(ctx, ctr+"_state"); err != nil {
		errs = append(errs, wrap(err))
	}
	return errors.Join(errs...)
}

// RemoveBuilder removes the org's builder with its cache.
func (d *Client) RemoveBuilder(ctx context.Context, name string) error {
	return d.removeBuilder(ctx, d.builderName(name))
}

// EnsureBuilder creates a buildx docker-container builder capped at memMB with
// a low cpu weight, so a build yields to running tiles. The daemon's own
// builder ignores every resource flag. The builder runs on BuilderNetwork,
// away from every other container; one made before that (it lists no network
// in its driver options) is removed, its cache kept, and made again. Shells
// out: buildx has no API. On a worker the builder's container runs there,
// reached through the CLI proxy.
func (d *Client) EnsureBuilder(ctx context.Context, name string, memMB int) error {
	d.dropLegacyBuilder(ctx)
	name = d.builderName(name)
	cmd, done, err := d.command(ctx, "buildx", "inspect", name)
	if err != nil {
		return err
	}
	defer done()
	if out, err := cmd.Output(); err == nil {
		if strings.Contains(string(out), `network="`+BuilderNetwork+`"`) {
			return nil
		}
		rm, doneRm, err := d.command(ctx, "buildx", "rm", "--keep-state", name)
		if err != nil {
			return err
		}
		defer doneRm()
		if out, err := rm.CombinedOutput(); err != nil {
			return fmt.Errorf("buildx rm: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	if err := d.ensureBuilderNetwork(ctx); err != nil {
		return err
	}
	args := []string{"buildx", "create", "--name", name, "--driver", "docker-container",
		"--driver-opt", fmt.Sprintf("memory=%dm", memMB), "--driver-opt", "cpu-shares=256",
		"--driver-opt", "network=" + BuilderNetwork}
	if d.px != nil {
		args = append(args, d.endpoint())
	}
	cmd, done2, err := d.command(ctx, args...)
	if err != nil {
		return err
	}
	defer done2()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("buildx create: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// replaceLines writes w whole lines with old replaced by new, so a match
// split across two writes is still caught; flush writes the rest.
type replaceLines struct {
	w        io.Writer
	old, new []byte
	buf      []byte
}

func (r *replaceLines) Write(p []byte) (int, error) {
	r.buf = append(r.buf, p...)
	i := bytes.LastIndexByte(r.buf, '\n')
	if i < 0 {
		return len(p), nil
	}
	_, err := r.w.Write(bytes.ReplaceAll(r.buf[:i+1], r.old, r.new))
	r.buf = append(r.buf[:0], r.buf[i+1:]...)
	return len(p), err
}

func (r *replaceLines) flush() {
	if len(r.buf) > 0 {
		_, _ = r.w.Write(bytes.ReplaceAll(r.buf, r.old, r.new))
		r.buf = r.buf[:0]
	}
}

// useBuilder keeps the builder alive until the last build or prune finishes.
// The name is already mapped to the target Docker daemon.
func (d *Client) useBuilder(ctx context.Context, name string) func() {
	buildsMu.Lock()
	buildsActive[name]++
	buildsMu.Unlock()
	// An idle builder is stopped (container gone from memory, state and cache
	// kept; the next build starts it). The stop runs under buildsMu, so a
	// build starting meanwhile waits for it instead of losing its builder.
	// ponytail: one lock for every builder, so a stop delays other orgs'
	// build starts by a second; per-builder locks if that ever shows.
	return func() {
		buildsMu.Lock()
		defer buildsMu.Unlock()
		buildsActive[name]--
		if buildsActive[name] > 0 {
			return
		}
		delete(buildsActive, name)
		// Bounded: a hung daemon must not hold buildsMu, which every build waits on.
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), idleStopTimeout)
		defer cancel()
		if cmd, done, err := d.command(sctx, "buildx", "stop", name); err == nil {
			defer done()
			_ = cmd.Run()
		}
	}
}

// Build builds dir into tag with buildx, streaming plain progress to log, and
// returns the image id. --load puts the result in the daemon.
func (d *Client) Build(
	ctx context.Context,
	builder, dir, dockerfile, tag string,
	buildArgs, labels map[string]string,
	log io.Writer,
) (string, error) {
	name := d.builderName(builder)
	defer d.useBuilder(ctx, name)()
	args := []string{"buildx", "build", "--builder", name, "--load", "-f", dockerfile, "-t", tag, "--progress=plain"}
	if noCache(ctx) {
		args = append(args, "--no-cache", "--pull") // a rebuild picks up a moved base tag too
	}
	if noNetwork(ctx) {
		args = append(args, "--network", "none")
	}
	for k, v := range buildArgs {
		args = append(args, "--build-arg", k+"="+v)
	}
	for k, v := range labels {
		args = append(args, "--label", k+"="+v)
	}
	cmd, done, err := d.command(ctx, append(args, ".")...)
	if err != nil {
		return "", err
	}
	defer done()
	// buildx names its instance in the log; a worker's carries the node's
	// mesh address, which members reading the log must not see.
	w := &replaceLines{w: log, old: []byte(name), new: []byte(builder)}
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, w, w
	err = cmd.Run()
	w.flush()
	if err != nil {
		return "", fmt.Errorf("buildx build: %w", err)
	}
	info, err := d.cli.ImageInspect(ctx, tag)
	if err != nil {
		return "", wrap(err)
	}
	return info.ID, nil
}
