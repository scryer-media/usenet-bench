package benchmark

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// HoldPathEnv asks an adapter to hold its client for the caller instead of
// running a queue itself: the adapter starts the client, waits for its public
// API, writes a HoldInfo at this path, and keeps the client running until its
// standard input closes. It then stops the client and writes a HoldResult at
// BENCH_RESULT_PATH. The caller drives the client through the public API in
// between. BENCH_QUEUE_PATH must still name the jobs the caller plans to
// submit, so the client is rendered for a queue.
const HoldPathEnv = "BENCH_HOLD_PATH"

// HoldInfo is what a holding adapter tells its caller once the client is
// ready.
type HoldInfo struct {
	SchemaVersion int    `json:"schema_version"`
	Client        Client `json:"client"`
	// Endpoint is the client's public API base URL, reachable from the host.
	Endpoint       string `json:"endpoint"`
	ClientVersion  string `json:"client_version"`
	ClientIdentity string `json:"client_identity"`
	// PathMap turns a path the client reports into a host path. A native
	// client reports host paths and has none.
	PathMap []PathMapping `json:"path_map,omitempty"`
}

// PathMapping maps the client's view of a directory onto the host's.
type PathMapping struct {
	Client string `json:"client"`
	Host   string `json:"host"`
}

// HoldResult is what a holding adapter writes once the client has stopped.
// The resource counters cover the client's whole held lifetime.
type HoldResult struct {
	SchemaVersion        int             `json:"schema_version"`
	Client               Client          `json:"client"`
	ClientVersion        string          `json:"client_version"`
	ClientIdentity       string          `json:"client_identity"`
	RenderedConfigSHA256 string          `json:"rendered_config_sha256"`
	Connections          int             `json:"connections"`
	HeldFrom             time.Time       `json:"held_from"`
	HeldUntil            time.Time       `json:"held_until"`
	ResourceMetrics      ResourceMetrics `json:"resource_metrics"`
}

