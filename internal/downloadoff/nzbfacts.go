package downloadoff

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// NZBFactsDirName holds each entry's NZB facts, <out>/nzb-facts/<id>.json:
// what the NZB itself says, read once per entry and shared by both clients.
const NZBFactsDirName = "nzb-facts"

// nzbFactsProfileName is the facts' name inside an entry's profile.
const nzbFactsProfileName = "nzb-facts.json"

// Bounds on the facts kept per NZB.
const (
	maxFactFiles          = 5000
	maxFactMissingNumbers = 200
)

// Recovery kinds an NZB's file can be.
const (
	recoveryPAR2Index  = "par2-index"
	recoveryPAR2Volume = "par2-volume"
	recoveryPAR3       = "par3"
	recoveryRev        = "rev"
)

// NZBFacts is the NZB's own account of the release: every file with its
// subject, size and articles, and which files exist to repair others.
type NZBFacts struct {
	SchemaVersion int       `json:"schema_version"`
	ID            string    `json:"id"`
	ReadAt        time.Time `json:"read_at"`
	Files         int       `json:"files"`
	Bytes         int64     `json:"bytes"`
	Segments      int       `json:"segments"`
	// SegmentsShort counts the articles the subjects promise and the NZB
	// does not list: articles no client could fetch.
	SegmentsShort  int   `json:"segments_short"`
	RecoveryFiles  int   `json:"recovery_files"`
	RecoveryBytes  int64 `json:"recovery_bytes"`
	RecoveryBlocks int   `json:"recovery_blocks"`
	// FileList holds up to maxFactFiles files in NZB order.
	FileList  []NZBFactFile `json:"file_list"`
	Truncated bool          `json:"truncated,omitempty"`
	Error     string        `json:"error,omitempty"`
}

// NZBFactFile is one file of the NZB.
type NZBFactFile struct {
	Subject  string `json:"subject"`
	Name     string `json:"name"`
	Bytes    int64  `json:"bytes"`
	Segments int    `json:"segments"`
	// ExpectedSegments is the N of the subject's "(n/N)", when it has one.
	ExpectedSegments int `json:"expected_segments,omitempty"`
	// MissingNumbers are article numbers from 1 to ExpectedSegments the NZB
	// does not list, up to maxFactMissingNumbers.
	MissingNumbers []int `json:"missing_numbers,omitempty"`
	MissingCount   int   `json:"missing_count,omitempty"`
	// Recovery is the file's recovery kind; empty for every other file.
	// RecoveryBlocks is a PAR2 volume's block count from its volNN+MM name.
	Recovery       string `json:"recovery,omitempty"`
	RecoveryBlocks int    `json:"recovery_blocks,omitempty"`
}

var (
	subjectParts = regexp.MustCompile(`\((\d+)/(\d+)\)\s*$`)
	par2Volume   = regexp.MustCompile(`(?i)\.vol\d+\+(\d+)\.par2$`)
	revVolume    = regexp.MustCompile(`(?i)\.rev$`)
)

// recoveryKind names a file that exists to repair others, and a PAR2
// volume's block count.
func recoveryKind(name string) (string, int) {
	lower := strings.ToLower(name)
	switch {
	case strings.HasSuffix(lower, ".par2"):
		if match := par2Volume.FindStringSubmatch(name); match != nil {
			blocks, _ := strconv.Atoi(match[1])
			return recoveryPAR2Volume, blocks
		}
		return recoveryPAR2Index, 0
	case strings.HasSuffix(lower, ".par3"):
		return recoveryPAR3, 0
	case revVolume.MatchString(lower):
		return recoveryRev, 0
	}
	return "", 0
}

// ReadNZBFacts reads the facts of one NZB document.
func ReadNZBFacts(id string, data []byte, now time.Time) NZBFacts {
	facts := NZBFacts{SchemaVersion: 1, ID: id, ReadAt: now.UTC(), FileList: []NZBFactFile{}}
	parsed, err := parseNZB(data)
	if err != nil {
		facts.Error = err.Error()
		return facts
	}
	for _, file := range parsed.Files {
		name := filenameFromSubject(file.Subject)
		fact := NZBFactFile{Subject: file.Subject, Name: name, Bytes: file.bytes(), Segments: len(file.Segments)}
		if match := subjectParts.FindStringSubmatch(file.Subject); match != nil {
			fact.ExpectedSegments, _ = strconv.Atoi(match[2])
		}
		if fact.ExpectedSegments > 0 {
			present := make(map[int]bool, len(file.Segments))
			for _, segment := range file.Segments {
				present[segment.Number] = true
			}
			for number := 1; number <= fact.ExpectedSegments; number++ {
				if present[number] {
					continue
				}
				fact.MissingCount++
				if len(fact.MissingNumbers) < maxFactMissingNumbers {
					fact.MissingNumbers = append(fact.MissingNumbers, number)
				}
			}
		}
		fact.Recovery, fact.RecoveryBlocks = recoveryKind(name)
		facts.Files++
		facts.Bytes += fact.Bytes
		facts.Segments += fact.Segments
		facts.SegmentsShort += fact.MissingCount
		if fact.Recovery != "" {
			facts.RecoveryFiles++
			facts.RecoveryBytes += fact.Bytes
			facts.RecoveryBlocks += fact.RecoveryBlocks
		}
		if len(facts.FileList) < maxFactFiles {
			facts.FileList = append(facts.FileList, fact)
		} else {
			facts.Truncated = true
		}
	}
	return facts
}

// nzbFactsPath is where an entry's facts are kept.
func nzbFactsPath(outDir, id string) string {
	return filepath.Join(outDir, NZBFactsDirName, id+".json")
}

// writeNZBFacts writes the entry's facts once: a later phase or rerun finds
// them in place. It never fails the run; what went wrong is in the facts.
func writeNZBFacts(cfg Config, id, nzbPath string) {
	path := nzbFactsPath(cfg.OutDir, id)
	if _, err := os.Stat(path); err == nil {
		return
	}
	var facts NZBFacts
	if data, err := os.ReadFile(nzbPath); err != nil {
		facts = NZBFacts{SchemaVersion: 1, ID: id, ReadAt: cfg.Clock.Now().UTC(), FileList: []NZBFactFile{}, Error: err.Error()}
	} else {
		facts = ReadNZBFacts(id, data, cfg.Clock.Now())
	}
	encoded, err := marshalIndent(facts)
	if err != nil {
		cfg.Log("%s: NZB facts: %v", id, err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		cfg.Log("%s: NZB facts: %v", id, err)
		return
	}
	temp := path + ".tmp"
	if err := os.WriteFile(temp, encoded, 0o644); err != nil {
		cfg.Log("%s: NZB facts: %v", id, err)
		return
	}
	if err := os.Rename(temp, path); err != nil {
		cfg.Log("%s: NZB facts: %v", id, err)
	}
}

// nzbFactsProfileFile is the entry's facts for its profile, or nothing when
// none were written.
func nzbFactsProfileFile(outDir, id string) []ProfileFile {
	contents, err := os.ReadFile(nzbFactsPath(outDir, id))
	if err != nil {
		return nil
	}
	return []ProfileFile{{Path: nzbFactsProfileName, Contents: contents}}
}
