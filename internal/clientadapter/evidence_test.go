package clientadapter

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// fakeSABEvidence answers the modes the evidence reads as SABnzbd does: the
// queue slot and the file list exist only for a job in the queue
// (api.py build_queue, build_file_list), history for one that left it.
type fakeSABEvidence struct {
	mu      sync.Mutex
	queued  map[string]map[string]any
	history map[string]map[string]any
	modes   []string
}

func (f *fakeSABEvidence) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	query := r.URL.Query()
	mode := query.Get("mode")
	f.modes = append(f.modes, mode)
	w.Header().Set("Content-Type", "application/json")
	switch mode {
	case "queue":
		var slots []map[string]any
		if slot, ok := f.queued[query.Get("nzo_ids")]; ok {
			slots = append(slots, slot)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"queue": map[string]any{"slots": slots}})
	case "get_files":
		if _, ok := f.queued[query.Get("value")]; !ok {
			_ = json.NewEncoder(w).Encode(map[string]any{"status": false, "error": "not found"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"files": []map[string]any{
			{"filename": "a.rar", "mbleft": "0.25", "mb": "10.00", "bytes": "10485760.00", "status": "finished", "nzf_id": "SABnzbd_nzf_1"},
			{"filename": "a.vol00+01.par2", "mbleft": "1.00", "mb": "1.00", "bytes": "1048576.00", "status": "queued", "nzf_id": "SABnzbd_nzf_2", "set": "a"},
		}})
	case "history":
		var slots []map[string]any
		if slot, ok := f.history[query.Get("nzo_ids")]; ok {
			slots = append(slots, slot)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"history": map[string]any{"slots": slots}})
	case "server_stats":
		_ = json.NewEncoder(w).Encode(map[string]any{"total": 11534336, "servers": map[string]any{
			"benchmark": map[string]any{"total": 11534336, "articles_tried": 30, "articles_success": 28},
		}})
	default:
		http.Error(w, "unexpected mode", http.StatusBadRequest)
	}
}

func TestSABLiveSampleOnlyWhileQueued(t *testing.T) {
	fake := &fakeSABEvidence{
		queued:  map[string]map[string]any{"SABnzbd_nzo_q": {"nzo_id": "SABnzbd_nzo_q", "mb": "11.00", "mbleft": "1.25", "mbmissing": "0.25", "password": "archive-secret"}},
		history: map[string]map[string]any{"SABnzbd_nzo_h": {"nzo_id": "SABnzbd_nzo_h", "status": "Failed", "fail_message": "Aborted, cannot be completed"}},
	}
	api := &API{product: &sabAPI{baseURL: "http://sabnzbd.invalid", client: &http.Client{Transport: handlerTransport{fake}}}}
	if !api.LiveSampleSupported() {
		t.Fatal("SABnzbd reads a live sample")
	}
	sample := api.LiveSample(context.Background(), "sabnzbd", "SABnzbd_nzo_q")
	if !sample.InQueue || len(sample.Errors) != 0 {
		t.Fatalf("queued sample %+v", sample)
	}
	if strings.Contains(string(sample.Parts["queue_slot"]), "archive-secret") || !strings.Contains(string(sample.Parts["queue_slot"]), `"mbmissing":"0.25"`) {
		t.Fatalf("queue slot %s", sample.Parts["queue_slot"])
	}
	if !strings.Contains(string(sample.Parts["files"]), "a.vol00+01.par2") {
		t.Fatalf("files %s", sample.Parts["files"])
	}
	// A job that left the queue answers neither part, and get_files is not
	// asked.
	fake.modes = nil
	left := api.LiveSample(context.Background(), "sabnzbd", "SABnzbd_nzo_h")
	if left.InQueue || len(left.Parts) != 0 || len(left.Errors) != 0 {
		t.Fatalf("history job sample %+v", left)
	}
	if strings.Join(fake.modes, ",") != "queue" {
		t.Fatalf("modes %v", fake.modes)
	}
	// The job report adds the server totals beside the history row.
	detail := api.JobDetail(context.Background(), "sabnzbd", "SABnzbd_nzo_h")
	if _, ok := detail.Parts["history"]; !ok || !strings.Contains(string(detail.Parts["server_stats"]), `"articles_tried":30`) {
		t.Fatalf("detail %+v", detail)
	}
}

func TestWeaverDetailReadsSnapshotAndOutputs(t *testing.T) {
	var queries []string
	var mu sync.Mutex
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Query string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		queries = append(queries, body.Query)
		mu.Unlock()
		data := map[string]any{}
		switch {
		case strings.Contains(body.Query, "jobDetailSnapshot"):
			data["jobDetailSnapshot"] = map[string]any{"jobEventCount": 3, "downloadSummary": map[string]any{"layout": "ARCHIVE", "post": map[string]any{"articles": 30, "missingArticles": 2}}}
		case strings.Contains(body.Query, "jobOutputFiles"):
			data["jobOutputFiles"] = map[string]any{"totalCount": 1, "files": []map[string]any{{"name": "a.mkv", "path": "a.mkv", "sizeBytes": 10}}}
		case strings.Contains(body.Query, "jobEvents"):
			data["jobEvents"] = []map[string]any{{"kind": "REPAIR_COMPLETE", "message": "repaired"}}
		default:
			data["job"] = map[string]any{"id": 7, "status": "COMPLETE"}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	})
	api := fakeWeaverAPI(handler)
	if api.LiveSampleSupported() {
		t.Fatal("Weaver keeps its picture after the job ends; no live sample")
	}
	detail := api.JobDetail(context.Background(), "weaver", "7")
	for _, part := range []string{"job", "job_detail_snapshot", "job_output_files", "job_events"} {
		if _, ok := detail.Parts[part]; !ok {
			t.Errorf("part %s missing: %+v", part, detail)
		}
	}
	for _, query := range queries {
		if strings.Contains(query, "serverHost") {
			t.Fatalf("the server's host is asked for: %s", query)
		}
	}
}

func TestSABLoggingSection(t *testing.T) {
	if got := SABLoggingSection(func(string) string { return "" }); got != nil {
		t.Fatalf("default %v", got)
	}
	if got := SABLoggingSection(func(string) string { return "info" }); got != nil {
		t.Fatalf("info %v", got)
	}
	got := strings.Join(SABLoggingSection(func(key string) string {
		if key == SABLogLevelEnv {
			return "debug"
		}
		return ""
	}), "\n")
	if !strings.Contains(got, "[logging]") || !strings.Contains(got, "log_level = 2") || !strings.Contains(got, "max_log_size = 33554432") {
		t.Fatalf("debug %q", got)
	}
}

// The rendered sabnzbd.ini gains a [logging] section only when debug is asked
// for; the default leaves SABnzbd at its own level.
func TestSABnzbdIniLoggingSection(t *testing.T) {
	t.Setenv(SABLogLevelEnv, "")
	if spec := renderSABnzbd(Config{NNTPHost: "news.invalid", NNTPPort: "563"}, false); strings.Contains(string(spec.ConfigContent), "[logging]") {
		t.Fatalf("default ini has a logging section:\n%s", spec.ConfigContent)
	}
	t.Setenv(SABLogLevelEnv, "debug")
	spec := renderSABnzbd(Config{NNTPHost: "news.invalid", NNTPPort: "563"}, false)
	content := string(spec.ConfigContent)
	if !strings.Contains(content, "\n[logging]\nlog_level = 2\n") || strings.Index(content, "[logging]") < strings.Index(content, "[[benchmark]]") {
		t.Fatalf("debug ini:\n%s", content)
	}
}
