package s3

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// DefaultVersionDays is how long old versions are kept when a slice says
// nothing.
const DefaultVersionDays = 7

// abortDays is how long an incomplete multipart upload may sit before the
// server drops its parts; always on.
const abortDays = 7

// Protect is a bucket's data-protection settings. VersionDays 0 = versioning
// off (suspended; old versions still age out after DefaultVersionDays).
// QuotaBytes 0 = no cap. CORS is the allowed origins, empty = no CORS.
type Protect struct {
	VersionDays int
	QuotaBytes  int64
	CORS        []string
}

// Protect makes the bucket match p: versioning, the lifecycle rules, quota
// and CORS. Every call writes all of it, so it is idempotent and a re-sync
// repairs drift. Only the root key (this Admin) may do any of it; an app key
// never holds the actions (see GrantUser).
func (a Admin) Protect(ctx context.Context, name string, p Protect) (err error) {
	defer unDial(&err)
	c := a.c()
	status := types.BucketVersioningStatusSuspended
	days := DefaultVersionDays
	if p.VersionDays > 0 {
		status, days = types.BucketVersioningStatusEnabled, p.VersionDays
	}
	if _, err := c.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{
		Bucket:                  aws.String(name),
		VersioningConfiguration: &types.VersioningConfiguration{Status: status},
	}); err != nil {
		return fmt.Errorf("versioning: %w", err)
	}
	// One lifecycle document holds all three rules: a PUT replaces the lot.
	if _, err := c.PutBucketLifecycleConfiguration(ctx, &s3.PutBucketLifecycleConfigurationInput{
		Bucket: aws.String(name),
		LifecycleConfiguration: &types.BucketLifecycleConfiguration{Rules: []types.LifecycleRule{
			{
				ID: aws.String("abort-incomplete-uploads"), Status: types.ExpirationStatusEnabled,
				Filter:                         &types.LifecycleRuleFilter{Prefix: aws.String("")},
				AbortIncompleteMultipartUpload: &types.AbortIncompleteMultipartUpload{DaysAfterInitiation: aws.Int32(abortDays)},
			},
			{
				ID: aws.String("expire-old-versions"), Status: types.ExpirationStatusEnabled,
				Filter:                      &types.LifecycleRuleFilter{Prefix: aws.String("")},
				NoncurrentVersionExpiration: &types.NoncurrentVersionExpiration{NoncurrentDays: aws.Int32(int32(days))},
			},
			{
				ID: aws.String("expire-delete-markers"), Status: types.ExpirationStatusEnabled,
				Filter:     &types.LifecycleRuleFilter{Prefix: aws.String("")},
				Expiration: &types.LifecycleExpiration{ExpiredObjectDeleteMarker: aws.Bool(true)},
			},
		}},
	}); err != nil {
		return fmt.Errorf("lifecycle: %w", err)
	}
	if err := a.setQuota(ctx, name, p.QuotaBytes); err != nil {
		return fmt.Errorf("quota: %w", err)
	}
	if err := a.setCORS(ctx, name, p.CORS); err != nil {
		return fmt.Errorf("cors: %w", err)
	}
	return nil
}

func (a Admin) setQuota(ctx context.Context, name string, bytes int64) error {
	body, _ := json.Marshal(map[string]any{"quota": bytes, "quotatype": "HARD"})
	return a.admin(ctx, http.MethodPut, "set-bucket-quota", url.Values{"bucket": {name}}, body)
}

func (a Admin) setCORS(ctx context.Context, name string, origins []string) error {
	if len(origins) == 0 {
		_, err := a.c().DeleteBucketCors(ctx, &s3.DeleteBucketCorsInput{Bucket: aws.String(name)})
		var ae interface{ ErrorCode() string }
		if errors.As(err, &ae) && ae.ErrorCode() == "NoSuchCORSConfiguration" {
			return nil
		}
		return err
	}
	_, err := a.c().PutBucketCors(ctx, &s3.PutBucketCorsInput{
		Bucket: aws.String(name),
		CORSConfiguration: &types.CORSConfiguration{CORSRules: []types.CORSRule{{
			AllowedOrigins: origins,
			AllowedMethods: []string{"GET", "PUT", "POST", "DELETE", "HEAD"},
			AllowedHeaders: []string{"*"},
			ExposeHeaders:  []string{"ETag"},
			MaxAgeSeconds:  aws.Int32(3600),
		}}},
	})
	return err
}

