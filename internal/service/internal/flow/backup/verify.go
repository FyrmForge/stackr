package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/FyrmForge/stackr/internal/service/internal/s3"
)

const (
	maxDumpVerify = 1 << 40
	// Gzip must validate its trailer after tar ends. Allow tar record padding
	// without draining unlimited unparsed data.
	maxTarTail = 1 << 20
)

// A verification error keeps an orphan on its source node, even when an
// alternate destination is available.
type storedVerificationError struct{ error }

func (e *storedVerificationError) Unwrap() error { return e.error }

type archiveReader struct {
	ctx context.Context
	src io.Reader
}

func (r archiveReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(p)
}

// verifyStoredArchive reads back the uploaded bytes from the exact key and
// checks the archive before the run can become done. It needs no scratch copy.
func verifyStoredArchive(ctx context.Context, dest s3.Destination, key, pass string, size int64, expected []byte, isTar bool) (err error) {
	if key == "" || size <= 0 || size == math.MaxInt64 {
		return errors.New("the upload did not record an archive key and size")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	obj, err := dest.Get(ctx, key)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, obj.Close(), ctx.Err()) }()

	ciphertext := &io.LimitedReader{R: archiveReader{ctx, obj}, N: size + 1}
	digest := sha256.New()
	plain, err := decrypt(io.TeeReader(ciphertext, digest), pass)
	if err != nil {
		return err
	}
	if err := verifyArchive(plain, isTar, maxDumpVerify); err != nil {
		return err
	}
	if ciphertext.N != 1 || !bytes.Equal(expected, digest.Sum(nil)) {
		return errors.New("the stored archive differs from the upload")
	}
	return nil
}

// verifyArchive checks gzip through EOF, including its trailer and, for a
// decrypted stream, the end of the authenticated object. Tar can end before
// gzip reaches either one. Limit dump data and trailing tar bytes while
// letting tar parse the volume itself at any size.
func verifyArchive(src io.Reader, isTar bool, limit int64) (err error) {
	input := &struct{ io.Reader }{Reader: src}
	gz, err := gzip.NewReader(input)
	if err != nil {
		return fmt.Errorf("not a gzip archive: %w", err)
	}
	defer func() { err = errors.Join(err, gz.Close()) }()
	var compressedTail io.LimitedReader
	if isTar {
		tr := tar.NewReader(gz)
		for {
			if _, err := tr.Next(); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				return fmt.Errorf("corrupt tar archive: %w", err)
			}
		}
		limit = min(limit, maxTarTail)
		// Bound compressed reads too. An empty gzip member uses no
		// decompressed bytes, and gzip can read a series of them.
		compressedTail = io.LimitedReader{R: src, N: 2*limit + 1}
		input.Reader = &compressedTail
	}
	plain := &io.LimitedReader{R: gz, N: limit + 1}
	if _, err := io.Copy(io.Discard, plain); err != nil {
		return fmt.Errorf("corrupt gzip stream: %w", err)
	}
	if plain.N == 0 || (isTar && compressedTail.N == 0) {
		return errors.New("archive expands past the verify limit")
	}
	return nil
}
