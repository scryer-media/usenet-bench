package downloadoff

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// A rerun runs chosen entries again for one client, through the same queue,
// verify-and-delete and timeout logic as a phase, under the run's current
// settings. Its rows go to files of their own; the run's outcomes, results
// and phase records are never read for writing, replaced or joined, and the
// four phases are neither resumed nor advanced.
const (
	// RerunOutcomesName holds one line per rerun job, each with its rerun
	// number and its own profile.
	RerunOutcomesName = "rerun-outcomes.jsonl"
	// RerunPhasesName holds one record per rerun queue.
	RerunPhasesName = "rerun-phases.jsonl"
	// rerunPendingDirName holds a rerun's job reports until its profiles
	// take them.
	rerunPendingDirName = "rerun-pending"
)

// SelectSettingRefusals is the selector for every row of the rerun's client
// whose failure was one of its own settings refusing the release (the
// report's W-ref and S-ref rule).
const SelectSettingRefusals = "setting-refusals"

// RerunSpec is what to rerun.
type RerunSpec struct {
	Client string
	// IDs are named entries; Select is a selector, or empty.
	IDs    []string
	Select string
}

// AppendRerunOutcome writes one rerun row and syncs it.
func AppendRerunOutcome(outDir string, line OutcomeLine) error {
	return appendJSONLine(filepath.Join(outDir, RerunOutcomesName), line)
}

// ReadRerunOutcomes reads every rerun row in order. Each is kept: a later
// rerun of an entry does not hide an earlier one.
func ReadRerunOutcomes(outDir string) ([]OutcomeLine, error) {
	var lines []OutcomeLine
	err := readJSONLines(filepath.Join(outDir, RerunOutcomesName), func(line OutcomeLine) {
		if line.ID != "" && line.Client != "" && line.Rerun > 0 {
			lines = append(lines, line)
		}
	})
	return lines, err
}

// ReadRerunPhases reads rerun-phases.jsonl in order.
func ReadRerunPhases(outDir string) ([]PhaseRecord, error) {
	var records []PhaseRecord
	err := readJSONLines(filepath.Join(outDir, RerunPhasesName), func(record PhaseRecord) {
		if record.Rerun > 0 {
			records = append(records, record)
		}
	})
	return records, err
}

// rerunPendingRoot is where a rerun keeps job reports for its profiles.
func rerunPendingRoot(outDir string, rerun int) string {
	return filepath.Join(outDir, rerunPendingDirName, fmt.Sprint(rerun))
}

// rerunEntryProfile is the profile of one rerun job, relative to the output
// directory. The rerun number keeps it apart from every other profile.
func rerunEntryProfile(rerun int, id string) string {
	return fmt.Sprintf("profiles/rerun-%d-%s.tar.zst", rerun, id)
}

// ReadRerunIDsFile reads ids one per line; blank lines and lines starting
// with # are skipped.
func ReadRerunIDsFile(path string) ([]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var ids []string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		ids = append(ids, line)
	}
	return ids, scanner.Err()
}

