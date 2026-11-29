package nativeadapter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/scryer-media/usenet-bench/internal/benchmark"
	"github.com/scryer-media/usenet-bench/internal/clientadapter"
	"github.com/scryer-media/usenet-bench/internal/netcheck"
)

// Run executes a native product through its public control API. Sequential
// queue input intentionally starts one fresh native process per fixture so
// native lanes retain the cold-run lifecycle of the direct benchmark path.
// Queued and queue-drain input keep one native process alive for the whole
// suite and submit every job before any terminal wait, as the Docker lane does.
func Run(ctx context.Context, cfg Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	if cfg.QueueInput != nil {
		if cfg.QueueInput.SubmissionMode == benchmark.SubmissionModeSequential {
			return runSequentialQueue(ctx, cfg)
		}
		return runQueueDrain(ctx, cfg)
	}
	nativeRun, err := runSingle(ctx, cfg)
	if err != nil {
		return err
	}
	// AdapterResult carries no terminal status, so the single-fixture path
	// cannot record a did-not-finish job; only the queue paths can.
	if nativeRun.terminalStatus != "succeeded" {
		return fmt.Errorf("run native job %s: %s", cfg.RunID, nativeRun.terminalError)
	}
	if err := writeResult(cfg.ResultPath, nativeRun.result); err != nil {
		return err
	}
	return nil
}

type nativeRun struct {
	result              benchmark.AdapterResult
	jobID               string
	submissionStartedAt time.Time
	acceptedAt          time.Time
	terminal            clientadapter.TerminalObservation
	// terminalSource says what bounds the terminal observation: the polled
	// public API, or the completion instant the client logged itself.
	terminalSource string
	// terminalStatus is "succeeded" or "failed": a client that reported its
	// own failure is a recorded outcome, not a harness error. Everything that
	// stops the run before a terminal observation is still returned as an
	// error, because there is then nothing honest to record.
	terminalStatus string
	terminalError  string
}

// nativeSession is one running native client: its rendered configuration,
// software identity, process with its per-OS telemetry, and a ready public API.
// The single-fixture path and the queue drain both run through one, so process
// start, readiness, shutdown and resource accounting are the same for both.
type nativeSession struct {
	spec              productSpec
	identity          string
	toolchainIdentity string
	process           *nativeProcess
	api               *clientadapter.API
	// clientVersion is the version the client's own API reported, or the
	// declared one when the API states none.
	clientVersion string
}

// startSession renders the product, launches it, and waits for its public API.
// On error nothing is left running: a process that started is stopped and its
// accounting released before the error is returned.
func startSession(ctx context.Context, cfg Config) (*nativeSession, error) {
	spec, err := renderProduct(cfg)
	if err != nil {
		return nil, err
	}
	if err := writeProductFiles(cfg, spec); err != nil {
		return nil, err
	}
	identity, toolchainIdentity, err := nativeSoftwareIdentity(cfg, spec)
	if err != nil {
		return nil, err
	}
	process, err := startProcess(ctx, cfg, spec)
	if err != nil {
		return nil, err
	}
	session := &nativeSession{spec: spec, identity: identity, toolchainIdentity: toolchainIdentity, process: process}
	api, err := clientadapter.NewAPI(cfg.Client, cfg.APIEndpoint)
	if err == nil {
		startupCtx, cancelStartup := context.WithTimeout(ctx, cfg.StartupTimeout)
		actualVersion, readyErr := waitUntilReady(startupCtx, cfg.PollInterval, api, process)
		cancelStartup()
		if readyErr != nil {
			err = readyErr
		} else if err = reconcileAPIVersion(cfg.ClientVersion, actualVersion); err == nil {
			session.api = api
			session.clientVersion = recordedAPIVersion(cfg.ClientVersion, actualVersion)
		}
	}
	if err != nil {
		_ = process.stop()
		process.ensureStopped()
		return nil, err
	}
	return session, nil
}

// stop asks the client to shut down and waits for it, so the process's CPU
// accounting and log are complete.
func (session *nativeSession) stop() error { return session.process.stop() }

// close releases the process and its accounting; it force-stops a client that
// is still running. It is safe after stop.
func (session *nativeSession) close() { session.process.ensureStopped() }

