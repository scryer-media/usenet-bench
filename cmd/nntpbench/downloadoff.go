package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/scryer-media/usenet-bench/internal/benchmark"
	"github.com/scryer-media/usenet-bench/internal/clientadapter"
	"github.com/scryer-media/usenet-bench/internal/downloadoff"
	"github.com/scryer-media/usenet-bench/internal/weaversource"
)

// downloadOff runs a corpus of real NZBs through Weaver and SABnzbd against
// the provider in --provider-env. Each client runs a full queue of half the
// corpus at a time, in four phases: the first client on half A, the second on
// half A, the second on half B, the first on half B.
func downloadOff(args []string) error {
	flags := flag.NewFlagSet("downloadoff", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	var corpus, out, providerEnvPath, adaptersPath, target, clients, only, work string
	var limit int
	var seed int64
	var floor, slack time.Duration
	var minRate, diskFloorGiB float64
	var keepOutputs, redoHarness, rerunList, oneQueue bool
	var connections int
	var weaverExtensions, rerunClient, rerunIDs, rerunFile, rerunSelect string
	var exclude, excludeReason, excludeClient string
	var baseline, onlyMissingFrom, sabLogLevel string
	var liveSamples bool
	var weaverSource, weaverSourceCommit, weaverSourceProfile string
	var weaverSourceAllowDirty bool
	flags.StringVar(&corpus, "corpus", "", "corpus directory holding manifest.jsonl and nzbs/")
	flags.StringVar(&out, "out", "", "output directory: results.jsonl, run.json and profiles/; reused to resume")
	flags.StringVar(&providerEnvPath, "provider-env", "", "provider .env (NNTP_HOST, NNTP_PORT, NNTP_TLS, NNTP_USERNAME, NNTP_PASSWORD, NNTP_CONNECTIONS); both clients get the same provider and connection count")
	flags.StringVar(&adaptersPath, "adapters", "", "adapter catalog JSON")
	flags.StringVar(&target, "target", "", "execution target: docker-linux, macos-native or windows-native (defaults to this host's native target, or docker-linux on Linux)")
	flags.StringVar(&clients, "clients", "weaver,sabnzbd", "the two clients, the first running half A first and half B last and the second both halves in between; or one client alone (weaver or sabnzbd), which runs half A then half B: a SABnzbd-only run makes a baseline, and a run of either alone is compared in the report with --baseline")
	flags.IntVar(&limit, "limit", 0, "run at most this many entries of the shuffled order (0: all)")
	flags.StringVar(&only, "only", "", "comma-separated entry ids to run, in shuffled order")
	flags.Int64Var(&seed, "seed", 0, "shuffle seed (0: the seed recorded in --out, or a new one)")
	flags.DurationVar(&floor, "job-timeout", 30*time.Minute, "job timeout floor; the release's size at --min-rate is added to it")
	flags.Float64Var(&minRate, "min-rate", 2, "slowest rate in MB/s (10^6 bytes) still counted as finishing, for the size part of the job timeout")
	flags.DurationVar(&slack, "adapter-slack", 15*time.Minute, "bound on starting a phase's client and on stopping it")
	flags.StringVar(&work, "work", "", "scratch directory for a phase's NZBs and its client's downloads (default <out>/work); emptied at start")
	flags.BoolVar(&keepOutputs, "keep-outputs", false, "debug only: keep every job's downloads and the phase directories in the work directory")
	flags.BoolVar(&redoHarness, "redo-harness-errors", false, "rerun entries whose results line is a harness error")
	flags.IntVar(&connections, "connections", 0, "connections each client opens, in place of the provider env's NNTP_CONNECTIONS (0: the env's count); a resume may change it, and run.json records each change")
	flags.StringVar(&weaverExtensions, "weaver-unwanted-extensions", "", "Weaver's unwanted-extension list for every Weaver phase and rerun: default, or cleared (empty, the check off); cleared is applied and read back before a phase submits anything, and a phase refuses to start if it fails. Unset keeps what run.json records; a change is recorded there")
	flags.StringVar(&rerunClient, "rerun", "", "rerun mode: run chosen entries again for this client (weaver or sabnzbd) as one queue, apart from the four phases, which are neither resumed nor advanced; rows go to rerun-outcomes.jsonl and rerun-phases.jsonl")
	flags.StringVar(&rerunIDs, "rerun-ids", "", "with --rerun: comma-separated entry ids")
	flags.StringVar(&rerunFile, "rerun-ids-file", "", "with --rerun: file of entry ids, one per line (# comments)")
	flags.StringVar(&rerunSelect, "rerun-select", "", "with --rerun: "+downloadoff.SelectSettingRefusals+" adds every row of the client whose failure was its own setting refusing the release (an unwanted extension)")
	flags.BoolVar(&rerunList, "rerun-list", false, "with --rerun: print the selected entry ids and their count, and start nothing")
	flags.StringVar(&exclude, "exclude", "", "comma-separated entry ids never to submit to --exclude-client for the rest of the run; each gets an outcome row with status excluded and its entry the class excluded, out of the matrix; run.json records it and every resume honours it. Refused for an entry and client that already has an outcome")
	flags.StringVar(&excludeReason, "exclude-reason", "", "with --exclude (required): why, recorded with the exclusion")
	flags.StringVar(&excludeClient, "exclude-client", downloadoff.ExcludeBoth, "with --exclude: the client to keep the entries from, or both")
	flags.StringVar(&baseline, "baseline", "", "with a single client: the output directory of a stored run of the other client (a two-client run or a single-client run), read only; a new run takes its seed, so the order and halves match, and run.json records it for the report; several, comma-separated, are read as one when each covers other entries (the first gives the seed), and an entry two of them hold a verdict on is refused")
	flags.StringVar(&onlyMissingFrom, "only-missing-from", "", "with a single client: plan only the corpus entries this stored run holds no row for, for that client, e.g. a SABnzbd pass over the part of a corpus a kept baseline does not cover; run.json records it and a resume keeps it")
	flags.BoolVar(&oneQueue, "one-queue", false, "with a single client: give it every planned entry as one queue, in one phase, in place of half A then half B; run.json records it and a resume keeps it")
	flags.StringVar(&sabLogLevel, "sab-log-level", "info", "SABnzbd's log level: info (its default) or debug, the only level at which it logs par2 and unrar output; debug needs the clientadapter binary built from this tree and is recorded in each SABnzbd phase record")
	flags.BoolVar(&liveSamples, "live-samples", true, "sample each started job's queue entry and per-file bytes left once per poll, beside the poller (SABnzbd answers them only while the job is queued); false turns it off")
	flags.StringVar(&weaverSource, "weaver-source", "", "run Weaver built from this source tree (a Weaver checkout) in place of the adapter catalog's published image: the image is built by the steps of Weaver's release workflow, cargo --locked, tagged weaver-source:<commit>-<profile>, and run by the same adapter as a release image; an image already built from the same tree is reused. docker-linux only, on a Linux x86_64 host; run.json records the build as weaver_source, never as a release, and a resume must name the same tree")
	flags.StringVar(&weaverSourceCommit, "weaver-source-commit", "", "with --weaver-source: the commit (or branch or tag) the tree must be at; refused otherwise")
	flags.BoolVar(&weaverSourceAllowDirty, "weaver-source-allow-dirty", false, "with --weaver-source: build a tree with uncommitted or untracked changes, which is otherwise refused; run.json records it as dirty with a fingerprint of the changes")
	flags.StringVar(&weaverSourceProfile, "weaver-source-profile", weaversource.ProfileRelease, "with --weaver-source: the Cargo profile, release (what Weaver ships) or e2e (thin LTO, debug assertions)")
	flags.Float64Var(&diskFloorGiB, "disk-floor", 25, "stop cleanly when the work directory's volume has less than this many GiB free (0: no check)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if corpus == "" || out == "" || providerEnvPath == "" || adaptersPath == "" {
		return fmt.Errorf("--corpus, --out, --provider-env and --adapters are required")
	}
	if exclude == "" && (excludeReason != "" || excludeClient != downloadoff.ExcludeBoth) {
		return fmt.Errorf("--exclude-reason and --exclude-client go with --exclude")
	}
	if exclude != "" && rerunClient != "" {
		return fmt.Errorf("--exclude is recorded by a resume of the run, not by a rerun")
	}
	if weaverSource == "" && (weaverSourceCommit != "" || weaverSourceAllowDirty || weaverSourceProfile != weaversource.ProfileRelease) {
		return fmt.Errorf("--weaver-source-commit, --weaver-source-allow-dirty and --weaver-source-profile go with --weaver-source")
	}
	if diskFloorGiB < 0 {
		return fmt.Errorf("--disk-floor must not be negative")
	}
	if minRate <= 0 {
		return fmt.Errorf("--min-rate must be positive")
	}
	if target == "" {
		target = defaultDownloadOffTarget()
	}
	switch sabLogLevel {
	case "info":
		sabLogLevel = ""
	case "debug":
		// The adapters inherit this process's environment and render SABnzbd's
		// configuration from it.
		if err := os.Setenv(clientadapter.SABLogLevelEnv, "debug"); err != nil {
			return err
		}
	default:
		return fmt.Errorf("--sab-log-level is info or debug, not %q", sabLogLevel)
	}
	extensionSetting, err := downloadoff.ParseExtensionSetting(weaverExtensions)
	if err != nil {
		return err
	}
	var rerun *downloadoff.RerunSpec
	if rerunClient != "" {
		if only != "" || limit != 0 || redoHarness {
			return fmt.Errorf("--rerun takes its entries from --rerun-ids, --rerun-ids-file and --rerun-select, not --only, --limit or --redo-harness-errors")
		}
		rerun = &downloadoff.RerunSpec{Client: rerunClient, IDs: splitCSV(rerunIDs), Select: rerunSelect}
		if rerunFile != "" {
			ids, err := downloadoff.ReadRerunIDsFile(rerunFile)
			if err != nil {
				return fmt.Errorf("read --rerun-ids-file: %w", err)
			}
			rerun.IDs = append(rerun.IDs, ids...)
		}
		if len(rerun.IDs) == 0 && rerun.Select == "" {
			return fmt.Errorf("--rerun needs --rerun-ids, --rerun-ids-file or --rerun-select")
		}
	} else if rerunIDs != "" || rerunFile != "" || rerunSelect != "" || rerunList {
		return fmt.Errorf("--rerun-ids, --rerun-ids-file, --rerun-select and --rerun-list need --rerun <client>")
	}
	// Adapters run with the suite directory as their working directory, so
	// every path they are handed is made absolute here.
	for _, path := range []*string{&corpus, &out, &work, &onlyMissingFrom, &weaverSource} {
		if *path == "" {
			continue
		}
		if *path, err = filepath.Abs(*path); err != nil {
			return err
		}
	}
	baselines, err := absList(baseline)
	if err != nil {
		return err
	}
	if rerunList {
		// Reads the manifest and the run's outcomes only: no lock, no
		// provider, no client, nothing written.
		entries, err := downloadoff.LoadManifest(corpus)
		if err != nil {
			return err
		}
		ids, err := downloadoff.SelectRerun(out, entries, *rerun)
		if err != nil {
			return err
		}
		for _, id := range ids {
			fmt.Println(id)
		}
		fmt.Fprintf(os.Stderr, "downloadoff: rerun for %s selects %d entries; nothing was started\n", rerun.Client, len(ids))
		return nil
	}
	provider, err := benchmark.LoadProviderEnv(providerEnvPath)
	if err != nil {
		return err
	}
	if connections < 0 {
		return fmt.Errorf("--connections must not be negative")
	}
	if connections > 0 {
		provider.Connections = connections
	}
	catalog, err := benchmark.LoadAdapterCatalog(adaptersPath)
	if err != nil {
		return err
	}
	cfg := downloadoff.Config{
		CorpusDir:         corpus,
		OutDir:            out,
		WorkDir:           work,
		ProviderEnvPath:   providerEnvPath,
		Provider:          provider,
		Catalog:           catalog,
		Target:            benchmark.ExecutionTarget(target),
		Clients:           splitCSV(clients),
		Only:              splitCSV(only),
		Limit:             limit,
		Seed:              seed,
		Timeout:           downloadoff.TimeoutPolicy{Floor: floor, MinBytesPerSecond: int64(minRate * 1e6)},
		AdapterSlack:      slack,
		KeepOutputs:       keepOutputs,
		RedoHarnessErrors: redoHarness,
		DiskFloor:         int64(diskFloorGiB * (1 << 30)),
		WeaverExtensions:  extensionSetting,
		Rerun:             rerun,
		Exclude:           downloadoff.ExcludeRequest{IDs: splitCSV(exclude), Client: excludeClient, Reason: excludeReason},
		Baseline:          first(baselines),
		MoreBaselines:     rest(baselines),
		OnlyMissingFrom:   onlyMissingFrom,
		OneQueue:          oneQueue,
		SABLogLevel:       sabLogLevel,
		NoLiveSamples:     !liveSamples,
	}
	// Refuse a provider or target the adapters cannot be given before any
	// entry starts, rather than writing a harness error for every entry.
	for _, client := range cfg.Clients {
		run, err := benchmark.SingleJobRun(benchmark.SingleJobConfig{Catalog: catalog, Target: cfg.Target, Client: benchmark.Client(client), Provider: provider, SuiteID: "downloadoff-check"})
		if err != nil {
			return err
		}
		if _, ok := catalog.For(run.Client, run.ArchiveToolchain, run.ExecutionTarget); !ok {
			return fmt.Errorf("%s has no %s adapter for %s", adaptersPath, client, target)
		}
	}
	// Weaver from source is built once the run's settings are known to be
	// good, and before anything starts.
	if weaverSource != "" {
		if !slices.Contains(splitCSV(clients), downloadoff.ClientWeaver) || (rerun != nil && rerun.Client != downloadoff.ClientWeaver) {
			return fmt.Errorf("--weaver-source goes with a run or rerun of Weaver")
		}
		if benchmark.ExecutionTarget(target) != benchmark.DockerLinux {
			return fmt.Errorf("--weaver-source builds a container image, so it runs on --target %s, not %s", benchmark.DockerLinux, target)
		}
		built, err := buildWeaverSource(out, weaversource.Options{Checkout: weaverSource, Commit: weaverSourceCommit, AllowDirty: weaverSourceAllowDirty, Profile: weaverSourceProfile})
		if err != nil {
			return err
		}
		if cfg.Catalog, err = weaversource.PinCatalog(catalog, benchmark.DockerLinux, built.ImageID); err != nil {
			return err
		}
		cfg.WeaverSource = &built
	}

	// The first interrupt ends the running phase cleanly: the jobs it
	// finished are kept, its client is stopped and the rest run on resume.
	// The second cancels what is in flight.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := make(chan struct{})
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt)
	defer signal.Stop(signals)
	var once sync.Once
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case <-done:
				return
			case <-signals:
			}
			stopped := false
			once.Do(func() {
				close(stop)
				stopped = true
				fmt.Fprintln(os.Stderr, "downloadoff: stopping the running phase; finished jobs are kept and the rest run on resume; interrupt again to cancel")
			})
			if !stopped {
				fmt.Fprintln(os.Stderr, "downloadoff: cancelling")
				cancel()
			}
		}
	}()
	cfg.Stop = stop
	cfg.Log = func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "%s %s\n", time.Now().Format("15:04:05 MST"), fmt.Sprintf(format, args...))
	}
	summary, err := downloadoff.Run(ctx, cfg)
	if rerun != nil {
		fmt.Fprintf(os.Stderr, "downloadoff: rerun for %s, %d entries, %d finished now", rerun.Client, summary.Planned, summary.Finished)
	} else {
		fmt.Fprintf(os.Stderr, "downloadoff: seed %d, %d planned, %d already done, %d finished now", summary.Seed, summary.Planned, summary.Skipped, summary.Finished)
		if summary.Excluded > 0 {
			fmt.Fprintf(os.Stderr, ", %d excluded rows written", summary.Excluded)
		}
		if summary.Superseded > 0 {
			fmt.Fprintf(os.Stderr, ", %d SABnzbd timeouts set aside and run again", summary.Superseded)
		}
	}
	if summary.Stopped {
		fmt.Fprint(os.Stderr, ", stopped on request")
	}
	fmt.Fprintln(os.Stderr)
	return err
}

