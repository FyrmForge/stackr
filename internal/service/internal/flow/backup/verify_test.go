package backup

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	bk "github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/s3"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func TestOrphanBackupKeepsOriginalAndPriorArchive(t *testing.T) {
	for _, kind := range []string{"garbage", "truncated gzip trailer"} {
		t.Run(kind, func(t *testing.T) {
			w := setup(t)
			w.fake.Volumes = []docker.VolumeInfo{{Name: w.vol.Name, SizeBytes: 10}}
			_, err := w.f.Volumes.Orphan(ctx, w.vol)
			must(t, err)
			sp := Spec{Dest: w.dest, Prefix: bk.OrphanPrefix(w.vol.ID), Trigger: "orphan", Mode: bk.Live, VerifyStored: true}
			previous, err := w.f.Backup(ctx, Subject{Volume: w.vol}, sp, io.Discard)
			must(t, err)
			good := w.fake.TarOut
			before := storedBytes(t, w.dest, previous.ObjectKey)
			w.fake.TarOut = damagedArchive(kind, good)

			err = w.f.Orphans(ctx, 0, w.dest, io.Discard)
			requireVerificationError(t, err, w.vol.Slug, w.dest.Name)
			_, err = w.f.Volumes.Get(ctx, w.vol.ID)
			must(t, err)
			for _, call := range w.fake.Calls() {
				if call.Method == "RemoveVolume" {
					t.Fatal("the volume was removed")
				}
			}
			runs, err := w.f.Backups.Runs(ctx, w.vol.ID)
			must(t, err)
			if len(runs) != 2 || runs[0].Status != bk.Failed || runs[0].ObjectKey == previous.ObjectKey || runs[1].Status != bk.Done {
				t.Fatalf("backup runs = %+v", runs)
			}
			if after := storedBytes(t, w.dest, previous.ObjectKey); !bytes.Equal(before, after) {
				t.Fatal("the previous good archive changed")
			}

			w.fake.TarOut = good
			must(t, w.f.Orphans(ctx, 0, w.dest, io.Discard))
			if _, err := w.f.Volumes.Get(ctx, w.vol.ID); err == nil {
				t.Fatal("the retry did not remove the orphan")
			}
			keys, err := open(w.dest).List(ctx, sp.Prefix+"/")
			must(t, err)
			if len(keys) != 1 || keys[0] == previous.ObjectKey {
				t.Fatalf("retry left %v, want only the verified final archive", keys)
			}
		})
	}
}

