package downloadoff

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/scryer-media/usenet-bench/internal/clientadapter"
)

// ClientDetail is the part of a client's own job report the results keep:
// failure text, and the article, repair and unpack evidence each client's
// public API exposes. The full report is in the profile.
type ClientDetail struct {
	// Captured is false when the adapter saved no report.
	Captured bool `json:"captured"`
	// Status is the client's own terminal status word.
	Status string `json:"status,omitempty"`
	// FailMessage is SABnzbd's fail_message or Weaver's job error.
	FailMessage string `json:"fail_message,omitempty"`
	// StageLog is SABnzbd's stage_log: verify, repair and unpack lines,
	// including its count of missing articles.
	StageLog []StageLogEntry `json:"stage_log,omitempty"`
	// TotalBytes and DownloadedBytes are the client's own byte counts.
	TotalBytes      *int64 `json:"total_bytes,omitempty"`
	DownloadedBytes *int64 `json:"downloaded_bytes,omitempty"`
	// Weaver: bytes it could not fetch, its health figure, and how much of
	// the optional recovery it pulled.
	FailedBytes                     *int64   `json:"failed_bytes,omitempty"`
	Health                          *float64 `json:"health,omitempty"`
	OptionalRecoveryBytes           *int64   `json:"optional_recovery_bytes,omitempty"`
	OptionalRecoveryDownloadedBytes *int64   `json:"optional_recovery_downloaded_bytes,omitempty"`
	// EventKinds counts Weaver's job events by kind; Events keeps those
	// about failure, missing articles, verification, repair and extraction.
	EventKinds map[string]int `json:"event_kinds,omitempty"`
	Events     []string       `json:"events,omitempty"`
	// DownloadSeconds and PostProcessSeconds are SABnzbd's own timings of
	// the job's download and its verify, repair and unpack.
	DownloadSeconds    *int64 `json:"download_seconds,omitempty"`
	PostProcessSeconds *int64 `json:"post_process_seconds,omitempty"`
	// OutputPath is the folder the client says it delivered into, as the
	// client sees it.
	OutputPath string `json:"output_path,omitempty"`
	// Errors are the parts of the report the client would not give.
	Errors map[string]string `json:"errors,omitempty"`
}

// StageLogEntry is one SABnzbd post-processing stage.
type StageLogEntry struct {
	Name    string   `json:"name"`
	Actions []string `json:"actions"`
}

// maxDetailEvents bounds the Weaver event lines kept in a results line.
const maxDetailEvents = 40

