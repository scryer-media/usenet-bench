package downloadoff

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/scryer-media/usenet-bench/internal/benchmark"
	"github.com/scryer-media/usenet-bench/internal/weaversource"
)

// The two clients a download-off compares.
const (
	ClientWeaver = string(benchmark.Weaver)
	ClientSAB    = string(benchmark.SABnzbd)
)

// Config is one download-off run.
type Config struct {
	CorpusDir string
	OutDir    string
	// WorkDir holds the phase's NZBs and the running client's directories.
	WorkDir string
	// ProviderEnvPath is recorded (the file name only); Provider is its contents
	// and is never written anywhere but the adapters' environment.
	ProviderEnvPath string
	Provider        benchmark.ProviderEnv
	Catalog         benchmark.AdapterCatalog
	Target          benchmark.ExecutionTarget
	// Clients runs first on half A and last on half B.
	Clients []string
	Only    []string
	Limit   int
	// Seed is the shuffle seed. Zero takes the seed recorded by an earlier
	// run in OutDir, or a new one.
	Seed    int64
	Timeout TimeoutPolicy
	// AdapterSlack bounds a client's start and its stop.
	AdapterSlack time.Duration
	// DiskFloor is the free space below which the run stops; zero disables
	// the check.
	DiskFloor int64
	// PollInterval is how often a phase asks its client about its queue.
	PollInterval time.Duration
	// KeepOutputs leaves every job's files and the phase directories. Debug
	// only: disk use is then unbounded.
	KeepOutputs       bool
	RedoHarnessErrors bool
	// WeaverExtensions sets Weaver's unwanted-extension list for every
	// Weaver phase and rerun: cleared empties it before anything is
	// submitted. Empty keeps what run.json records, which is the default for
	// a new run. A change is recorded in run.json.
	WeaverExtensions ExtensionSetting
	// Exclude keeps entries from a client for the rest of the run; run.json
	// records it and every resume honours it.
	Exclude ExcludeRequest
	// Rerun, when set, runs only the chosen entries for one client, apart
	// from the four phases, which it neither resumes nor advances.
	Rerun *RerunSpec
	// Stop, when closed, ends the running phase: its finished jobs are kept
	// and the rest run on resume.
	Stop <-chan struct{}
	Log  func(format string, args ...any)
	// Launch, Clock and FreeSpace are the client launcher, the time and the
	// free-space reading; tests replace them.
	Launch    LaunchClient
	Clock     Clock
	FreeSpace func(path string) (uint64, error)
	// NoLiveSamples turns off the per-poll sample of each started job's
	// queue entry and file list (SABnzbd answers those only while the job is
	// queued). It is on by default.
	NoLiveSamples bool
	// SABLogLevel is recorded in each SABnzbd phase record: "debug" when the
	// adapters were asked for SABnzbd's debug log (clientadapter's
	// SABLogLevelEnv), empty for its default.
	SABLogLevel string
	// Baseline is a stored run whose outcomes a single-client run is
	// compared with: an output directory of a run with the other client.
	Baseline string
	// MoreBaselines are further stored runs of the other client, each
	// covering entries the others do not: a corpus whose first baseline
	// covers part of it, and a later run over the rest. No entry may have a
	// verdict in two of them.
	MoreBaselines []string
	// OnlyMissingFrom, when set, plans only the entries that stored run has
	// no row at all for, for the client running: the rest of a corpus a
	// baseline covers part of. run.json records it.
	OnlyMissingFrom string
	// OneQueue gives a single client every planned entry as one queue, in
	// one phase, in place of half A then half B. run.json records it, and a
	// resume keeps it.
	OneQueue bool
	// WeaverSource, when set, is the source build Weaver runs as: the catalog
	// already runs its image. run.json records it, a resume must name the
	// same tree, and every Weaver row and phase carries its version label.
	WeaverSource *weaversource.Provenance
	// jobDone is called after each outcome is recorded; tests hook it.
	jobDone func(client, id string)
	// liveSampled is called after each live sample; tests hook it.
	liveSampled func(id string)
	// diskCheckEvery is how often a running phase reads free space; zero is
	// diskCheckInterval.
	diskCheckEvery time.Duration
}