// SelectRerun returns the entry ids a rerun covers, sorted: the named ids
// and those the selector picks from the run's outcomes. It writes nothing,
// so it serves the listing too.
func SelectRerun(outDir string, entries []Entry, spec RerunSpec) ([]string, error) {
	if spec.Client != ClientWeaver && spec.Client != ClientSAB {
		return nil, fmt.Errorf("a rerun names one client, weaver or sabnzbd, not %q", spec.Client)
	}
	known := map[string]bool{}
	for _, entry := range entries {
		known[entry.ID] = true
	}
	chosen := map[string]bool{}
	var unknown []string
	for _, id := range spec.IDs {
		if !known[id] {
			unknown = append(unknown, id)
			continue
		}
		chosen[id] = true
	}
	if len(unknown) > 0 {
		return nil, fmt.Errorf("the corpus has no entry %s", strings.Join(unknown, ", "))
	}
	switch spec.Select {
	case "":
	case SelectSettingRefusals:
		outcomes, err := ReadOutcomes(outDir)
		if err != nil {
			return nil, err
		}
		for id, byClient := range outcomes {
			line, ok := byClient[spec.Client]
			if ok && known[id] && refusedBySetting(line.Outcome) {
				chosen[id] = true
			}
		}
	default:
		return nil, fmt.Errorf("unknown rerun selector %q; the selector is %s", spec.Select, SelectSettingRefusals)
	}
	ids := make([]string, 0, len(chosen))
	for id := range chosen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

// nextRerun is one past the highest rerun number already used.
func nextRerun(outDir string) (int, error) {
	highest := 0
	records, err := ReadRerunPhases(outDir)
	if err != nil {
		return 0, err
	}
	for _, record := range records {
		highest = max(highest, record.Rerun)
	}
	lines, err := ReadRerunOutcomes(outDir)
	if err != nil {
		return 0, err
	}
	for _, line := range lines {
		highest = max(highest, line.Rerun)
	}
	// A rerun that died before writing a row still left its pending folder.
	if dirs, err := os.ReadDir(filepath.Join(outDir, rerunPendingDirName)); err == nil {
		for _, dir := range dirs {
			var n int
			if _, scanErr := fmt.Sscan(dir.Name(), &n); scanErr == nil {
				highest = max(highest, n)
			}
		}
	}
	return highest + 1, nil
}

// runRerun runs the chosen entries for one client as one queue. The run may
// be finished or stopped part way; neither its phases nor its rows change.
func runRerun(ctx context.Context, cfg Config, entries []Entry, results map[string]ResultLine) (RunSummary, error) {
	summary := RunSummary{Seed: cfg.Seed}
	ids, err := SelectRerun(cfg.OutDir, entries, *cfg.Rerun)
	if err != nil {
		return summary, err
	}
	if len(ids) == 0 {
		return summary, fmt.Errorf("the rerun selects no entry")
	}
	exclusions, err := readExclusions(cfg.OutDir)
	if err != nil {
		return summary, err
	}
	excluded := exclusionsByKey(exclusions)
	wanted := map[string]bool{}
	for _, id := range ids {
		if exclusion, ok := excluded[exclusionKey(id, cfg.Rerun.Client)]; ok {
			cfg.Log("%s: excluded from %s (%s), not rerun", id, cfg.Rerun.Client, exclusion.Reason)
			continue
		}
		wanted[id] = true
	}
	var run []plannedEntry
	halves := map[string]bool{}
	for _, entry := range planEntries(ShuffleEntries(entries, cfg.Seed), nil, 0, nil, cfg.OneQueue) {
		if !wanted[entry.ID] {
			continue
		}
		if previous, ok := results[entry.ID]; ok && previous.Class == ClassCorpusError {
			cfg.Log("%s: corpus error in the run, not rerun", entry.ID)
			continue
		}
		run = append(run, entry)
		halves[entry.Half] = true
	}
	summary.Planned = len(run)
	if len(run) == 0 {
		return summary, fmt.Errorf("no selected entry can be rerun: each was a corpus error or is excluded from %s", cfg.Rerun.Client)
	}
	sortedEntries(run)
	number, err := nextRerun(cfg.OutDir)
	if err != nil {
		return summary, err
	}
	half := strings.Join(sortedKeys(halves), "+")
	phase := Phase{Rerun: number, Client: cfg.Rerun.Client, Half: half}
	cfg.Log("rerun %d: %s, %d entries, Weaver unwanted extensions %s", number, phase.Client, len(run), cfg.WeaverExtensions.orDefault())
	finished := 0
	userDone := cfg.jobDone
	cfg.jobDone = func(client, id string) {
		finished++
		if userDone != nil {
			userDone(client, id)
		}
	}
	// The store is read for corpus errors only; a rerun records nothing in it.
	store := &outcomeStore{outcomes: map[string]map[string]OutcomeLine{}, results: results}
	err = runPhase(ctx, cfg, phase, run, store)
	summary.Finished = finished
	if errors.Is(err, errStopped) {
		summary.Stopped = true
		return summary, nil
	}
	return summary, err
}

// writeRerunProfiles gives each rerun job its own profile: the client's job
// report, its log lines, its outcome row and its delivered files' hashes.
func (p *phaseRun) writeRerunProfiles(done []doneJob) error {
	lines := map[string]OutcomeLine{}
	all, err := ReadRerunOutcomes(p.cfg.OutDir)
	if err != nil {
		return err
	}
	for _, line := range all {
		if line.Rerun == p.phase.Rerun && line.Client == p.phase.Client {
			lines[line.ID] = line
		}
	}
	for _, job := range done {
		id := job.entry.ID
		line := lines[id]
		encoded, err := marshalIndent(line)
		if err != nil {
			return err
		}
		pending := pendingDir(p.pendingRoot, id, p.phase.Client)
		files := []ProfileFile{
			{Path: "outcome.json", Contents: encoded},
			{Path: "README.txt", Contents: []byte(fmt.Sprintf("download-off rerun %d of entry %s by %s (position %d, half %s).\n"+
				"outcome.json: the rerun row, as in rerun-outcomes.jsonl. The run's own row for this entry is unchanged in outcomes.jsonl and results.jsonl.\n"+
				"%s/client-job-detail.json and %s/client-log.txt: the client's report and its log lines for the job.\n"+
				evidenceReadme+
				"Passwords are scrubbed. The client's whole log is in profiles/%s.tar.zst.\n",
				p.phase.Rerun, id, p.phase.Client, job.entry.Position, job.entry.Half, p.phase.Client, p.phase.Client, p.phase.label()))},
		}
		if line.HashError != "" {
			files = append(files, ProfileFile{Path: p.phase.Client + "/output-hash-error.txt", Contents: []byte(line.HashError + "\n")})
		}
		files = append(files, nzbFactsProfileFile(p.cfg.OutDir, id)...)
		dirs := []ProfileDir{{Prefix: p.phase.Client, Root: pending}}
		if err := writeProfileScrubbed(filepath.Join(p.cfg.OutDir, filepath.FromSlash(rerunEntryProfile(p.phase.Rerun, id))), dirs, files, p.scrub); err != nil {
			return fmt.Errorf("rerun %d entry %s profile: %w", p.phase.Rerun, id, err)
		}
		if err := os.RemoveAll(filepath.Dir(pending)); err != nil {
			return err
		}
	}
	// Empty folders only; a report a crash left is kept for a look.
	_ = os.Remove(filepath.Join(p.pendingRoot, pendingDirName))
	_ = os.Remove(p.pendingRoot)
	_ = os.Remove(filepath.Join(p.cfg.OutDir, rerunPendingDirName))
	return nil
}

func marshalIndent(value any) ([]byte, error) {
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(encoded, '\n'), nil
}