// resourceMetrics reports the client's resources over the whole process
// lifetime. It is read after stop, once the process has exited.
func (session *nativeSession) resourceMetrics() benchmark.ResourceMetrics {
	peakRSSMeasurement, peakRSSHint := session.process.memoryMeasurement()
	return benchmark.ResourceMetrics{
		CPUTimeNanoseconds:   session.process.cpuMeasurement(),
		InstructionsRetired:  nativeInstructionMeasurement(),
		PeakRSSBytes:         peakRSSMeasurement,
		PeakRSSHighWaterHint: peakRSSHint,
		DeviceWriteBytes:     nativeDeviceWriteMeasurement(),
	}
}

func runSingle(ctx context.Context, cfg Config) (nativeRun, error) {
	session, err := startSession(ctx, cfg)
	if err != nil {
		return nativeRun{}, err
	}
	defer session.close()
	cfg.ClientVersion = session.clientVersion
	spec, identity, toolchainIdentity, api := session.spec, session.identity, session.toolchainIdentity, session.api

	var queueTiming clientadapter.QueueTiming
	var completion clientadapter.TerminalObservation
	terminalStatus, terminalError := "succeeded", ""
	queueTiming, err = api.QueueWithTiming(ctx, cfg.NZBPath, cfg.ArchivePassword)
	if err == nil {
		// A job that never reaches a terminal state is bounded here and
		// reported as the run's error: without a terminal observation
		// there is no timing to record. A job the client itself failed is
		// different -- it was observed -- so it becomes a recorded
		// did-not-finish instead of an adapter error.
		waitCtx, cancelWait := context.WithTimeout(ctx, cfg.JobTimeout)
		completion, err = api.WaitCompleteWithObservation(waitCtx, queueTiming.JobID, cfg.PollInterval, queueTiming.SubmissionStartedAt)
		var terminalFailure *clientadapter.TerminalFailureError
		switch {
		case errors.As(err, &terminalFailure):
			terminalStatus, terminalError, err = "failed", terminalFailure.Error(), nil
		case err != nil && ctx.Err() == nil && waitCtx.Err() != nil:
			terminalStatus, terminalError, err = "timed_out", fmt.Sprintf("client job %s did not reach a terminal state within %s of acceptance", queueTiming.JobID, cfg.JobTimeout), nil
		}
		cancelWait()
		if err == nil && cfg.CaptureJobDetail {
			// Read once the job is terminal and before the client stops;
			// the timing above is already fixed.
			detail := api.JobDetail(ctx, string(cfg.Client), queueTiming.JobID)
			err = clientadapter.WriteJobDetail(filepath.Join(cfg.ConfigDir, clientadapter.JobDetailFileName), detail)
		}
	}
	stopErr := session.stop()
	if err == nil && stopErr != nil {
		err = stopErr
	}
	if err != nil {
		return nativeRun{}, err
	}
	// The process has stopped, so its log is complete: narrow the polled
	// window to the completion the client logged itself. A log that cannot
	// do that leaves the polled observation in place and says why on stderr.
	terminalSource := terminalSourcePublicAPI
	if terminalStatus == "succeeded" {
		if reported, reportErr := clientReportedTerminal(cfg.Client, cfg.ConfigDir, completion, cfg.PollInterval); reportErr != nil {
			fmt.Fprintf(os.Stderr, "nativeadapter: keeping the polled terminal observation for %s: %v\n", cfg.RunID, reportErr)
		} else {
			completion, terminalSource = reported, terminalSourceClientLog
		}
	}
	result := benchmark.AdapterResult{
		SchemaVersion:            7,
		RunID:                    cfg.RunID,
		Client:                   cfg.Client,
		ArchiveToolchain:         cfg.ArchiveToolchain,
		ArchiveToolchainIdentity: toolchainIdentity,
		ExecutionTarget:          cfg.ExecutionTarget,
		Transport:                cfg.Transport,
		TLSValidation:            cfg.TLSValidation,
		TransportLabel:           cfg.TransportLabel,
		ServerLink:               cfg.ServerLink,
		ArticleProfile:           cfg.ArticleProfile,
		StorageProfile:           cfg.StorageProfile,
		QueuedAt:                 queueTiming.AcceptedAt,
		CompletionAt:             completion.ObservedAt,
		ClientIdentity:           identity,
		ClientVersion:            cfg.ClientVersion,
		RenderedConfigSHA256:     spec.ConfigSHA256,
		ResourceMetrics:          session.resourceMetrics(),
	}
	if err := result.ValidateFor(benchmark.Run{
		ID:               cfg.RunID,
		Client:           cfg.Client,
		ArchiveToolchain: cfg.ArchiveToolchain,
		ExecutionTarget:  cfg.ExecutionTarget,
		Transport:        cfg.Transport,
		TLSValidation:    cfg.TLSValidation,
		TransportLabel:   cfg.TransportLabel,
		ServerLink:       cfg.ServerLink,
		ArticleProfile:   cfg.ArticleProfile,
		StorageProfile:   cfg.StorageProfile,
	}); err != nil {
		return nativeRun{}, fmt.Errorf("validate adapter result: %w", err)
	}
	return nativeRun{
		result:              result,
		jobID:               queueTiming.JobID,
		submissionStartedAt: queueTiming.SubmissionStartedAt,
		acceptedAt:          queueTiming.AcceptedAt,
		terminal:            completion,
		terminalSource:      terminalSource,
		terminalStatus:      terminalStatus,
		terminalError:       terminalError,
	}, nil
}

