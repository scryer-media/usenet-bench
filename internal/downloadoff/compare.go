package downloadoff

import (
	"fmt"
	"sort"
)

// Comparison classes.
const (
	ClassBothCompleteMatch  = "both-complete-match"
	ClassBothCompleteDiffer = "both-complete-differ"
	ClassWeaverOnly         = "weaver-only"
	ClassSABOnly            = "sab-only"
	ClassBothFailed         = "both-failed"
	// ClassHarnessError is an entry where at least one client never reached
	// an outcome (the adapter failed to start it, crashed or wrote no
	// result). It says nothing about either client and the report keeps it
	// out of the matrix.
	ClassHarnessError = "harness-error"
	// ClassSingleClient is an entry of a single-client run: one client's
	// outcome, compared only in the report, against a stored baseline.
	ClassSingleClient = "single-client"
)

// Flags added beside a class.
const (
	// FlagFewerUsable marks a client that reported success but delivered
	// fewer usable files than the other client: Weaver's "Partial" notion.
	FlagWeaverFewerUsable = "weaver-fewer-usable"
	FlagSABFewerUsable    = "sab-fewer-usable"
	// FlagNoUsable marks a client that reported success and delivered no
	// usable file at all.
	FlagWeaverNoUsable = "weaver-success-no-usable"
	FlagSABNoUsable    = "sab-success-no-usable"
	// FlagFailedWithUsable marks a client that reported failure yet left
	// usable files: Weaver reports a Partial job as failed through its API.
	FlagWeaverFailedWithUsable = "weaver-failed-with-usable"
	FlagSABFailedWithUsable    = "sab-failed-with-usable"
	// FlagPartial marks a client that ended the job as a partial delivery,
	// in its own words (Weaver 0.17+). It did not succeed, so the class
	// counts it as not completing; the flag says it was not a plain failure.
	FlagWeaverPartial = "weaver-partial"
	FlagSABPartial    = "sab-partial"
)

// ClientSide is what the comparison needs from one client's run. Partial is
// a client that ended the job as a partial delivery; Succeeded is false then.
type ClientSide struct {
	Succeeded    bool
	Partial      bool
	HarnessError bool
	Files        []OutputFile
}

// FileKey is a delivered file's identity, ignoring its name: the clients
// rename obfuscated files differently.
type FileKey struct {
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Comparison is the verdict on one entry.
type Comparison struct {
	Class string   `json:"class"`
	Flags []string `json:"flags,omitempty"`
	// WeaverOnlyFiles and SABOnlyFiles are the usable files one client
	// delivered and the other did not, by content.
	WeaverOnlyFiles []OutputFile `json:"weaver_only_files,omitempty"`
	SABOnlyFiles    []OutputFile `json:"sab_only_files,omitempty"`
	// MatchedUsable is the number of usable files both delivered.
	MatchedUsable int `json:"matched_usable"`
}

// Compare classifies one entry. Completion is the client's own terminal
// status; a match is the same multiset of (size, sha256) over usable files,
// whatever each client named them.
func Compare(weaver, sab ClientSide) Comparison {
	var result Comparison
	if weaver.HarnessError || sab.HarnessError {
		result.Class = ClassHarnessError
		return result
	}
	weaverUsable := usableFiles(weaver.Files)
	sabUsable := usableFiles(sab.Files)
	result.WeaverOnlyFiles, result.SABOnlyFiles, result.MatchedUsable = multisetDifference(weaverUsable, sabUsable)
	switch {
	case weaver.Succeeded && sab.Succeeded:
		if len(result.WeaverOnlyFiles) == 0 && len(result.SABOnlyFiles) == 0 {
			result.Class = ClassBothCompleteMatch
		} else {
			result.Class = ClassBothCompleteDiffer
		}
	case weaver.Succeeded:
		result.Class = ClassWeaverOnly
	case sab.Succeeded:
		result.Class = ClassSABOnly
	default:
		result.Class = ClassBothFailed
	}
	if weaver.Succeeded && len(weaverUsable) < len(sabUsable) {
		result.Flags = append(result.Flags, FlagWeaverFewerUsable)
	}
	if sab.Succeeded && len(sabUsable) < len(weaverUsable) {
		result.Flags = append(result.Flags, FlagSABFewerUsable)
	}
	if weaver.Succeeded && len(weaverUsable) == 0 {
		result.Flags = append(result.Flags, FlagWeaverNoUsable)
	}
	if sab.Succeeded && len(sabUsable) == 0 {
		result.Flags = append(result.Flags, FlagSABNoUsable)
	}
	if weaver.Partial {
		result.Flags = append(result.Flags, FlagWeaverPartial)
	} else if !weaver.Succeeded && len(weaverUsable) > 0 {
		result.Flags = append(result.Flags, FlagWeaverFailedWithUsable)
	}
	if sab.Partial {
		result.Flags = append(result.Flags, FlagSABPartial)
	} else if !sab.Succeeded && len(sabUsable) > 0 {
		result.Flags = append(result.Flags, FlagSABFailedWithUsable)
	}
	return result
}

func usableFiles(files []OutputFile) []OutputFile {
	var usable []OutputFile
	for _, file := range files {
		if file.Kind == KindUsable {
			usable = append(usable, file)
		}
	}
	return usable
}

// multisetDifference returns the files of a not matched in b and of b not
// matched in a, by (size, sha256), and the count matched.
func multisetDifference(a, b []OutputFile) (onlyA, onlyB []OutputFile, matched int) {
	pool := map[FileKey][]OutputFile{}
	for _, file := range b {
		key := FileKey{file.Size, file.SHA256}
		pool[key] = append(pool[key], file)
	}
	for _, file := range a {
		key := FileKey{file.Size, file.SHA256}
		if remaining := pool[key]; len(remaining) > 0 {
			pool[key] = remaining[1:]
			matched++
			continue
		}
		onlyA = append(onlyA, file)
	}
	for _, files := range pool {
		onlyB = append(onlyB, files...)
	}
	sort.Slice(onlyB, func(i, j int) bool { return onlyB[i].Path < onlyB[j].Path })
	return onlyA, onlyB, matched
}

// String is a one-line description for logs.
func (c Comparison) String() string {
	return fmt.Sprintf("%s (matched %d, weaver-only %d, sab-only %d, flags %v)", c.Class, c.MatchedUsable, len(c.WeaverOnlyFiles), len(c.SABOnlyFiles), c.Flags)
}
