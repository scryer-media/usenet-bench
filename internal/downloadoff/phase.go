package downloadoff

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/scryer-media/usenet-bench/internal/benchmark"
	"github.com/scryer-media/usenet-bench/internal/clientadapter"
)

// A client's terminal status on an entry.
const (
	statusSucceeded = "succeeded"
	statusFailed    = "failed"
	// statusPartial is a job the client itself ended as a partial delivery
	// (Weaver 0.17+): neither a success nor a failure, and not a harness
	// error. A Weaver before 0.17 shows such a job as failed.
	statusPartial      = "partial"
	statusTimedOut     = "timed_out"
	statusHarnessError = "harness_error"
)

// fellShort is a terminal status whose row carries the client's failure
// message: a failure or a partial delivery.
func fellShort(status string) bool {
	return status == statusFailed || status == statusPartial
}

// PhasesName is the append-only file of phase records.
const PhasesName = "phases.jsonl"

// plannedEntry is an entry with its place in the shuffled order.
type plannedEntry struct {
	Entry
	Position int
	Half     string
}

// Clock is the time a phase runs on. Tests drive it by hand.
type Clock interface {
	Now() time.Time
	After(time.Duration) <-chan time.Time
}

type realClock struct{}

func (realClock) Now() time.Time                         { return time.Now() }
func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// QueueClient is one running client that a phase fills and drains through
// its public API. Its methods may be called from two goroutines at once: the
// poller and the job finisher.
type QueueClient interface {
	// Version is the client's own version.
	Version() string
	// Submit queues an NZB under name and returns the client's job id. A
	// *clientadapter.SubmissionRefusedError is the client declining the job.
	Submit(ctx context.Context, nzbPath, name string) (string, error)
	// Observe reports the state of the jobs the client lists.
	Observe(ctx context.Context, jobIDs []string) (map[string]clientadapter.JobStatus, error)
	// Detail is what the client's API says about a job.
	Detail(ctx context.Context, jobID string) clientadapter.JobDetail
	// Remove takes the job out of the client and has it delete its files.
	Remove(ctx context.Context, jobID string) error
	// HostPath maps a path the client reported onto the host.
	HostPath(clientPath string) (string, bool)
	// OutputDir and IncompleteDir are the client's completion and
	// intermediate directories on the host.
	OutputDir() string
	IncompleteDir() string
	// Stop stops the client and reports its resources over the phase.
	Stop(ctx context.Context) ClientStop
}

// ClientStop is what stopping a phase's client reported.
type ClientStop struct {
	CPUNanoseconds   *uint64 `json:"cpu_nanoseconds,omitempty"`
	PeakRSSBytes     *uint64 `json:"peak_rss_bytes,omitempty"`
	HostReceiveBytes *uint64 `json:"host_receive_bytes,omitempty"`
	ClientIdentity   string  `json:"client_identity,omitempty"`
	Error            string  `json:"error,omitempty"`
	// Evidence is the adapter's own record, kept in the phase profile.
	Evidence any `json:"evidence,omitempty"`
}

// PhaseLaunch is what a phase asks of the launcher.
type PhaseLaunch struct {
	Phase Phase
	// SuiteDir is created by the launcher and must not exist.
	SuiteDir string
	SuiteID  string
	NZBPaths []string
}

// LaunchClient starts the client for a phase and returns once its API is
// ready.
type LaunchClient func(ctx context.Context, launch PhaseLaunch) (QueueClient, error)

// PhaseRecord is one line of phases.jsonl: one run of one phase. A phase cut
// short and rerun on resume has a record per run.
type PhaseRecord struct {
	SchemaVersion int       `json:"schema_version"`
	Phase         int       `json:"phase"`
	Client        string    `json:"client"`
	Half          string    `json:"half"`
	StartedAt     time.Time `json:"started_at"`
	FinishedAt    time.Time `json:"finished_at"`
	// Planned is the entries this run set out to finish, Submitted those the
	// client took, Recorded those with an outcome written.
	Planned   int  `json:"planned"`
	Submitted int  `json:"submitted"`
	Recorded  int  `json:"recorded"`
	Complete  bool `json:"complete"`
	Stopped   bool `json:"stopped,omitempty"`
	// Rerun is set on a record of rerun-phases.jsonl: the rerun it ran.
	Rerun int `json:"rerun,omitempty"`
	// WeaverUnwantedExtensions is the run's Weaver unwanted-extension
	// setting when this phase ran. A record without it ran under the default.
	WeaverUnwantedExtensions ExtensionSetting `json:"weaver_unwanted_extensions,omitempty"`
	// SABLogLevel is the SABnzbd log level a SABnzbd phase asked for;
	// absent is SABnzbd's own default, info.
	SABLogLevel string `json:"sab_log_level,omitempty"`
	// Error is why the phase ended early, or why its client could not start.
	Error string `json:"error,omitempty"`
	// The window from the first submission to the last terminal job, and
	// what the client did in it. Jobs overlap in a queue, so these totals,
	// not per-job times, are what compares across clients.
	FirstSubmissionAt        time.Time `json:"first_submission_at,omitempty"`
	LastTerminalAt           time.Time `json:"last_terminal_at,omitempty"`
	WallNanoseconds          int64     `json:"wall_nanoseconds"`
	DeliveredBytes           int64     `json:"delivered_bytes"`
	DownloadedBytes          int64     `json:"downloaded_bytes"`
	DeliveredBytesPerSecond  float64   `json:"delivered_bytes_per_second,omitempty"`
	DownloadedBytesPerSecond float64   `json:"downloaded_bytes_per_second,omitempty"`
	// CPUNanoseconds is the client's CPU over its whole run, start-up and
	// shutdown included.
	CPUNanoseconds   *uint64 `json:"cpu_nanoseconds,omitempty"`
	PeakRSSBytes     *uint64 `json:"peak_rss_bytes,omitempty"`
	HostReceiveBytes *uint64 `json:"host_receive_bytes,omitempty"`
	ClientVersion    string  `json:"client_version,omitempty"`
	Profile          string  `json:"profile,omitempty"`
}