// RunRecord is <out>/run.json: what an output directory was run with. A
// resumed run must agree with it, or its order and its results would not be
// one series.
type RunRecord struct {
	SchemaVersion   int                       `json:"schema_version"`
	Seed            int64                     `json:"seed"`
	CorpusDir       string                    `json:"corpus_dir"`
	Clients         []string                  `json:"clients"`
	Target          benchmark.ExecutionTarget `json:"target"`
	ProviderEnvPath string                    `json:"provider_env_path"`
	Connections     int                       `json:"connections"`
	Transport       benchmark.Transport       `json:"transport"`
	TimeoutFloor    string                    `json:"timeout_floor"`
	TimeoutMinRate  int64                     `json:"timeout_min_bytes_per_second"`
	// ConnectionChanges lists each resume that changed the connection count.
	// Every outcome carries the count its client ran with.
	ConnectionChanges []ConnectionChange `json:"connection_changes,omitempty"`
	// WeaverUnwantedExtensions is the Weaver unwanted-extension setting the
	// run is under now; absent is the default. SettingChanges lists each
	// resume or rerun that changed it.
	WeaverUnwantedExtensions ExtensionSetting `json:"weaver_unwanted_extensions,omitempty"`
	SettingChanges           []SettingChange  `json:"setting_changes,omitempty"`
	// Exclusions keeps entries from a client, each with its reason and time.
	Exclusions []Exclusion `json:"exclusions,omitempty"`
	// Baseline is the stored run a single-client run is compared with.
	Baseline string `json:"baseline,omitempty"`
	// MoreBaselines are the further baselines, each covering other entries.
	MoreBaselines []string `json:"more_baselines,omitempty"`
	// OnlyMissingFrom is the stored run whose uncovered entries are the plan.
	OnlyMissingFrom string `json:"only_missing_from,omitempty"`
	// OneQueue is set when the run gave its one client the whole order as
	// one queue; absent is half A then half B.
	OneQueue bool `json:"one_queue,omitempty"`
	// WeaverSource is where Weaver came from when it was built from a source
	// tree rather than run from a published release image; absent is the
	// published image the adapter catalog names.
	WeaverSource *weaversource.Provenance `json:"weaver_source,omitempty"`
}

// ConnectionChange is one resume run with another connection count.
type ConnectionChange struct {
	At   time.Time `json:"at"`
	From int       `json:"from"`
	To   int       `json:"to"`
}

// runRecordSchema 2 is the queued download-off; 1 was one job at a time.
const runRecordSchema = 2

// RunSummary counts what one invocation did.
type RunSummary struct {
	Seed     int64
	Planned  int
	Skipped  int
	Finished int
	Stopped  bool
	// Superseded is the SABnzbd timeouts this resume set aside to run again.
	Superseded int
	// Excluded is the excluded rows this invocation wrote.
	Excluded int
}

// errStopped ends a phase that a stop request cut short.
var errStopped = errors.New("stopped on request")

