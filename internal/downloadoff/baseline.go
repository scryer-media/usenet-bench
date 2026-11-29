package downloadoff

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// A baseline is a stored run of the other client: the output directory of a
// two-client run, or of a single-client run of that client. A single-client
// run is compared with it entry by entry in the report. A baseline is only
// read, never written.

// ReadRunRecord reads <dir>/run.json; ok is false when there is none.
func ReadRunRecord(dir string) (RunRecord, bool, error) {
	contents, err := os.ReadFile(filepath.Join(dir, "run.json"))
	if os.IsNotExist(err) {
		return RunRecord{}, false, nil
	}
	if err != nil {
		return RunRecord{}, false, err
	}
	var record RunRecord
	if err := json.Unmarshal(contents, &record); err != nil {
		return RunRecord{}, false, fmt.Errorf("decode %s: %w", filepath.Join(dir, "run.json"), err)
	}
	return record, true, nil
}

// otherClient is the client a single-client run is compared with.
func otherClient(client string) string {
	if client == ClientWeaver {
		return ClientSAB
	}
	return ClientWeaver
}

// checkBaseline confirms dir is a run that holds the other client's outcomes.
func checkBaseline(dir, client string) (RunRecord, error) {
	record, ok, err := ReadRunRecord(dir)
	if err != nil {
		return record, err
	}
	if !ok {
		return record, fmt.Errorf("baseline %s has no run.json; name the output directory of a download-off run", dir)
	}
	other := otherClient(client)
	found := false
	for _, name := range record.Clients {
		found = found || name == other
	}
	if !found {
		return record, fmt.Errorf("baseline %s ran %s, not %s", dir, strings.Join(record.Clients, ","), other)
	}
	if _, err := os.Stat(filepath.Join(dir, OutcomesName)); err != nil {
		return record, fmt.Errorf("baseline %s: %w", dir, err)
	}
	return record, nil
}

// baselineDirs is every baseline a run is compared with: Baseline, then
// MoreBaselines.
func (cfg Config) baselineDirs() []string {
	if cfg.Baseline == "" {
		return nil
	}
	return append([]string{cfg.Baseline}, cfg.MoreBaselines...)
}

// BaselineDirs is every baseline the run record names.
func (r RunRecord) BaselineDirs() []string {
	if r.Baseline == "" {
		return nil
	}
	return append([]string{r.Baseline}, r.MoreBaselines...)
}

// settleBaseline takes the baselines recorded in run.json when none is named,
// checks each, and gives a new run the first baseline's seed when none is
// named, so the runs share the order and the halves.
func settleBaseline(cfg *Config) error {
	previous, resumed, err := ReadRunRecord(cfg.OutDir)
	if err != nil {
		return err
	}
	if cfg.Baseline == "" && len(cfg.MoreBaselines) > 0 {
		return fmt.Errorf("more baselines need a first one")
	}
	if cfg.Baseline == "" && resumed && len(cfg.Clients) == 1 {
		cfg.Baseline, cfg.MoreBaselines = previous.Baseline, previous.MoreBaselines
	}
	if cfg.Baseline == "" {
		return nil
	}
	dirs := cfg.baselineDirs()
	seen := map[string]bool{}
	for i, dir := range dirs {
		if abs, err := filepath.Abs(dir); err == nil {
			dirs[i] = abs
		}
		if out, err := filepath.Abs(cfg.OutDir); err == nil && out == dirs[i] {
			return fmt.Errorf("the baseline is the run's own output directory")
		}
		if seen[dirs[i]] {
			return fmt.Errorf("baseline %s is named twice", dirs[i])
		}
		seen[dirs[i]] = true
		if _, err := checkBaseline(dirs[i], cfg.Clients[0]); err != nil {
			return err
		}
	}
	cfg.Baseline, cfg.MoreBaselines = dirs[0], dirs[1:]
	if len(cfg.MoreBaselines) == 0 {
		cfg.MoreBaselines = nil
	}
	if _, err := ReadBaselines(dirs, otherClient(cfg.Clients[0])); err != nil {
		return err
	}
	record, err := checkBaseline(cfg.Baseline, cfg.Clients[0])
	if err != nil {
		return err
	}
	switch {
	case cfg.Seed == 0 && !resumed:
		cfg.Seed = record.Seed
		cfg.Log("seed %d taken from the baseline, so the order and halves match it", record.Seed)
	case cfg.Seed != 0 && cfg.Seed != record.Seed:
		cfg.Log("seed %d, baseline seed %d: entries keep their comparison, but positions and halves differ from the baseline's", cfg.Seed, record.Seed)
	}
	return nil
}