// ReadPhases reads phases.jsonl in order.
func ReadPhases(outDir string) ([]PhaseRecord, error) {
	var records []PhaseRecord
	err := readJSONLines(filepath.Join(outDir, PhasesName), func(record PhaseRecord) {
		if record.Phase > 0 {
			records = append(records, record)
		}
	})
	return records, err
}

// diskCheckInterval is how often a running phase reads free space. At the
// fastest a client writes on a 10 Gbit/s link, about 1.2 GB/s, 15 seconds is
// about 17 GiB: under the 25 GiB default floor.
const diskCheckInterval = 15 * time.Second

// ErrDiskFloor is a phase stopped because the downloads volume ran low.
var ErrDiskFloor = errors.New("free space on the downloads volume is below the disk floor")

// outcomeStore is every outcome so far, shared by the phases of a run. Only
// a phase's job finisher writes to it.
type outcomeStore struct {
	mu       sync.Mutex
	outcomes map[string]map[string]OutcomeLine
	results  map[string]ResultLine
	finished int
	// rebuiltFrom is the profile of a results line a resume superseded, by
	// entry; the entry's new line names it.
	rebuiltFrom map[string]string
}

func (store *outcomeStore) get(id string) map[string]OutcomeLine {
	store.mu.Lock()
	defer store.mu.Unlock()
	copied := map[string]OutcomeLine{}
	for client, line := range store.outcomes[id] {
		copied[client] = line
	}
	return copied
}

// record writes an outcome. The entry's results line is written when the
// phase closes, once the client's log lines for the job are in its report.
func (store *outcomeStore) record(cfg Config, line OutcomeLine) error {
	if err := AppendOutcome(cfg.OutDir, line); err != nil {
		return err
	}
	store.mu.Lock()
	if store.outcomes[line.ID] == nil {
		store.outcomes[line.ID] = map[string]OutcomeLine{}
	}
	store.outcomes[line.ID][line.Client] = line
	store.mu.Unlock()
	return nil
}

func (store *outcomeStore) joinIfReady(cfg Config, entry plannedEntry) error {
	outcomes := store.get(entry.ID)
	if len(outcomes) < len(cfg.Clients) {
		return nil
	}
	store.mu.Lock()
	rebuiltFrom := store.rebuiltFrom[entry.ID]
	store.mu.Unlock()
	result, err := joinEntry(cfg, entry, outcomes, rebuiltFrom)
	if err != nil {
		return err
	}
	store.mu.Lock()
	store.results[entry.ID] = result
	store.finished++
	store.mu.Unlock()
	cfg.Log("%s: %s (weaver %s, sabnzbd %s)", entry.ID, result.Class, outcomes[ClientWeaver].Outcome.Status, outcomes[ClientSAB].Outcome.Status)
	return nil
}

// phaseJob is one entry in a phase's queue.
type phaseJob struct {
	entry       plannedEntry
	nzbPath     string
	jobID       string
	timeout     time.Duration
	submittedAt time.Time
	// activeAt is the first report of the job as active. startedAt is when
	// the job itself was first seen moving, which a queued job never is; the
	// job timeout runs from it.
	activeAt   time.Time
	startedAt  time.Time
	terminalAt time.Time
	terminal   bool
	last       clientadapter.JobStatus
}

// finishedJob is a terminal job handed to the finisher.
type finishedJob struct {
	job     *phaseJob
	status  string
	message string
	// clientMessage is the client's own words on a job it failed without
	// running, such as the reason it refused the submission.
	clientMessage string
	// collect is true when the client ran the job: its report is read, its
	// output hashed, and the job and its files removed.
	collect bool
	// detail is set when the report was read before the job was removed.
	detail  *clientadapter.JobDetail
	removed bool
	// incomplete is the job's intermediate folder listing, taken before the
	// job was removed when the poller removed it.
	incomplete *IncompleteListing
}

