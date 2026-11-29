package clientadapter

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/scryer-media/usenet-bench/internal/benchmark"
)

type productAPI interface {
	waitReady(context.Context) (string, error)
	queue(context.Context, string, string, queueOptions) (string, error)
	waitComplete(context.Context, string, time.Duration) (time.Time, error)
	observe(context.Context, []string) (map[string]jobObservation, error)
}

type queueOptions struct {
	submissionName string
	forceAccept    bool
}

func (options queueOptions) filename(nzbPath string) string {
	if strings.TrimSpace(options.submissionName) != "" {
		return options.submissionName
	}
	return filepath.Base(nzbPath)
}

type jobObservationState uint8

const (
	jobUnknown jobObservationState = iota
	jobQueued
	jobActive
	jobComplete
	jobFailed
)

type jobObservation struct {
	state  jobObservationState
	status string
	// pendingAt, when set, is a later instant than the start of the whole
	// observation at which the job was still not observable as terminal. An
	// observer that makes more than one request sets it to the start of the
	// request that would have shown the job terminal, so the terminal lower
	// bound does not also carry the round trips that came before it. On a
	// terminal observation it is the start of the request, within the same
	// observation, that still showed the job pending.
	pendingAt time.Time
	// working is set when the client puts the job in a state only the job
	// being worked on can be in: past its download (verifying, repairing,
	// unpacking, moving), or in SABnzbd's history without a verdict. A
	// queued job behind it never is, whatever status word the client gives.
	working bool
	// partial is set on a failed observation the client itself calls a
	// partial delivery: Weaver 0.17+ shows such a job as FAILED in its status
	// and as PARTIAL in its outcome. Callers that do not model a partial
	// delivery keep seeing a failure.
	partial bool
}

// pendingSince returns the lower bound a non-terminal observation supports.
func (observation jobObservation) pendingSince(requestStartedAt time.Time) time.Time {
	if observation.pendingAt.After(requestStartedAt) {
		return observation.pendingAt
	}
	return requestStartedAt
}

// terminalLowerBound returns the lower bound a terminal observation supports:
// the previous one, unless this observation itself saw the job pending later.
func (observation jobObservation) terminalLowerBound(previous time.Time) time.Time {
	if observation.pendingAt.After(previous) {
		return observation.pendingAt
	}
	return previous
}

func classifyLiveStatus(status string) jobObservation {
	normalized := strings.ToUpper(strings.TrimSpace(status))
	switch normalized {
	case "":
		return jobObservation{state: jobUnknown}
	case "QUEUED", "PAUSED":
		return jobObservation{state: jobQueued, status: status}
	default:
		return jobObservation{state: jobActive, status: status, working: workingStatus(status)}
	}
}

// workingStatus reports a status word that names a stage after a job's
// download: SABnzbd's QuickCheck, Verifying, Repairing, Extracting, Moving and
// Running, and Weaver's verify, repair, extract, move and post-processing
// states, queued or running. Only a job whose own download has ended is in
// one. A word that could also describe a job waiting its turn (SABnzbd's
// Downloading, which it gives every job in its queue) is not on the list.
func workingStatus(status string) bool {
	normalized := strings.NewReplacer("_", "", "-", "", " ", "").Replace(strings.ToUpper(strings.TrimSpace(status)))
	switch normalized {
	case "QUICKCHECK", "VERIFYING", "REPAIRING", "QUEUEDREPAIR", "EXTRACTING", "QUEUEDEXTRACT",
		"MOVING", "RUNNING", "QUEUEDPOSTPROCESSING", "POSTPROCESSING":
		return true
	}
	return false
}

func stringSet(values []string) map[string]bool {
	set := make(map[string]bool, len(values))
	for _, value := range values {
		set[value] = true
	}
	return set
}

// API is the product-neutral public-control-plane adapter shared by the
// Docker and native launchers. It deliberately exposes only readiness, NZB
// submission, and terminal completion; no client-specific fast path leaks
// into the benchmark contract.
type API struct {
	product productAPI
}

func NewAPI(client benchmark.Client, endpoint string) (*API, error) {
	var product productAPI
	switch client {
	case benchmark.SABnzbd:
		product = &sabAPI{baseURL: endpoint, client: &http.Client{Timeout: 30 * time.Second}}
	case benchmark.NZBGet:
		product = &nzbgetAPI{baseURL: endpoint, client: &http.Client{Timeout: 30 * time.Second}}
	case benchmark.NZBFast:
		// nzbfast serves the SABnzbd control API, so it is driven through the
		// same requests SABnzbd is rather than through a fast path of its own.
		product = &sabAPI{baseURL: endpoint, client: &http.Client{Timeout: 30 * time.Second}, dialect: sabDialectNZBFast}
	case benchmark.Weaver:
		jar, err := cookiejar.New(nil)
		if err != nil {
			return nil, fmt.Errorf("create Weaver session cookie jar: %w", err)
		}
		product = &weaverAPI{baseURL: endpoint, client: &http.Client{Timeout: 30 * time.Second, Jar: jar}}
	default:
		return nil, fmt.Errorf("unsupported client %q", client)
	}
	return &API{product: product}, nil
}