func runSequentialQueue(ctx context.Context, cfg Config) error {
	input := cfg.QueueInput
	if input == nil {
		return fmt.Errorf("native sequential queue requires queue input")
	}
	jobs := make([]benchmark.QueueJobResult, 0, len(input.Jobs))
	var clientIdentity, clientVersion, renderedConfigSHA256, toolchainIdentity string
	var suiteMetrics benchmark.ResourceMetrics
	var queueStartedAt, queueCompletedAt time.Time
	for index, inputJob := range input.Jobs {
		jobCfg := cfg
		jobCfg.QueueInput = nil
		jobCfg.RunID = inputJob.RunID
		jobCfg.NZBPath = inputJob.NZBPath
		jobCfg.ArchivePassword = inputJob.ArchivePassword
		jobCfg.ConfigDir = filepath.Join(cfg.ConfigDir, fmt.Sprintf("job-%03d", index+1))
		jobCfg.ResultPath = filepath.Join(jobCfg.ConfigDir, "adapter-result.json")
		nativeRun, err := runSingle(ctx, jobCfg)
		if err != nil {
			return fmt.Errorf("run native sequential job %s: %w", inputJob.RunID, err)
		}
		clientIdentity, clientVersion, renderedConfigSHA256 = nativeRun.result.ClientIdentity, nativeRun.result.ClientVersion, nativeRun.result.RenderedConfigSHA256
		toolchainIdentity = nativeRun.result.ArchiveToolchainIdentity
		suiteMetrics = nativeRun.result.ResourceMetrics
		if queueStartedAt.IsZero() {
			queueStartedAt = nativeRun.submissionStartedAt
		}
		queueCompletedAt = nativeRun.terminal.ObservedAt
		job := benchmark.QueueJobResult{
			TimingClock:                     "monotonic",
			RunID:                           inputJob.RunID,
			JobID:                           nativeRun.jobID,
			SubmissionStartedAt:             nativeRun.submissionStartedAt,
			AcceptedAt:                      nativeRun.acceptedAt,
			QueuedAt:                        nativeRun.acceptedAt,
			CompletionAt:                    nativeRun.terminal.ObservedAt,
			FixtureWallClockNanoseconds:     nativeRun.terminal.ObservedAt.Sub(nativeRun.acceptedAt).Nanoseconds(),
			TerminalStatus:                  nativeRun.terminalStatus,
			TerminalError:                   nativeRun.terminalError,
			ProcessingTimingError:           "native public API does not expose active-processing transitions",
			ResourceMetrics:                 &nativeRun.result.ResourceMetrics,
			TerminalObservationLowerBound:   nativeRun.terminal.LowerBound,
			TerminalObservedAt:              nativeRun.terminal.ObservedAt,
			TerminalObservationUncertainty:  nativeRun.terminal.ObservedAt.Sub(nativeRun.terminal.LowerBound).Nanoseconds(),
			TerminalObservationSource:       nativeRun.terminalSource,
			SubmissionToTerminalNanoseconds: nativeRun.terminal.ObservedAt.Sub(nativeRun.submissionStartedAt).Nanoseconds(),
		}
		jobs = append(jobs, job)
	}
	result := benchmark.QueueAdapterResult{
		SchemaVersion:            7,
		SuiteID:                  input.SuiteID,
		SubmissionMode:           input.SubmissionMode,
		Client:                   cfg.Client,
		ArchiveToolchain:         cfg.ArchiveToolchain,
		ArchiveToolchainIdentity: toolchainIdentity,
		ExecutionTarget:          cfg.ExecutionTarget,
		Transport:                cfg.Transport,
		TLSValidation:            cfg.TLSValidation,
		TransportLabel:           cfg.TransportLabel,
		ServerLink:               cfg.ServerLink,
		ArticleProfile:           cfg.ArticleProfile,
		StorageProfile:           cfg.StorageProfile,
		QueueStartedAt:           queueStartedAt,
		QueueCompletedAt:         queueCompletedAt,
		QueueElapsedNanoseconds:  queueCompletedAt.Sub(queueStartedAt).Nanoseconds(),
		StatusPollIntervalNanos:  cfg.PollInterval.Nanoseconds(),
		Jobs:                     jobs,
		ClientIdentity:           clientIdentity,
		ClientVersion:            clientVersion,
		RenderedConfigSHA256:     renderedConfigSHA256,
		Connections:              cfg.Connections,
		ResourceMetrics:          suiteMetrics,
	}
	if err := validateNativeSequentialQueueResult(result); err != nil {
		return err
	}
	return writeQueueResult(cfg.ResultPath, result)
}

