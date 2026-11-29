package clientadapter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"time"
)

// LiveJobSample is what a client's public API says about a job while it is
// still in the queue: the parts a client stops answering once the job has
// left it. SABnzbd answers per-file bytes left (mode=get_files) and the job's
// missing bytes (the queue slot's mbmissing) only for a job in its queue.
type LiveJobSample struct {
	Client    string                     `json:"client"`
	JobID     string                     `json:"job_id"`
	SampledAt time.Time                  `json:"sampled_at"`
	InQueue   bool                       `json:"in_queue"`
	Parts     map[string]json.RawMessage `json:"parts,omitempty"`
	Errors    map[string]string          `json:"errors,omitempty"`
}

type liveSampler interface {
	liveSample(ctx context.Context, jobID string, sample *LiveJobSample)
}

// LiveSampleSupported reports whether the client's adapter reads a live
// sample.
func (api *API) LiveSampleSupported() bool {
	_, ok := api.product.(liveSampler)
	return ok
}

// LiveSample asks the client about a job still in its queue. It never fails:
// what could not be read is recorded in the sample.
func (api *API) LiveSample(ctx context.Context, client, jobID string) LiveJobSample {
	sample := LiveJobSample{Client: client, JobID: jobID, SampledAt: time.Now().UTC(), Parts: map[string]json.RawMessage{}, Errors: map[string]string{}}
	sampler, ok := api.product.(liveSampler)
	if !ok {
		sample.Errors["sample"] = "this client's adapter reads no live sample"
		return sample
	}
	sampler.liveSample(ctx, jobID, &sample)
	return sample
}

// SABnzbd's queue slot for one job (api.py build_queue: mb, mbleft,
// mbmissing, status, percentage) and its file list (api.py build_file_list:
// each file's bytes and bytes left, finished, active or queued). Both are
// built from the job in the queue, so a job in history answers neither.
func (api *sabAPI) liveSample(ctx context.Context, jobID string, sample *LiveJobSample) {
	var queue struct {
		Queue struct {
			Slots []map[string]any `json:"slots"`
		} `json:"queue"`
	}
	if err := api.get(ctx, "queue", url.Values{"nzo_ids": {jobID}}, &queue); err != nil {
		sample.Errors["queue_slot"] = err.Error()
		return
	}
	for _, slot := range queue.Queue.Slots {
		if fieldString(slot, "nzo_id") != jobID {
			continue
		}
		// The archive password is the operator's, not evidence.
		delete(slot, "password")
		encoded, err := json.Marshal(slot)
		if err != nil {
			sample.Errors["queue_slot"] = err.Error()
			return
		}
		sample.Parts["queue_slot"] = encoded
		sample.InQueue = true
		break
	}
	if !sample.InQueue {
		return
	}
	var files struct {
		Files json.RawMessage `json:"files"`
	}
	if err := api.get(ctx, "get_files", url.Values{"value": {jobID}}, &files); err != nil {
		sample.Errors["files"] = err.Error()
		return
	}
	sample.Parts["files"] = files.Files
}

// sabServerStats is SABnzbd's per-server totals (api.py _api_server_stats:
// bytes, articles_tried and articles_success per server name). They are
// cumulative over the client's run, not per job: the difference between two
// jobs' readings is what the queue fetched in between.
func (api *sabAPI) serverStats(ctx context.Context, detail *JobDetail) {
	var stats json.RawMessage
	if err := api.get(ctx, "server_stats", nil, &stats); err != nil {
		detail.Errors["server_stats"] = err.Error()
		return
	}
	detail.Parts["server_stats"] = stats
}

// weaverJobSummaryQuery reads Weaver's job detail snapshot: the archive
// tree, the recovery outcome per node and set, the post's article counts and
// which server served how many articles. The server's host is not asked for.
const weaverJobSummaryQuery = `query { jobDetailSnapshot(jobId: %d) { jobEventCount serverAttribution { serverId articles wireBytes } downloadSummary { layout nodeCount maxDepth recoveryCount post { files articles missingArticles failedArticles oldestPost newestPost groups } recovery { nodeId kind outcome setCount sets { blocksReachable damagedSlices outcome slicesRepaired readBack } } nodes { id parentId kind name volumes depth extracted givenUp reason encrypted passwordNeeded } } } }`

// weaverOutputFilesQuery is the first page of the job's delivered files as
// Weaver lists them.
const weaverOutputFilesQuery = `query { jobOutputFiles(jobId: %d, first: 1000) { totalBytes totalCount archived nextCursor files { name path sizeBytes } } }`

func (api *weaverAPI) jobSummary(ctx context.Context, id uint64, detail *JobDetail) {
	var snapshot struct {
		Snapshot json.RawMessage `json:"jobDetailSnapshot"`
	}
	if err := api.graphQL(ctx, fmt.Sprintf(weaverJobSummaryQuery, id), nil, &snapshot); err != nil {
		detail.Errors["job_detail_snapshot"] = err.Error()
	} else {
		detail.Parts["job_detail_snapshot"] = snapshot.Snapshot
	}
	var outputs struct {
		Outputs json.RawMessage `json:"jobOutputFiles"`
	}
	if err := api.graphQL(ctx, fmt.Sprintf(weaverOutputFilesQuery, id), nil, &outputs); err != nil {
		detail.Errors["job_output_files"] = err.Error()
	} else {
		detail.Parts["job_output_files"] = outputs.Outputs
	}
}

// SABLogLevelEnv asks for SABnzbd's debug log. Unset, or "info", leaves
// SABnzbd at its own default (cfg.py log_level 1, info), which is what every
// run measured so far ran with. "debug" (log_level 2) is the only level at
// which SABnzbd writes par2cmdline's and unrar's own output to sabnzbd.log
// (newsunpack.py: "par2cmdline output was", "UNRAR output"); its stage log
// keeps only its summary lines. Debug logs far more, so the rotation is raised
// with it: SABnzbd's default keeps 5 files of 5 MiB (cfg.py max_log_size,
// log_backups).
const SABLogLevelEnv = "BENCH_SABNZBD_LOG_LEVEL"

// sabDebugLogSize is each debug log file's size before SABnzbd rotates it;
// under the download-off's per-file profile limit of 64 MiB.
const sabDebugLogSize = 32 << 20

// SABLoggingSection is the [logging] section of sabnzbd.ini for the level
// SABLogLevelEnv asks for, or nothing for the default.
func SABLoggingSection(getenv func(string) string) []string {
	switch getenv(SABLogLevelEnv) {
	case "debug":
		return []string{"[logging]", "log_level = 2", fmt.Sprintf("max_log_size = %d", sabDebugLogSize), "log_backups = 5", ""}
	default:
		return nil
	}
}