// Run runs the four phases over the entries still to finish: the first
// client on half A, the second on half A, the second on half B, the first on
// half B. Each client's outcome on an entry is kept as it finishes, and an
// entry's results line is written once both clients have one.
func Run(ctx context.Context, cfg Config) (summary RunSummary, err error) {
	if err := cfg.validate(); err != nil {
		return summary, err
	}
	if cfg.Log == nil {
		cfg.Log = func(string, ...any) {}
	}
	if cfg.WorkDir == "" {
		cfg.WorkDir = filepath.Join(cfg.OutDir, "work")
	}
	if cfg.AdapterSlack == 0 {
		cfg.AdapterSlack = 15 * time.Minute
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 2 * time.Second
	}
	if cfg.Clock == nil {
		cfg.Clock = realClock{}
	}
	if cfg.FreeSpace == nil {
		cfg.FreeSpace = availableBytes
	}
	if cfg.Launch == nil {
		cfg.Launch = HeldLauncher(cfg.Catalog, cfg.Target, cfg.Provider, cfg.AdapterSlack)
	}
	for _, dir := range []string{cfg.OutDir, filepath.Join(cfg.OutDir, "profiles")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return summary, err
		}
	}
	unlock, err := lockOutput(cfg.OutDir)
	if err != nil {
		return summary, err
	}
	defer unlock()
	if err := settleBaseline(&cfg); err != nil {
		return summary, err
	}
	if err := settleOnlyMissing(&cfg); err != nil {
		return summary, err
	}
	if err := settleOneQueue(&cfg); err != nil {
		return summary, err
	}
	if cfg.Seed, cfg.WeaverExtensions, err = settleRunRecord(cfg); err != nil {
		return summary, err
	}
	summary.Seed = cfg.Seed
	entries, err := LoadManifest(cfg.CorpusDir)
	if err != nil {
		return summary, err
	}
	results, _, err := ReadResults(cfg.OutDir)
	if err != nil {
		return summary, err
	}
	if cfg.Rerun != nil {
		if len(cfg.Exclude.IDs) > 0 {
			return summary, fmt.Errorf("--exclude is recorded by a resume of the run, not by a rerun")
		}
		// Whatever is in the work directory is a phase or rerun cut short;
		// its finished jobs are recorded and the rest run on resume.
		if err := os.RemoveAll(cfg.WorkDir); err != nil {
			return summary, fmt.Errorf("clear work directory: %w", err)
		}
		if err := os.MkdirAll(cfg.WorkDir, 0o755); err != nil {
			return summary, err
		}
		return runRerun(ctx, cfg, entries, results)
	}
	outcomes, err := ReadOutcomes(cfg.OutDir)
	if err != nil {
		return summary, err
	}
	// Whatever is in the work directory is a phase cut short; its finished
	// jobs are in outcomes.jsonl and the rest run again.
	if err := os.RemoveAll(cfg.WorkDir); err != nil {
		return summary, fmt.Errorf("clear work directory: %w", err)
	}
	if err := os.MkdirAll(cfg.WorkDir, 0o755); err != nil {
		return summary, err
	}
	// SABnzbd timeouts clocked from the first active report are not verdicts:
	// they are set aside here, and the planning below runs them again.
	rebuiltFrom := map[string]string{}
	if summary.Superseded, err = supersedeFalseTimeouts(cfg, outcomes, results, rebuiltFrom); err != nil {
		return summary, err
	}
	if summary.Superseded > 0 {
		cfg.Log("set aside %d SABnzbd timeouts clocked from the first active report; they run again (see %s)", summary.Superseded, SupersededName)
	}
	known := make(map[string]bool, len(entries))
	for _, entry := range entries {
		known[entry.ID] = true
	}
	exclusions, err := settleExclusions(cfg, known, outcomes)
	if err != nil {
		return summary, err
	}
	excluded := exclusionsByKey(exclusions)
	store := &outcomeStore{outcomes: outcomes, results: results, rebuiltFrom: rebuiltFrom}
	covered, err := coveredEntries(cfg, entries)
	if err != nil {
		return summary, err
	}
	planned := planEntries(ShuffleEntries(entries, cfg.Seed), cfg.Only, cfg.Limit, covered, cfg.OneQueue)
	summary.Planned = len(planned)
	if cfg.Baseline != "" {
		logBaselineGaps(cfg, planned)
	}
	// An excluded entry is never submitted to that client: its row says so,
	// and the entry joins once the other client has one.
	for _, entry := range planned {
		if _, done := results[entry.ID]; done {
			continue
		}
		for _, client := range cfg.Clients {
			exclusion, ok := excluded[exclusionKey(entry.ID, client)]
			if _, have := outcomes[entry.ID][client]; !ok || have {
				continue
			}
			if err := store.record(cfg, excludedOutcome(cfg, entry, exclusion)); err != nil {
				return summary, err
			}
			summary.Excluded++
		}
	}
	todo := map[string][]plannedEntry{}
	for _, entry := range planned {
		previous, done := results[entry.ID]
		redo := cfg.RedoHarnessErrors && done && previous.Class == ClassHarnessError
		if done && !redo {
			summary.Skipped++
			continue
		}
		have := outcomes[entry.ID]
		missing := 0
		for _, client := range cfg.Clients {
			line, ok := have[client]
			if !ok || (redo && line.Outcome.Status == statusHarnessError) {
				todo[client] = append(todo[client], entry)
				missing++
			}
		}
		// Both outcomes and no results line: a run stopped between the two.
		if missing == 0 && !done {
			if err := store.joinIfReady(cfg, entry); err != nil {
				return summary, err
			}
		}
	}
	for _, phase := range PlanPhases(cfg.Clients, cfg.OneQueue) {
		var run []plannedEntry
		for _, entry := range todo[phase.Client] {
			if entry.Half == phase.Half {
				run = append(run, entry)
			}
		}
		if len(run) == 0 {
			continue
		}
		if stopRequested(cfg.Stop) {
			summary.Stopped = true
			break
		}
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		sortedEntries(run)
		err := runPhase(ctx, cfg, phase, run, store)
		summary.Finished = store.finished
		if errors.Is(err, errStopped) {
			summary.Stopped = true
			break
		}
		if err != nil {
			return summary, err
		}
	}
	summary.Finished = store.finished
	return summary, nil
}

