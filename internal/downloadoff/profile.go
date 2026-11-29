package downloadoff

import (
	"archive/tar"
	"bufio"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

// profileFileLimit bounds one file taken into a profile, logs apart. State
// databases and API snapshots are far smaller; anything larger is payload
// that escaped the downloads directory. A log is never left out for its
// size: a long queue's client log runs past this limit, and it is the only
// record of what the client did.
const profileFileLimit = 64 << 20

// isLogFile is the rule phaseLogs lists a phase's logs by: a .log file or a
// rotated copy of one.
func isLogFile(name string) bool {
	return strings.HasSuffix(name, ".log") || strings.Contains(name, ".log.")
}

// scrubLog copies a log into a temporary file line by line, each line
// through the scrub, so a log of any size is taken with one line in memory.
// The caller closes and removes the file; it is positioned at its start.
func scrubLog(src string, scrub scrubber) (tmp *os.File, size int64, err error) {
	in, err := os.Open(src)
	if err != nil {
		return nil, 0, err
	}
	defer in.Close()
	tmp, err = os.CreateTemp("", "profile-log-*")
	if err != nil {
		return nil, 0, err
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
			tmp = nil
		}
	}()
	reader := bufio.NewReaderSize(in, 1<<20)
	writer := bufio.NewWriterSize(tmp, 1<<20)
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			written, writeErr := writer.Write(scrub.apply(line))
			size += int64(written)
			if writeErr != nil {
				return nil, 0, writeErr
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return nil, 0, readErr
		}
	}
	if err = writer.Flush(); err != nil {
		return nil, 0, err
	}
	if _, err = tmp.Seek(0, io.SeekStart); err != nil {
		return nil, 0, err
	}
	return tmp, size, nil
}

// ProfileDir is a directory taken into a profile under Prefix, leaving out
// any subdirectory named in Skip (relative to Root).
type ProfileDir struct {
	Prefix string
	Root   string
	Skip   []string
}

// ProfileFile is an in-memory file taken into a profile.
type ProfileFile struct {
	Path     string
	Contents []byte
}

// WriteProfile writes a .tar.zst holding the directories and files given.
// Every file's contents pass through the secret redaction first, so the
// password cannot reach the archive even from a file the scrub missed. A file
// over the size limit is left out and named in skipped.txt, unless it is a
// log: a log is always taken whole.
func WriteProfile(dst string, dirs []ProfileDir, files []ProfileFile, secret string) (err error) {
	return writeProfileScrubbed(dst, dirs, files, scrubber{password: secret})
}

// writeProfileScrubbed is WriteProfile with the run's whole scrub: the
// provider's password, host and account name.
func writeProfileScrubbed(dst string, dirs []ProfileDir, files []ProfileFile, scrub scrubber) (err error) {
	tmp := dst + ".partial"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("create profile: %w", err)
	}
	defer func() {
		if out != nil {
			_ = out.Close()
		}
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()
	encoder, err := zstd.NewWriter(out, zstd.WithEncoderLevel(zstd.SpeedBetterCompression), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return err
	}
	archive := tar.NewWriter(encoder)
	modTime := time.Now().UTC().Truncate(time.Second)
	add := func(name string, contents []byte) error {
		contents = scrub.apply(contents)
		header := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(contents)), ModTime: modTime, Typeflag: tar.TypeReg, Format: tar.FormatPAX}
		if err := archive.WriteHeader(header); err != nil {
			return err
		}
		_, err := archive.Write(contents)
		return err
	}
	addLog := func(name, src string) error {
		scrubbed, size, err := scrubLog(src, scrub)
		if err != nil {
			return err
		}
		defer func() {
			_ = scrubbed.Close()
			_ = os.Remove(scrubbed.Name())
		}()
		header := &tar.Header{Name: name, Mode: 0o644, Size: size, ModTime: modTime, Typeflag: tar.TypeReg, Format: tar.FormatPAX}
		if err := archive.WriteHeader(header); err != nil {
			return err
		}
		_, err = io.Copy(archive, scrubbed)
		return err
	}
	var skipped []string
	for _, dir := range dirs {
		skip := map[string]bool{}
		for _, name := range dir.Skip {
			skip[filepath.Clean(filepath.Join(dir.Root, name))] = true
		}
		var paths []string
		walkErr := filepath.WalkDir(dir.Root, func(p string, entry fs.DirEntry, err error) error {
			if err != nil {
				if os.IsNotExist(err) && p == dir.Root {
					return filepath.SkipDir
				}
				return err
			}
			if entry.IsDir() {
				if skip[filepath.Clean(p)] {
					return filepath.SkipDir
				}
				return nil
			}
			if entry.Type().IsRegular() {
				paths = append(paths, p)
			}
			return nil
		})
		if walkErr != nil {
			return fmt.Errorf("walk %s: %w", dir.Root, walkErr)
		}
		sort.Strings(paths)
		for _, p := range paths {
			rel, err := filepath.Rel(dir.Root, p)
			if err != nil {
				return err
			}
			name := path.Join(dir.Prefix, filepath.ToSlash(rel))
			info, err := os.Stat(p)
			if err != nil {
				return err
			}
			if isLogFile(filepath.Base(p)) {
				if err := addLog(name, p); err != nil {
					return fmt.Errorf("take log %s: %w", name, err)
				}
				continue
			}
			if info.Size() > profileFileLimit {
				skipped = append(skipped, fmt.Sprintf("%s\t%d bytes", name, info.Size()))
				continue
			}
			contents, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			if err := add(name, contents); err != nil {
				return err
			}
		}
	}
	for _, file := range files {
		if err := add(file.Path, file.Contents); err != nil {
			return err
		}
	}
	if len(skipped) > 0 {
		var list []byte
		for _, line := range skipped {
			list = append(list, line...)
			list = append(list, '\n')
		}
		if err := add("skipped.txt", list); err != nil {
			return err
		}
	}
	if err := archive.Close(); err != nil {
		return err
	}
	if err := encoder.Close(); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		out = nil
		return err
	}
	out = nil
	return os.Rename(tmp, dst)
}