func (api *API) WaitReady(ctx context.Context) (string, error) {
	return api.product.waitReady(ctx)
}

func (api *API) Queue(ctx context.Context, nzbPath, archivePassword string) (string, error) {
	return api.product.queue(ctx, nzbPath, archivePassword, queueOptions{})
}

// QueueTiming bounds a public API submission with timestamps captured by the
// launcher immediately before the request and after the accepted response.
type QueueTiming struct {
	JobID               string
	SubmissionStartedAt time.Time
	AcceptedAt          time.Time
}

// QueueWithTiming queues one NZB and records the actual public API submission
// interval. It is intended for adapters that must preserve queue-acceptance
// timing rather than infer it from a later poll.
func (api *API) QueueWithTiming(ctx context.Context, nzbPath, archivePassword string) (QueueTiming, error) {
	// Preserve monotonic readings until every elapsed counter has been captured.
	timing := QueueTiming{SubmissionStartedAt: time.Now()}
	jobID, err := api.Queue(ctx, nzbPath, archivePassword)
	timing.AcceptedAt = time.Now()
	if err != nil {
		return QueueTiming{}, err
	}
	timing.JobID = jobID
	return timing, nil
}

// TerminalObservation records the honest interval in which terminal status
// first became observable through the public client API.
type TerminalObservation struct {
	LowerBound time.Time
	ObservedAt time.Time
}

// TerminalFailureError reports that the client itself moved a job to a failed
// terminal state. It is not a harness error: the run happened, the client
// answered, and the answer was failure. Lanes that own a did-not-finish
// artifact shape should record the job as failed rather than abandoning the
// suite, which is why the failure is a distinguishable type rather than a
// formatted string.
type TerminalFailureError struct {
	JobID  string
	Status string
}

func (err *TerminalFailureError) Error() string {
	return fmt.Sprintf("client job %s terminal status %q", err.JobID, err.Status)
}

// WaitCompleteWithObservation polls the public API and retains the previous
// confirmed non-terminal observation as the terminal lower bound. Callers can
// therefore report uncertainty without substituting a nominal poll interval.
func (api *API) WaitCompleteWithObservation(ctx context.Context, jobID string, interval time.Duration, submissionStartedAt time.Time) (TerminalObservation, error) {
	lowerBound := submissionStartedAt
	for {
		requestStartedAt := time.Now()
		observations, err := api.product.observe(ctx, []string{jobID})
		observedAt := time.Now()
		if err != nil {
			return TerminalObservation{LowerBound: lowerBound, ObservedAt: observedAt}, err
		}
		observation, found := observations[jobID]
		if found {
			switch observation.state {
			case jobComplete:
				return TerminalObservation{LowerBound: observation.terminalLowerBound(lowerBound), ObservedAt: observedAt}, nil
			case jobFailed:
				// The observation is returned alongside the error: the client
				// reached a terminal state and the timing up to it is real, so
				// a lane that can record a did-not-finish job has everything
				// it needs to record one.
				return TerminalObservation{LowerBound: observation.terminalLowerBound(lowerBound), ObservedAt: observedAt}, &TerminalFailureError{JobID: jobID, Status: observation.status}
			case jobQueued, jobActive:
				lowerBound = observation.pendingSince(requestStartedAt)
			}
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return TerminalObservation{LowerBound: lowerBound, ObservedAt: time.Now()}, ctx.Err()
		case <-timer.C:
		}
	}
}

func (api *API) WaitComplete(ctx context.Context, jobID string, interval time.Duration) (time.Time, error) {
	return api.product.waitComplete(ctx, jobID, interval)
}

func newProductAPI(cfg Config, endpoint string) (productAPI, error) {
	api, err := NewAPI(cfg.Client, endpoint)
	if err != nil {
		return nil, err
	}
	return api.product, nil
}

// sabDialect names which product is answering the SABnzbd control API. The
// requests are the same for both; what differs is where the product states its
// own version and what it may do with a submission it takes for a duplicate.
type sabDialect uint8

const (
	sabDialectSABnzbd sabDialect = iota
	sabDialectNZBFast
)

type sabAPI struct {
	baseURL string
	client  *http.Client
	dialect sabDialect
}

func (api *sabAPI) productName() string {
	if api.dialect == sabDialectNZBFast {
		return "nzbfast"
	}
	return "SABnzbd"
}