// entry is one version or delete marker of a key.
type entry struct {
	Key      string
	ID       string
	Modified time.Time
	Marker   bool
	Latest   bool
	Size     int64
	ETag     string
}

// versions walks every version and delete marker under prefix and hands each
// page to fn. A bucket that is gone yields nothing.
func (a Admin) versions(ctx context.Context, name, prefix string, fn func([]entry) error) error {
	p := s3.NewListObjectVersionsPaginator(a.c(), &s3.ListObjectVersionsInput{
		Bucket: aws.String(name), Prefix: aws.String(prefix),
	})
	for p.HasMorePages() {
		pctx, cancel := context.WithTimeout(ctx, pageLimit) // a server that never answers cannot hang a listing
		out, err := p.NextPage(pctx)
		cancel()
		if err != nil {
			return err
		}
		var page []entry
		for _, v := range out.Versions {
			page = append(page, entry{aws.ToString(v.Key), aws.ToString(v.VersionId), aws.ToTime(v.LastModified), false, aws.ToBool(v.IsLatest), aws.ToInt64(v.Size), aws.ToString(v.ETag)})
		}
		for _, m := range out.DeleteMarkers {
			page = append(page, entry{aws.ToString(m.Key), aws.ToString(m.VersionId), aws.ToTime(m.LastModified), true, aws.ToBool(m.IsLatest), 0, ""})
		}
		if err := fn(page); err != nil {
			return err
		}
	}
	return nil
}

// Sizes is the bytes of current objects and of old versions, apart.
func (a Admin) Sizes(ctx context.Context, name string) (current, old int64, err error) {
	defer unDial(&err)
	err = a.versions(ctx, name, "", func(page []entry) error {
		for _, e := range page {
			if e.Latest {
				current += e.Size
			} else {
				old += e.Size
			}
		}
		return nil
	})
	return current, old, err
}

// pick is the version of one key that was current at t: the newest entry at
// or before t. ok is false when there is nothing to copy: the key did not
// exist then (no entry, or a delete marker was newest). ambiguous is a
// version and a delete marker with the same timestamp that neither is the
// latest of: the listing gives no order between them, so the caller leaves
// the key alone. The listed IsLatest flag is only an ordering hint; whether
// the version is still current is checked live before copying. Restore
// never deletes.
func pick(es []entry, t time.Time) (e entry, ok, ambiguous bool) {
	sort.SliceStable(es, func(i, j int) bool {
		if !es[i].Modified.Equal(es[j].Modified) {
			return es[i].Modified.After(es[j].Modified)
		}
		return es[i].Latest && !es[j].Latest
	})
	for i, c := range es {
		if c.Modified.After(t) {
			continue
		}
		if i+1 < len(es) && es[i+1].Modified.Equal(c.Modified) && es[i+1].Marker != c.Marker && !c.Latest {
			return c, false, true
		}
		return c, !c.Marker, false
	}
	return entry{}, false, false
}

// head is what a key serves now: its version id ("" when there is none: the
// key is deleted or gone), size and ETag.
type head struct {
	ID, ETag string
	Size     int64
}

// current reads the key's live head. One request, under headLimit.
func (a Admin) current(ctx context.Context, name, key string) (head, error) {
	ctx, cancel := context.WithTimeout(ctx, headLimit)
	defer cancel()
	out, err := a.c().HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(name), Key: aws.String(key)})
	var re *awshttp.ResponseError
	if errors.As(err, &re) && re.HTTPStatusCode() == http.StatusNotFound {
		return head{}, nil
	}
	if err != nil {
		return head{}, err
	}
	return head{aws.ToString(out.VersionId), aws.ToString(out.ETag), aws.ToInt64(out.ContentLength)}, nil
}

// copyMax is the largest object one CopyObject moves.
const copyMax = 5 << 30

// RestoreResult counts what Restore did. Err is the first failure, if any.
// NotTried are keys that needed a restore when it stopped; Changed are keys an
// app wrote during the restore, left alone.
type RestoreResult struct {
	Restored, Skipped, Failed, NotTried, Changed int
	Err                                          error
}

