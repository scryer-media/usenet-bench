package clientadapter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"sync/atomic"
	"testing"
)

// A queue of hundreds of jobs is observed in batches small enough for Weaver's
// GraphQL complexity limit, and every job is still answered.
func TestWeaverObserveBatchesLargeQueues(t *testing.T) {
	alias := regexp.MustCompile(`j(\d+): job\(id: (\d+)\)`)
	var requests, largest atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Query string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		requests.Add(1)
		matches := alias.FindAllStringSubmatch(body.Query, -1)
		if n := int64(len(matches)); n > largest.Load() {
			largest.Store(n)
		}
		data := map[string]any{}
		for _, m := range matches {
			data["j"+m[1]] = map[string]any{"status": "DOWNLOADING", "downloadedBytes": m[2]}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer server.Close()
	api := &weaverAPI{baseURL: server.URL, client: server.Client()}
	ids := make([]string, 250)
	for i := range ids {
		ids[i] = strconv.Itoa(10001 + i)
	}
	observed, err := api.observe(context.Background(), ids)
	if err != nil {
		t.Fatal(err)
	}
	progress, err := api.progress(context.Background(), ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(observed) != len(ids) || len(progress) != len(ids) {
		t.Fatalf("observed %d and progress %d of %d jobs", len(observed), len(progress), len(ids))
	}
	for _, id := range ids {
		want, _ := strconv.ParseInt(id, 10, 64)
		if progress[id] != want {
			t.Fatalf("job %s progress %d, want %d", id, progress[id], want)
		}
	}
	if got := requests.Load(); got != 6 {
		t.Fatalf("%d requests, want 6 (3 batches each for status and progress)", got)
	}
	if largest.Load() > weaverJobsPerQuery {
		t.Fatalf("a query asked for %d jobs, over %d", largest.Load(), weaverJobsPerQuery)
	}
	_ = fmt.Sprint()
}
