package downloadoff

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// SupersededName lists rows of outcomes.jsonl and results.jsonl that a
// resume set aside to run again. The rows stay where they are; a later line
// for the same entry replaces them, as any later line does.
const SupersededName = "superseded.jsonl"

// supersededPendingName holds a set-aside row's job report that was still
// waiting for its entry's profile.
const supersededPendingName = "superseded-pending"

// Superseded row kinds.
const (
	SupersededOutcome = "outcome"
	SupersededResult  = "result"
)

// reasonClockFromActive is why an SABnzbd timeout written under the old
// clock is not a verdict.
const reasonClockFromActive = "SABnzbd timeout clocked from the first active report, which SABnzbd gives every queued job; run again with the clock from the job's own start"

// SupersededLine names one set-aside row.
type SupersededLine struct {
	SchemaVersion int    `json:"schema_version"`
	Kind          string `json:"kind"`
	ID            string `json:"id"`
	Client        string `json:"client,omitempty"`
	Phase         int    `json:"phase,omitempty"`
	// RowTime is the row's own time: an outcome's recorded_at, a results
	// line's finished_at. With kind, id and client it names the row.
	RowTime time.Time `json:"row_time"`
	Status  string    `json:"status,omitempty"`
	Message string    `json:"message,omitempty"`
	// Profile is the results line's archive, which keeps both clients'
	// reports; Pending is where an outcome's report waiting for its profile
	// was moved.
	Profile      string    `json:"profile,omitempty"`
	Pending      string    `json:"pending,omitempty"`
	Reason       string    `json:"reason"`
	SupersededAt time.Time `json:"superseded_at"`
}

func (line SupersededLine) key() string {
	return supersededKey(line.Kind, line.ID, line.Client, line.RowTime)
}

func supersededKey(kind, id, client string, at time.Time) string {
	return strings.Join([]string{kind, id, client, at.UTC().Format(time.RFC3339Nano)}, "|")
}

// ReadSuperseded reads superseded.jsonl by row key.
func ReadSuperseded(outDir string) (map[string]SupersededLine, error) {
	lines := map[string]SupersededLine{}
	err := readJSONLines(filepath.Join(outDir, SupersededName), func(line SupersededLine) {
		if line.Kind != "" && line.ID != "" {
			lines[line.key()] = line
		}
	})
	return lines, err
}

// isFalseTimeout is an SABnzbd timeout written before the timeout clock ran
// from the job's own start. Those rows carry no timeout_clock and the old
// message, "... of becoming active ...". SABnzbd reports every queued job as
// Downloading, so their clock ran while the job waited its turn and the
// timeout says nothing about the job. A timeout under the new clock carries
// timeout_clock "job_started" and is a verdict. Byte counts cannot tell the
// two apart: the old rows record -1 when SABnzbd's history had no row.
func isFalseTimeout(line OutcomeLine) bool {
	outcome := line.Outcome
	return line.Client == ClientSAB &&
		outcome.Status == statusTimedOut &&
		outcome.TimeoutClock == "" &&
		strings.Contains(outcome.Message, "of becoming active")
}

// supersedeFalseTimeouts sets aside every false SABnzbd timeout so the
// resume runs it again. Each row, and the results line joined from it, is
// named in superseded.jsonl and dropped from the maps the resume plans from;
// the files keep them. A results line's profile is kept in rebuiltFrom so
// the new line can name it. It is safe to run again: rows already named are
// not named twice, and until a new outcome replaces a row it is set aside on
// every resume.
func supersedeFalseTimeouts(cfg Config, outcomes map[string]map[string]OutcomeLine, results map[string]ResultLine, rebuiltFrom map[string]string) (int, error) {
	marked, err := ReadSuperseded(cfg.OutDir)
	if err != nil {
		return 0, err
	}
	var ids []string
	for id, byClient := range outcomes {
		if line, ok := byClient[ClientSAB]; ok && isFalseTimeout(line) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	now := cfg.Clock.Now().UTC()
	mark := func(line SupersededLine) error {
		if _, done := marked[line.key()]; done {
			return nil
		}
		line.SchemaVersion = 1
		line.Reason = reasonClockFromActive
		line.SupersededAt = now
		if err := appendJSONLine(filepath.Join(cfg.OutDir, SupersededName), line); err != nil {
			return err
		}
		marked[line.key()] = line
		return nil
	}
	for _, id := range ids {
		line := outcomes[id][ClientSAB]
		pending, err := setAsidePending(cfg.OutDir, id, line)
		if err != nil {
			return 0, err
		}
		if err := mark(SupersededLine{Kind: SupersededOutcome, ID: id, Client: ClientSAB, Phase: line.Phase, RowTime: line.RecordedAt,
			Status: line.Outcome.Status, Message: line.Outcome.Message, Pending: pending}); err != nil {
			return 0, err
		}
		if result, ok := results[id]; ok {
			if err := mark(SupersededLine{Kind: SupersededResult, ID: id, RowTime: result.FinishedAt, Status: result.Class, Profile: result.Profile}); err != nil {
				return 0, err
			}
			rebuiltFrom[id] = result.Profile
			delete(results, id)
		}
		delete(outcomes[id], ClientSAB)
		if len(outcomes[id]) == 0 {
			delete(outcomes, id)
		}
	}
	return len(ids), nil
}

// setAsidePending moves a set-aside outcome's report, still waiting for its
// entry's profile, out of the way of the new run's report.
func setAsidePending(outDir, id string, line OutcomeLine) (string, error) {
	from := pendingDir(outDir, id, line.Client)
	if _, err := os.Stat(from); os.IsNotExist(err) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	base := filepath.ToSlash(filepath.Join(supersededPendingName, id, fmt.Sprintf("%s-phase-%d", line.Client, line.Phase)))
	rel, to := base, ""
	for attempt := 1; ; attempt++ {
		if attempt > 1 {
			rel = fmt.Sprintf("%s-%d", base, attempt)
		}
		to = filepath.Join(outDir, filepath.FromSlash(rel))
		if _, err := os.Stat(to); os.IsNotExist(err) {
			break
		} else if err != nil {
			return "", err
		}
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return "", err
	}
	if err := os.Rename(from, to); err != nil {
		return "", fmt.Errorf("set aside %s report on %s: %w", line.Client, id, err)
	}
	return rel, nil
}