// BaselineOutcomes are a baseline's rows for one client: those that can be
// compared, and why each other entry cannot.
type BaselineOutcomes struct {
	Dir     string
	Client  string
	Usable  map[string]OutcomeLine
	Refused map[string]string
	// Profiles is each entry's archive in the baseline, from its results.
	Profiles map[string]string
	// From is, for a merge of several baselines, the baseline each usable
	// row came from.
	From map[string]string
}

// ReadBaselines reads several baselines' rows for client as one: each entry
// takes the row of the one baseline that holds a verdict on it. Two that
// both hold one for an entry are refused, since the comparison would depend
// on which was read first. An entry none has a verdict for keeps the first
// baseline's reason.
func ReadBaselines(dirs []string, client string) (BaselineOutcomes, error) {
	merged := BaselineOutcomes{Dir: strings.Join(dirs, ","), Client: client, Usable: map[string]OutcomeLine{}, Refused: map[string]string{}, Profiles: map[string]string{}, From: map[string]string{}}
	for _, dir := range dirs {
		one, err := ReadBaseline(dir, client)
		if err != nil {
			return merged, err
		}
		for id, line := range one.Usable {
			if first, ok := merged.From[id]; ok {
				return merged, fmt.Errorf("baselines %s and %s both hold a %s verdict on entry %s; name baselines that do not overlap", first, dir, client, id)
			}
			merged.Usable[id] = line
			merged.From[id] = dir
			delete(merged.Refused, id)
			if profile, ok := one.Profiles[id]; ok {
				merged.Profiles[id] = profile
			}
		}
		for id, reason := range one.Refused {
			if _, usable := merged.Usable[id]; usable {
				continue
			}
			if _, ok := merged.Refused[id]; !ok {
				merged.Refused[id] = reason
			}
		}
	}
	if len(dirs) == 1 {
		merged.Dir = dirs[0]
	}
	return merged, nil
}

// ReadBaseline reads a baseline's rows for client. A later row for an entry
// replaces an earlier one, as in any run. A false SABnzbd timeout and an
// excluded row are not verdicts, so neither is compared.
func ReadBaseline(dir, client string) (BaselineOutcomes, error) {
	baseline := BaselineOutcomes{Dir: dir, Client: client, Usable: map[string]OutcomeLine{}, Refused: map[string]string{}, Profiles: map[string]string{}}
	outcomes, err := ReadOutcomes(dir)
	if err != nil {
		return baseline, err
	}
	for id, byClient := range outcomes {
		line, ok := byClient[client]
		switch {
		case !ok:
		case isFalseTimeout(line):
			baseline.Refused[id] = "the baseline's " + client + " row is a timeout clocked from the first active report, not a verdict"
		case line.Outcome.Status == statusExcluded:
			baseline.Refused[id] = "the baseline excluded the entry from " + client
		default:
			baseline.Usable[id] = line
		}
	}
	results, _, err := ReadResults(dir)
	if err != nil {
		return baseline, err
	}
	for id, result := range results {
		if result.Profile != "" {
			baseline.Profiles[id] = result.Profile
		}
	}
	return baseline, nil
}

// missingReason is why an entry cannot be compared with the baseline, or
// empty when it can.
func (b BaselineOutcomes) missingReason(id string) string {
	if _, ok := b.Usable[id]; ok {
		return ""
	}
	if reason, ok := b.Refused[id]; ok {
		return reason
	}
	return noBaselineRow(b.Client)
}

// noBaselineRow is the reason for an entry no baseline has a row for.
func noBaselineRow(client string) string {
	return "the baseline has no " + client + " row for the entry"
}