// FindJobDetail returns the path of the job detail an adapter saved under
// configDir (the Docker lane writes it at the top, the native lane under
// job-001), or "" when there is none.
func FindJobDetail(configDir string) string {
	var found string
	_ = filepath.WalkDir(configDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() && path != configDir && strings.EqualFold(entry.Name(), "incomplete") {
			return filepath.SkipDir
		}
		if !entry.IsDir() && entry.Name() == clientadapter.JobDetailFileName && found == "" {
			found = path
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

// LoadClientDetail reads a saved job detail and extracts the summary.
func LoadClientDetail(path string) (ClientDetail, []byte) {
	if path == "" {
		return ClientDetail{}, nil
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return ClientDetail{Errors: map[string]string{"read": err.Error()}}, nil
	}
	var saved clientadapter.JobDetail
	if err := json.Unmarshal(contents, &saved); err != nil {
		return ClientDetail{Errors: map[string]string{"decode": err.Error()}}, contents
	}
	return ExtractClientDetail(saved), contents
}

// ExtractClientDetail summarises a saved job detail.
func ExtractClientDetail(saved clientadapter.JobDetail) ClientDetail {
	detail := ClientDetail{Captured: true}
	if len(saved.Errors) > 0 {
		detail.Errors = saved.Errors
	}
	if raw, ok := saved.Parts["history"]; ok {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) == nil {
			if _, sab := fields["nzo_id"]; sab {
				extractSAB(fields, &detail)
			} else {
				extractNZBGet(fields, &detail)
			}
		}
	}
	if raw, ok := saved.Parts["job"]; ok {
		extractWeaverJob(raw, &detail)
	}
	if raw, ok := saved.Parts["job_events"]; ok {
		extractWeaverEvents(raw, &detail)
	}
	return detail
}

func extractSAB(fields map[string]json.RawMessage, detail *ClientDetail) {
	detail.Status = jsonString(fields["status"])
	detail.FailMessage = jsonString(fields["fail_message"])
	detail.TotalBytes = jsonInt(fields["bytes"])
	detail.DownloadedBytes = jsonInt(fields["downloaded"])
	detail.DownloadSeconds = jsonInt(fields["download_time"])
	detail.PostProcessSeconds = jsonInt(fields["postproc_time"])
	detail.OutputPath = jsonString(fields["storage"])
	var stages []struct {
		Name    string   `json:"name"`
		Actions []string `json:"actions"`
	}
	if json.Unmarshal(fields["stage_log"], &stages) == nil {
		for _, stage := range stages {
			detail.StageLog = append(detail.StageLog, StageLogEntry{Name: stage.Name, Actions: stage.Actions})
		}
	}
}

func extractNZBGet(fields map[string]json.RawMessage, detail *ClientDetail) {
	detail.Status = jsonString(fields["Status"])
	if size := jsonInt(fields["FileSizeMB"]); size != nil {
		bytes := *size << 20
		detail.TotalBytes = &bytes
	}
	if health := jsonFloat(fields["Health"]); health != nil {
		detail.Health = health
	}
	for _, field := range []string{"ParStatus", "UnpackStatus", "MoveStatus", "DeleteStatus"} {
		if value := jsonString(fields[field]); value != "" {
			detail.StageLog = append(detail.StageLog, StageLogEntry{Name: field, Actions: []string{value}})
		}
	}
}

func extractWeaverJob(raw json.RawMessage, detail *ClientDetail) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return
	}
	detail.Status = jsonString(fields["status"])
	detail.FailMessage = jsonString(fields["error"])
	detail.TotalBytes = jsonInt(fields["totalBytes"])
	detail.DownloadedBytes = jsonInt(fields["downloadedBytes"])
	detail.FailedBytes = jsonInt(fields["failedBytes"])
	detail.Health = jsonFloat(fields["health"])
	detail.OptionalRecoveryBytes = jsonInt(fields["optionalRecoveryBytes"])
	detail.OptionalRecoveryDownloadedBytes = jsonInt(fields["optionalRecoveryDownloadedBytes"])
	detail.OutputPath = jsonString(fields["outputDir"])
}

// ClientActiveNanoseconds is the time the client reports the job took, or 0
// when it reports none.
func (detail ClientDetail) ClientActiveNanoseconds() int64 {
	if detail.DownloadSeconds == nil {
		return 0
	}
	seconds := *detail.DownloadSeconds
	if detail.PostProcessSeconds != nil {
		seconds += *detail.PostProcessSeconds
	}
	return seconds * int64(1e9)
}

var weaverEventKeywords = []string{"FAIL", "ERROR", "MISSING", "REPAIR", "VERIF", "PAR", "EXTRACT", "UNPACK", "DAMAGE", "CORRUPT"}

func extractWeaverEvents(raw json.RawMessage, detail *ClientDetail) {
	var events []struct {
		Kind    string `json:"kind"`
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &events) != nil {
		return
	}
	detail.EventKinds = map[string]int{}
	for _, event := range events {
		detail.EventKinds[event.Kind]++
		upper := strings.ToUpper(event.Kind)
		for _, keyword := range weaverEventKeywords {
			if strings.Contains(upper, keyword) {
				detail.Events = append(detail.Events, event.Kind+": "+event.Message)
				break
			}
		}
	}
	if len(detail.Events) > maxDetailEvents {
		// Keep the first and the last: how it started going wrong and how
		// it ended.
		half := maxDetailEvents / 2
		kept := append([]string(nil), detail.Events[:half]...)
		kept = append(kept, "... "+strconv.Itoa(len(detail.Events)-maxDetailEvents)+" more ...")
		detail.Events = append(kept, detail.Events[len(detail.Events)-half:]...)
	}
}

func jsonString(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	return ""
}

func jsonInt(raw json.RawMessage) *int64 {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var number json.Number
	if json.Unmarshal(raw, &number) == nil {
		if value, err := number.Int64(); err == nil {
			return &value
		}
		if value, err := number.Float64(); err == nil {
			truncated := int64(value)
			return &truncated
		}
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		if value, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64); err == nil {
			return &value
		}
	}
	return nil
}

func jsonFloat(raw json.RawMessage) *float64 {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var value float64
	if json.Unmarshal(raw, &value) == nil {
		return &value
	}
	return nil
}

// sortedKeys returns a map's keys in order.
func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