// buildWeaverSource builds the source tree's image before the run starts,
// logging every step to <out>/weaver-source-build.log and staging the image's
// build context in <out>, removed once the image is made. An interrupt stops
// the build.
func buildWeaverSource(out string, opts weaversource.Options) (weaversource.Provenance, error) {
	if _, err := os.Stat(filepath.Join(out, ".downloadoff.lock")); err == nil {
		return weaversource.Provenance{}, fmt.Errorf("%s is locked by another download-off, or by one that died; Weaver is not built for it", out)
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return weaversource.Provenance{}, err
	}
	logPath := filepath.Join(out, weaversource.BuildLogName)
	logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return weaversource.Provenance{}, err
	}
	defer logFile.Close()
	opts.StageDir = filepath.Join(out, "weaver-source-stage")
	defer os.RemoveAll(opts.StageDir)
	opts.BuildLog = logPath
	opts.Runner = weaversource.ExecRunner{Log: logFile}
	opts.Log = func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "%s %s\n", time.Now().Format("15:04:05 MST"), fmt.Sprintf(format, args...))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return weaversource.Build(ctx, opts)
}

func defaultDownloadOffTarget() string {
	switch runtime.GOOS {
	case "darwin":
		return string(benchmark.MacOSNative)
	case "windows":
		return string(benchmark.WindowsNative)
	default:
		return string(benchmark.DockerLinux)
	}
}

// downloadOffReport prints and writes the report of a download-off output
// directory.
func downloadOffReport(args []string) error {
	flags := flag.NewFlagSet("downloadoff-report", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	var out, baseline string
	flags.StringVar(&out, "out", "", "download-off output directory")
	flags.StringVar(&baseline, "baseline", "", "for a single-client run: the stored run of the other client to compare with, read only, or several comma-separated, each covering other entries (default: the ones its run.json names)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if out == "" {
		return fmt.Errorf("--out is required")
	}
	baselines, err := absList(baseline)
	if err != nil {
		return err
	}
	report, err := downloadoff.BuildReportAgainst(out, baselines...)
	if err != nil {
		return err
	}
	if err := downloadoff.WriteReport(out, report); err != nil {
		return err
	}
	downloadoff.PrintReport(os.Stdout, report)
	return nil
}

// absList splits a comma-separated list of paths and makes each absolute.
func absList(value string) ([]string, error) {
	paths := splitCSV(value)
	for i, path := range paths {
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		paths[i] = abs
	}
	return paths, nil
}

func first(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func rest(values []string) []string {
	if len(values) < 2 {
		return nil
	}
	return values[1:]
}