type phaseRun struct {
	cfg      Config
	phase    Phase
	client   QueueClient
	store    *outcomeStore
	suiteDir string
	// pendingRoot holds each job's report and log lines until a profile
	// takes them: the output directory, or a rerun's own folder in it.
	pendingRoot string

	// samples takes the client's live picture of each started job; nil
	// when the client has none or the run turned it off.
	samples *liveSamples
	// scrub takes the provider's password, host and account name out of
	// every saved report and evidence file.
	scrub scrubber

	mu     sync.Mutex
	record PhaseRecord
	// done is every job this run recorded, for its log lines and its join.
	done []doneJob
}

type doneJob struct {
	entry   plannedEntry
	excerpt excerptJob
}

// runPhase runs one client over its half as one full queue. Each job that
// reaches a terminal state is handed to a finisher that, while the client
// keeps downloading, reads the job's report, hashes its output, removes the
// job with its files and records the outcome.
func runPhase(ctx context.Context, cfg Config, phase Phase, entries []plannedEntry, store *outcomeStore) (err error) {
	p := &phaseRun{cfg: cfg, phase: phase, store: store, pendingRoot: cfg.OutDir, scrub: newScrubber(cfg.Provider)}
	if phase.Rerun > 0 {
		p.pendingRoot = rerunPendingRoot(cfg.OutDir, phase.Rerun)
	}
	p.record = PhaseRecord{SchemaVersion: 1, Phase: phase.Number, Rerun: phase.Rerun, Client: phase.Client, Half: phase.Half, StartedAt: cfg.Clock.Now().UTC(),
		WeaverUnwantedExtensions: cfg.WeaverExtensions.orDefault()}
	if phase.Client == ClientSAB {
		p.record.SABLogLevel = cfg.SABLogLevel
	}
	p.suiteDir = filepath.Join(cfg.WorkDir, phase.label())
	nzbDir := filepath.Join(cfg.WorkDir, "nzbs-"+strings.TrimPrefix(phase.label(), "phase-"))
	for _, dir := range []string{p.suiteDir, nzbDir} {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(nzbDir, 0o755); err != nil {
		return err
	}
	defer func() {
		if !cfg.KeepOutputs {
			if removeErr := os.RemoveAll(nzbDir); removeErr != nil && err == nil {
				err = removeErr
			}
		}
	}()

	var jobs []*phaseJob
	for _, entry := range entries {
		// An entry whose NZB failed its check in an earlier phase is done.
		store.mu.Lock()
		previous, seen := store.results[entry.ID]
		store.mu.Unlock()
		if seen && previous.Class == ClassCorpusError {
			continue
		}
		nzbPath := filepath.Join(nzbDir, entry.ID+".nzb")
		if _, decodeErr := DecompressNZB(cfg.CorpusDir, entry.Entry, nzbPath); decodeErr != nil {
			if phase.Rerun > 0 {
				// A rerun never writes the run's results.
				return fmt.Errorf("%s: corpus error: %w", entry.ID, decodeErr)
			}
			cfg.Log("%s: corpus error: %v", entry.ID, decodeErr)
			line := entryLine(cfg, entry)
			line.Class = ClassCorpusError
			line.Error = decodeErr.Error()
			line.StartedAt = cfg.Clock.Now().UTC()
			line.FinishedAt = line.StartedAt
			if err := AppendResult(cfg.OutDir, line); err != nil {
				return err
			}
			store.mu.Lock()
			store.results[entry.ID] = line
			store.mu.Unlock()
			continue
		}
		// The NZB's own facts are read once per entry, by the first phase
		// that decodes it; a failure is recorded in the facts, never fatal.
		writeNZBFacts(cfg, entry.ID, nzbPath)
		jobs = append(jobs, &phaseJob{entry: entry, nzbPath: nzbPath, timeout: cfg.Timeout.JobTimeout(entry.SizeBytes)})
	}
	if len(jobs) == 0 {
		return nil
	}
	p.record.Planned = len(jobs)
	if err := p.checkDisk(); err != nil {
		return err
	}

	if phase.Half == HalfWhole {
		cfg.Log("%s: %s on the whole queue, %d jobs", phase.title(), phase.Client, len(jobs))
	} else {
		cfg.Log("%s: %s on half %s, %d jobs", phase.title(), phase.Client, phase.Half, len(jobs))
	}
	launch := PhaseLaunch{Phase: phase, SuiteDir: p.suiteDir, SuiteID: "downloadoff-" + strings.TrimSuffix(phase.label(), "-"+phase.Client)}
	for _, job := range jobs {
		launch.NZBPaths = append(launch.NZBPaths, job.nzbPath)
	}
	client, launchErr := cfg.Launch(ctx, launch)
	if launchErr != nil {
		// A client that never started is a harness error for every entry it
		// was to run; the other phases go on.
		cfg.Log("%s: %s did not start: %v", phase.title(), phase.Client, launchErr)
		p.record.Error = "client did not start: " + launchErr.Error()
		for _, job := range jobs {
			job.terminalAt = cfg.Clock.Now()
			if err := p.finish(ctx, finishedJob{job: job, status: statusHarnessError, message: p.record.Error}); err != nil {
				return err
			}
		}
		return p.close(ctx, ClientStop{})
	}
	p.client = client
	// A setting the run asks of the client is applied and read back before
	// anything is submitted; a client that does not take it runs nothing.
	if phase.Client == ClientWeaver && cfg.WeaverExtensions == ExtensionsCleared {
		if err := clearUnwantedExtensions(ctx, client); err != nil {
			p.record.Error = "clearing Weaver's unwanted extension list failed, so nothing was submitted: " + err.Error()
			cfg.Log("%s: %s", phase.title(), p.record.Error)
			stop := client.Stop(context.WithoutCancel(ctx))
			if closeErr := p.close(ctx, stop); closeErr != nil {
				return closeErr
			}
			return fmt.Errorf("%w: %s: %v", ErrSettingNotApplied, phase.title(), err)
		}
		cfg.Log("%s: Weaver's unwanted extension list is cleared and reads back empty", phase.title())
	}

	work := make(chan finishedJob, len(jobs))
	workerErr := make(chan error, 1)
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		for item := range work {
			if err := p.finish(ctx, item); err != nil {
				workerErr <- err
				for range work {
				}
				return
			}
		}
	}()
	terminal := func(job *phaseJob, finished finishedJob) {
		job.terminal = true
		job.terminalAt = cfg.Clock.Now()
		finished.job = job
		work <- finished
	}

	// Free space is read again right before the batch goes in: launching a
	// client and applying its settings take time, and its own files count.
	if err := p.checkDisk(); err != nil {
		cfg.Log("%s: %v; nothing was submitted", phase.title(), err)
		p.record.Error = err.Error()
		stop := client.Stop(context.WithoutCancel(ctx))
		if closeErr := p.close(ctx, stop); closeErr != nil {
			return closeErr
		}
		return err
	}

	// The live sampler runs beside the poller and never holds it up.
	p.samples = startLiveSamples(ctx, client, !cfg.NoLiveSamples, cfg.liveSampled)
	defer p.samples.stop()

	// The whole half goes into the queue before anything is waited on.
	byID := map[string]*phaseJob{}
	for _, job := range jobs {
		job.submittedAt = cfg.Clock.Now()
		if p.record.FirstSubmissionAt.IsZero() {
			p.record.FirstSubmissionAt = job.submittedAt.UTC()
		}
		id, submitErr := client.Submit(ctx, job.nzbPath, job.entry.ID+".nzb")
		if submitErr != nil {
			var refused *clientadapter.SubmissionRefusedError
			if errors.As(submitErr, &refused) {
				terminal(job, finishedJob{status: statusFailed, message: "client refused the submission: " + refused.Reason, clientMessage: refused.Reason})
			} else {
				terminal(job, finishedJob{status: statusHarnessError, message: "submit: " + submitErr.Error()})
			}
			continue
		}
		job.jobID = id
		byID[id] = job
		p.record.Submitted++
	}

	var loopErr error
	stopped := false
	lastSignature := ""
	lastProgressAt := cfg.Clock.Now()
	observeFailing := false
	// Free space is read on a fixed cadence while the phase runs, not only
	// as jobs finish: a client whose post-processing stalls finishes nothing
	// while its downloads go on filling the volume.
	diskEvery := cfg.diskCheckEvery
	if diskEvery <= 0 {
		diskEvery = diskCheckInterval
	}
	nextDiskCheck := cfg.Clock.Now().Add(diskEvery)
poll:
	for {
		var pending []*phaseJob
		for _, job := range jobs {
			if !job.terminal {
				pending = append(pending, job)
			}
		}
		if len(pending) == 0 {
			break
		}
		select {
		case loopErr = <-workerErr:
			break poll
		default:
		}
		if stopRequested(cfg.Stop) {
			stopped = true
			break
		}
		if ctx.Err() != nil {
			loopErr = ctx.Err()
			break
		}
		if now := cfg.Clock.Now(); !now.Before(nextDiskCheck) {
			nextDiskCheck = now.Add(diskEvery)
			if err := p.checkDisk(); err != nil {
				cfg.Log("%s: %v", phase.title(), err)
				loopErr = err
				break
			}
		}
		ids := make([]string, 0, len(pending))
		for _, job := range pending {
			ids = append(ids, job.jobID)
		}
		statuses, observeErr := client.Observe(ctx, ids)
		now := cfg.Clock.Now()
		if observeErr != nil {
			if !observeFailing {
				cfg.Log("%s: %s did not answer: %v", phase.title(), phase.Client, observeErr)
			}
			observeFailing = true
		} else {
			observeFailing = false
			for _, job := range pending {
				status, ok := statuses[job.jobID]
				if !ok {
					continue
				}
				job.last = status
				if job.startedAt.IsZero() && jobStarted(status) {
					job.startedAt = now
				}
				switch status.State {
				case clientadapter.JobStateActive:
					if job.activeAt.IsZero() {
						job.activeAt = now
					}
				case clientadapter.JobStateComplete:
					terminal(job, finishedJob{status: statusSucceeded, collect: true})
				case clientadapter.JobStateFailed:
					terminal(job, finishedJob{status: statusFailed, message: status.Status, collect: true})
				case clientadapter.JobStatePartial:
					terminal(job, finishedJob{status: statusPartial, message: status.Status, collect: true})
				}
			}
			p.samples.offer(sampleIDs(pending))
		}
		// A job's bound runs from when the job itself began to move, not from
		// submission or from the client calling it active: in a full queue
		// most of a job's wait is its turn, and SABnzbd calls every queued job
		// Downloading. A job that moved and then hangs still runs out its
		// bound; one that never moves is caught by the stall check below.
		for _, job := range pending {
			if job.terminal || job.startedAt.IsZero() || now.Sub(job.startedAt) < job.timeout {
				continue
			}
			detail := client.Detail(ctx, job.jobID)
			// What the job left in the intermediate folder is listed before
			// the client is asked to delete it.
			incomplete := listIncomplete(client, job.entry.ID, reportedIncompletePath(detail), cfg.Clock.Now())
			removeErr := client.Remove(ctx, job.jobID)
			message := fmt.Sprintf("no terminal state within %s of starting to download; last reported status %q, %d bytes downloaded", job.timeout, job.last.Status, job.last.DownloadedBytes)
			if removeErr != nil {
				message += "; removing it failed: " + removeErr.Error()
			}
			cfg.Log("%s: %s timed out", job.entry.ID, phase.Client)
			terminal(job, finishedJob{status: statusTimedOut, message: message, collect: true, detail: &detail, removed: removeErr == nil, incomplete: &incomplete})
		}
		if signature := progressSignature(jobs); signature != lastSignature {
			lastSignature = signature
			lastProgressAt = now
		} else if now.Sub(lastProgressAt) >= cfg.Timeout.Floor {
			named := stalledJobs(pending)
			message := fmt.Sprintf("phase stalled: no job finished and no bytes moved for %s (%s)", cfg.Timeout.Floor, named)
			cfg.Log("%s: %s", phase.title(), message)
			p.record.Error = message
			for _, job := range pending {
				if !job.terminal {
					// The client is asked for its report and to remove the
					// job, as for a timeout, so a stall keeps its evidence.
					terminal(job, finishedJob{status: statusHarnessError, message: message, collect: job.jobID != ""})
				}
			}
			break
		}
		select {
		case <-cfg.Clock.After(cfg.PollInterval):
		case loopErr = <-workerErr:
			break poll
		case <-ctx.Done():
		case <-stopChannel(cfg.Stop):
		}
	}
	close(work)
	<-workerDone
	if loopErr == nil {
		select {
		case loopErr = <-workerErr:
		default:
		}
	}
	p.samples.stop()
	stop := client.Stop(context.WithoutCancel(ctx))
	if stopped {
		p.record.Stopped = true
	}
	if loopErr != nil && p.record.Error == "" {
		p.record.Error = loopErr.Error()
	}
	if closeErr := p.close(ctx, stop); closeErr != nil && loopErr == nil {
		loopErr = closeErr
	}
	if loopErr != nil {
		return loopErr
	}
	if stopped {
		return errStopped
	}
	return nil
}