// WriteHoldFile writes a hold document atomically, so a reader polling for it
// never sees half of it.
func WriteHoldFile(path string, value any) error {
	contents, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".partial"
	if err := os.WriteFile(tmp, append(contents, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// WaitForRelease returns when release reaches end of file (the caller closed
// the adapter's standard input) or ctx ends.
func WaitForRelease(ctx context.Context, release io.Reader) {
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, release)
		close(done)
	}()
	select {
	case <-ctx.Done():
	case <-done:
	}
}

// MapClientPath turns a path the client reported into a host path. A client
// with no mapping reports host paths. The second value is false when the path
// lies outside every mapped directory.
func MapClientPath(mappings []PathMapping, clientPath string) (string, bool) {
	clientPath = strings.TrimSpace(clientPath)
	if clientPath == "" {
		return "", false
	}
	if len(mappings) == 0 {
		return filepath.Clean(clientPath), true
	}
	for _, mapping := range mappings {
		prefix := strings.TrimRight(mapping.Client, "/")
		if clientPath != prefix && !strings.HasPrefix(clientPath, prefix+"/") {
			continue
		}
		rest := strings.TrimPrefix(clientPath, prefix)
		return filepath.Join(mapping.Host, filepath.FromSlash(rest)), true
	}
	return "", false
}

// HeldClientConfig starts one client for a caller-driven queue.
type HeldClientConfig struct {
	Catalog  AdapterCatalog
	Target   ExecutionTarget
	Client   Client
	Provider ProviderEnv
	// SuiteDir is created and must not exist. It holds the queue input, the
	// hold documents, the adapter log, the client's configuration and its
	// downloads.
	SuiteDir string
	SuiteID  string
	// NZBPaths are the NZBs the caller plans to submit. The adapter does not
	// submit them; they are listed so the client is rendered for a queue.
	NZBPaths []string
	// StartupTimeout bounds the adapter's start of the client and, after
	// release, its stop.
	StartupTimeout time.Duration
}

// HeldClient is a running client the caller drives through its public API.
type HeldClient struct {
	Run          Run
	Info         HoldInfo
	OutputDir    string
	DownloadsDir string
	ConfigDir    string
	LogPath      string

	command    *exec.Cmd
	stdin      io.WriteCloser
	exited     chan struct{}
	waitErr    error
	resultPath string
	nic        func(context.Context) NICReceiveDelta
	stopBound  time.Duration
}

// HeldClientStop is what stopping a held client produced.
type HeldClientStop struct {
	Result         *HoldResult      `json:"result,omitempty"`
	HostNICReceive *NICReceiveDelta `json:"host_nic_receive,omitempty"`
}

// StartHeldClient starts the client through its adapter in hold mode and
// returns once the client's API is ready. The adapter runs until Stop.
func StartHeldClient(ctx context.Context, cfg HeldClientConfig) (*HeldClient, error) {
	run, err := SingleJobRun(SingleJobConfig{Target: cfg.Target, Client: cfg.Client, Provider: cfg.Provider, SuiteID: cfg.SuiteID})
	if err != nil {
		return nil, err
	}
	adapter, ok := cfg.Catalog.For(run.Client, run.ArchiveToolchain, run.ExecutionTarget)
	if !ok {
		return nil, fmt.Errorf("adapter catalog has no entry for %s/%s/%s", run.Client, run.ArchiveToolchain, run.ExecutionTarget)
	}
	if len(cfg.NZBPaths) == 0 || cfg.Provider.Connections < 1 {
		return nil, fmt.Errorf("a held client needs NZBs and a positive connection count")
	}
	if cfg.StartupTimeout <= 0 {
		cfg.StartupTimeout = 15 * time.Minute
	}
	if err := os.Mkdir(cfg.SuiteDir, 0o755); err != nil {
		return nil, fmt.Errorf("create suite directory: %w", err)
	}
	held := &HeldClient{
		Run:          run,
		DownloadsDir: filepath.Join(cfg.SuiteDir, "downloads"),
		ConfigDir:    filepath.Join(cfg.SuiteDir, "config"),
		LogPath:      filepath.Join(cfg.SuiteDir, "adapter.log"),
		resultPath:   filepath.Join(cfg.SuiteDir, "hold-result.json"),
		exited:       make(chan struct{}),
		stopBound:    cfg.StartupTimeout,
	}
	held.OutputDir = filepath.Join(held.DownloadsDir, "complete")
	for _, dir := range []string{held.OutputDir, held.ConfigDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create %s: %w", dir, err)
		}
	}
	input := QueueInput{SchemaVersion: 3, SuiteID: cfg.SuiteID, SubmissionMode: SubmissionModeQueueDrain}
	for index, path := range cfg.NZBPaths {
		absolute, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		input.Jobs = append(input.Jobs, QueueInputJob{RunID: fmt.Sprintf("%s-%04d", run.ID, index+1), FixtureID: strings.TrimSuffix(filepath.Base(absolute), filepath.Ext(absolute)), NZBPath: absolute})
	}
	inputPath := filepath.Join(cfg.SuiteDir, "queue-input.json")
	if err := writeQueueInput(inputPath, input); err != nil {
		return nil, err
	}
	holdPath := filepath.Join(cfg.SuiteDir, "hold.json")
	config := RunConfig{
		NNTPHost:      cfg.Provider.Host,
		PlaintextPort: cfg.Provider.Port,
		TLSPort:       cfg.Provider.Port,
		NNTPUsername:  cfg.Provider.Username,
		NNTPPassword:  cfg.Provider.Password,
		Connections:   cfg.Provider.Connections,
		Profile:       run.Profile,
	}
	port := config.PlaintextPort
	if run.Transport == TLS {
		port = config.TLSPort
	}
	firstNZB := input.Jobs[0].NZBPath
	logFile, err := os.OpenFile(held.LogPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return nil, fmt.Errorf("create adapter log: %w", err)
	}
	// The adapter outlives no caller: it is not tied to ctx, because killing
	// it would leave its client running. Closing its input is the stop.
	command := exec.Command(adapter.Command[0], adapter.Command[1:]...)
	command.Dir = cfg.SuiteDir
	command.Stdout = logFile
	command.Stderr = logFile
	command.Env = append(os.Environ(), adapterEnvironment(config, run, filepath.Dir(firstNZB), firstNZB, "", held.OutputDir, held.ConfigDir, held.resultPath, port)...)
	command.Env = append(command.Env, "BENCH_QUEUE_PATH="+inputPath, HoldPathEnv+"="+holdPath)
	command.Env = append(command.Env, NewLocalOutputStore(held.OutputDir).Environment()...)
	for key, value := range adapter.Environment {
		command.Env = append(command.Env, key+"="+value)
	}
	stdin, err := command.StdinPipe()
	if err != nil {
		_ = logFile.Close()
		return nil, err
	}
	held.command, held.stdin = command, stdin
	held.nic = MeasureNICReceive(ctx)
	if err := command.Start(); err != nil {
		_ = logFile.Close()
		return nil, fmt.Errorf("start %s adapter: %w", run.Client, err)
	}
	go func() {
		held.waitErr = command.Wait()
		_ = logFile.Close()
		close(held.exited)
	}()
	info, err := held.awaitHold(ctx, holdPath, cfg.StartupTimeout)
	if err != nil {
		_, _ = held.Stop(context.WithoutCancel(ctx))
		return nil, err
	}
	held.Info = info
	return held, nil
}