// planEntries keeps the entries this run covers, each with its place in the
// whole shuffle, so --only and --limit never move an entry to the other half.
// A one-queue run has no halves: every entry is in the whole.
func planEntries(ordered []Entry, only []string, limit int, skip map[string]bool, oneQueue bool) []plannedEntry {
	wanted := map[string]bool{}
	for _, id := range only {
		wanted[id] = true
	}
	var planned []plannedEntry
	for position, entry := range ordered {
		if len(wanted) > 0 && !wanted[entry.ID] {
			continue
		}
		if skip[entry.ID] {
			continue
		}
		if limit > 0 && len(planned) >= limit {
			break
		}
		planned = append(planned, plannedEntry{Entry: entry, Position: position, Half: HalfAt(position, oneQueue)})
	}
	return planned
}

func (cfg Config) validate() error {
	if cfg.CorpusDir == "" || cfg.OutDir == "" {
		return fmt.Errorf("corpus and output directories are required")
	}
	switch len(cfg.Clients) {
	case 1:
		if cfg.Clients[0] != ClientWeaver && cfg.Clients[0] != ClientSAB {
			return fmt.Errorf("a single-client download-off runs weaver or sabnzbd, not %q", cfg.Clients[0])
		}
	case 2:
		if !((cfg.Clients[0] == ClientWeaver && cfg.Clients[1] == ClientSAB) || (cfg.Clients[0] == ClientSAB && cfg.Clients[1] == ClientWeaver)) {
			return fmt.Errorf("a download-off compares weaver and sabnzbd; --clients must name those two, or one of them alone")
		}
	default:
		return fmt.Errorf("a download-off compares weaver and sabnzbd; --clients must name those two, or one of them alone")
	}
	if cfg.WeaverSource != nil && !slices.Contains(cfg.Clients, ClientWeaver) {
		return fmt.Errorf("Weaver from source goes with a run of Weaver")
	}
	if cfg.Baseline != "" && len(cfg.Clients) != 1 {
		return fmt.Errorf("--baseline goes with a single-client run (--clients weaver or --clients sabnzbd)")
	}
	if cfg.OnlyMissingFrom != "" && len(cfg.Clients) != 1 {
		return fmt.Errorf("--only-missing-from goes with a single-client run (--clients weaver or --clients sabnzbd)")
	}
	if cfg.OneQueue && len(cfg.Clients) != 1 {
		return fmt.Errorf("--one-queue goes with a single-client run (--clients weaver or --clients sabnzbd)")
	}
	if cfg.Provider.Connections < 1 {
		return fmt.Errorf("the provider env must give a positive connection count")
	}
	if cfg.Timeout.Floor <= 0 || cfg.Timeout.MinBytesPerSecond <= 0 {
		return fmt.Errorf("the job timeout floor and minimum rate must be positive")
	}
	return nil
}

func stopRequested(stop <-chan struct{}) bool {
	if stop == nil {
		return false
	}
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

// lockOutput keeps a second runner off the output directory. A lock left by
// a runner that died is removed by the operator; the message says where.
func lockOutput(outDir string) (func(), error) {
	path := filepath.Join(outDir, ".downloadoff.lock")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		if os.IsExist(err) {
			return nil, fmt.Errorf("%s exists: another download-off is running on this output directory, or one died; remove the file only if none is running", path)
		}
		return nil, err
	}
	_, _ = fmt.Fprintf(file, "%d\n", os.Getpid())
	_ = file.Close()
	return func() { _ = os.Remove(path) }, nil
}

