package downloadoff

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// ResultsName is the append-only results file in the output directory.
const ResultsName = "results.jsonl"

// ResultSchemaVersion is the version of a results line. Version 2 runs each
// client over a full queue per half; per-job wall times are not comparable.
const ResultSchemaVersion = 2

// ClassCorpusError is an entry whose NZB could not be read or did not match
// the manifest. No client ran.
const ClassCorpusError = "corpus-error"

// ResultLine is one entry's outcome, one JSON line in results.jsonl.
type ResultLine struct {
	SchemaVersion int       `json:"schema_version"`
	ID            string    `json:"id"`
	Title         string    `json:"title"`
	Indexer       string    `json:"indexer"`
	Group         string    `json:"group"`
	Category      string    `json:"category"`
	CategoryID    int       `json:"category_id"`
	SizeBytes     int64     `json:"size_bytes"`
	NZBBytes      int64     `json:"nzb_bytes"`
	PostedAt      time.Time `json:"posted_at"`
	AgeDays       float64   `json:"age_days"`
	Shape         Shape     `json:"shape"`
	Strata        Strata    `json:"strata"`
	// Source is the entry's source in a combined corpus.
	Source *EntrySource `json:"source,omitempty"`
	// Seed and Position place the entry in the run's shuffled order, Half is
	// the half of it the entry ran in, ClientOrder is which client ran that
	// half first, and Phases is the phase each client ran it in.
	Seed        int64          `json:"seed"`
	Position    int            `json:"position"`
	Half        string         `json:"half"`
	ClientOrder []string       `json:"client_order"`
	Phases      map[string]int `json:"phases,omitempty"`
	// JobTimeoutNanoseconds is the bound each client was given.
	JobTimeoutNanoseconds int64                    `json:"job_timeout_nanoseconds"`
	Clients               map[string]ClientOutcome `json:"clients,omitempty"`
	Class                 string                   `json:"class"`
	Flags                 []string                 `json:"flags,omitempty"`
	Error                 string                   `json:"error,omitempty"`
	// Profile is the archive's path relative to the output directory.
	Profile string `json:"profile,omitempty"`
	// RebuiltFrom is the profile of the results line this one replaces,
	// when a resume ran an outcome again that was not a verdict (an SABnzbd
	// timeout clocked from submission). That profile keeps the other
	// client's job report; superseded.jsonl names the rows replaced.
	RebuiltFrom string    `json:"rebuilt_from,omitempty"`
	StartedAt   time.Time `json:"started_at"`
	FinishedAt  time.Time `json:"finished_at"`
}

// ClientOutcome is one client's run of one entry.
type ClientOutcome struct {
	Client string `json:"client"`
	// Status is the client's terminal status ("succeeded", "failed",
	// "partial", "timed_out") or "harness_error" when it never reached one.
	// "partial" is a partial delivery in the client's own words (Weaver
	// 0.17+); a Weaver before 0.17 shows one as "failed".
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
	// Failure is set on a failed or partial row: the client's own failure
	// message, then the harness's note on the job. Rows written before it
	// have none; FailureOf recovers what their detail kept.
	Failure        *FailureText `json:"failure,omitempty"`
	JobID          string       `json:"job_id,omitempty"`
	ClientVersion  string       `json:"client_version,omitempty"`
	ClientIdentity string       `json:"client_identity,omitempty"`
	Connections    int          `json:"connections,omitempty"`
	// Phase is the phase the client ran the entry in.
	Phase int `json:"phase,omitempty"`
	// SubmittedAt, ActiveAt and TerminalAt are when the harness submitted the
	// job, first saw it active and saw it terminal.
	SubmittedAt time.Time  `json:"submitted_at,omitempty"`
	ActiveAt    *time.Time `json:"active_at,omitempty"`
	TerminalAt  time.Time  `json:"terminal_at,omitempty"`
	// SubmissionToTerminalNanoseconds includes the time the job waited in a
	// full queue, and ActiveToTerminalNanoseconds overlaps the jobs beside
	// it, so neither compares across clients; the phase totals do.
	SubmissionToTerminalNanoseconds int64 `json:"submission_to_terminal_nanoseconds,omitempty"`
	ActiveToTerminalNanoseconds     int64 `json:"active_to_terminal_nanoseconds,omitempty"`
	// StartedAt is when the harness first saw the job itself move: its own
	// downloaded bytes above zero, or a state only the job being worked on
	// can be in. The job timeout runs from it, never while the job waits.
	StartedAt                    *time.Time `json:"started_at,omitempty"`
	StartedToTerminalNanoseconds int64      `json:"started_to_terminal_nanoseconds,omitempty"`
	// TimeoutClock names the rule the job timeout ran on: "job_started".
	// A row without it was written before that rule, when the clock started
	// at the first active report; SABnzbd gives that report to queued jobs
	// too, so such an SABnzbd timeout is not a verdict on the job.
	TimeoutClock string `json:"timeout_clock,omitempty"`
	// Evidence says what the job's evidence files hold and which capture
	// steps failed; rows written before the evidence existed have none.
	Evidence *EvidenceSummary `json:"evidence,omitempty"`
	// Exclusion is set on a row with status "excluded": the entry was never
	// submitted to this client.
	Exclusion *Exclusion `json:"exclusion,omitempty"`
	// WeaverUnwantedExtensions is the Weaver unwanted-extension setting the
	// row ran under, "default" or "cleared". A row without it ran under the
	// default.
	WeaverUnwantedExtensions ExtensionSetting `json:"weaver_unwanted_extensions,omitempty"`
	// ClientActiveNanoseconds is the time the client itself reports the job
	// took (SABnzbd's download plus post-processing time), when it does.
	ClientActiveNanoseconds int64 `json:"client_active_nanoseconds,omitempty"`
	// BytesDownloaded is what the client says it downloaded, or -1 when it
	// does not say. The client's CPU is measured per phase, not per job.
	BytesDownloaded int64 `json:"bytes_downloaded"`
	// AverageBytesPerSecond is BytesDownloaded over the client's own active
	// time, when it reports both.
	AverageBytesPerSecond float64 `json:"average_bytes_per_second,omitempty"`
	// Detail is what the client's public API says about the finished job.
	Detail  ClientDetail  `json:"detail"`
	Outputs OutputSummary `json:"outputs"`
}