// hasRow is true when a baseline holds any row for the entry, a verdict or
// not.
func (b BaselineOutcomes) hasRow(id string) bool {
	_, usable := b.Usable[id]
	_, refused := b.Refused[id]
	return usable || refused
}

// logBaselineGaps names, at the start, each planned entry the baseline
// cannot be compared on. The run still runs them.
func logBaselineGaps(cfg Config, planned []plannedEntry) {
	baseline, err := ReadBaselines(cfg.baselineDirs(), otherClient(cfg.Clients[0]))
	if err != nil {
		cfg.Log("baseline %s: %v", strings.Join(cfg.baselineDirs(), ", "), err)
		return
	}
	var gaps []string
	noRow := 0
	for _, entry := range planned {
		if !baseline.hasRow(entry.ID) {
			noRow++
		} else if reason := baseline.missingReason(entry.ID); reason != "" {
			gaps = append(gaps, entry.ID+" ("+reason+")")
		}
	}
	if noRow > 0 {
		cfg.Log("baseline %s has no %s row for %d planned entries; they run, and the report counts them as no baseline, apart from the comparison", baseline.Dir, baseline.Client, noRow)
	}
	if len(gaps) == 0 && noRow > 0 {
		return
	}
	if len(gaps) == 0 {
		cfg.Log("baseline %s holds a %s row for every planned entry", baseline.Dir, baseline.Client)
		return
	}
	sort.Strings(gaps)
	cfg.Log("baseline %s: %d planned entries will not be compared: %s", baseline.Dir, len(gaps), strings.Join(gaps, "; "))
}

// settleOneQueue takes the recorded one-queue setting on a resume, so a
// resume need not name it again; naming it on a run recorded in halves is
// refused with the run's other differences.
func settleOneQueue(cfg *Config) error {
	previous, resumed, err := ReadRunRecord(cfg.OutDir)
	if err != nil {
		return err
	}
	if resumed && previous.OneQueue {
		cfg.OneQueue = true
	}
	return nil
}

// settleOnlyMissing takes the recorded --only-missing-from when none is
// named, and checks the run it names.
func settleOnlyMissing(cfg *Config) error {
	previous, resumed, err := ReadRunRecord(cfg.OutDir)
	if err != nil {
		return err
	}
	if cfg.OnlyMissingFrom == "" && resumed {
		cfg.OnlyMissingFrom = previous.OnlyMissingFrom
	}
	if cfg.OnlyMissingFrom == "" {
		return nil
	}
	if abs, err := filepath.Abs(cfg.OnlyMissingFrom); err == nil {
		cfg.OnlyMissingFrom = abs
	}
	if out, err := filepath.Abs(cfg.OutDir); err == nil && out == cfg.OnlyMissingFrom {
		return fmt.Errorf("--only-missing-from names the run's own output directory")
	}
	if _, ok, err := ReadRunRecord(cfg.OnlyMissingFrom); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("--only-missing-from %s has no run.json; name the output directory of a download-off run", cfg.OnlyMissingFrom)
	}
	if _, err := os.Stat(filepath.Join(cfg.OnlyMissingFrom, OutcomesName)); err != nil {
		return fmt.Errorf("--only-missing-from %s: %w", cfg.OnlyMissingFrom, err)
	}
	return nil
}

// coveredEntries is, under --only-missing-from, every corpus entry that run
// holds any row for, for the client running: a verdict, an exclusion or a
// timeout set aside alike. Those are left out of the plan, so the run covers
// exactly what the stored run did not.
func coveredEntries(cfg Config, entries []Entry) (map[string]bool, error) {
	if cfg.OnlyMissingFrom == "" {
		return nil, nil
	}
	outcomes, err := ReadOutcomes(cfg.OnlyMissingFrom)
	if err != nil {
		return nil, err
	}
	covered := map[string]bool{}
	for _, entry := range entries {
		if _, ok := outcomes[entry.ID][cfg.Clients[0]]; ok {
			covered[entry.ID] = true
		}
	}
	cfg.Log("only missing from %s: it holds a %s row for %d of %d corpus entries; the other %d are planned", cfg.OnlyMissingFrom, cfg.Clients[0], len(covered), len(entries), len(entries)-len(covered))
	return covered, nil
}
