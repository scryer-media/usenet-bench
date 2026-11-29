package downloadoff

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/klauspost/compress/zstd"
)

// MaxNZBBytes bounds a decompressed NZB. Real NZBs run to tens of megabytes;
// anything past this is a broken or hostile file, not a release.
const MaxNZBBytes = 512 << 20

// DecompressNZB streams the entry's .nzb.zst into dst, checks the decoded
// bytes against the manifest's sha256, and returns the decoded size. On any
// failure dst is removed.
func DecompressNZB(corpusDir string, entry Entry, dst string) (written int64, err error) {
	src, err := entry.NZBPath(corpusDir)
	if err != nil {
		return 0, err
	}
	in, err := os.Open(src)
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", entry.File, err)
	}
	defer in.Close()
	decoder, err := zstd.NewReader(in, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(1<<30))
	if err != nil {
		return 0, fmt.Errorf("open zstd stream %s: %w", entry.File, err)
	}
	defer decoder.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return 0, fmt.Errorf("create scratch NZB: %w", err)
	}
	defer func() {
		closeErr := out.Close()
		if err == nil && closeErr != nil {
			err = closeErr
		}
		if err != nil {
			_ = os.Remove(dst)
		}
	}()
	hash := sha256.New()
	written, err = io.Copy(io.MultiWriter(out, hash), io.LimitReader(decoder, MaxNZBBytes+1))
	if err != nil {
		return written, fmt.Errorf("decompress %s: %w", entry.File, err)
	}
	if written > MaxNZBBytes {
		return written, fmt.Errorf("decompress %s: larger than %d bytes", entry.File, MaxNZBBytes)
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != entry.NZBSHA256 {
		return written, &DigestMismatchError{ID: entry.ID, Want: entry.NZBSHA256, Got: got}
	}
	return written, nil
}

// DigestMismatchError is a corpus file that is not the NZB the manifest
// describes.
type DigestMismatchError struct {
	ID, Want, Got string
}

func (e *DigestMismatchError) Error() string {
	return fmt.Sprintf("entry %s: decompressed NZB sha256 is %s, manifest says %s", e.ID, e.Got, e.Want)
}

// IsDigestMismatch reports whether err is a DigestMismatchError.
func IsDigestMismatch(err error) bool {
	var mismatch *DigestMismatchError
	return errors.As(err, &mismatch)
}
