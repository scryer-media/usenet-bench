package benchmark

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// SingleJobConfig runs one NZB through one client adapter, the way the
// sequential lane runs one fixture: a fresh client, the provider's own
// connection count, one submission, one terminal state. It exists for
// workloads that are not generated fixtures -- real posts whose payload the
// harness cannot know beforehand -- so nothing here checks the output against
// a fixture manifest. The caller owns what the output means.
type SingleJobConfig struct {
	Catalog  AdapterCatalog
	Target   ExecutionTarget
	Client   Client
	Provider ProviderEnv
	// SuiteDir is created by the run and must not exist. It holds the queue
	// input, the adapter's result and log, the client's configuration and the
	// downloads directory.
	SuiteDir string
	SuiteID  string
	NZBPath  string
	// JobTimeout bounds the job's time from acceptance to a terminal state. A
	// job that outlives it is a recorded did-not-finish, not a harness error.
	JobTimeout time.Duration
	// AdapterSlack is added to JobTimeout for the adapter process as a whole:
	// client start-up, readiness and shutdown.
	AdapterSlack time.Duration
	// CaptureJobDetail asks the adapter to save what the client's public API
	// says about the finished job (history row, job events) beside its config.
	CaptureJobDetail bool
}

// SingleJobOutcome is what one client run produced.
type SingleJobOutcome struct {
	Run            Run                 `json:"run"`
	AdapterResult  *QueueAdapterResult `json:"adapter_result,omitempty"`
	Job            *QueueJobResult     `json:"job,omitempty"`
	HostNICReceive *NICReceiveDelta    `json:"host_nic_receive,omitempty"`
	OutputDir      string              `json:"-"`
	DownloadsDir   string              `json:"-"`
	ConfigDir      string              `json:"-"`
	// HarnessError is set when the run never reached a client outcome: the
	// adapter could not start the client, crashed, or wrote no valid result.
	HarnessError string `json:"harness_error,omitempty"`
}

// singleJobArticleProfile is a label only. Real posts come at whatever size
// their poster chose; the adapters echo the profile back and use it for
// nothing else.
const singleJobArticleProfile = Article700K

// SingleJobRun builds the run an adapter is told about. A TLS provider is a
// real one, validated against public roots on the external link; a plaintext
// provider is accepted only on a loopback address, which is the local test
// server and never a real provider.
func SingleJobRun(cfg SingleJobConfig) (Run, error) {
	article, err := ResolveArticleProfile(singleJobArticleProfile)
	if err != nil {
		return Run{}, err
	}
	run := Run{
		ID:               cfg.SuiteID + "-" + string(cfg.Client),
		Order:            1,
		FixtureID:        cfg.SuiteID,
		Client:           cfg.Client,
		ArchiveToolchain: VanillaArchiveToolchain,
		ExecutionTarget:  cfg.Target,
		Profile:          ProfileEquivalentThroughput,
		StorageProfile:   DefaultStorageProfile(),
		ArticleProfile:   article,
		Repetition:       1,
		FreshClientState: true,
		Metric:           PrimaryMetric,
	}
	if cfg.Provider.TLS {
		run.Transport = TLS
		run.TLSValidation = TLSPublicRoots
		run.TransportLabel = "tls-public-roots"
		run.ServerLink, err = ResolveServerLinkProfile(LinkExternal, 0, 0, 0)
		if err != nil {
			return Run{}, err
		}
		return run, nil
	}
	if !loopbackHost(cfg.Provider.Host) {
		return Run{}, fmt.Errorf("the provider env declares plaintext NNTP to a non-loopback host; a real provider is measured over TLS only")
	}
	run.Transport = Plaintext
	run.TLSValidation = TLSNotApplicable
	run.TransportLabel = string(Plaintext)
	run.ServerLink = DefaultServerLinkProfile()
	return run, nil
}

func loopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// RunSingleJob starts the client through its adapter, submits the NZB as a
// one-job sequential suite, and returns the adapter's own record of it. A
// client failure or timeout is an outcome in Job; only a run that produced no
// valid result sets HarnessError.
func RunSingleJob(ctx context.Context, cfg SingleJobConfig) (outcome SingleJobOutcome) {
	run, err := SingleJobRun(cfg)
	if err != nil {
		outcome.HarnessError = err.Error()
		return outcome
	}
	outcome.Run = run
	adapter, ok := cfg.Catalog.For(run.Client, run.ArchiveToolchain, run.ExecutionTarget)
	if !ok {
		outcome.HarnessError = fmt.Sprintf("adapter catalog has no entry for %s/%s/%s", run.Client, run.ArchiveToolchain, run.ExecutionTarget)
		return outcome
	}
	if cfg.JobTimeout <= 0 || cfg.Provider.Connections < 1 {
		outcome.HarnessError = "job timeout and provider connections must be positive"
		return outcome
	}
	if err := os.Mkdir(cfg.SuiteDir, 0o755); err != nil {
		outcome.HarnessError = fmt.Sprintf("create suite directory: %v", err)
		return outcome
	}
	outcome.DownloadsDir = filepath.Join(cfg.SuiteDir, "downloads")
	outcome.OutputDir = filepath.Join(outcome.DownloadsDir, "complete")
	outcome.ConfigDir = filepath.Join(cfg.SuiteDir, "config")
	for _, dir := range []string{outcome.OutputDir, outcome.ConfigDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			outcome.HarnessError = fmt.Sprintf("create %s: %v", dir, err)
			return outcome
		}
	}
	nzbPath, err := filepath.Abs(cfg.NZBPath)
	if err != nil {
		outcome.HarnessError = err.Error()
		return outcome
	}
	input := QueueInput{SchemaVersion: 3, SuiteID: cfg.SuiteID, SubmissionMode: SubmissionModeSequential, Jobs: []QueueInputJob{{RunID: run.ID, FixtureID: run.FixtureID, NZBPath: nzbPath}}}
	inputPath := filepath.Join(cfg.SuiteDir, "queue-input.json")
	if err := writeQueueInput(inputPath, input); err != nil {
		outcome.HarnessError = err.Error()
		return outcome
	}
	config := RunConfig{
		NNTPHost:      cfg.Provider.Host,
		PlaintextPort: cfg.Provider.Port,
		TLSPort:       cfg.Provider.Port,
		NNTPUsername:  cfg.Provider.Username,
		NNTPPassword:  cfg.Provider.Password,
		Connections:   cfg.Provider.Connections,
		Profile:       run.Profile,
		Timeout:       cfg.JobTimeout + cfg.AdapterSlack,
	}
	// The adapters each read their own job bound; both are set, after the
	// catalog's environment, so the per-release bound is the one that holds.
	jobTimeout := cfg.JobTimeout.String()
	extra := []string{"BENCH_QUEUE_PATH=" + inputPath}
	extra = append(extra, NewLocalOutputStore(outcome.OutputDir).Environment()...)
	if cfg.CaptureJobDetail {
		extra = append(extra, "BENCH_CAPTURE_JOB_DETAIL=true")
	}
	resultPath := filepath.Join(cfg.SuiteDir, "adapter-result.json")
	logPath := filepath.Join(cfg.SuiteDir, "adapter.log")
	finishNIC := MeasureNICReceive(ctx)
	adapterErr := invokeSingleJobAdapter(ctx, config, run, adapter, filepath.Dir(nzbPath), nzbPath, outcome.OutputDir, outcome.ConfigDir, resultPath, logPath, extra, []string{"CLIENT_JOB_TIMEOUT=" + jobTimeout, "NATIVE_JOB_TIMEOUT=" + jobTimeout})
	nic := finishNIC(context.WithoutCancel(ctx))
	outcome.HostNICReceive = &nic
	if adapterErr != nil {
		outcome.HarnessError = adapterErr.Error()
		return outcome
	}
	result, err := loadQueueAdapterResult(resultPath)
	if err != nil {
		outcome.HarnessError = err.Error()
		return outcome
	}
	if err := result.ValidateFor(queueSuite{ID: cfg.SuiteID, Runs: []Run{run}}, SubmissionModeSequential); err != nil {
		outcome.HarnessError = err.Error()
		return outcome
	}
	outcome.AdapterResult = &result
	job := result.Jobs[0]
	outcome.Job = &job
	return outcome
}

func invokeSingleJobAdapter(parent context.Context, config RunConfig, run Run, adapter Adapter, fixtureDir, nzbPath, outputDir, configDir, resultPath, logPath string, extra, overrides []string) error {
	ctx, cancel := context.WithTimeout(parent, config.Timeout)
	defer cancel()
	logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return fmt.Errorf("create adapter log: %w", err)
	}
	defer logFile.Close()
	port := config.PlaintextPort
	if run.Transport == TLS {
		port = config.TLSPort
	}
	command := exec.CommandContext(ctx, adapter.Command[0], adapter.Command[1:]...)
	command.Dir = filepath.Dir(resultPath)
	command.Stdout = logFile
	command.Stderr = logFile
	command.Env = append(os.Environ(), adapterEnvironment(config, run, fixtureDir, nzbPath, "", outputDir, configDir, resultPath, port)...)
	command.Env = append(command.Env, extra...)
	for key, value := range adapter.Environment {
		command.Env = append(command.Env, key+"="+value)
	}
	// exec keeps the last value of a repeated key, so these win over the
	// catalog's.
	command.Env = append(command.Env, overrides...)
	if err := command.Run(); err != nil {
		if parent.Err() != nil {
			return fmt.Errorf("adapter %s interrupted: %w (see %s)", run.Client, parent.Err(), filepath.Base(logPath))
		}
		if ctx.Err() != nil {
			return fmt.Errorf("adapter %s exceeded %s (see %s)", run.Client, config.Timeout, filepath.Base(logPath))
		}
		return fmt.Errorf("adapter %s failed: %w (see %s)", run.Client, err, filepath.Base(logPath))
	}
	return nil
}

// IsClientBookkeepingFile reports whether a file in a client's completion
// directory is that client's own bookkeeping (Weaver's output marker,
// nzbfast's manifest) rather than delivered payload.
func IsClientBookkeepingFile(client Client, outputDir, path string, size int64) (bool, error) {
	return isClientBookkeeping(client, outputDir, discoveredFile{path: path, size: size})
}