// runQueueDrain keeps one native client alive for the whole suite, submits
// every job back to back, and monitors all of them to a terminal state. The
// submission and monitoring are the Docker lane's own (clientadapter's
// SubmitAndDrain), so the two lanes time the same sequence; only the process
// and its telemetry are native. Resources are the client's over its whole
// process lifetime, which contains the drain, so they are suite-level only and
// no job carries metrics of its own, as on the Docker lane.
func runQueueDrain(ctx context.Context, cfg Config) error {
	input := cfg.QueueInput
	if input == nil {
		return fmt.Errorf("native queue drain requires queue input")
	}
	session, err := startSession(ctx, cfg)
	if err != nil {
		return err
	}
	defer session.close()
	if cfg.HoldPath != "" {
		return holdSession(ctx, cfg, session, os.Stdin)
	}
	jobs, err := session.api.SubmitAndDrain(ctx, cfg.PollInterval, cfg.JobTimeout, input.Jobs)
	stopErr := session.stop()
	if err == nil && stopErr != nil {
		err = stopErr
	}
	if err != nil {
		return fmt.Errorf("run native %s queue %s: %w", input.SubmissionMode, input.SuiteID, err)
	}
	cfg.ClientVersion = session.clientVersion
	result := nativeQueueDrainResult(cfg, session.identity, session.toolchainIdentity, session.spec.ConfigSHA256, jobs, session.resourceMetrics())
	if err := validateNativeQueueDrainResult(result, len(input.Jobs)); err != nil {
		return err
	}
	return writeQueueResult(cfg.ResultPath, result)
}

// nativeQueueDrainResult assembles the suite result. The suite window is taken
// over every job, because jobs finish out of submission order and a refused
// copy is recorded after the accepted ones.
func nativeQueueDrainResult(cfg Config, clientIdentity, toolchainIdentity, renderedConfigSHA256 string, jobs []benchmark.QueueJobResult, metrics benchmark.ResourceMetrics) benchmark.QueueAdapterResult {
	queueStartedAt, queueCompletedAt := clientadapter.QueueSuiteBounds(jobs)
	return benchmark.QueueAdapterResult{
		SchemaVersion:            7,
		SuiteID:                  cfg.QueueInput.SuiteID,
		SubmissionMode:           cfg.QueueInput.SubmissionMode,
		Client:                   cfg.Client,
		ArchiveToolchain:         cfg.ArchiveToolchain,
		ArchiveToolchainIdentity: toolchainIdentity,
		ExecutionTarget:          cfg.ExecutionTarget,
		Transport:                cfg.Transport,
		TLSValidation:            cfg.TLSValidation,
		TransportLabel:           cfg.TransportLabel,
		ServerLink:               cfg.ServerLink,
		ArticleProfile:           cfg.ArticleProfile,
		StorageProfile:           cfg.StorageProfile,
		QueueStartedAt:           queueStartedAt,
		QueueCompletedAt:         queueCompletedAt,
		QueueElapsedNanoseconds:  queueCompletedAt.Sub(queueStartedAt).Nanoseconds(),
		StatusPollIntervalNanos:  cfg.PollInterval.Nanoseconds(),
		Jobs:                     jobs,
		ClientIdentity:           clientIdentity,
		ClientVersion:            cfg.ClientVersion,
		RenderedConfigSHA256:     renderedConfigSHA256,
		Connections:              cfg.Connections,
		ResourceMetrics:          metrics,
	}
}

