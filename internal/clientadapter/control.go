package clientadapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// JobState is a job's state as a caller driving a held client sees it.
type JobState string

const (
	JobStateUnknown  JobState = "unknown"
	JobStateQueued   JobState = "queued"
	JobStateActive   JobState = "active"
	JobStateComplete JobState = "complete"
	JobStateFailed   JobState = "failed"
	// JobStatePartial is a job the client ended as a partial delivery: some
	// usable output, not all of it. Only Weaver 0.17+ says so; it is neither
	// a completion nor a failure.
	JobStatePartial JobState = "partial"
)

// JobStatus is one job's observed state. DownloadedBytes is the client's own
// count of the job's downloaded bytes, or -1 when it does not say.
//
// Started is true once the client shows that this job itself is being worked
// on: its own downloaded bytes are above zero, or it is in a state only the
// job being worked on can be in. State alone does not say so: SABnzbd reports
// every job in its queue as Downloading, the ones waiting behind the running
// job included. Only a client that gives no per-job progress at all is taken
// at its word that an active job has started.
type JobStatus struct {
	State           JobState
	Status          string
	DownloadedBytes int64
	Started         bool
}

// jobController is what a product offers a caller that drives its queue:
// per-job download progress and removal of a job with its files.
type jobController interface {
	progress(ctx context.Context, jobIDs []string) (map[string]int64, error)
	remove(ctx context.Context, jobID string) error
}

// Submit queues one NZB under name. Duplicate detection is bypassed, as a
// fresh client per job would never see a duplicate; a client that still
// declines the job returns a *SubmissionRefusedError.
func (api *API) Submit(ctx context.Context, nzbPath, name string) (string, error) {
	return api.product.queue(ctx, nzbPath, "", queueOptions{submissionName: name, forceAccept: true})
}

// Observe reports the state of each job, classified exactly as the queue
// monitor classifies it, with the client's download progress where it gives
// one. A job the client does not list is absent from the answer.
func (api *API) Observe(ctx context.Context, jobIDs []string) (map[string]JobStatus, error) {
	observations, err := api.product.observe(ctx, jobIDs)
	if err != nil {
		return nil, err
	}
	var progress map[string]int64
	controller, reportsProgress := api.product.(jobController)
	if reportsProgress {
		if progress, err = controller.progress(ctx, jobIDs); err != nil {
			return nil, err
		}
	}
	statuses := make(map[string]JobStatus, len(observations))
	for id, observation := range observations {
		status := JobStatus{Status: observation.status, DownloadedBytes: -1}
		switch observation.state {
		case jobQueued:
			status.State = JobStateQueued
		case jobActive:
			status.State = JobStateActive
		case jobComplete:
			status.State = JobStateComplete
		case jobFailed:
			status.State = JobStateFailed
			if observation.partial {
				status.State = JobStatePartial
			}
		default:
			status.State = JobStateUnknown
		}
		if bytes, ok := progress[id]; ok {
			status.DownloadedBytes = bytes
		}
		status.Started = status.DownloadedBytes > 0 || observation.working ||
			(!reportsProgress && status.State == JobStateActive)
		statuses[id] = status
	}
	return statuses, nil
}

// Remove takes a job out of the client, queued, running or finished, and has
// the client delete its files.
func (api *API) Remove(ctx context.Context, jobID string) error {
	controller, ok := api.product.(jobController)
	if !ok {
		return fmt.Errorf("this client's adapter cannot remove jobs")
	}
	return controller.remove(ctx, jobID)
}

// SABnzbd's queue slot gives the job's size and what is left of it, in MB.
func (api *sabAPI) progress(ctx context.Context, jobIDs []string) (map[string]int64, error) {
	var response struct {
		Queue struct {
			Slots []map[string]any `json:"slots"`
		} `json:"queue"`
	}
	if err := api.get(ctx, "queue", url.Values{"nzo_ids": {strings.Join(jobIDs, ",")}}, &response); err != nil {
		return nil, fmt.Errorf("read %s queue progress: %w", api.productName(), err)
	}
	wanted := stringSet(jobIDs)
	progress := map[string]int64{}
	for _, slot := range response.Queue.Slots {
		id := fieldString(slot, "nzo_id")
		if !wanted[id] {
			continue
		}
		total, totalErr := strconv.ParseFloat(fieldString(slot, "mb"), 64)
		left, leftErr := strconv.ParseFloat(fieldString(slot, "mbleft"), 64)
		if totalErr != nil || leftErr != nil {
			continue
		}
		progress[id] = int64((total - left) * (1 << 20))
	}
	return progress, nil
}

// SABnzbd removes a queued or running job through the queue and a finished
// one through the history; del_files has it delete the job's folders. Asking
// both is harmless: each answers for a job it does not hold.
func (api *sabAPI) remove(ctx context.Context, jobID string) error {
	var queueResult, historyResult map[string]any
	queueErr := api.get(ctx, "queue", url.Values{"name": {"delete"}, "value": {jobID}, "del_files": {"1"}}, &queueResult)
	historyErr := api.get(ctx, "history", url.Values{"name": {"delete"}, "value": {jobID}, "del_files": {"1"}}, &historyResult)
	if queueErr != nil && historyErr != nil {
		return fmt.Errorf("remove %s job %s: %w", api.productName(), jobID, errors.Join(queueErr, historyErr))
	}
	return nil
}