func stopChannel(stop <-chan struct{}) <-chan struct{} {
	if stop == nil {
		return nil
	}
	return stop
}

// timeoutClockJobStarted marks an outcome whose timeout ran from the job's
// own start.
const timeoutClockJobStarted = "job_started"

// jobStarted reports a job the client shows moving itself: the adapter's
// judgement, or its own bytes above zero.
func jobStarted(status clientadapter.JobStatus) bool {
	return status.Started || status.DownloadedBytes > 0
}

// progressSignature changes whenever a job moves: a state, a status word or
// a byte count changes, or a job finishes.
func progressSignature(jobs []*phaseJob) string {
	var builder strings.Builder
	for _, job := range jobs {
		if job.terminal {
			builder.WriteString("T;")
			continue
		}
		fmt.Fprintf(&builder, "%s:%s:%d;", job.last.State, job.last.Status, job.last.DownloadedBytes)
	}
	return builder.String()
}

// stalledJobs names the jobs a stall is about: those started, or the next
// queued when none is. A client's "active" is not used: SABnzbd reports every
// queued job as Downloading.
func stalledJobs(pending []*phaseJob) string {
	var active []string
	for _, job := range pending {
		if !job.terminal && !job.startedAt.IsZero() {
			active = append(active, fmt.Sprintf("%s job %s %q", job.entry.ID, job.jobID, job.last.Status))
		}
	}
	if len(active) > 0 {
		return "started: " + strings.Join(active, ", ")
	}
	return fmt.Sprintf("none started; next %s job %s %q", pending[0].entry.ID, pending[0].jobID, pending[0].last.Status)
}

