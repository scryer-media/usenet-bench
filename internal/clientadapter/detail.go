package clientadapter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// CaptureJobDetailEnv asks an adapter to save what the client's public API
// says about a finished job, beside the client's configuration. It is read
// once the job is terminal, so it never touches the timed window.
const CaptureJobDetailEnv = "BENCH_CAPTURE_JOB_DETAIL"

// CaptureJobDetailRequested reads CaptureJobDetailEnv.
func CaptureJobDetailRequested(getenv func(string) string) bool {
	enabled, _ := strconv.ParseBool(strings.TrimSpace(getenv(CaptureJobDetailEnv)))
	return enabled
}

// JobDetailFileName is the name of the saved detail in a job's config dir.
const JobDetailFileName = "client-job-detail.json"

// JobDetail is what a client's public API reports about one finished job.
// Each part is the client's own answer, unparsed; a part the client would
// not give says why instead.
type JobDetail struct {
	Client     string                     `json:"client"`
	JobID      string                     `json:"job_id"`
	CapturedAt time.Time                  `json:"captured_at"`
	Parts      map[string]json.RawMessage `json:"parts,omitempty"`
	Errors     map[string]string          `json:"errors,omitempty"`
}

type jobDetailer interface {
	jobDetail(ctx context.Context, jobID string, detail *JobDetail)
}

// JobDetail asks the client for everything its public API says about a job.
// It never fails: what could not be read is recorded in the result.
func (api *API) JobDetail(ctx context.Context, client, jobID string) JobDetail {
	detail := JobDetail{Client: client, JobID: jobID, CapturedAt: time.Now().UTC(), Parts: map[string]json.RawMessage{}, Errors: map[string]string{}}
	detailer, ok := api.product.(jobDetailer)
	if !ok {
		detail.Errors["detail"] = "this client's adapter reads no job detail"
		return detail
	}
	detailCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	detailer.jobDetail(detailCtx, jobID, &detail)
	return detail
}

// WriteJobDetail saves a detail as JSON at path.
func WriteJobDetail(path string, detail JobDetail) error {
	contents, err := json.MarshalIndent(detail, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, append(contents, '\n'), 0o644); err != nil {
		return fmt.Errorf("write job detail: %w", err)
	}
	return nil
}

// SABnzbd's history row carries fail_message, stage_log (verify, repair and
// unpack lines, articles missing), bytes and downloaded.
func (api *sabAPI) jobDetail(ctx context.Context, jobID string, detail *JobDetail) {
	api.historyDetail(ctx, jobID, detail)
	api.serverStats(ctx, detail)
}

func (api *sabAPI) historyDetail(ctx context.Context, jobID string, detail *JobDetail) {
	var response struct {
		History struct {
			Slots []json.RawMessage `json:"slots"`
		} `json:"history"`
	}
	if err := api.get(ctx, "history", url.Values{"nzo_ids": {jobID}, "limit": {"10"}}, &response); err != nil {
		detail.Errors["history"] = err.Error()
		return
	}
	for _, slot := range response.History.Slots {
		var fields map[string]any
		if err := json.Unmarshal(slot, &fields); err == nil && fieldString(fields, "nzo_id") == jobID {
			detail.Parts["history"] = slot
			return
		}
	}
	detail.Errors["history"] = "history lists no row for the job"
}

// NZBGet's history record carries the par, unpack and health statuses.
func (api *nzbgetAPI) jobDetail(ctx context.Context, jobID string, detail *JobDetail) {
	var raw json.RawMessage
	if err := api.rpc(ctx, "history", nil, &raw); err != nil {
		detail.Errors["history"] = err.Error()
		return
	}
	var records []json.RawMessage
	if err := json.Unmarshal(raw, &records); err != nil {
		detail.Errors["history"] = err.Error()
		return
	}
	for _, record := range records {
		var fields map[string]any
		if err := json.Unmarshal(record, &fields); err == nil && fieldString(fields, "NZBID") == jobID {
			detail.Parts["history"] = record
			return
		}
	}
	detail.Errors["history"] = "history lists no record for the job"
}

// weaverJobDetailQueries are the job fields asked for, tried in order; an older build that lacks a
// field answers the next, smaller one.
var weaverJobDetailQueries = []string{
	"id name status error progress totalBytes downloadedBytes failedBytes health optionalRecoveryBytes optionalRecoveryDownloadedBytes outputDir",
	"id name status error totalBytes downloadedBytes",
}

// weaverJobDetailEventLimit bounds the job events read for the detail.
const weaverJobDetailEventLimit = 2000

// Weaver's job answers status, error, health and byte counts; its events log
// the stages (verify, repair, extract) and their failures.
func (api *weaverAPI) jobDetail(ctx context.Context, jobID string, detail *JobDetail) {
	id, err := strconv.ParseUint(jobID, 10, 64)
	if err != nil {
		detail.Errors["job"] = fmt.Sprintf("invalid Weaver job id %q", jobID)
		return
	}
	var lastErr error
	for _, fields := range weaverJobDetailQueries {
		var data struct {
			Job json.RawMessage `json:"job"`
		}
		query := fmt.Sprintf("query { job(id: %d) { %s } }", id, fields)
		if lastErr = api.graphQL(ctx, query, nil, &data); lastErr == nil {
			detail.Parts["job"] = data.Job
			break
		}
	}
	if lastErr != nil {
		detail.Errors["job"] = lastErr.Error()
	}
	api.jobSummary(ctx, id, detail)
	var events struct {
		JobEvents json.RawMessage `json:"jobEvents"`
	}
	// Builds before the limit argument answer the whole list, which a job
	// short enough to be on such a build keeps small.
	for _, query := range []string{
		fmt.Sprintf("query { jobEvents(jobId: %d, limit: %d) { kind message timestamp fileId } }", id, weaverJobDetailEventLimit),
		fmt.Sprintf("query { jobEvents(jobId: %d) { kind message timestamp } }", id),
	} {
		if lastErr = api.graphQL(ctx, query, nil, &events); lastErr == nil {
			detail.Parts["job_events"] = events.JobEvents
			return
		}
	}
	detail.Errors["job_events"] = lastErr.Error()
}