// validateNativeQueueDrainResult refuses a drain result the controller would
// refuse, before it is written: every planned job present once, inside the
// suite window, with a terminal status and, when not finished, a reason.
func validateNativeQueueDrainResult(result benchmark.QueueAdapterResult, plannedJobs int) error {
	if result.SubmissionMode != benchmark.SubmissionModeQueueDrain && result.SubmissionMode != benchmark.SubmissionModeQueued {
		return fmt.Errorf("native queue drain result has submission mode %q", result.SubmissionMode)
	}
	if len(result.Jobs) != plannedJobs {
		return fmt.Errorf("native queue drain result reports %d jobs, expected %d", len(result.Jobs), plannedJobs)
	}
	if result.QueueStartedAt.IsZero() || result.QueueCompletedAt.IsZero() || result.QueueCompletedAt.Before(result.QueueStartedAt) {
		return fmt.Errorf("native queue drain result has invalid suite timing")
	}
	if err := result.ResourceMetrics.Validate(); err != nil {
		return fmt.Errorf("validate native queue resource metrics: %w", err)
	}
	seen := make(map[string]bool, len(result.Jobs))
	for _, job := range result.Jobs {
		if seen[job.RunID] {
			return fmt.Errorf("native queue drain result repeats run %s", job.RunID)
		}
		seen[job.RunID] = true
		if job.QueuedAt.Before(result.QueueStartedAt) || job.SubmissionStartedAt.Before(result.QueueStartedAt) || job.CompletionAt.After(result.QueueCompletedAt) {
			return fmt.Errorf("native queue drain job %s lies outside the suite window", job.RunID)
		}
		if job.ResourceMetrics != nil {
			return fmt.Errorf("native queue drain job %s carries fixture resource metrics; a drain reports suite-level metrics only", job.RunID)
		}
		if job.TerminalStatus != "succeeded" && job.TerminalStatus != "failed" && job.TerminalStatus != "timed_out" {
			return fmt.Errorf("native queue drain job %s has invalid terminal status %q", job.RunID, job.TerminalStatus)
		}
		if job.TerminalStatus != "succeeded" && strings.TrimSpace(job.TerminalError) == "" {
			return fmt.Errorf("native queue drain job %s omits the reason the client did not finish", job.RunID)
		}
	}
	return nil
}

func reconcileAPIVersion(declared, actual string) error {
	declared, actual = strings.TrimSpace(declared), strings.TrimSpace(actual)
	if actual != "" && declared != actual {
		return fmt.Errorf("NATIVE_CLIENT_VERSION %q does not match client API version %q", declared, actual)
	}
	return nil
}

func validateNativeSequentialQueueResult(result benchmark.QueueAdapterResult) error {
	if result.SubmissionMode != benchmark.SubmissionModeSequential || len(result.Jobs) != 1 {
		return fmt.Errorf("native sequential result must contain exactly one sequential job")
	}
	if result.QueueStartedAt.IsZero() || result.QueueCompletedAt.IsZero() || result.QueueCompletedAt.Before(result.QueueStartedAt) {
		return fmt.Errorf("native sequential result has invalid suite timing")
	}
	if err := result.ResourceMetrics.Validate(); err != nil {
		return fmt.Errorf("validate native queue resource metrics: %w", err)
	}
	job := result.Jobs[0]
	if job.SubmissionStartedAt.IsZero() || job.AcceptedAt.IsZero() || !job.AcceptedAt.Equal(job.QueuedAt) || job.AcceptedAt.Before(job.SubmissionStartedAt) || !result.QueueStartedAt.Equal(job.SubmissionStartedAt) || job.TerminalObservationLowerBound.IsZero() || job.TerminalObservedAt.IsZero() || !job.TerminalObservedAt.Equal(job.CompletionAt) || job.TerminalObservationLowerBound.Before(job.SubmissionStartedAt) || job.CompletionAt.Before(job.TerminalObservationLowerBound) {
		return fmt.Errorf("native sequential result has invalid public API timing")
	}
	if job.TimingClock != "monotonic" && (job.FixtureWallClockNanoseconds != job.CompletionAt.Sub(job.QueuedAt).Nanoseconds() || job.SubmissionToTerminalNanoseconds != job.TerminalObservedAt.Sub(job.SubmissionStartedAt).Nanoseconds() || job.TerminalObservationUncertainty != job.TerminalObservedAt.Sub(job.TerminalObservationLowerBound).Nanoseconds()) {
		return fmt.Errorf("native sequential result has inconsistent timing durations")
	}
	if job.SubmissionToTerminalNanoseconds <= 0 || (job.TerminalStatus == "succeeded" && !benchmark.ObservationUncertaintyAcceptable(job.TerminalObservationUncertainty, job.SubmissionToTerminalNanoseconds)) {
		return fmt.Errorf("native sequential result has terminal observation uncertainty above %s", benchmark.ObservationUncertaintyRule)
	}
	if job.ResourceMetrics == nil {
		return fmt.Errorf("native sequential result lacks fixture resource metrics")
	}
	if err := job.ResourceMetrics.Validate(); err != nil {
		return fmt.Errorf("validate native fixture resource metrics: %w", err)
	}
	if job.TerminalStatus != "succeeded" && job.TerminalStatus != "failed" && job.TerminalStatus != "timed_out" {
		return fmt.Errorf("native sequential result has invalid terminal status %q", job.TerminalStatus)
	}
	if job.TerminalStatus != "succeeded" && strings.TrimSpace(job.TerminalError) == "" {
		return fmt.Errorf("native sequential result omits the reason the client did not finish")
	}
	return nil
}