// settleRunRecord writes run.json on the first run and checks a resumed run
// against it. It returns the seed and the Weaver extension setting to use.
func settleRunRecord(cfg Config) (int64, ExtensionSetting, error) {
	if cfg.Clock == nil {
		cfg.Clock = realClock{}
	}
	path := filepath.Join(cfg.OutDir, "run.json")
	transport := benchmark.Plaintext
	if cfg.Provider.TLS {
		transport = benchmark.TLS
	}
	record := RunRecord{
		SchemaVersion:   runRecordSchema,
		Seed:            cfg.Seed,
		CorpusDir:       filepath.Base(cfg.CorpusDir),
		Clients:         cfg.Clients,
		Target:          cfg.Target,
		ProviderEnvPath: filepath.Base(cfg.ProviderEnvPath),
		Connections:     cfg.Provider.Connections,
		Transport:       transport,
		TimeoutFloor:    cfg.Timeout.Floor.String(),
		TimeoutMinRate:  cfg.Timeout.MinBytesPerSecond,
		Baseline:        cfg.Baseline,
		MoreBaselines:   cfg.MoreBaselines,
		OnlyMissingFrom: cfg.OnlyMissingFrom,
		OneQueue:        cfg.OneQueue,
		WeaverSource:    cfg.WeaverSource,
	}
	if cfg.WeaverExtensions == ExtensionsCleared {
		record.WeaverUnwantedExtensions = ExtensionsCleared
	}
	contents, err := os.ReadFile(path)
	if err == nil {
		var previous RunRecord
		if err := json.Unmarshal(contents, &previous); err != nil {
			return 0, "", fmt.Errorf("decode %s: %w", path, err)
		}
		if previous.SchemaVersion != runRecordSchema {
			return 0, "", fmt.Errorf("%s was run one job at a time by an earlier download-off; its results do not join a queued run, so use a new output directory", cfg.OutDir)
		}
		if record.Seed == 0 {
			record.Seed = previous.Seed
		}
		var differences []string
		if record.Seed != previous.Seed {
			differences = append(differences, fmt.Sprintf("seed %d, recorded %d", record.Seed, previous.Seed))
		}
		if strings.Join(record.Clients, ",") != strings.Join(previous.Clients, ",") {
			differences = append(differences, fmt.Sprintf("clients %v, recorded %v", record.Clients, previous.Clients))
		}
		if record.Target != previous.Target {
			differences = append(differences, fmt.Sprintf("target %s, recorded %s", record.Target, previous.Target))
		}
		if record.Transport != previous.Transport {
			differences = append(differences, fmt.Sprintf("%s transport, recorded %s", record.Transport, previous.Transport))
		}
		// A rerun of SABnzbd runs no Weaver, so it need not name one.
		sabRerun := cfg.Rerun != nil && cfg.Rerun.Client != ClientWeaver
		if difference := weaverSourceDifference(record.WeaverSource, previous.WeaverSource); difference != "" && !sabRerun {
			differences = append(differences, difference)
		}
		if record.OnlyMissingFrom != previous.OnlyMissingFrom {
			differences = append(differences, fmt.Sprintf("only missing from %q, recorded %q", record.OnlyMissingFrom, previous.OnlyMissingFrom))
		}
		if record.OneQueue != previous.OneQueue {
			differences = append(differences, "one queue, recorded half A then half B")
		}
		if len(differences) > 0 {
			return 0, "", fmt.Errorf("%s was run differently (%s); resume with the same settings or use a new output directory", cfg.OutDir, strings.Join(differences, "; "))
		}
		changed := false
		now := cfg.Clock.Now().UTC()
		// The connection count may change on a resume: each outcome records
		// the count it ran with, and run.json keeps the history.
		if record.Connections != previous.Connections {
			cfg.Log("connections %d, recorded %d; the change is recorded in run.json", record.Connections, previous.Connections)
			previous.ConnectionChanges = append(previous.ConnectionChanges, ConnectionChange{At: now, From: previous.Connections, To: record.Connections})
			previous.Connections = record.Connections
			changed = true
		}
		// Weaver's extension setting is kept unless this invocation names
		// one; a change is recorded, and every phase and row says which it
		// ran under.
		setting := previous.WeaverUnwantedExtensions.orDefault()
		if cfg.WeaverExtensions != "" && cfg.WeaverExtensions != setting {
			cfg.Log("Weaver unwanted extensions %s, recorded %s; the change is recorded in run.json", cfg.WeaverExtensions, setting)
			previous.SettingChanges = append(previous.SettingChanges, SettingChange{At: now, Setting: settingWeaverUnwantedExtensions, From: string(setting), To: string(cfg.WeaverExtensions)})
			setting = cfg.WeaverExtensions
			previous.WeaverUnwantedExtensions = setting
			if setting == ExtensionsDefault {
				previous.WeaverUnwantedExtensions = ""
			}
			changed = true
		}
		// The same tree may be built again into another image; the change is
		// recorded, and each row's version label names the tree.
		if record.WeaverSource != nil && previous.WeaverSource != nil && record.WeaverSource.ImageID != previous.WeaverSource.ImageID {
			cfg.Log("Weaver from source: image %s, recorded %s, for the same tree; the change is recorded in run.json", record.WeaverSource.ImageID, previous.WeaverSource.ImageID)
			previous.SettingChanges = append(previous.SettingChanges, SettingChange{At: now, Setting: settingWeaverSourceImage, From: previous.WeaverSource.ImageID, To: record.WeaverSource.ImageID})
			previous.WeaverSource = record.WeaverSource
			changed = true
		}
		if now, was := strings.Join(cfg.baselineDirs(), ","), strings.Join(previous.BaselineDirs(), ","); cfg.Baseline != "" && now != was {
			if was != "" {
				cfg.Log("baseline %s, recorded %s; the change is recorded in run.json", now, was)
			}
			previous.Baseline, previous.MoreBaselines = cfg.Baseline, cfg.MoreBaselines
			changed = true
		}
		if changed {
			encoded, err := json.MarshalIndent(previous, "", "  ")
			if err != nil {
				return 0, "", err
			}
			if err := os.WriteFile(path, append(encoded, '\n'), 0o644); err != nil {
				return 0, "", err
			}
		}
		return record.Seed, setting, nil
	}
	if !os.IsNotExist(err) {
		return 0, "", err
	}
	if record.Seed == 0 {
		record.Seed = cfg.Clock.Now().UnixNano()
	}
	encoded, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return 0, "", err
	}
	if err := os.WriteFile(path, append(encoded, '\n'), 0o644); err != nil {
		return 0, "", err
	}
	return record.Seed, record.WeaverUnwantedExtensions.orDefault(), nil
}