// ReadResults reads results.jsonl. A later line for an id replaces an
// earlier one. A missing file is no results.
func ReadResults(outDir string) (map[string]ResultLine, []string, error) {
	contents, err := os.ReadFile(filepath.Join(outDir, ResultsName))
	if os.IsNotExist(err) {
		return map[string]ResultLine{}, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read results: %w", err)
	}
	results := map[string]ResultLine{}
	var order []string
	scanner := bufio.NewScanner(bytes.NewReader(contents))
	scanner.Buffer(make([]byte, 64<<10), 64<<20)
	line := 0
	for scanner.Scan() {
		line++
		text := bytes.TrimSpace(scanner.Bytes())
		if len(text) == 0 {
			continue
		}
		var result ResultLine
		if err := json.Unmarshal(text, &result); err != nil {
			// Only a line cut short by a crash fails to decode: AppendResult
			// writes whole lines. It is not a result, so the entry is redone.
			continue
		}
		if _, seen := results[result.ID]; !seen {
			order = append(order, result.ID)
		}
		results[result.ID] = result
	}
	if err := scanner.Err(); err != nil {
		return nil, nil, fmt.Errorf("read results: %w", err)
	}
	return results, order, nil
}

// AppendResult writes one line and syncs it, so a result on disk is whole.
func AppendResult(outDir string, result ResultLine) error {
	return appendJSONLine(filepath.Join(outDir, ResultsName), result)
}

// appendJSONLine writes one JSON line and syncs it, so a line on disk is
// whole; a line a crash cut short is ended first.
func appendJSONLine(path string, value any) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("open %s: %w", filepath.Base(path), err)
	}
	if err := ensureLineStart(path); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.Write(append(encoded, '\n')); err != nil {
		_ = file.Close()
		return fmt.Errorf("append to %s: %w", filepath.Base(path), err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("sync %s: %w", filepath.Base(path), err)
	}
	return file.Close()
}

// readJSONLines decodes every whole line of a JSON lines file into a fresh
// T and hands it to each. A line cut short by a crash does not decode and is
// skipped. A missing file has no lines.
func readJSONLines[T any](path string, each func(T)) error {
	contents, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
	scanner := bufio.NewScanner(bytes.NewReader(contents))
	scanner.Buffer(make([]byte, 64<<10), 256<<20)
	for scanner.Scan() {
		text := bytes.TrimSpace(scanner.Bytes())
		if len(text) == 0 {
			continue
		}
		var value T
		if err := json.Unmarshal(text, &value); err != nil {
			continue
		}
		each(value)
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
	return nil
}

// ensureLineStart ends a line cut short by a crash, so the next result
// starts on its own line.
func ensureLineStart(path string) error {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.Size() == 0 {
		return err
	}
	last := make([]byte, 1)
	if _, err := file.ReadAt(last, info.Size()-1); err != nil {
		return err
	}
	if last[0] == '\n' {
		return nil
	}
	_, err = file.WriteAt([]byte{'\n'}, info.Size())
	return err
}