func recordedAPIVersion(declared, actual string) string {
	if actual = strings.TrimSpace(actual); actual != "" {
		return actual
	}
	return strings.TrimSpace(declared)
}

type nativeProcess struct {
	command *exec.Cmd
	done    chan struct{}
	err     error
	cpu     cpuAccountant
	memory  memoryAccountant
}

// cpuAccountant charges the client's CPU to the run. Which processes it can
// see and how it counts them is the platform's: the exited process's own
// user and system time where wait folds in what the kernel charged
// (cpu_other.go), a job object summing exact cycle counts over the whole tree
// on Windows (cpu_windows.go). Whatever it cannot vouch for is unavailable
// with a reason, never a number.
type cpuAccountant interface {
	attach(*os.Process) error
	measurement(*os.ProcessState) benchmark.CounterMeasurement
	close()
}

type unavailableCPUAccount struct{ reason string }

func (unavailableCPUAccount) attach(*os.Process) error { return nil }

func (account unavailableCPUAccount) measurement(*os.ProcessState) benchmark.CounterMeasurement {
	return benchmark.UnavailableMeasurement("client_process", "native-cpu-accounting", runtime.GOOS, account.reason)
}

func (unavailableCPUAccount) close() {}

// memoryAccountant records the resident memory of the client and everything
// it starts, as a peak rather than a total: memory is occupied, not spent, so
// the interesting figure is the most the tree held at once. It returns the
// sampled tree figure and, second, whatever exact high-water mark the
// platform keeps for free -- a hint whose meaning differs per platform and
// which is never a substitute for the sampled one.
type memoryAccountant interface {
	measurement(*os.ProcessState) (benchmark.CounterMeasurement, benchmark.CounterMeasurement)
	close()
}

type unavailableMemoryAccount struct{ reason string }

func (account unavailableMemoryAccount) measurement(*os.ProcessState) (benchmark.CounterMeasurement, benchmark.CounterMeasurement) {
	return benchmark.UnavailableMeasurement("client_process_tree", "native-memory-accounting", runtime.GOOS, account.reason),
		benchmark.UnavailableMeasurement("client_process", "native-memory-high-water", runtime.GOOS, account.reason)
}

func (unavailableMemoryAccount) close() {}

// checkAPIPortFree refuses to launch a client onto a port something else is
// already listening on. The product does not necessarily refuse: SABnzbd
// relocates to the next free port and rewrites its own ini, after which this
// adapter polls the original port and reads whatever stranger answers there --
// waiting on someone else's HTTP until the job timeout, or worse, mistaking
// their responses for the client's. Nothing downstream can detect that, so it
// has to be refused here, immediately before the launch that would cause it.
func checkAPIPortFree(endpoint string) error {
	host, port, err := nativeAPIAddress(endpoint)
	if err != nil {
		return err
	}
	if err := netcheck.Available(net.JoinHostPort(host, strconv.Itoa(port))); err != nil {
		return fmt.Errorf("the client API address is not this run's to use: %w", err)
	}
	return nil
}