// finish records one terminal job. For a job the client ran it reads the
// client's report, hashes what the client delivered, has the client remove
// the job with its files and deletes what is left, all while the client goes
// on with the rest of the queue.
func (p *phaseRun) finish(ctx context.Context, item finishedJob) error {
	job := item.job
	cfg := p.cfg
	outcome := ClientOutcome{
		Client:          p.phase.Client,
		Status:          item.status,
		Message:         item.message,
		JobID:           job.jobID,
		Connections:     cfg.Provider.Connections,
		Phase:           p.phase.Number,
		BytesDownloaded: -1,
		// Every row says which Weaver setting the run was under.
		WeaverUnwantedExtensions: cfg.WeaverExtensions.orDefault(),
		TimeoutClock:             timeoutClockJobStarted,
	}
	if p.client != nil {
		outcome.ClientVersion = p.clientVersion()
	}
	if !job.submittedAt.IsZero() {
		outcome.SubmittedAt = job.submittedAt.UTC()
		outcome.TerminalAt = job.terminalAt.UTC()
		outcome.SubmissionToTerminalNanoseconds = job.terminalAt.Sub(job.submittedAt).Nanoseconds()
	}
	if !job.activeAt.IsZero() {
		active := job.activeAt.UTC()
		outcome.ActiveAt = &active
		outcome.ActiveToTerminalNanoseconds = job.terminalAt.Sub(job.activeAt).Nanoseconds()
	}
	if !job.startedAt.IsZero() {
		started := job.startedAt.UTC()
		outcome.StartedAt = &started
		outcome.StartedToTerminalNanoseconds = job.terminalAt.Sub(job.startedAt).Nanoseconds()
	}
	var files []OutputFile
	var hashErr string
	var notes []string
	if item.collect {
		var detail clientadapter.JobDetail
		if item.detail != nil {
			detail = *item.detail
		} else {
			detail = p.client.Detail(ctx, job.jobID)
		}
		outcome.Detail = ExtractClientDetail(detail)
		if err := p.saveDetail(job.entry.ID, detail); err != nil {
			return err
		}
		evidence := &evidenceWriter{dir: pendingDir(p.pendingRoot, job.entry.ID, p.phase.Client), scrub: p.scrub}
		p.captureBeforeRemove(evidence, item, detail)
		outputDir, note := p.locateOutput(outcome.Detail.OutputPath, job.entry.ID)
		if note != "" {
			notes = append(notes, note)
		}
		if outputDir != "" {
			hashed, err := HashOutputs(benchmark.Client(p.phase.Client), outputDir)
			if err != nil {
				hashErr = err.Error()
			}
			files = hashed
		}
		evidence.writeJSON(DeliveredFilesName, deliveredFiles{OutputFolder: relativeOutput(p.client.OutputDir(), outputDir), Files: nonNil(files), Note: deliveredNote})
		if !item.removed {
			if err := p.client.Remove(ctx, job.jobID); err != nil {
				notes = append(notes, "removing the job from the client failed: "+err.Error())
			}
		}
		if !cfg.KeepOutputs {
			if err := p.deleteJobFiles(outputDir, job.entry.ID); err != nil {
				return fmt.Errorf("delete %s files for %s: %w", p.phase.Client, job.entry.ID, err)
			}
		}
		// The container lane runs its clients under TZ=UTC; native clients
		// log in the host's zone.
		zone := time.Local
		if cfg.Target == benchmark.DockerLinux {
			zone = time.UTC
		}
		slice := writeLogSlice(evidence, p.suiteDir, p.phase.Client, job.entry.ID, job.jobID, sliceStart(job.startedAt, cfg.PollInterval), zone)
		writePostProcess(evidence, p.phase.Client, detail, slice)
		evidence.finishErrors()
		summary := evidence.summary
		outcome.Evidence = &summary
	}
	if hashErr != "" {
		notes = append(notes, "output hashing: "+hashErr)
	}
	if fellShort(outcome.Status) {
		outcome.Failure = recordFailure(outcome.Detail, item.collect, item.clientMessage, item.message, notes, p.scrub)
	}
	for _, note := range notes {
		if outcome.Message != "" {
			outcome.Message += "; "
		}
		outcome.Message += note
	}
	outcome.Outputs = Summarize(files)
	if outcome.Detail.DownloadedBytes != nil {
		outcome.BytesDownloaded = *outcome.Detail.DownloadedBytes
	}
	if active := outcome.Detail.ClientActiveNanoseconds(); active > 0 {
		outcome.ClientActiveNanoseconds = active
		if outcome.BytesDownloaded >= 0 {
			outcome.AverageBytesPerSecond = float64(outcome.BytesDownloaded) / (float64(active) / 1e9)
		}
	}
	line := OutcomeLine{
		SchemaVersion: 1,
		ID:            job.entry.ID,
		Client:        p.phase.Client,
		Phase:         p.phase.Number,
		Half:          p.phase.Half,
		Position:      job.entry.Position,
		Outcome:       outcome,
		Files:         files,
		HashError:     hashErr,
		RecordedAt:    cfg.Clock.Now().UTC(),
	}
	if p.phase.Rerun > 0 {
		// A rerun row goes to its own file and never into the run's
		// outcomes, so no original is replaced and nothing is joined.
		line.Rerun = p.phase.Rerun
		line.Profile = rerunEntryProfile(p.phase.Rerun, job.entry.ID)
		if err := AppendRerunOutcome(cfg.OutDir, line); err != nil {
			return err
		}
	} else if err := p.store.record(cfg, line); err != nil {
		return err
	}
	cfg.Log("%s: %s %s", job.entry.ID, p.phase.Client, describeOutcome(outcome))
	p.mu.Lock()
	p.done = append(p.done, doneJob{entry: job.entry, excerpt: excerptJob{entryID: job.entry.ID, jobID: job.jobID, submittedAt: job.submittedAt, activeAt: job.activeAt, terminalAt: job.terminalAt}})
	p.record.Recorded++
	if outcome.Status != statusHarnessError && !job.submittedAt.IsZero() {
		p.record.DeliveredBytes += outcome.Outputs.Bytes
		if outcome.BytesDownloaded > 0 {
			p.record.DownloadedBytes += outcome.BytesDownloaded
		}
		if job.terminalAt.After(p.record.LastTerminalAt) {
			p.record.LastTerminalAt = job.terminalAt.UTC()
		}
	}
	p.mu.Unlock()
	if cfg.jobDone != nil {
		cfg.jobDone(p.phase.Client, job.entry.ID)
	}
	if item.collect {
		return p.checkDisk()
	}
	return nil
}

