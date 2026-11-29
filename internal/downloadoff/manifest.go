// Package downloadoff runs a corpus of real posts through two clients against
// one real provider, one release and one client at a time, and compares what
// each delivered. Completion is the measure; speed is recorded beside it.
package downloadoff

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// ManifestName is the corpus index, one entry per line.
const ManifestName = "manifest.jsonl"

// Entry is one corpus line. Unknown fields are kept out of the way
// rather than refused, so a corpus that adds a field does not stop a run.
type Entry struct {
	ID         string    `json:"id"`
	File       string    `json:"file"`
	NZBSHA256  string    `json:"nzb_sha256"`
	Indexer    string    `json:"indexer"`
	GUID       string    `json:"guid"`
	Title      string    `json:"title"`
	CategoryID int       `json:"category_id"`
	Category   string    `json:"category"`
	Group      string    `json:"group"`
	SizeBytes  int64     `json:"size_bytes"`
	NZBBytes   int64     `json:"nzb_bytes"`
	PostedAt   time.Time `json:"posted_at"`
	AgeDays    float64   `json:"age_days"`
	Grabs      int       `json:"grabs"`
	Newsgroups []string  `json:"newsgroups"`
	Poster     string    `json:"poster"`
	Shape      Shape     `json:"shape"`
	Strata     Strata    `json:"strata"`
	GrabbedAt  time.Time `json:"grabbed_at"`
	// Source is set in a combined corpus only: the corpus the entry came
	// from, and whether it was that corpus's manifest pick or a pool
	// leftover.
	Source *EntrySource `json:"source,omitempty"`
}

// EntrySource is where an entry of a combined corpus came from.
type EntrySource struct {
	Corpus string `json:"corpus"`
	Pick   string `json:"pick"`
}

// Shape is what the NZB says the post is made of.
type Shape struct {
	Files           int     `json:"files"`
	Archive         string  `json:"archive"`
	Obfuscated      bool    `json:"obfuscated"`
	PAR2            bool    `json:"par2"`
	PAR2Files       int     `json:"par2_files"`
	PAR2RecoveryPct float64 `json:"par2_recovery_pct"`
	Segments        int     `json:"segments"`
	SegmentBytes    int64   `json:"segment_bytes"`
}

// Strata are the corpus's sampling buckets.
type Strata struct {
	Media string `json:"media"`
	Age   string `json:"age"`
	Size  string `json:"size"`
}

var (
	entryIDExpression = regexp.MustCompile(`^[0-9a-f]{16}$`)
	sha256Expression  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// archiveKinds are the shapes a manifest names.
var archiveKinds = map[string]bool{"rar-part": true, "rar-old": true, "7z": true, "zip": true, "split": true, "none": true}

// LoadManifest reads <corpus>/manifest.jsonl. Every line is checked, and an id
// listed twice is refused: results are keyed by id.
func LoadManifest(corpusDir string) ([]Entry, error) {
	file, err := os.Open(filepath.Join(corpusDir, ManifestName))
	if err != nil {
		return nil, fmt.Errorf("open corpus manifest: %w", err)
	}
	defer file.Close()
	return ParseManifest(file)
}

// ParseManifest reads manifest lines from r.
func ParseManifest(r io.Reader) ([]Entry, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64<<10), 16<<20)
	var entries []Entry
	seen := map[string]int{}
	line := 0
	for scanner.Scan() {
		line++
		text := bytes.TrimSpace(scanner.Bytes())
		if len(text) == 0 {
			continue
		}
		var entry Entry
		if err := json.Unmarshal(text, &entry); err != nil {
			return nil, fmt.Errorf("manifest line %d: %w", line, err)
		}
		if err := entry.Validate(); err != nil {
			return nil, fmt.Errorf("manifest line %d: %w", line, err)
		}
		if first, ok := seen[entry.ID]; ok {
			return nil, fmt.Errorf("manifest line %d repeats id %s from line %d", line, entry.ID, first)
		}
		seen[entry.ID] = line
		entries = append(entries, entry)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read corpus manifest: %w", err)
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("corpus manifest lists no entries")
	}
	return entries, nil
}

// Validate checks what the runner relies on: the id names files and results,
// the file path stays inside the corpus, and the digest is checkable.
func (e Entry) Validate() error {
	if !entryIDExpression.MatchString(e.ID) {
		return fmt.Errorf("id %q is not 16 lower-case hex characters", e.ID)
	}
	if !sha256Expression.MatchString(e.NZBSHA256) {
		return fmt.Errorf("entry %s: nzb_sha256 is not 64 lower-case hex characters", e.ID)
	}
	if _, err := e.relativeFile(); err != nil {
		return fmt.Errorf("entry %s: %w", e.ID, err)
	}
	if e.SizeBytes < 0 || e.NZBBytes < 0 {
		return fmt.Errorf("entry %s: negative size", e.ID)
	}
	if e.Shape.Archive != "" && !archiveKinds[e.Shape.Archive] {
		return fmt.Errorf("entry %s: unknown archive kind %q", e.ID, e.Shape.Archive)
	}
	return nil
}

// relativeFile returns the entry's NZB path as a clean, relative,
// slash-separated path that cannot leave the corpus directory.
func (e Entry) relativeFile() (string, error) {
	name := e.File
	if name == "" || strings.Contains(name, "\\") || strings.ContainsRune(name, 0) {
		return "", fmt.Errorf("file %q is not a relative slash-separated path", name)
	}
	clean := path.Clean(name)
	if clean != name || path.IsAbs(clean) || clean == "." || strings.HasPrefix(clean, "../") || clean == ".." || filepath.VolumeName(clean) != "" {
		return "", fmt.Errorf("file %q is not a clean path inside the corpus", name)
	}
	if !strings.HasSuffix(clean, ".nzb.zst") {
		return "", fmt.Errorf("file %q is not a .nzb.zst", name)
	}
	return clean, nil
}

// NZBPath is the entry's compressed NZB inside corpusDir.
func (e Entry) NZBPath(corpusDir string) (string, error) {
	rel, err := e.relativeFile()
	if err != nil {
		return "", err
	}
	return filepath.Join(corpusDir, filepath.FromSlash(rel)), nil
}