// Restore copies the version of every key under prefix that was current at
// t back on top as a new version. exact limits it to the key named prefix
// itself. Keys that did not exist at t are left alone: it never deletes.
// It is per key, not atomic: a failure on one key is counted and the rest
// go on. progress, if set, is told after each key; note gets a line for what
// the job log should say (an outage, a key left alone).
//
// A server that is restarting is waited for, see step. On cancel the counts
// come back with ctx.Err().
// ponytail: collects every version under prefix in memory and copies one key
// at a time; a bucket past a few million versions wants paging by key. An
// object over 5 GiB fails (CopyObject's cap); multipart UploadPartCopy later.
func (a Admin) Restore(ctx context.Context, name, prefix string, exact bool, t time.Time, progress func(RestoreResult), note func(string)) (res RestoreResult, err error) {
	defer unDial(&err)
	say := func(s string) {
		if note != nil {
			note(s)
		}
	}
	var by map[string][]entry
	if err := a.step(ctx, name, say, func() error {
		by = map[string][]entry{}
		return a.versions(ctx, name, prefix, func(page []entry) error {
			for _, e := range page {
				if !exact || e.Key == prefix {
					by[e.Key] = append(by[e.Key], e)
				}
			}
			return nil
		})
	}); err != nil {
		return RestoreResult{}, unstop(err)
	}
	keys := make([]string, 0, len(by))
	for k := range by {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var r RestoreResult
	c := a.c()
	for i, k := range keys {
		if err := ctx.Err(); err != nil {
			return r, err
		}
		e, ok, amb := pick(by[k], t)
		var cur head
		if ok && !amb {
			if err := a.step(ctx, name, say, func() (err error) { cur, err = a.current(ctx, name, k); return }); err != nil {
				if stopped, err := a.failed(ctx, &r, k, err, keys[i+1:], by, t); stopped || err != nil {
					return r, err
				}
				continue
			}
		}
		switch {
		case amb:
			r.Failed++
			r.Err = cmpErr(r.Err, fmt.Errorf("%s: a version and a delete marker share a timestamp, left alone", k))
		case !ok, cur.ID == e.ID:
			r.Skipped++
		case e.Size > copyMax:
			r.Failed++
			r.Err = cmpErr(r.Err, fmt.Errorf("%s: over 5 GiB, too large to restore", k))
		default:
			src := (&url.URL{Path: name + "/" + k}).EscapedPath() + "?versionId=" + url.QueryEscape(e.ID)
			sent, changed := false, false
			err := a.step(ctx, name, say, func() error {
				if sent {
					// An earlier try may have landed with its answer lost, or an
					// app may have written since: look before sending again. A
					// multipart object's ETag changes on a copy, so such a copy
					// reads as changed.
					h, err := a.current(ctx, name, k)
					switch {
					case err != nil:
						return err
					case h == cur: // untouched: send
					case h.Size == e.Size && sameETag(h.ETag, e.ETag): // landed, its answer was lost
						return nil
					default:
						changed = true
						return nil
					}
				}
				sent = true
				// One attempt: a second send is step's to make, after it has looked.
				_, err := c.CopyObject(ctx, &s3.CopyObjectInput{
					Bucket: aws.String(name), Key: aws.String(k), CopySource: aws.String(src),
				}, func(o *s3.Options) { o.Retryer = aws.NopRetryer{} })
				return err
			})
			switch {
			case err != nil:
				if stopped, err := a.failed(ctx, &r, k, err, keys[i+1:], by, t); stopped || err != nil {
					return r, err
				}
				continue
			case changed:
				r.Changed++
				say(k + " changed during the restore, left alone")
			default:
				r.Restored++ // counted before ctx is looked at: the copy is done
			}
		}
		if progress != nil {
			progress(r)
		}
	}
	return r, nil
}

func sameETag(a, b string) bool {
	return a != "" && strings.Trim(a, `"`) == strings.Trim(b, `"`)
}

// failed counts key k as failed with err. A cancel returns ctx.Err() (stopped
// false, the error set); a stop (the server did not come back, or will not
// take this node's calls) also counts the rest from the listing in memory:
// NotTried for those that needed a restore, the others as they always count.
func (a Admin) failed(ctx context.Context, r *RestoreResult, k string, err error, rest []string, by map[string][]entry, t time.Time) (stopped bool, cancel error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	r.Failed++
	r.Err = cmpErr(r.Err, keyErr(k, unstop(err)))
	var s stopRestore
	if !errors.As(err, &s) {
		return false, nil
	}
	for _, k := range rest {
		switch e, ok, amb := pick(by[k], t); {
		case amb:
			r.Failed++
		case !ok, e.Latest:
			r.Skipped++
		case e.Size > copyMax:
			r.Failed++
		default:
			r.NotTried++
		}
	}
	return true, nil
}

const (
	headLimit   = 30 * time.Second // one HeadObject; a CopyObject has none, a 5 GB copy is slow
	pageLimit   = 60 * time.Second // one listing page
	upLimit     = 5 * time.Second  // the "is it back" probe
	outageLimit = 60 * time.Second // one outage, by the clock, requests included
	maxOutages  = 3                // one key that meets this many is failed
)

// stopRestore is a step that cannot go on: the server did not come back in
// time, or refuses for good (a worker too old, a tile gone).
type stopRestore struct{ err error }

func (e stopRestore) Error() string { return e.err.Error() }
func (e stopRestore) Unwrap() error { return e.err }

func unstop(err error) error {
	var s stopRestore
	if errors.As(err, &s) {
		return s.err
	}
	return err
}

// step runs f, one listing or one key. On trouble (see trouble) it asks
// whether the server is up. Up: f runs once more, as the outage may just have
// ended; trouble again with the server up is f's own failure. Down: it is
// noted, the server is polled for up to outageLimit, and f runs again when it
// is back. A step that meets maxOutages is failed, and the caller goes on to
// the next key; a server that stays away, or refuses for good, is a
// stopRestore.
func (a Admin) step(ctx context.Context, name string, say func(string), f func() error) error {
	outages, again := 0, false
	for {
		err := f()
		if err == nil {
			return nil
		}
		if d, ok := finalDial(err); ok {
			return stopRestore{d}
		}
		if !trouble(ctx, err) {
			return err
		}
		alive, final := a.up(ctx, name)
		switch {
		case final != nil:
			return stopRestore{final}
		case alive && again:
			return err
		case alive:
			again = true
			continue
		}
		if outages++; outages >= maxOutages {
			return err
		}
		say(plain(err) + ", waiting for it")
		start := time.Now()
		for {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			left := outageLimit - time.Since(start)
			if left <= 0 {
				return stopRestore{err}
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(min(2*time.Second, left)):
			}
			if alive, final = a.up(ctx, name); final != nil {
				return stopRestore{final}
			} else if alive {
				break
			}
		}
		say("back after " + time.Since(start).Round(time.Second).String())
		again = false
	}
}

// up asks, with one attempt and a short limit, whether the server answers:
// any HTTP answer under 500 is up. final is a dial that will not work
// however long we wait.
func (a Admin) up(ctx context.Context, name string) (alive bool, final error) {
	pctx, cancel := context.WithTimeout(ctx, upLimit)
	defer cancel()
	_, err := a.c().ListObjectVersions(pctx, &s3.ListObjectVersionsInput{Bucket: aws.String(name), MaxKeys: aws.Int32(1)},
		func(o *s3.Options) { o.Retryer = aws.NopRetryer{} })
	var re *awshttp.ResponseError
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &re) && re.HTTPStatusCode() > 0 && re.HTTPStatusCode() < 500:
		return true, nil
	}
	final, _ = finalDial(err)
	return false, final
}

