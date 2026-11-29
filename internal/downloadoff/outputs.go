package downloadoff

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/scryer-media/usenet-bench/internal/benchmark"
)

// OutputFile is one file a client left in its completion directory.
type OutputFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	// Kind is "usable" (an end file someone can open), "intermediate" (an
	// archive volume, split part or recovery file that exists to make
	// something else), "sidecar" (nfo, sfv, nzb and the like) or
	// "bookkeeping" (the client's own marker).
	Kind string `json:"kind"`
}

const (
	KindUsable       = "usable"
	KindIntermediate = "intermediate"
	KindSidecar      = "sidecar"
	KindBookkeeping  = "bookkeeping"
)

var (
	rarVolumeExpression   = regexp.MustCompile(`\.(rar|r\d{2,3}|s\d{2})$`)
	splitPartExpression   = regexp.MustCompile(`\.(\d{3}|7z\.\d{3}|z\d{2}|zip\.\d{3})$`)
	recoveryExpression    = regexp.MustCompile(`\.(par2|par3|rev)$`)
	intermediateExtension = map[string]bool{".7z": true, ".zip": true}
	sidecarExtension      = map[string]bool{".nfo": true, ".diz": true, ".url": true, ".sfv": true, ".md5": true, ".sha1": true, ".nzb": true, ".srr": true, ".srs": true}
)

// sidecarTextLimit is the size under which a .txt is taken for a release note
// rather than content.
const sidecarTextLimit = 1 << 20

// ClassifyOutput names a delivered file's kind from its name and size. It
// follows Weaver's notion of a usable file: an archive volume, a split part
// or a recovery file is never usable, whatever arrived of it.
func ClassifyOutput(name string, size int64) string {
	lower := strings.ToLower(filepath.Base(name))
	ext := filepath.Ext(lower)
	switch {
	case recoveryExpression.MatchString(lower), rarVolumeExpression.MatchString(lower), splitPartExpression.MatchString(lower), intermediateExtension[ext]:
		return KindIntermediate
	case sidecarExtension[ext], ext == ".txt" && size < sidecarTextLimit:
		return KindSidecar
	default:
		return KindUsable
	}
}

// HashOutputs walks a client's completion directory and records every file's
// relative path, size and sha256, streamed one file at a time. A missing
// directory is an empty output.
func HashOutputs(client benchmark.Client, outputDir string) ([]OutputFile, error) {
	var files []OutputFile
	if _, err := os.Stat(outputDir); os.IsNotExist(err) {
		return nil, nil
	}
	err := filepath.WalkDir(outputDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			// A link or device in the output is recorded, never followed.
			rel, _ := filepath.Rel(outputDir, path)
			files = append(files, OutputFile{Path: filepath.ToSlash(rel), Size: -1, Kind: KindBookkeeping})
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(outputDir, path)
		if err != nil {
			return err
		}
		file := OutputFile{Path: filepath.ToSlash(rel), Size: info.Size()}
		bookkeeping, err := benchmark.IsClientBookkeepingFile(client, outputDir, path, info.Size())
		if err != nil {
			return err
		}
		if bookkeeping {
			file.Kind = KindBookkeeping
		} else {
			file.Kind = ClassifyOutput(rel, info.Size())
		}
		if file.SHA256, err = hashFile(path); err != nil {
			return err
		}
		files = append(files, file)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("hash %s output: %w", client, err)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

func hashFile(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// OutputSummary counts a client's delivered files.
type OutputSummary struct {
	Files       int   `json:"files"`
	Bytes       int64 `json:"bytes"`
	UsableFiles int   `json:"usable_files"`
	UsableBytes int64 `json:"usable_bytes"`
}

// Summarize counts files and usable files.
func Summarize(files []OutputFile) OutputSummary {
	var summary OutputSummary
	for _, file := range files {
		if file.Kind == KindBookkeeping {
			continue
		}
		summary.Files++
		summary.Bytes += file.Size
		if file.Kind == KindUsable {
			summary.UsableFiles++
			summary.UsableBytes += file.Size
		}
	}
	return summary
}