func (api *sabAPI) waitReady(ctx context.Context) (string, error) {
	var response struct {
		Version string `json:"version"`
		NZBFast string `json:"nzbfast"`
	}
	if err := api.get(ctx, "version", nil, &response); err != nil {
		return "", err
	}
	version := response.Version
	if api.dialect == sabDialectNZBFast {
		// `version` is the SABnzbd release nzbfast presents itself as to
		// Sonarr and Radarr; its own release is stated beside it.
		version = response.NZBFast
	}
	if strings.TrimSpace(version) == "" {
		return "", fmt.Errorf("%s version response was empty", api.productName())
	}
	return strings.TrimSpace(version), nil
}

func (api *sabAPI) queue(ctx context.Context, nzbPath, archivePassword string, options queueOptions) (string, error) {
	file, err := os.Open(nzbPath)
	if err != nil {
		return "", fmt.Errorf("open NZB: %w", err)
	}
	defer file.Close()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("name", options.filename(nzbPath))
	if err != nil {
		return "", fmt.Errorf("create %s NZB request: %w", api.productName(), err)
	}
	if _, err := io.Copy(part, file); err != nil {
		return "", fmt.Errorf("copy NZB into %s request: %w", api.productName(), err)
	}
	if err := writer.Close(); err != nil {
		return "", fmt.Errorf("close %s NZB request: %w", api.productName(), err)
	}
	params := url.Values{"mode": {"addfile"}, "output": {"json"}, "apikey": {apiKey}}
	if options.forceAccept {
		// SABnzbd's addfile API has no force-duplicate switch. An explicit NZB
		// name becomes the job name used by its duplicate matcher, so the twenty
		// intentionally identical uploads remain distinct queue entries.
		params.Set("nzbname", strings.TrimSuffix(options.filename(nzbPath), filepath.Ext(options.filename(nzbPath))))
	}
	if archivePassword != "" {
		params.Set("password", archivePassword)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, api.apiURL(params), &body)
	if err != nil {
		return "", fmt.Errorf("build %s queue request: %w", api.productName(), err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	var response struct {
		Status bool     `json:"status"`
		NZOIDs []string `json:"nzo_ids"`
		Held   []string `json:"held"`
		Error  string   `json:"error"`
	}
	if err := decodeJSON(api.client, req, &response); err != nil {
		return "", fmt.Errorf("queue NZB in %s: %w", api.productName(), err)
	}
	if !response.Status || len(response.NZOIDs) != 1 || strings.TrimSpace(response.NZOIDs[0]) == "" {
		if reason := strings.TrimSpace(response.Error); reason != "" {
			return "", fmt.Errorf("%s did not accept exactly one queued NZB: %s", api.productName(), reason)
		}
		return "", fmt.Errorf("%s did not accept exactly one queued NZB", api.productName())
	}
	if len(response.Held) > 0 {
		// nzbfast answers an accepted submission it takes for a duplicate
		// with the job parked rather than queued. A parked job never runs, so
		// waiting on it would time a hold instead of a download. It is the
		// client refusing to run this workload, which is a result about the
		// client -- so it is raised as a refusal the controller records as a
		// did-not-finish, not as a harness failure that discards the phase.
		return "", &SubmissionRefusedError{
			Client: api.productName(),
			Reason: fmt.Sprintf("%s parked the queued NZB as a held duplicate instead of running it", api.productName()),
		}
	}
	return response.NZOIDs[0], nil
}

func (api *sabAPI) waitComplete(ctx context.Context, nzoID string, interval time.Duration) (time.Time, error) {
	return waitForTerminal(ctx, interval, func(ctx context.Context) (bool, error) {
		var response struct {
			History struct {
				Slots []map[string]any `json:"slots"`
			} `json:"history"`
		}
		if err := api.get(ctx, "history", url.Values{"limit": {"100"}}, &response); err != nil {
			return false, err
		}
		for _, slot := range response.History.Slots {
			if fieldString(slot, "nzo_id") != nzoID {
				continue
			}
			status := strings.ToLower(fieldString(slot, "status"))
			switch {
			case strings.Contains(status, "complete") || strings.Contains(status, "success"):
				return true, nil
			case strings.Contains(status, "fail"), strings.Contains(status, "delete"), strings.Contains(status, "abort"):
				return false, fmt.Errorf("%s history status %q", api.productName(), fieldString(slot, "status"))
			}
		}
		return false, nil
	})
}

func (api *sabAPI) observe(ctx context.Context, jobIDs []string) (map[string]jobObservation, error) {
	wanted := stringSet(jobIDs)
	// History comes first because SABnzbd lists a job as terminal only
	// there. A history answer without a terminal entry shows the job was
	// not yet terminal at some instant after this request started.
	observations, err := api.observeHistory(ctx, jobIDs, wanted)
	if err != nil {
		return nil, err
	}
	// A job SABnzbd has moved into history never returns to the queue, so
	// once history lists every job the queue has nothing left to say. Not
	// asking keeps its round trip out of the terminal window, which is where
	// a job spends its last polls: post-processing, then complete.
	if len(observations) == len(wanted) {
		return observations, nil
	}

	var queueResponse struct {
		Queue struct {
			Slots []map[string]any `json:"slots"`
		} `json:"queue"`
	}
	queueRequestedAt := time.Now()
	if err := api.get(ctx, "queue", nil, &queueResponse); err != nil {
		return nil, fmt.Errorf("observe %s queue: %w", api.productName(), err)
	}
	var pastDownload []string
	for _, slot := range queueResponse.Queue.Slots {
		id := fieldString(slot, "nzo_id")
		if !wanted[id] {
			continue
		}
		if _, inHistory := observations[id]; inHistory {
			continue
		}
		status := fieldString(slot, "status")
		observation := classifyLiveStatus(status)
		if observation.state == jobQueued || observation.state == jobActive {
			// Listed in the queue, the job was not terminal when SABnzbd
			// built this answer, which is after the request started.
			observation.pendingAt = queueRequestedAt
		}
		if sabQueueStatusPastDownload(status) {
			pastDownload = append(pastDownload, id)
		}
		observations[id] = observation
	}
	if len(pastDownload) == 0 {
		return observations, nil
	}
	// A job the queue shows past its download is about to move to history,
	// and a post with nothing to unpack gets there before the next poll
	// with no post-processing row in between: waiting out the poll interval
	// would put the whole interval and both round trips inside the terminal
	// window. Ask history again at once instead. A job it now lists as
	// terminal was pending when the queue request started, and one it lists
	// post-processing was pending when this request started.
	rechecked, err := api.observeHistory(ctx, pastDownload, stringSet(pastDownload))
	if err != nil {
		return nil, err
	}
	for id, observation := range rechecked {
		if observation.state == jobComplete || observation.state == jobFailed {
			observation.pendingAt = queueRequestedAt
		}
		observations[id] = observation
	}
	return observations, nil
}

// sabQueueStatusPastDownload reports whether a queue status is one SABnzbd
// shows only after the job's articles are all downloaded: quick-check,
// verification, repair, unpacking, moving, or the completed-awaiting-history
// state.
func sabQueueStatusPastDownload(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "", "QUEUED", "PAUSED", "DOWNLOADING", "FETCHING", "GRABBING", "CHECKING":
		return false
	default:
		return true
	}
}

// observeHistory asks SABnzbd's history for the jobs being waited on. Asking
// for just those keeps a busy SABnzbd from building a hundred unrelated rows
// on every poll; the slots are still matched here, so an answer that ignores
// the filter is merely larger.
func (api *sabAPI) observeHistory(ctx context.Context, jobIDs []string, wanted map[string]bool) (map[string]jobObservation, error) {
	observations := make(map[string]jobObservation, len(jobIDs))
	var historyResponse struct {
		History struct {
			Slots []map[string]any `json:"slots"`
		} `json:"history"`
	}
	historyLimit := len(jobIDs)
	if historyLimit < 100 {
		historyLimit = 100
	}
	historyRequestedAt := time.Now()
	historyQuery := url.Values{
		"limit":   {strconv.Itoa(historyLimit)},
		"nzo_ids": {strings.Join(jobIDs, ",")},
	}
	if err := api.get(ctx, "history", historyQuery, &historyResponse); err != nil {
		return nil, fmt.Errorf("observe %s history: %w", api.productName(), err)
	}
	for _, slot := range historyResponse.History.Slots {
		id := fieldString(slot, "nzo_id")
		if !wanted[id] {
			continue
		}
		status := fieldString(slot, "status")
		normalized := strings.ToLower(status)
		switch {
		case strings.Contains(normalized, "complete"), strings.Contains(normalized, "success"):
			observations[id] = jobObservation{state: jobComplete, status: status}
		case strings.Contains(normalized, "fail"), strings.Contains(normalized, "delete"), strings.Contains(normalized, "abort"):
			observations[id] = jobObservation{state: jobFailed, status: status}
		default:
			// SABnzbd lists a job in its history only once its download has
			// ended, so a row there without a verdict is this job being
			// post-processed, or waiting for it.
			observations[id] = jobObservation{state: jobActive, status: status, pendingAt: historyRequestedAt, working: true}
		}
	}
	return observations, nil
}

func (api *sabAPI) get(ctx context.Context, mode string, extra url.Values, target any) error {
	params := url.Values{"mode": {mode}, "output": {"json"}, "apikey": {apiKey}}
	for key, values := range extra {
		params[key] = append([]string(nil), values...)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, api.apiURL(params), nil)
	if err != nil {
		return err
	}
	return decodeJSON(api.client, req, target)
}

func (api *sabAPI) apiURL(params url.Values) string {
	return strings.TrimRight(api.baseURL, "/") + "/api?" + params.Encode()
}

type nzbgetAPI struct {
	baseURL string
	client  *http.Client
}

type nzbgetPPParameter map[string]string

func nzbgetPPParameters(archivePassword string) []nzbgetPPParameter {
	parameters := make([]nzbgetPPParameter, 0, 1)
	if archivePassword != "" {
		parameters = append(parameters, nzbgetPPParameter{"*Unpack:Password": archivePassword})
	}
	return parameters
}

func (api *nzbgetAPI) waitReady(ctx context.Context) (string, error) {
	var raw json.RawMessage
	if err := api.rpc(ctx, "version", nil, &raw); err != nil {
		return "", err
	}
	var version string
	if err := json.Unmarshal(raw, &version); err != nil || strings.TrimSpace(version) == "" {
		return "", fmt.Errorf("NZBGet version response was invalid")
	}
	if err := api.checkNotPaused(ctx); err != nil {
		return "", err
	}
	return version, nil
}

// nzbgetPauseFlags are the switches that each stop NZBGet fetching anything.
var nzbgetPauseFlags = []string{"DownloadPaused", "ServerPaused", "Download2Paused"}

// checkNotPaused is what makes answering the API mean ready to download.
// NZBGet pauses every activity when it rejects one line of its configuration
// -- a setting a newer release renamed is enough -- and then goes on starting,
// serving its API and accepting NZBs. Without this the run reads as healthy,
// downloads nothing, and ends at its deadline having measured a pause.
func (api *nzbgetAPI) checkNotPaused(ctx context.Context) error {
	var raw json.RawMessage
	if err := api.rpc(ctx, "status", nil, &raw); err != nil {
		return fmt.Errorf("read NZBGet status: %w", err)
	}
	var status map[string]any
	if err := json.Unmarshal(raw, &status); err != nil {
		return fmt.Errorf("NZBGet status response was invalid")
	}
	var paused []string
	for _, flag := range nzbgetPauseFlags {
		if value, ok := status[flag].(bool); ok && value {
			paused = append(paused, flag)
		}
	}
	if len(paused) == 0 {
		return nil
	}
	return fmt.Errorf("NZBGet is up but paused (%s); it pauses everything when it rejects a configuration line, so check its log for an \"Invalid option\" error rather than waiting for a download that will not start", strings.Join(paused, ", "))
}

func (api *nzbgetAPI) queue(ctx context.Context, nzbPath, archivePassword string, options queueOptions) (string, error) {
	contents, err := os.ReadFile(nzbPath)
	if err != nil {
		return "", fmt.Errorf("read NZB: %w", err)
	}
	parameters := nzbgetPPParameters(archivePassword)
	dupeMode := "SCORE"
	if options.forceAccept {
		dupeMode = "FORCE"
	}
	params := nzbgetAppendParameters(options.filename(nzbPath), contents, parameters, dupeMode)
	var raw json.RawMessage
	if err := api.rpc(ctx, "append", params, &raw); err != nil {
		return "", fmt.Errorf("queue NZB in NZBGet: %w", err)
	}
	var id json.Number
	if err := json.Unmarshal(raw, &id); err != nil {
		return "", fmt.Errorf("NZBGet append did not return a numeric queue id")
	}
	parsed, err := strconv.ParseInt(id.String(), 10, 64)
	if err != nil || parsed < 1 {
		return "", fmt.Errorf("NZBGet append returned invalid queue id %q", id.String())
	}
	return id.String(), nil
}

func nzbgetAppendParameters(filename string, contents []byte, parameters []nzbgetPPParameter, dupeMode string) []any {
	return []any{
		filename,
		base64.StdEncoding.EncodeToString(contents),
		"", 0, false, false, "", 0, dupeMode, false, parameters,
	}
}

func (api *nzbgetAPI) waitComplete(ctx context.Context, nzbID string, interval time.Duration) (time.Time, error) {
	return waitForTerminal(ctx, interval, func(ctx context.Context) (bool, error) {
		var raw json.RawMessage
		if err := api.rpc(ctx, "history", nil, &raw); err != nil {
			return false, err
		}
		var records []map[string]any
		if err := json.Unmarshal(raw, &records); err != nil {
			return false, fmt.Errorf("decode NZBGet history: %w", err)
		}
		for _, record := range records {
			if fieldString(record, "NZBID") != nzbID {
				continue
			}
			status := strings.ToUpper(fieldString(record, "Status"))
			if nzbgetHistoryComplete(status) && !nzbgetHistoryFailed(record, status) {
				return true, nil
			}
			// A history record is terminal in NZBGet. Anything that is not an
			// unqualified success (FAILURE/*, DELETED/*, WARNING/*, or a failed
			// granular stage) ends the run instead of polling until timeout.
			return false, fmt.Errorf("NZBGet history status %q", fieldString(record, "Status"))
		}
		return false, nil
	})
}

func (api *nzbgetAPI) observe(ctx context.Context, jobIDs []string) (map[string]jobObservation, error) {
	wanted := stringSet(jobIDs)
	observations := make(map[string]jobObservation, len(jobIDs))
	var raw json.RawMessage
	if err := api.rpc(ctx, "listgroups", nil, &raw); err != nil {
		return nil, fmt.Errorf("observe NZBGet queue: %w", err)
	}
	var groups []map[string]any
	if err := json.Unmarshal(raw, &groups); err != nil {
		return nil, fmt.Errorf("decode NZBGet queue: %w", err)
	}
	for _, group := range groups {
		id := fieldString(group, "NZBID")
		if wanted[id] {
			observations[id] = classifyLiveStatus(fieldString(group, "Status"))
		}
	}

	if err := api.rpc(ctx, "history", nil, &raw); err != nil {
		return nil, fmt.Errorf("observe NZBGet history: %w", err)
	}
	var records []map[string]any
	if err := json.Unmarshal(raw, &records); err != nil {
		return nil, fmt.Errorf("decode NZBGet history: %w", err)
	}
	for _, record := range records {
		id := fieldString(record, "NZBID")
		if !wanted[id] {
			continue
		}
		status := strings.ToUpper(fieldString(record, "Status"))
		switch {
		case nzbgetHistoryFailed(record, status):
			observations[id] = jobObservation{state: jobFailed, status: fieldString(record, "Status")}
		case nzbgetHistoryComplete(status):
			observations[id] = jobObservation{state: jobComplete, status: fieldString(record, "Status")}
		default:
			// History entries are terminal; a WARNING/* record with clean
			// granular stages is still not a benchmark success.
			observations[id] = jobObservation{state: jobFailed, status: fieldString(record, "Status")}
		}
	}
	return observations, nil
}

func nzbgetHistoryComplete(status string) bool {
	return strings.HasPrefix(status, "SUCCESS") || status == "COMPLETED" || status == "COMPLETE"
}

func (api *nzbgetAPI) rpc(ctx context.Context, method string, params any, target *json.RawMessage) error {
	payload, err := json.Marshal(struct {
		Version string `json:"version"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
		ID      string `json:"id"`
	}{Version: "2.0", Method: method, Params: params, ID: "nntpbench"})
	if err != nil {
		return fmt.Errorf("encode NZBGet RPC request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(api.baseURL, "/")+"/jsonrpc", bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build NZBGet RPC request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(controlUsername, apiKey)
	var response struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := decodeJSON(api.client, req, &response); err != nil {
		return err
	}
	if response.Error != nil {
		return fmt.Errorf("NZBGet RPC %s failed (%d): %s", method, response.Error.Code, response.Error.Message)
	}
	if len(response.Result) == 0 || string(response.Result) == "null" {
		return fmt.Errorf("NZBGet RPC %s returned no result", method)
	}
	*target = response.Result
	return nil
}

func nzbgetHistoryFailed(record map[string]any, status string) bool {
	if strings.Contains(status, "FAIL") || strings.Contains(status, "DELETE") || strings.Contains(status, "BAD") {
		return true
	}
	for _, field := range []string{"DeleteStatus", "ParStatus", "UnpackStatus", "MoveStatus", "ScriptStatus"} {
		value := strings.ToUpper(fieldString(record, field))
		if value != "" && value != "SUCCESS" && value != "NONE" {
			return true
		}
	}
	return false
}

type weaverAPI struct {
	baseURL string
	client  *http.Client
	// noOutcome is set once Weaver answers that a job has no outcome field:
	// a release before 0.17, which shows a partial delivery only as FAILED.
	noOutcome atomic.Bool
}

func (api *weaverAPI) waitReady(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(api.baseURL, "/")+"/", nil)
	if err != nil {
		return "", fmt.Errorf("build Weaver session request: %w", err)
	}
	response, err := api.client.Do(req)
	if err != nil {
		return "", err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1024))
	_ = response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return "", fmt.Errorf("Weaver session endpoint returned HTTP %d", response.StatusCode)
	}
	// `version` is the running binary's Cargo package version. Returning it
	// lets the launchers reconcile the declared client version for Weaver
	// exactly as they already do for SABnzbd and NZBGet.
	var data struct {
		Version string `json:"version"`
	}
	if err := api.graphQL(ctx, "query { version }", nil, &data); err != nil {
		return "", err
	}
	if strings.TrimSpace(data.Version) == "" {
		return "", fmt.Errorf("Weaver GraphQL readiness query returned no version")
	}
	return strings.TrimSpace(data.Version), nil
}

func (api *weaverAPI) queue(ctx context.Context, nzbPath, archivePassword string, options queueOptions) (string, error) {
	contents, err := os.ReadFile(nzbPath)
	if err != nil {
		return "", fmt.Errorf("read NZB: %w", err)
	}
	input := map[string]any{
		"nzbBase64": base64.StdEncoding.EncodeToString(contents),
		"filename":  options.filename(nzbPath),
	}
	if archivePassword != "" {
		input["password"] = archivePassword
	}
	if options.forceAccept {
		input["force"] = true
	}
	var data struct {
		SubmitNZB struct {
			Accepted  bool            `json:"accepted"`
			Status    string          `json:"status"`
			JobID     json.RawMessage `json:"jobId"`
			ErrorCode string          `json:"errorCode"`
			Message   string          `json:"message"`
			Item      *struct {
				ID json.RawMessage `json:"id"`
			} `json:"item"`
		} `json:"submitNzb"`
	}
	query := "mutation Submit($input: SubmitNzbInput!) { submitNzb(input: $input) { accepted status jobId errorCode message item { id } } }"
	if err := api.graphQL(ctx, query, map[string]any{"input": input}, &data); err != nil {
		return "", fmt.Errorf("queue NZB in Weaver: %w", err)
	}
	if !data.SubmitNZB.Accepted {
		reason := strings.TrimSpace(strings.Join([]string{data.SubmitNZB.Status, data.SubmitNZB.ErrorCode, data.SubmitNZB.Message}, " "))
		if reason == "" {
			reason = "no reason reported"
		}
		return "", fmt.Errorf("Weaver did not accept queued NZB: %s", reason)
	}
	rawID := data.SubmitNZB.JobID
	if data.SubmitNZB.Item != nil && len(data.SubmitNZB.Item.ID) > 0 {
		rawID = data.SubmitNZB.Item.ID
	}
	id, err := numericID(rawID)
	if err != nil {
		return "", fmt.Errorf("Weaver submission id: %w", err)
	}
	return id, nil
}

func (api *weaverAPI) waitComplete(ctx context.Context, jobID string, interval time.Duration) (time.Time, error) {
	return waitForTerminal(ctx, interval, func(ctx context.Context) (bool, error) {
		var data struct {
			Job *struct {
				Status string `json:"status"`
			} `json:"job"`
		}
		query := "query { job(id: " + jobID + ") { status } }"
		if err := api.graphQL(ctx, query, nil, &data); err != nil {
			return false, err
		}
		if data.Job == nil {
			return false, fmt.Errorf("Weaver job %s disappeared", jobID)
		}
		status := strings.ToUpper(data.Job.Status)
		switch {
		case strings.Contains(status, "COMPLETE") || strings.Contains(status, "SUCCESS"):
			return true, nil
		case strings.Contains(status, "FAIL"), strings.Contains(status, "CANCEL"), strings.Contains(status, "ERROR"):
			return false, fmt.Errorf("Weaver job status %q", data.Job.Status)
		default:
			return false, nil
		}
	})
}

func (api *weaverAPI) observe(ctx context.Context, jobIDs []string) (map[string]jobObservation, error) {
	data := map[string]*struct {
		Status string `json:"status"`
	}{}
	if err := weaverJobBatches(jobIDs, func(start int, batch []string) error {
		var query strings.Builder
		query.WriteString("query {")
		for offset, id := range batch {
			fmt.Fprintf(&query, " j%d: job(id: %s) { status }", start+offset, id)
		}
		query.WriteString(" }")
		var part map[string]*struct {
			Status string `json:"status"`
		}
		if err := api.graphQL(ctx, query.String(), nil, &part); err != nil {
			return err
		}
		for key, value := range part {
			data[key] = value
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("observe Weaver queue: %w", err)
	}
	observations := make(map[string]jobObservation, len(jobIDs))
	for index, id := range jobIDs {
		job := data[fmt.Sprintf("j%d", index)]
		if job == nil {
			continue
		}
		status := strings.ToUpper(job.Status)
		switch {
		case strings.Contains(status, "COMPLETE"), strings.Contains(status, "SUCCESS"):
			observations[id] = jobObservation{state: jobComplete, status: job.Status}
		case strings.Contains(status, "FAIL"), strings.Contains(status, "CANCEL"), strings.Contains(status, "ERROR"):
			observations[id] = jobObservation{state: jobFailed, status: job.Status}
		default:
			observations[id] = classifyLiveStatus(job.Status)
		}
	}
	if err := api.markPartial(ctx, observations); err != nil {
		return nil, err
	}
	return observations, nil
}

// markPartial asks Weaver for the outcome of each job it shows as failed, and
// marks the ones it calls a partial delivery. Only failed jobs are asked, so
// a poll that finds none costs nothing more. A Weaver without the outcome
// field says so once and is not asked again; its failures stay failures.
func (api *weaverAPI) markPartial(ctx context.Context, observations map[string]jobObservation) error {
	if api.noOutcome.Load() {
		return nil
	}
	var failed []string
	for id, observation := range observations {
		if observation.state == jobFailed {
			failed = append(failed, id)
		}
	}
	if len(failed) == 0 {
		return nil
	}
	sort.Strings(failed)
	return weaverJobBatches(failed, func(start int, batch []string) error {
		var query strings.Builder
		query.WriteString("query {")
		for offset, id := range batch {
			fmt.Fprintf(&query, " j%d: job(id: %s) { outcome }", start+offset, id)
		}
		query.WriteString(" }")
		var part map[string]*struct {
			Outcome *string `json:"outcome"`
		}
		if err := api.graphQL(ctx, query.String(), nil, &part); err != nil {
			if strings.Contains(err.Error(), `Unknown field "outcome"`) {
				api.noOutcome.Store(true)
				return nil
			}
			return fmt.Errorf("read Weaver job outcomes: %w", err)
		}
		for offset, id := range batch {
			job := part[fmt.Sprintf("j%d", start+offset)]
			if job == nil || job.Outcome == nil || !strings.EqualFold(*job.Outcome, "PARTIAL") {
				continue
			}
			observation := observations[id]
			observation.partial = true
			observations[id] = observation
		}
		return nil
	})
}

func (api *weaverAPI) graphQL(ctx context.Context, query string, variables any, target any) error {
	payload, err := json.Marshal(struct {
		Query     string `json:"query"`
		Variables any    `json:"variables,omitempty"`
	}{Query: query, Variables: variables})
	if err != nil {
		return fmt.Errorf("encode Weaver GraphQL request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(api.baseURL, "/")+"/graphql", bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build Weaver GraphQL request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	var response struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := decodeJSON(api.client, req, &response); err != nil {
		return err
	}
	if len(response.Errors) > 0 {
		return fmt.Errorf("Weaver GraphQL error: %s", response.Errors[0].Message)
	}
	if len(response.Data) == 0 || string(response.Data) == "null" {
		return fmt.Errorf("Weaver GraphQL returned no data")
	}
	if err := json.Unmarshal(response.Data, target); err != nil {
		return fmt.Errorf("decode Weaver GraphQL data: %w", err)
	}
	return nil
}

func decodeJSON(client *http.Client, request *http.Request, target any) error {
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4<<10))
		return fmt.Errorf("HTTP %d", response.StatusCode)
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, 64<<20))
	decoder.UseNumber()
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("decode JSON response: %w", err)
	}
	return nil
}

func waitForTerminal(ctx context.Context, interval time.Duration, check func(context.Context) (bool, error)) (time.Time, error) {
	for {
		complete, err := check(ctx)
		if err != nil {
			return time.Time{}, err
		}
		if complete {
			return time.Now().Round(0).UTC(), nil
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return time.Time{}, ctx.Err()
		case <-timer.C:
		}
	}
}

func fieldString(fields map[string]any, name string) string {
	normalized := normalizeField(name)
	for key, value := range fields {
		if normalizeField(key) != normalized {
			continue
		}
		switch typed := value.(type) {
		case string:
			return typed
		case json.Number:
			return typed.String()
		case float64:
			return strconv.FormatInt(int64(typed), 10)
		}
	}
	return ""
}

func normalizeField(value string) string {
	value = strings.ToLower(value)
	value = strings.ReplaceAll(value, "_", "")
	return strings.ReplaceAll(value, "-", "")
}

func numericID(raw json.RawMessage) (string, error) {
	var value json.Number
	if err := json.Unmarshal(raw, &value); err == nil {
		if _, err := strconv.ParseUint(value.String(), 10, 64); err == nil {
			return value.String(), nil
		}
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		if _, err := strconv.ParseUint(text, 10, 64); err == nil {
			return text, nil
		}
	}
	return "", fmt.Errorf("expected positive numeric id")
}

// SubmissionRefusedError is a client declining to run a submission it
// accepted the bytes of. It is a client outcome, not a harness fault: the
// adapter started, the client answered, and what it answered was no. The
// controller records it as a did-not-finish with the client's own reason, the
// way it records a client that failed a job or never reached a terminal
// state, rather than failing the whole phase and discarding the other
// clients' measurements alongside it.
//
// The case this exists for is nzbfast's duplicate hold: it parks an NZB whose
// content it has seen before, which the interleaved and repeated lanes submit
// by design. Treating that as a harness failure threw away every other client
// in the phase over one client's policy.
type SubmissionRefusedError struct {
	Client string
	Reason string
}

func (e *SubmissionRefusedError) Error() string {
	return e.Reason
}

// weaverJobsPerQuery keeps an aliased per-job query under Weaver's GraphQL
// complexity limit (512): each job field costs about three, so a whole queue of
// hundreds of jobs is asked in batches.
const weaverJobsPerQuery = 100

// weaverJobBatches checks every id is a Weaver job id, then calls ask with each
// batch and the index of its first id, so aliases stay unique across batches.
func weaverJobBatches(jobIDs []string, ask func(start int, batch []string) error) error {
	for _, id := range jobIDs {
		if _, err := strconv.ParseUint(id, 10, 64); err != nil {
			return fmt.Errorf("invalid Weaver job id %q", id)
		}
	}
	for start := 0; start < len(jobIDs); start += weaverJobsPerQuery {
		end := min(start+weaverJobsPerQuery, len(jobIDs))
		if err := ask(start, jobIDs[start:end]); err != nil {
			return err
		}
	}
	return nil
}