func startProcess(ctx context.Context, cfg Config, spec productSpec) (*nativeProcess, error) {
	if err := checkAPIPortFree(cfg.APIEndpoint); err != nil {
		return nil, err
	}
	logPath := filepath.Join(cfg.ConfigDir, "native-client.log")
	logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return nil, fmt.Errorf("create native client log: %w", err)
	}
	command := exec.CommandContext(ctx, spec.Command[0], spec.Command[1:]...)
	if cfg.WorkingDir != "" {
		command.Dir = cfg.WorkingDir
	}
	command.Stdout = logFile
	command.Stderr = logFile
	command.Env = effectiveNativeEnvironment(spec)
	configureNativeProcess(command)
	account := newCPUAccountant()
	if err := command.Start(); err != nil {
		account.close()
		_ = logFile.Close()
		return nil, fmt.Errorf("start native %s process: %w", cfg.Client, err)
	}
	process := &nativeProcess{command: command, done: make(chan struct{}), cpu: account}
	if err := process.cpu.attach(command.Process); err != nil {
		process.cpu.close()
		process.cpu = unavailableCPUAccount{reason: "native CPU accounting could not attach to the client: " + err.Error()}
	}
	// Memory sampling starts only once the tree's membership mechanism is in
	// place, because on Windows that mechanism is what enumerates the tree.
	process.memory = newMemoryAccountant(process.cpu, command.Process)
	if err := resumeAccountedProcess(command.Process); err != nil {
		_ = command.Process.Kill()
		_ = command.Wait()
		process.memory.close()
		process.cpu.close()
		_ = logFile.Close()
		return nil, err
	}
	go func() {
		process.err = command.Wait()
		_ = logFile.Close()
		close(process.done)
	}()
	return process, nil
}

func (process *nativeProcess) wait(ctx context.Context) error {
	select {
	case <-process.done:
		return process.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (process *nativeProcess) exited() bool {
	select {
	case <-process.done:
		return true
	default:
		return false
	}
}

func (process *nativeProcess) stop() error {
	if process.exited() {
		return nil
	}
	if err := interruptNativeProcessTree(process.command.Process); err != nil && !process.exited() {
		return fmt.Errorf("request native process-tree shutdown: %w", err)
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := process.wait(stopCtx); err == nil || process.exited() {
		return nil
	}
	if err := killNativeProcessTree(process.command.Process); err != nil && !process.exited() {
		return fmt.Errorf("force-stop native process tree: %w", err)
	}
	_ = process.wait(stopCtx)
	return nil
}

func (process *nativeProcess) ensureStopped() {
	if process == nil {
		return
	}
	defer process.cpu.close()
	if process.memory != nil {
		defer process.memory.close()
	}
	if process.exited() {
		return
	}
	_ = killNativeProcessTree(process.command.Process)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = process.wait(ctx)
}

func (process *nativeProcess) cpuMeasurement() benchmark.CounterMeasurement {
	if process == nil || process.command.ProcessState == nil {
		return benchmark.UnavailableMeasurement("client_process", "native-cpu-accounting", runtime.GOOS, "native client process did not exit before CPU accounting")
	}
	return process.cpu.measurement(process.command.ProcessState)
}

// memoryMeasurement returns the sampled process-tree peak and the platform's
// high-water hint. Unlike CPU time, the sampled figure is collected while the
// client runs, so it survives a client that never exited cleanly; only the
// hint depends on the wait status.
func (process *nativeProcess) memoryMeasurement() (benchmark.CounterMeasurement, benchmark.CounterMeasurement) {
	if process == nil || process.memory == nil {
		reason := "native memory accounting was not started"
		return benchmark.UnavailableMeasurement("client_process_tree", "native-memory-accounting", runtime.GOOS, reason),
			benchmark.UnavailableMeasurement("client_process", "native-memory-high-water", runtime.GOOS, reason)
	}
	return process.memory.measurement(process.command.ProcessState)
}

// nativeDeviceWriteMeasurement states why the native lanes carry no
// bytes-written column. The Docker lane's figure is the client's cgroup, which
// charges the client and every helper it starts and nothing else on the host.
// Neither native host offers that: macOS has no per-process-tree block-io
// accounting at all, and Windows' IO_COUNTERS are per process and per handle
// rather than per device, so a sum over a job object counts writes to pipes
// and to the console alongside writes to the disk. A host-wide counter would
// be a different quantity again -- every other tenant of the machine included
// -- so it is recorded unavailable rather than filled with something that
// would not compare with the Docker lane's.
func nativeDeviceWriteMeasurement() benchmark.CounterMeasurement {
	return benchmark.UnavailableMeasurement(
		"client_process_tree",
		"native-device-writes",
		runtime.GOOS,
		"bytes written to device are not collected on the native lanes: neither host exposes per-process-tree block-io accounting comparable with the container cgroup counter",
	)
}

func nativeInstructionMeasurement() benchmark.CounterMeasurement {
	return benchmark.UnavailableMeasurement(
		"client_process",
		"native-instructions",
		runtime.GOOS,
		"retired-instruction collection is not yet available for the native macOS/Windows launcher",
	)
}

func waitUntilReady(ctx context.Context, interval time.Duration, api *clientadapter.API, process *nativeProcess) (string, error) {
	var lastErr error
	for {
		if process != nil && process.exited() {
			return "", fmt.Errorf("native client exited before API readiness: %w", process.err)
		}
		version, err := api.WaitReady(ctx)
		if err == nil {
			return version, nil
		}
		lastErr = err
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return "", fmt.Errorf("%w (last readiness error: %v)", ctx.Err(), lastErr)
		case <-process.done:
			return "", fmt.Errorf("native client exited before API readiness: %w", process.err)
		case <-timer.C:
		}
	}
}

func writeProductFiles(cfg Config, spec productSpec) error {
	directories := []string{cfg.ConfigDir, cfg.OutputDir, filepath.Join(cfg.ConfigDir, "incomplete")}
	if cfg.Client == benchmark.NZBGet {
		for _, name := range []string{"nzb", "queue", "tmp", "scripts"} {
			directories = append(directories, filepath.Join(cfg.ConfigDir, name))
		}
	}
	for _, directory := range directories {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			return fmt.Errorf("create native run directory: %w", err)
		}
	}
	if err := writeNewFile(filepath.Join(cfg.ConfigDir, spec.ConfigName), spec.Content); err != nil {
		return fmt.Errorf("write %s config: %w", cfg.Client, err)
	}
	if err := writeNewFile(filepath.Join(cfg.ConfigDir, "rendered-config.txt"), spec.Rendered); err != nil {
		return fmt.Errorf("write rendered native configuration: %w", err)
	}
	return nil
}

func writeResult(path string, result benchmark.AdapterResult) error {
	contents, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return fmt.Errorf("encode adapter result: %w", err)
	}
	contents = append(contents, '\n')
	if err := writeNewFile(path, contents); err != nil {
		return fmt.Errorf("write adapter result: %w", err)
	}
	return nil
}

