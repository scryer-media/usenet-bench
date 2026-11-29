package clientadapter

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/scryer-media/usenet-bench/internal/benchmark"
)

// holdClient hands a ready client to the caller (see benchmark.HoldPathEnv):
// it writes where the client's API is and how its download paths map onto the
// host, waits until release closes, and records the container's resources
// over the whole hold. The deferred cleanup in the caller stops the container.
func holdClient(ctx context.Context, cfg Config, spec ProductSpec, container *runningContainer, clientVersion string, cpu cpuSampler, memory *memorySampler, deviceWrites deviceWriteSampler, release io.Reader) error {
	heldFrom := time.Now().UTC()
	downloadsDir, _ := hostDownloadDirs(cfg)
	info := benchmark.HoldInfo{
		SchemaVersion:  1,
		Client:         cfg.Client,
		Endpoint:       container.endpoint,
		ClientVersion:  clientVersion,
		ClientIdentity: cfg.Image,
		PathMap:        []benchmark.PathMapping{{Client: "/downloads", Host: downloadsDir}},
	}
	if cfg.CompleteVolume != "" || cfg.IncompleteVolume != "" {
		return fmt.Errorf("a held client needs local storage, so the caller can read its output")
	}
	if err := benchmark.WriteHoldFile(cfg.HoldPath, info); err != nil {
		return fmt.Errorf("write hold info: %w", err)
	}
	benchmark.WaitForRelease(ctx, release)
	telemetryCtx, cancelTelemetry := context.WithTimeout(context.Background(), 15*time.Second)
	cpuMeasurement := cpu.finish(telemetryCtx)
	deviceWriteMeasurement := deviceWrites.finish(telemetryCtx)
	cancelTelemetry()
	peakRSS, peakRSSHint := memory.finish()
	result := benchmark.HoldResult{
		SchemaVersion:        1,
		Client:               cfg.Client,
		ClientVersion:        clientVersion,
		ClientIdentity:       cfg.Image,
		RenderedConfigSHA256: spec.ConfigSHA256,
		Connections:          cfg.Connections,
		HeldFrom:             heldFrom,
		HeldUntil:            time.Now().UTC(),
		ResourceMetrics: benchmark.ResourceMetrics{
			CPUTimeNanoseconds:   cpuMeasurement,
			InstructionsRetired:  benchmark.UnavailableMeasurement("client_container", "perf", "unknown", "not recorded for a held client"),
			PeakRSSBytes:         peakRSS,
			PeakRSSHighWaterHint: peakRSSHint,
			DeviceWriteBytes:     deviceWriteMeasurement,
		},
	}
	return benchmark.WriteHoldFile(cfg.ResultPath, result)
}
