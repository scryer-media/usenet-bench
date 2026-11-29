package downloadoff

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/scryer-media/usenet-bench/internal/benchmark"
	"github.com/scryer-media/usenet-bench/internal/clientadapter"
)

// heldQueueClient is a client held by its adapter and driven through its
// public API.
type heldQueueClient struct {
	held    *benchmark.HeldClient
	api     *clientadapter.API
	client  string
	version string
}

// HeldLauncher starts each phase's client through its adapter in hold mode.
func HeldLauncher(catalog benchmark.AdapterCatalog, target benchmark.ExecutionTarget, provider benchmark.ProviderEnv, startupBound time.Duration) LaunchClient {
	return func(ctx context.Context, launch PhaseLaunch) (QueueClient, error) {
		held, err := benchmark.StartHeldClient(ctx, benchmark.HeldClientConfig{
			Catalog:        catalog,
			Target:         target,
			Client:         benchmark.Client(launch.Phase.Client),
			Provider:       provider,
			SuiteDir:       launch.SuiteDir,
			SuiteID:        launch.SuiteID,
			NZBPaths:       launch.NZBPaths,
			StartupTimeout: startupBound,
		})
		if err != nil {
			return nil, err
		}
		api, err := clientadapter.NewAPI(benchmark.Client(launch.Phase.Client), held.Info.Endpoint)
		if err == nil {
			readyCtx, cancel := context.WithTimeout(ctx, startupBound)
			_, err = api.WaitReady(readyCtx)
			cancel()
		}
		if err != nil {
			_, _ = held.Stop(context.WithoutCancel(ctx))
			return nil, fmt.Errorf("%s API: %w", launch.Phase.Client, err)
		}
		return &heldQueueClient{held: held, api: api, client: launch.Phase.Client, version: held.Info.ClientVersion}, nil
	}
}

func (c *heldQueueClient) Version() string { return c.version }

func (c *heldQueueClient) Submit(ctx context.Context, nzbPath, name string) (string, error) {
	return c.api.Submit(ctx, nzbPath, name)
}

func (c *heldQueueClient) Observe(ctx context.Context, jobIDs []string) (map[string]clientadapter.JobStatus, error) {
	return c.api.Observe(ctx, jobIDs)
}

func (c *heldQueueClient) Detail(ctx context.Context, jobID string) clientadapter.JobDetail {
	return c.api.JobDetail(ctx, c.client, jobID)
}

// LiveSampleSupported and LiveSample read what the client says about a job
// only while it is queued.
func (c *heldQueueClient) LiveSampleSupported() bool { return c.api.LiveSampleSupported() }

func (c *heldQueueClient) LiveSample(ctx context.Context, jobID string) clientadapter.LiveJobSample {
	return c.api.LiveSample(ctx, c.client, jobID)
}

// SetUnwantedExtensions and UnwantedExtensions reach Weaver's setting; the
// adapter refuses them for a client without it.
func (c *heldQueueClient) SetUnwantedExtensions(ctx context.Context, extensions []string) ([]string, error) {
	return c.api.SetUnwantedExtensions(ctx, extensions)
}

func (c *heldQueueClient) UnwantedExtensions(ctx context.Context) ([]string, error) {
	return c.api.UnwantedExtensions(ctx)
}

func (c *heldQueueClient) Remove(ctx context.Context, jobID string) error {
	return c.api.Remove(ctx, jobID)
}

// HostPath maps through the adapter's path map; a native client already
// reports host paths.
func (c *heldQueueClient) HostPath(clientPath string) (string, bool) {
	if len(c.held.Info.PathMap) == 0 {
		return filepath.Clean(clientPath), filepath.IsAbs(clientPath)
	}
	return benchmark.MapClientPath(c.held.Info.PathMap, clientPath)
}

func (c *heldQueueClient) OutputDir() string { return c.held.OutputDir }

// IncompleteDir is under the downloads for a container and under the
// client's configuration on the native lane.
func (c *heldQueueClient) IncompleteDir() string {
	if len(c.held.Info.PathMap) == 0 {
		return filepath.Join(c.held.ConfigDir, "incomplete")
	}
	return filepath.Join(c.held.DownloadsDir, "incomplete")
}

func (c *heldQueueClient) Stop(ctx context.Context) ClientStop {
	stopped, err := c.held.Stop(ctx)
	stop := ClientStop{Evidence: stopped}
	if err != nil {
		stop.Error = err.Error()
	}
	if result := stopped.Result; result != nil {
		stop.ClientIdentity = result.ClientIdentity
		if result.ResourceMetrics.CPUTimeNanoseconds.Status == benchmark.CounterMeasured {
			stop.CPUNanoseconds = result.ResourceMetrics.CPUTimeNanoseconds.Value
		}
		if result.ResourceMetrics.PeakRSSBytes.Status == benchmark.CounterMeasured {
			stop.PeakRSSBytes = result.ResourceMetrics.PeakRSSBytes.Value
		}
	}
	if nic := stopped.HostNICReceive; nic != nil && nic.Available {
		delta := nic.DeltaBytes
		stop.HostReceiveBytes = &delta
	}
	return stop
}