func describeOutcome(outcome ClientOutcome) string {
	text := fmt.Sprintf("%s, %d files (%d usable)", outcome.Status, outcome.Outputs.Files, outcome.Outputs.UsableFiles)
	if outcome.Message != "" {
		text += ": " + outcome.Message
	}
	return text
}

// checkDisk stops the phase when the downloads volume runs low, rather than
// letting a client fill it.
func (p *phaseRun) checkDisk() error {
	if p.cfg.DiskFloor <= 0 {
		return nil
	}
	free, err := p.cfg.FreeSpace(p.cfg.WorkDir)
	if err != nil {
		return fmt.Errorf("read free space on %s: %w", p.cfg.WorkDir, err)
	}
	if free < uint64(p.cfg.DiskFloor) {
		return fmt.Errorf("%w: %.1f GiB free on %s, floor %.1f GiB; free space and resume with the same --out", ErrDiskFloor, float64(free)/(1<<30), p.cfg.WorkDir, float64(p.cfg.DiskFloor)/(1<<30))
	}
	return nil
}

// locateOutput is the host folder holding the job's delivered files: the
// one the client reported when it lies inside the completion directory, or
// else the folder named for the submission. A note says when the client's
// own answer was not used.
func (p *phaseRun) locateOutput(clientPath, stem string) (string, string) {
	root := p.client.OutputDir()
	if clientPath != "" {
		if host, ok := p.client.HostPath(clientPath); ok && strictlyWithin(root, host) {
			return host, ""
		}
	}
	fallback := filepath.Join(root, stem)
	if _, err := os.Stat(fallback); err == nil {
		if clientPath == "" {
			return fallback, ""
		}
		return fallback, fmt.Sprintf("client reported output folder %q outside its completion directory; used %s", clientPath, stem)
	}
	if clientPath != "" {
		return "", fmt.Sprintf("client reported output folder %q outside its completion directory, and none is named %s", clientPath, stem)
	}
	return "", ""
}