// Weaver reports each job's downloaded bytes.
func (api *weaverAPI) progress(ctx context.Context, jobIDs []string) (map[string]int64, error) {
	data := map[string]*struct {
		DownloadedBytes json.Number `json:"downloadedBytes"`
	}{}
	if err := weaverJobBatches(jobIDs, func(start int, batch []string) error {
		var query strings.Builder
		query.WriteString("query {")
		for offset, id := range batch {
			fmt.Fprintf(&query, " j%d: job(id: %s) { downloadedBytes }", start+offset, id)
		}
		query.WriteString(" }")
		var part map[string]*struct {
			DownloadedBytes json.Number `json:"downloadedBytes"`
		}
		if err := api.graphQL(ctx, query.String(), nil, &part); err != nil {
			return err
		}
		for key, value := range part {
			data[key] = value
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read Weaver job progress: %w", err)
	}
	progress := map[string]int64{}
	for index, id := range jobIDs {
		job := data[fmt.Sprintf("j%d", index)]
		if job == nil {
			continue
		}
		if value, err := job.DownloadedBytes.Int64(); err == nil {
			progress[id] = value
		}
	}
	return progress, nil
}

// Weaver cancels a queued or running job, then deletes the job's history row
// with its files; a finished job only needs the second. Each step answers an
// error for a job in the other state, so only both failing is an error.
func (api *weaverAPI) remove(ctx context.Context, jobID string) error {
	if _, err := strconv.ParseUint(jobID, 10, 64); err != nil {
		return fmt.Errorf("invalid Weaver job id %q", jobID)
	}
	var cancelled map[string]any
	cancelErr := api.graphQL(ctx, "mutation { cancelJob(id: "+jobID+") }", nil, &cancelled)
	var deleted map[string]any
	deleteErr := api.graphQL(ctx, "mutation { deleteHistory(id: "+jobID+", deleteFiles: true) { id } }", nil, &deleted)
	if cancelErr != nil && deleteErr != nil {
		return fmt.Errorf("remove Weaver job %s: %w", jobID, errors.Join(cancelErr, deleteErr))
	}
	return nil
}

// extensionController is a client whose unwanted extension list can be
// replaced and read back through its public API.
type extensionController interface {
	setUnwantedExtensions(ctx context.Context, extensions []string) ([]string, error)
	unwantedExtensions(ctx context.Context) ([]string, error)
}

// SetUnwantedExtensions replaces the client's unwanted extension list and
// returns the list as the client saved it. An empty list turns the check
// off. Only Weaver has the setting.
func (api *API) SetUnwantedExtensions(ctx context.Context, extensions []string) ([]string, error) {
	controller, ok := api.product.(extensionController)
	if !ok {
		return nil, fmt.Errorf("this client's adapter cannot set an unwanted extension list")
	}
	return controller.setUnwantedExtensions(ctx, extensions)
}

// UnwantedExtensions reads the client's unwanted extension list.
func (api *API) UnwantedExtensions(ctx context.Context) ([]string, error) {
	controller, ok := api.product.(extensionController)
	if !ok {
		return nil, fmt.Errorf("this client's adapter cannot read an unwanted extension list")
	}
	return controller.unwantedExtensions(ctx)
}

// Weaver replaces the list with setUnacceptableExtensions, which answers the
// list as saved, normalized.
func (api *weaverAPI) setUnwantedExtensions(ctx context.Context, extensions []string) ([]string, error) {
	if extensions == nil {
		extensions = []string{}
	}
	var data struct {
		Saved []string `json:"setUnacceptableExtensions"`
	}
	query := "mutation SetUnwanted($extensions: [String!]!) { setUnacceptableExtensions(extensions: $extensions) }"
	if err := api.graphQL(ctx, query, map[string]any{"extensions": extensions}, &data); err != nil {
		return nil, fmt.Errorf("set Weaver unwanted extensions: %w", err)
	}
	if data.Saved == nil {
		return nil, fmt.Errorf("set Weaver unwanted extensions: the answer carried no list")
	}
	return data.Saved, nil
}

// Weaver's post-processing settings carry the list in force.
func (api *weaverAPI) unwantedExtensions(ctx context.Context) ([]string, error) {
	var data struct {
		Settings *struct {
			Extensions []string `json:"unacceptableExtensions"`
		} `json:"postProcessingSettings"`
	}
	if err := api.graphQL(ctx, "query { postProcessingSettings { unacceptableExtensions } }", nil, &data); err != nil {
		return nil, fmt.Errorf("read Weaver unwanted extensions: %w", err)
	}
	if data.Settings == nil || data.Settings.Extensions == nil {
		return nil, fmt.Errorf("read Weaver unwanted extensions: the answer carried no list")
	}
	return data.Settings.Extensions, nil
}