func TestOrphanOffBoxVerificationDoesNotFallBack(t *testing.T) {
	for _, tc := range []struct {
		name      string
		getStatus int
		putFails  bool
	}{
		{name: "missing object", getStatus: http.StatusNotFound},
		{name: "denied read", getStatus: http.StatusForbidden},
		{name: "failed response body", getStatus: http.StatusOK},
		{name: "upload failure falls back", putFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := setup(t)
			srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodPut:
					_, _ = io.Copy(io.Discard, r.Body)
					if tc.putFails && !strings.HasSuffix(r.URL.Path, "/"+s3.ProbeKey) {
						http.Error(rw, "<Error><Code>AccessDenied</Code></Error>", http.StatusForbidden)
						return
					}
					rw.Header().Set("ETag", "test")
				case http.MethodGet:
					if tc.getStatus == http.StatusOK {
						rw.Header().Set("Content-Length", "512")
						_, _ = io.WriteString(rw, "incomplete response")
						return
					}
					http.Error(rw, http.StatusText(tc.getStatus), tc.getStatus)
				case http.MethodDelete:
					rw.WriteHeader(http.StatusNoContent)
				}
			}))
			t.Cleanup(srv.Close)
			dest, err := w.f.Backups.Create(ctx, nil, bk.Dest{
				Name: "off-box", Endpoint: srv.URL, AccessKey: "key", SecretKey: "secret", Bucket: "bucket",
			}, nil)
			must(t, err)
			must(t, w.f.ProbeDest(ctx, dest))
			run, err := w.f.Backups.Start(ctx, bk.KindVolume, &w.vol.ID, nil, dest.ID, "schedule")
			must(t, err)
			_, err = w.f.Backups.Finish(ctx, run, "some-scheduled-archive", 42, nil)
			must(t, err)

			w.fake.Volumes = []docker.VolumeInfo{{Name: w.vol.Name, SizeBytes: 10}}
			_, err = w.f.Volumes.Orphan(ctx, w.vol)
			must(t, err)
			err = w.f.Orphans(ctx, 0, w.dest, io.Discard)
			local, lerr := open(w.dest).List(ctx, bk.OrphanPrefix(w.vol.ID)+"/")
			must(t, lerr)
			if tc.putFails {
				must(t, err)
				if len(local) != 1 {
					t.Fatalf("upload failure should fall back, local archives = %v", local)
				}
				return
			}
			requireVerificationError(t, err, w.vol.Slug, dest.Name)
			_, err = w.f.Volumes.Get(ctx, w.vol.ID)
			must(t, err)
			runs, err := w.f.Backups.Runs(ctx, w.vol.ID)
			must(t, err)
			if len(local) != 0 || len(runs) != 2 || runs[0].DestID != dest.ID || runs[0].Status != bk.Failed {
				t.Errorf("verification should fail off-box without falling back, archives = %v, runs = %+v", local, runs)
			}
		})
	}
}

func TestRestoreRequiresVerifiedSafetyBackup(t *testing.T) {
	for _, kind := range []string{"garbage", "truncated gzip trailer"} {
		t.Run(kind, func(t *testing.T) {
			w := setup(t)
			sub := Subject{Volume: w.vol}
			source, err := w.f.Backup(ctx, sub, w.spec(0), io.Discard)
			must(t, err)
			pre := Spec{Dest: w.dest, Prefix: bk.Prefix("o1", w.vol.ID, ""), Keep: 1}
			priorSpec := pre
			priorSpec.Trigger, priorSpec.VerifyStored = bk.PreRestore, true
			prior, err := w.f.Backup(ctx, sub, priorSpec, io.Discard)
			must(t, err)
			before := storedBytes(t, w.dest, prior.ObjectKey)
			w.fake.TarOut = damagedArchive(kind, w.fake.TarOut)

			swapped := false
			err = w.f.Restore(ctx, Restore{
				RunID: source.ID, SourceVolumeID: w.vol.ID, Target: sub, Pre: pre,
				Swap: func() error { swapped = true; return nil },
			}, io.Discard)
			requireVerificationError(t, err, w.vol.Slug, w.dest.Name)
			if swapped || slices.Contains(order(w.fake), "UntarVolume") {
				t.Fatal("restore started wiping the target")
			}
			runs, err := w.f.Backups.Runs(ctx, w.vol.ID)
			must(t, err)
			if len(runs) != 3 || runs[0].Status != bk.Failed || runs[0].Trigger != bk.PreRestore {
				t.Fatalf("backup runs = %+v", runs)
			}
			if after := storedBytes(t, w.dest, prior.ObjectKey); !bytes.Equal(before, after) {
				t.Fatal("the previous good archive changed")
			}
		})
	}
}

func damagedArchive(kind string, good []byte) []byte {
	if kind == "garbage" {
		return []byte("this is not a compressed archive")
	}
	return good[:len(good)-5]
}

func storedBytes(t *testing.T, dest store.BackupDest, key string) []byte {
	t.Helper()
	r, err := open(dest).Get(ctx, key)
	must(t, err)
	data, err := io.ReadAll(r)
	must(t, r.Close())
	must(t, err)
	return data
}

