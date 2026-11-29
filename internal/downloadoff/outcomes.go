package downloadoff

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// OutcomesName is the append-only file of each client's outcome on each
// entry, written as the client finishes it. The two clients finish an entry
// in different phases; its results line is written once both have.
const OutcomesName = "outcomes.jsonl"

// pendingDirName holds each client's saved job report for an entry until the
// entry's profile is written.
const pendingDirName = "pending"

// OutcomeLine is one client's outcome on one entry.
type OutcomeLine struct {
	SchemaVersion int           `json:"schema_version"`
	ID            string        `json:"id"`
	Client        string        `json:"client"`
	Phase         int           `json:"phase"`
	Half          string        `json:"half"`
	Position      int           `json:"position"`
	Outcome       ClientOutcome `json:"outcome"`
	Files         []OutputFile  `json:"files,omitempty"`
	HashError     string        `json:"hash_error,omitempty"`
	RecordedAt    time.Time     `json:"recorded_at"`
	// Rerun is the rerun a row of rerun-outcomes.jsonl belongs to, and
	// Profile that row's own archive. Rows of outcomes.jsonl have neither.
	Rerun   int    `json:"rerun,omitempty"`
	Profile string `json:"profile,omitempty"`
}

// ReadOutcomes reads outcomes.jsonl by entry and client. A later line for an
// entry and client replaces an earlier one.
func ReadOutcomes(outDir string) (map[string]map[string]OutcomeLine, error) {
	outcomes := map[string]map[string]OutcomeLine{}
	err := readJSONLines(filepath.Join(outDir, OutcomesName), func(line OutcomeLine) {
		if line.ID == "" || line.Client == "" {
			return
		}
		if outcomes[line.ID] == nil {
			outcomes[line.ID] = map[string]OutcomeLine{}
		}
		outcomes[line.ID][line.Client] = line
	})
	return outcomes, err
}

// AppendOutcome writes one outcome line and syncs it.
func AppendOutcome(outDir string, line OutcomeLine) error {
	return appendJSONLine(filepath.Join(outDir, OutcomesName), line)
}

// pendingDir is where a client's report on an entry waits for the profile.
// root is the output directory, or a rerun's own folder in it.
func pendingDir(root, id, client string) string {
	return filepath.Join(root, pendingDirName, id, client)
}

// sideOfOutcome is what the comparison needs from one client's outcome.
func sideOfOutcome(line OutcomeLine, ok bool) ClientSide {
	if !ok || line.Outcome.Status == statusHarnessError {
		return ClientSide{HarnessError: true}
	}
	return ClientSide{Succeeded: line.Outcome.Status == statusSucceeded, Partial: line.Outcome.Status == statusPartial, Files: line.Files}
}