func (held *HeldClient) awaitHold(ctx context.Context, path string, bound time.Duration) (HoldInfo, error) {
	deadline := time.NewTimer(bound)
	defer deadline.Stop()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		contents, err := os.ReadFile(path)
		if err == nil {
			var info HoldInfo
			if err := json.Unmarshal(contents, &info); err != nil {
				return HoldInfo{}, fmt.Errorf("decode %s: %w", filepath.Base(path), err)
			}
			if info.SchemaVersion != 1 || strings.TrimSpace(info.Endpoint) == "" {
				return HoldInfo{}, fmt.Errorf("%s has no endpoint or an unsupported schema", filepath.Base(path))
			}
			return info, nil
		}
		if !os.IsNotExist(err) {
			return HoldInfo{}, err
		}
		select {
		case <-ctx.Done():
			return HoldInfo{}, ctx.Err()
		case <-held.exited:
			return HoldInfo{}, fmt.Errorf("adapter %s exited before its client was ready: %v (see %s)", held.Run.Client, held.waitErr, filepath.Base(held.LogPath))
		case <-deadline.C:
			return HoldInfo{}, fmt.Errorf("adapter %s did not have its client ready within %s (see %s)", held.Run.Client, bound, filepath.Base(held.LogPath))
		case <-ticker.C:
		}
	}
}

// Stop releases the client: the adapter stops it, records its resources and
// exits. A adapter that does not exit within the startup bound is killed,
// which can leave its client running; the error says so.
func (held *HeldClient) Stop(ctx context.Context) (HeldClientStop, error) {
	var stop HeldClientStop
	_ = held.stdin.Close()
	bound := time.NewTimer(held.stopBound)
	defer bound.Stop()
	var err error
	select {
	case <-held.exited:
		if held.waitErr != nil {
			err = fmt.Errorf("adapter %s failed: %w (see %s)", held.Run.Client, held.waitErr, filepath.Base(held.LogPath))
		}
	case <-bound.C:
		_ = held.command.Process.Kill()
		<-held.exited
		err = fmt.Errorf("adapter %s did not stop within %s and was killed; its client may still be running (see %s)", held.Run.Client, held.stopBound, filepath.Base(held.LogPath))
	}
	nic := held.nic(ctx)
	stop.HostNICReceive = &nic
	if contents, readErr := os.ReadFile(held.resultPath); readErr == nil {
		var result HoldResult
		if decodeErr := json.Unmarshal(contents, &result); decodeErr == nil {
			stop.Result = &result
		} else if err == nil {
			err = fmt.Errorf("decode hold result: %w", decodeErr)
		}
	} else if err == nil {
		err = fmt.Errorf("adapter %s wrote no hold result: %w", held.Run.Client, readErr)
	}
	return stop, err
}