// deleteJobFiles deletes the job's output folder and the intermediate folder
// named for it, if the client's removal left either. Nothing outside the
// client's download directories is touched, nor those directories themselves.
func (p *phaseRun) deleteJobFiles(outputDir, stem string) error {
	targets := []string{filepath.Join(p.client.OutputDir(), stem)}
	if outputDir != "" {
		targets = append(targets, outputDir)
	}
	if incomplete := p.client.IncompleteDir(); incomplete != "" {
		targets = append(targets, filepath.Join(incomplete, stem))
	}
	for _, target := range targets {
		if !strictlyWithin(p.client.OutputDir(), target) && !strictlyWithin(p.client.IncompleteDir(), target) {
			continue
		}
		if err := os.RemoveAll(target); err != nil {
			return err
		}
	}
	return nil
}

// strictlyWithin reports whether path lies inside root and is not root.
func strictlyWithin(root, path string) bool {
	if root == "" || path == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

// saveDetail keeps the client's report on the job, password redacted, until
// the entry's profile takes it.
func (p *phaseRun) saveDetail(id string, detail clientadapter.JobDetail) error {
	dir := pendingDir(p.pendingRoot, id, p.phase.Client)
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	contents, err := json.MarshalIndent(detail, "", "  ")
	if err != nil {
		return err
	}
	contents = p.scrub.apply(append(contents, '\n'))
	return os.WriteFile(filepath.Join(dir, clientadapter.JobDetailFileName), contents, 0o644)
}

// clientVersion is the version the phase's client reports. A Weaver built
// from source reports its tree's version, which may be a release's, so its
// rows carry the source label instead: "0.16.17+source.3db3c0507abc".
func (p *phaseRun) clientVersion() string {
	version := p.client.Version()
	if p.phase.Client == ClientWeaver && p.cfg.WeaverSource != nil {
		return p.cfg.WeaverSource.Label(version)
	}
	return version
}

// close finishes the phase: the client's resources go into the record, the
// client's log and configuration (downloads removed, password scrubbed) go
// once into the phase profile, and the record is appended.
func (p *phaseRun) close(ctx context.Context, stop ClientStop) error {
	cfg := p.cfg
	p.mu.Lock()
	record := p.record
	p.mu.Unlock()
	record.FinishedAt = cfg.Clock.Now().UTC()
	record.Complete = record.Recorded == record.Planned && record.Error == "" && !record.Stopped
	record.CPUNanoseconds = stop.CPUNanoseconds
	record.PeakRSSBytes = stop.PeakRSSBytes
	record.HostReceiveBytes = stop.HostReceiveBytes
	if p.client != nil {
		record.ClientVersion = p.clientVersion()
	}
	if stop.Error != "" {
		if record.Error != "" {
			record.Error += "; "
		}
		record.Error += "stopping the client: " + stop.Error
	}
	if !record.FirstSubmissionAt.IsZero() && record.LastTerminalAt.After(record.FirstSubmissionAt) {
		record.WallNanoseconds = record.LastTerminalAt.Sub(record.FirstSubmissionAt).Nanoseconds()
		seconds := float64(record.WallNanoseconds) / 1e9
		record.DeliveredBytesPerSecond = float64(record.DeliveredBytes) / seconds
		record.DownloadedBytesPerSecond = float64(record.DownloadedBytes) / seconds
	}
	if _, err := os.Stat(p.suiteDir); err == nil {
		if err := removePayload(p.suiteDir, filepath.Join(p.suiteDir, "downloads")); err != nil {
			return fmt.Errorf("delete phase %d downloads: %w", p.phase.Number, err)
		}
		if cfg.Provider.Password != "" {
			if err := benchmark.ScrubSecret(p.suiteDir, filepath.Join(p.suiteDir, "downloads"), cfg.Provider.Password); err != nil {
				return fmt.Errorf("scrub phase %d evidence: %w", p.phase.Number, err)
			}
		}
	}
	// Each job's own log lines go beside its report, then every entry both
	// clients have finished gets its results line and profile.
	p.mu.Lock()
	done := append([]doneJob(nil), p.done...)
	p.mu.Unlock()
	var excerpts []excerptJob
	for _, job := range done {
		if job.excerpt.jobID != "" {
			excerpts = append(excerpts, job.excerpt)
		}
	}
	if err := writeLogExcerpts(p.pendingRoot, p.phase.Client, p.suiteDir, p.scrub, excerpts); err != nil {
		return fmt.Errorf("%s log excerpts: %w", p.phase.title(), err)
	}
	if p.phase.Rerun > 0 {
		if err := p.writeRerunProfiles(done); err != nil {
			return err
		}
	} else {
		for _, job := range done {
			if err := p.store.joinIfReady(cfg, job.entry); err != nil {
				return err
			}
		}
	}
	profileRel, err := phaseProfilePath(cfg.OutDir, p.phase)
	if err != nil {
		return err
	}
	record.Profile = profileRel
	encoded, err := json.MarshalIndent(struct {
		Record PhaseRecord `json:"record"`
		Stop   ClientStop  `json:"stop"`
	}{record, stop}, "", "  ")
	if err != nil {
		return err
	}
	dirs := []ProfileDir{{Prefix: "client", Root: p.suiteDir, Skip: []string{"downloads"}}}
	files := []ProfileFile{{Path: "phase.json", Contents: append(encoded, '\n')}}
	if err := writeProfileScrubbed(filepath.Join(cfg.OutDir, filepath.FromSlash(profileRel)), dirs, files, newScrubber(cfg.Provider)); err != nil {
		return fmt.Errorf("%s profile: %w", p.phase.title(), err)
	}
	if !cfg.KeepOutputs {
		if err := os.RemoveAll(p.suiteDir); err != nil {
			return err
		}
	}
	if p.phase.Rerun > 0 {
		return appendJSONLine(filepath.Join(cfg.OutDir, RerunPhasesName), record)
	}
	return appendJSONLine(filepath.Join(cfg.OutDir, PhasesName), record)
}

// phaseProfilePath names a phase's profile.
func phaseProfilePath(outDir string, phase Phase) (string, error) {
	return freeProfilePath(outDir, phase.label())
}

// freeProfilePath is profiles/<base>.tar.zst, or the next free numbered name
// when a rerun already left one.
func freeProfilePath(outDir, base string) (string, error) {
	for attempt := 1; ; attempt++ {
		name := base
		if attempt > 1 {
			name += "-" + strconv.Itoa(attempt)
		}
		rel := "profiles/" + name + ".tar.zst"
		if _, err := os.Stat(filepath.Join(outDir, filepath.FromSlash(rel))); os.IsNotExist(err) {
			return rel, nil
		} else if err != nil {
			return "", err
		}
	}
}

// sortedEntries orders entries by their place in the shuffle.
func sortedEntries(entries []plannedEntry) {
	sort.Slice(entries, func(i, j int) bool { return entries[i].Position < entries[j].Position })
}