func writeQueueResult(path string, result benchmark.QueueAdapterResult) error {
	contents, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return fmt.Errorf("encode native queue adapter result: %w", err)
	}
	contents = append(contents, '\n')
	if err := writeNewFile(path, contents); err != nil {
		return fmt.Errorf("write native queue adapter result: %w", err)
	}
	return nil
}

func writeNewFile(path string, contents []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := file.Write(contents); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}

func commandIdentity(command string) (string, error) {
	resolved, err := exec.LookPath(command)
	if err != nil {
		return "", fmt.Errorf("resolve native client executable %q: %w", command, err)
	}
	contents, err := os.ReadFile(resolved)
	if err != nil {
		return "", fmt.Errorf("read native client executable %s: %w", resolved, err)
	}
	digest := sha256.Sum256(contents)
	return "sha256:" + hex.EncodeToString(digest[:]), nil
}

// holdSession hands the ready native client to the caller (see
// benchmark.HoldPathEnv), waits until release closes, then stops the client
// and records its resources over its whole process lifetime. A native client
// reports host paths, so there is no path map.
func holdSession(ctx context.Context, cfg Config, session *nativeSession, release io.Reader) error {
	heldFrom := time.Now().UTC()
	info := benchmark.HoldInfo{
		SchemaVersion:  1,
		Client:         cfg.Client,
		Endpoint:       cfg.APIEndpoint,
		ClientVersion:  session.clientVersion,
		ClientIdentity: session.identity,
	}
	if err := benchmark.WriteHoldFile(cfg.HoldPath, info); err != nil {
		return fmt.Errorf("write hold info: %w", err)
	}
	benchmark.WaitForRelease(ctx, release)
	if err := session.stop(); err != nil {
		return fmt.Errorf("stop held native %s: %w", cfg.Client, err)
	}
	return benchmark.WriteHoldFile(cfg.ResultPath, benchmark.HoldResult{
		SchemaVersion:        1,
		Client:               cfg.Client,
		ClientVersion:        session.clientVersion,
		ClientIdentity:       session.identity,
		RenderedConfigSHA256: session.spec.ConfigSHA256,
		Connections:          cfg.Connections,
		HeldFrom:             heldFrom,
		HeldUntil:            time.Now().UTC(),
		ResourceMetrics:      session.resourceMetrics(),
	})
}
