package clientadapter

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// fakeWeaverOutcomes answers the status, progress and outcome queries the
// queue observer sends. Without outcomes it answers the outcome query as a
// Weaver before 0.17 does, with an unknown-field error.
type fakeWeaverOutcomes struct {
	t        *testing.T
	statuses map[string]string
	outcomes map[string]string
	// outcomeErr, when set, is the error the outcome query answers.
	outcomeErr string
	mu         sync.Mutex
	asked      [][]string
}

var outcomeAlias = regexp.MustCompile(`j(\d+): job\(id: (\d+)\)`)

func (f *fakeWeaverOutcomes) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct{ Query string }
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		f.t.Error(err)
	}
	matches := outcomeAlias.FindAllStringSubmatch(body.Query, -1)
	data := map[string]any{}
	switch {
	case strings.Contains(body.Query, "{ outcome }"):
		var ids []string
		for _, m := range matches {
			ids = append(ids, m[2])
		}
		f.mu.Lock()
		f.asked = append(f.asked, ids)
		f.mu.Unlock()
		if f.outcomeErr != "" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": nil, "errors": []map[string]any{{"message": f.outcomeErr}}})
			return
		}
		for _, m := range matches {
			data["j"+m[1]] = map[string]any{"outcome": f.outcomes[m[2]]}
		}
	case strings.Contains(body.Query, "{ status }"):
		for _, m := range matches {
			data["j"+m[1]] = map[string]any{"status": f.statuses[m[2]]}
		}
	default:
		for _, m := range matches {
			data["j"+m[1]] = map[string]any{"downloadedBytes": 100}
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

func (f *fakeWeaverOutcomes) api(t *testing.T) *API {
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	return &API{product: &weaverAPI{baseURL: server.URL, client: server.Client()}}
}

// Weaver 0.17 shows a partial delivery as FAILED in its status and PARTIAL in
// its outcome: the observer reports it as partial, keeps a real failure a
// failure, and asks the outcome of failed jobs only.
func TestWeaverPartialOutcomeIsItsOwnState(t *testing.T) {
	fake := &fakeWeaverOutcomes{t: t,
		statuses: map[string]string{"1": "COMPLETE", "2": "FAILED", "3": "FAILED", "4": "DOWNLOADING"},
		outcomes: map[string]string{"1": "COMPLETE", "2": "PARTIAL", "3": "FAILED"},
	}
	statuses, err := fake.api(t).Observe(context.Background(), []string{"1", "2", "3", "4"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]JobState{"1": JobStateComplete, "2": JobStatePartial, "3": JobStateFailed, "4": JobStateActive}
	for id, state := range want {
		if statuses[id].State != state {
			t.Errorf("job %s: state %s, want %s", id, statuses[id].State, state)
		}
	}
	if statuses["2"].Status != "FAILED" {
		t.Errorf("a partial job keeps Weaver's status text, got %q", statuses["2"].Status)
	}
	if len(fake.asked) != 1 || strings.Join(fake.asked[0], ",") != "2,3" {
		t.Fatalf("outcome asked for %v, want the two failed jobs once", fake.asked)
	}
	// A poll with no failed job sends no outcome query.
	if _, err := fake.api(t).Observe(context.Background(), []string{"1", "4"}); err != nil || len(fake.asked) != 1 {
		t.Fatalf("outcome asked %v, err %v", fake.asked, err)
	}
}

// A Weaver before 0.17 has no outcome field: its failures stay failures, and
// it is not asked again.
func TestWeaverWithoutOutcomeKeepsFailures(t *testing.T) {
	fake := &fakeWeaverOutcomes{t: t, statuses: map[string]string{"1": "FAILED"},
		outcomeErr: `Unknown field "outcome" on type "Job".`}
	api := fake.api(t)
	for range 2 {
		statuses, err := api.Observe(context.Background(), []string{"1"})
		if err != nil {
			t.Fatal(err)
		}
		if statuses["1"].State != JobStateFailed {
			t.Fatalf("state %s, want failed", statuses["1"].State)
		}
	}
	if len(fake.asked) != 1 {
		t.Fatalf("outcome asked %d times, want once", len(fake.asked))
	}
}

// Any other error on the outcome query fails the observation, so the next
// poll asks again rather than recording a partial delivery as a failure.
func TestWeaverOutcomeErrorFailsTheObservation(t *testing.T) {
	fake := &fakeWeaverOutcomes{t: t, statuses: map[string]string{"1": "FAILED"}, outcomeErr: "query is too complex"}
	if _, err := fake.api(t).Observe(context.Background(), []string{"1"}); err == nil || !strings.Contains(err.Error(), "outcomes") {
		t.Fatalf("err %v, want the outcome query's error", err)
	}
}