// settingWeaverSourceImage names a change of the source-built Weaver image
// in run.json's setting changes.
const settingWeaverSourceImage = "weaver_source_image"

// weaverSourceDifference says how this invocation's Weaver differs from the
// one run.json records, or "" when they are the same tree. A published image
// and a source build, or two source trees, are not one series.
func weaverSourceDifference(now, recorded *weaversource.Provenance) string {
	switch {
	case now == nil && recorded == nil:
		return ""
	case now == nil:
		return "Weaver from the published image, recorded Weaver from source (" + recorded.Describe() + "); name the same tree with --weaver-source"
	case recorded == nil:
		return "Weaver from source (" + now.Describe() + "), recorded Weaver from the published image"
	case !now.SameTree(*recorded):
		return "Weaver from source " + now.Describe() + ", recorded " + recorded.Describe()
	}
	return ""
}

// removePayload deletes the downloads directory and every directory named
// "incomplete" under the suite (the native lane keeps its intermediate
// downloads inside the client's config), so only configuration, logs and
// reports remain.
func removePayload(suiteDir, downloadsDir string) error {
	if downloadsDir != "" {
		if err := os.RemoveAll(downloadsDir); err != nil {
			return err
		}
	}
	var incomplete []string
	_ = filepath.WalkDir(suiteDir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() && path != suiteDir && strings.EqualFold(entry.Name(), "incomplete") {
			incomplete = append(incomplete, path)
			return filepath.SkipDir
		}
		return nil
	})
	for _, dir := range incomplete {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	return nil
}