// joinEntry turns both clients' outcomes on an entry into its results line,
// writes the entry's profile with both clients' reports, and appends the
// line. The reports waiting in pending/ are removed once the profile holds
// them.
func joinEntry(cfg Config, entry plannedEntry, outcomes map[string]OutcomeLine, rebuiltFrom string) (ResultLine, error) {
	weaver, weaverOK := outcomes[ClientWeaver]
	sab, sabOK := outcomes[ClientSAB]
	comparison := Compare(sideOfOutcome(weaver, weaverOK), sideOfOutcome(sab, sabOK))
	if weaver.Outcome.Status == statusExcluded || sab.Outcome.Status == statusExcluded {
		// Kept from a client: no comparison, for or against either.
		comparison = Comparison{Class: ClassExcluded}
	} else if len(cfg.Clients) == 1 {
		// One client ran: the report compares it with the baseline.
		comparison = Comparison{Class: ClassSingleClient}
	}
	line := entryLine(cfg, entry)
	line.Class = comparison.Class
	line.Flags = comparison.Flags
	line.Clients = map[string]ClientOutcome{}
	line.Phases = map[string]int{}
	started := time.Time{}
	for client, outcome := range outcomes {
		line.Clients[client] = outcome.Outcome
		line.Phases[client] = outcome.Phase
		if submitted := outcome.Outcome.SubmittedAt; !submitted.IsZero() && (started.IsZero() || submitted.Before(started)) {
			started = submitted
		}
	}
	line.StartedAt = started
	profileRel, err := freeProfilePath(cfg.OutDir, entry.ID)
	if err != nil {
		return ResultLine{}, err
	}
	profile := EntryProfile{Entry: entry.Entry, Comparison: comparison, Outputs: map[string][]OutputFile{}, Outcomes: outcomes}
	var dirs []ProfileDir
	var files []ProfileFile
	for _, client := range sortedKeys(outcomes) {
		outcome := outcomes[client]
		profile.Outputs[client] = outcome.Files
		dirs = append(dirs, ProfileDir{Prefix: client, Root: pendingDir(cfg.OutDir, entry.ID, client)})
		if outcome.HashError != "" {
			files = append(files, ProfileFile{Path: client + "/output-hash-error.txt", Contents: []byte(outcome.HashError + "\n")})
		}
	}
	line.Profile = profileRel
	line.RebuiltFrom = rebuiltFrom
	line.FinishedAt = cfg.Clock.Now().UTC()
	profile.Result = line
	encoded, err := json.MarshalIndent(profile, "", "  ")
	if err != nil {
		return line, err
	}
	files = append(files, ProfileFile{Path: "profile.json", Contents: append(encoded, '\n')})
	files = append(files, nzbFactsProfileFile(cfg.OutDir, entry.ID)...)
	files = append(files, ProfileFile{Path: "README.txt", Contents: []byte("download-off profile for entry " + entry.ID + " (position " + strconv.Itoa(entry.Position) + ", half " + entry.Half + ").\n" +
		"profile.json: entry, results line, comparison, and each client's outcome with every delivered file's path, size and hash.\n" +
		"<client>/client-job-detail.json: the client's own report on the job, its failure, repair and unpack messages included.\n" +
		"<client>/client-log.txt: the client's log lines that name the job, with its submitted, active and terminal times.\n" +
		evidenceReadme +
		"Passwords are scrubbed. Each client's whole log is in profiles/phase-<n>-<client>.tar.zst.\n" + rebuiltNote(rebuiltFrom))})
	if err := writeProfileScrubbed(filepath.Join(cfg.OutDir, filepath.FromSlash(profileRel)), dirs, files, newScrubber(cfg.Provider)); err != nil {
		return line, fmt.Errorf("entry %s profile: %w", entry.ID, err)
	}
	if err := AppendResult(cfg.OutDir, line); err != nil {
		return line, err
	}
	if err := os.RemoveAll(filepath.Join(cfg.OutDir, pendingDirName, entry.ID)); err != nil {
		return line, err
	}
	return line, nil
}

// entryLine is the part of a results line the entry alone gives.
func entryLine(cfg Config, entry plannedEntry) ResultLine {
	return ResultLine{
		SchemaVersion:         ResultSchemaVersion,
		ID:                    entry.ID,
		Title:                 entry.Title,
		Indexer:               entry.Indexer,
		Group:                 entry.Group,
		Category:              entry.Category,
		CategoryID:            entry.CategoryID,
		SizeBytes:             entry.SizeBytes,
		NZBBytes:              entry.NZBBytes,
		PostedAt:              entry.PostedAt,
		AgeDays:               entry.AgeDays,
		Shape:                 entry.Shape,
		Strata:                entry.Strata,
		Source:                entry.Source,
		Seed:                  cfg.Seed,
		Position:              entry.Position,
		Half:                  entry.Half,
		ClientOrder:           ClientOrderForHalf(entry.Half, cfg.Clients),
		JobTimeoutNanoseconds: cfg.Timeout.JobTimeout(entry.SizeBytes).Nanoseconds(),
	}
}

// EntryProfile is profile.json inside an entry's archive.
type EntryProfile struct {
	Entry      Entry                   `json:"entry"`
	Result     ResultLine              `json:"result"`
	Comparison Comparison              `json:"comparison"`
	Outputs    map[string][]OutputFile `json:"outputs"`
	Outcomes   map[string]OutcomeLine  `json:"outcomes"`
}

// rebuiltNote tells a reader of a rebuilt profile where the rest is.
func rebuiltNote(rebuiltFrom string) string {
	if rebuiltFrom == "" {
		return ""
	}
	return "This entry was joined again after a resume reran an outcome that was not a verdict; " + rebuiltFrom +
		" holds the earlier profile, with the job report of the client that did not run again. superseded.jsonl names the rows replaced.\n"
}