// finalDial is the cause of a dial that waiting cannot fix.
func finalDial(err error) (error, bool) {
	var d *DialError
	if errors.As(err, &d) && !d.RetryableError() && !errors.Is(d.Err, context.Canceled) && !errors.Is(d.Err, context.DeadlineExceeded) {
		return d.Err, true
	}
	return nil, false
}

// trouble: what a server restarting, or one that is not there, looks like: a
// dial worth repeating, a 5xx, or an answer that was cut or never came
// (EOF, a reset, our own per-request limit while the caller's ctx lives). A
// refused copy or a bad key is not trouble.
func trouble(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	var d *DialError
	if errors.As(err, &d) {
		_, final := finalDial(err)
		return !final
	}
	var re *awshttp.ResponseError
	if errors.As(err, &re) && re.HTTPStatusCode() >= 500 {
		return true
	}
	var ue *url.Error
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ue) // no response came
}

// plain is a failure as one short sentence for the job log.
func plain(err error) string {
	var d *DialError
	if errors.As(err, &d) {
		return d.Err.Error()
	}
	err = short(err)
	for u := errors.Unwrap(err); u != nil; u = errors.Unwrap(err) {
		err = u
	}
	return err.Error()
}

func cmpErr(first, next error) error {
	if first != nil {
		return first
	}
	return next
}