func requireVerificationError(t *testing.T, err error, volume, destination string) {
	t.Helper()
	var verification *storedVerificationError
	if !errors.As(err, &verification) || !strings.Contains(err.Error(), volume) || !strings.Contains(err.Error(), destination) {
		t.Fatalf("verification error naming %s and %s expected, got %v", volume, destination, err)
	}
}

type archiveSource struct {
	s3.Destination
	body io.ReadCloser
}

func (s archiveSource) Get(context.Context, string) (io.ReadCloser, error) { return s.body, nil }

type archiveBody struct {
	io.Reader
	close func() error
}

func (b archiveBody) Close() error { return b.close() }

func TestVerifyStoredArchiveChecksExactBytesAndCloses(t *testing.T) {
	const pass = "verification test"
	closeFailed := errors.New("close failed")
	seal := func(data []byte) []byte {
		var buf bytes.Buffer
		enc, err := encrypt(&buf, pass, keyWorkFactor)
		must(t, err)
		_, err = enc.Write(data)
		must(t, err)
		must(t, enc.Close())
		return buf.Bytes()
	}
	plain := tarGz(t, "data.txt", "valid backup")
	good := seal(plain)
	digest := sha256.Sum256(good)
	for _, tc := range []struct {
		name    string
		data    []byte
		close   error
		cancel  bool
		wantErr bool
	}{
		{name: "verified", data: good},
		{name: "different valid archive", data: seal(plain), wantErr: true},
		{name: "truncated age object", data: good[:len(good)-1], wantErr: true},
		{name: "trailing ciphertext", data: append(bytes.Clone(good), 0), wantErr: true},
		{name: "close failure", data: good, close: closeFailed, wantErr: true},
		{name: "cancelled at close", data: good, cancel: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work, cancel := context.WithCancel(ctx)
			defer cancel()
			closed := false
			obj := archiveSource{body: archiveBody{Reader: bytes.NewReader(tc.data), close: func() error {
				closed = true
				if tc.cancel {
					cancel()
				}
				return tc.close
			}}}
			err := verifyStoredArchive(work, obj, "exact-key", pass, int64(len(good)), digest[:], true)
			if (err != nil) != tc.wantErr || !closed {
				t.Fatalf("verify = %v, closed = %t", err, closed)
			}
			if (tc.close != nil && !errors.Is(err, tc.close)) || (tc.cancel && !errors.Is(err, context.Canceled)) {
				t.Fatalf("close or cancellation error was lost: %v", err)
			}
		})
	}
}

func TestVerifyArchiveBoundsDumpAndTarTail(t *testing.T) {
	archive := tarGz(t, "big", strings.Repeat("x", 4096))
	const smallLimit = 1024
	must(t, verifyArchive(bytes.NewReader(archive), true, smallLimit))
	if err := verifyArchive(bytes.NewReader(archive), false, smallLimit); err == nil {
		t.Fatal("dump exceeded the decompression limit")
	}
	withTail := bytes.NewBuffer(bytes.Clone(archive))
	gz := gzip.NewWriter(withTail)
	_, err := gz.Write(make([]byte, smallLimit+1))
	must(t, err)
	must(t, gz.Close())
	if err := verifyArchive(withTail, true, smallLimit); err == nil {
		t.Fatal("archive exceeded the limit after tar EOF")
	}
	var empty bytes.Buffer
	must(t, gzip.NewWriter(&empty).Close())
	emptyMembers := append(bytes.Clone(archive), bytes.Repeat(empty.Bytes(), smallLimit)...)
	if err := verifyArchive(bytes.NewReader(emptyMembers), true, smallLimit); err == nil {
		t.Fatal("archive exceeded the compressed limit after tar EOF")
	}
	for _, isTar := range []bool{true, false} {
		t.Run(fmt.Sprint("tar=", isTar), func(t *testing.T) {
			if err := verifyArchive(bytes.NewReader(archive[:len(archive)-5]), isTar, maxDumpVerify); err == nil {
				t.Fatal("archive with a truncated gzip trailer passed")
			}
		})
	}
}
