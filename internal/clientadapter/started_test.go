package clientadapter

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"testing"
)

var weaverAlias = regexp.MustCompile(`j(\d+): job\(id: (\d+)\)`)

// fakeSABQueue answers SABnzbd's history and queue modes as SABnzbd does: a
// job in the queue reads Downloading whether it is worked on or waiting, and
// only mb above mbleft shows its own download has begun.
func fakeSABQueue(history, queue []map[string]any) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("mode") {
		case "history":
			_ = json.NewEncoder(w).Encode(map[string]any{"history": map[string]any{"slots": history}})
		case "queue":
			_ = json.NewEncoder(w).Encode(map[string]any{"queue": map[string]any{"slots": queue}})
		default:
			http.Error(w, "unexpected mode", http.StatusBadRequest)
		}
	})
}

// A job SABnzbd lists as Downloading has started only once its own bytes
// moved; a job in its history without a verdict is being post-processed.
func TestSABStartedFromItsOwnBytes(t *testing.T) {
	handler := fakeSABQueue(
		[]map[string]any{{"nzo_id": "SABnzbd_nzo_post", "status": "Verifying"}},
		[]map[string]any{
			{"nzo_id": "SABnzbd_nzo_wait", "status": "Downloading", "mb": "100.00", "mbleft": "100.00"},
			{"nzo_id": "SABnzbd_nzo_run", "status": "Downloading", "mb": "100.00", "mbleft": "40.00"},
			{"nzo_id": "SABnzbd_nzo_held", "status": "Paused", "mb": "100.00", "mbleft": "100.00"},
		})
	api := &API{product: &sabAPI{baseURL: "http://sabnzbd.invalid", client: &http.Client{Transport: handlerTransport{handler}}}}
	statuses, err := api.Observe(context.Background(), []string{"SABnzbd_nzo_wait", "SABnzbd_nzo_run", "SABnzbd_nzo_held", "SABnzbd_nzo_post"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]struct {
		state   JobState
		started bool
	}{
		"SABnzbd_nzo_wait": {JobStateActive, false},
		"SABnzbd_nzo_run":  {JobStateActive, true},
		"SABnzbd_nzo_held": {JobStateQueued, false},
		"SABnzbd_nzo_post": {JobStateActive, true},
	}
	for id, expected := range want {
		got := statuses[id]
		if got.State != expected.state || got.Started != expected.started {
			t.Errorf("%s: %+v, want state %s started %v", id, got, expected.state, expected.started)
		}
	}
	if statuses["SABnzbd_nzo_wait"].DownloadedBytes != 0 || statuses["SABnzbd_nzo_run"].DownloadedBytes != 60<<20 {
		t.Errorf("bytes %+v", statuses)
	}
}

// Weaver's queued jobs read QUEUED and have not started; a running job has
// once its bytes move, and a post-processing state is started at any bytes.
func TestWeaverStartedFromBytesOrStage(t *testing.T) {
	jobs := map[string]map[string]any{
		"1": {"status": "QUEUED", "downloadedBytes": 0},
		"2": {"status": "DOWNLOADING", "downloadedBytes": 0},
		"3": {"status": "DOWNLOADING", "downloadedBytes": 4096},
		"4": {"status": "VERIFYING", "downloadedBytes": 0},
		"5": {"status": "QUEUED_EXTRACT", "downloadedBytes": 0},
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Query string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		data := map[string]any{}
		for _, m := range weaverAlias.FindAllStringSubmatch(body.Query, -1) {
			data["j"+m[1]] = jobs[m[2]]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	})
	api := fakeWeaverAPI(handler)
	statuses, err := api.Observe(context.Background(), []string{"1", "2", "3", "4", "5"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"1": false, "2": false, "3": true, "4": true, "5": true}
	for id, started := range want {
		if statuses[id].Started != started {
			t.Errorf("job %s: %+v, want started %v", id, statuses[id], started)
		}
	}
	if statuses["1"].State != JobStateQueued {
		t.Errorf("queued job %+v", statuses["1"])
	}
}

func TestWorkingStatus(t *testing.T) {
	for _, status := range []string{"QuickCheck", "Verifying", "Repairing", "Extracting", "Moving", "Running", "QUEUED_REPAIR", "queued-extract", "Post Processing"} {
		if !workingStatus(status) {
			t.Errorf("%q is a stage after download", status)
		}
	}
	for _, status := range []string{"Downloading", "DOWNLOADING", "Queued", "Paused", "Fetching", "Grabbing", ""} {
		if workingStatus(status) {
			t.Errorf("%q is not a stage after download", status)
		}
	}
}
