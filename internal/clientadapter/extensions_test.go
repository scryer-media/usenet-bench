package clientadapter

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// handlerTransport answers requests from a handler in process: no socket.
type handlerTransport struct{ handler http.Handler }

func (t handlerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	t.handler.ServeHTTP(recorder, request)
	return recorder.Result(), nil
}

// fakeWeaverSettings keeps an unwanted-extension list behind Weaver's two
// GraphQL operations, and records each request.
type fakeWeaverSettings struct {
	list     []string
	requests []string
	refuse   string
}

func (fake *fakeWeaverSettings) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	fake.requests = append(fake.requests, string(body))
	var request struct {
		Query     string `json:"query"`
		Variables struct {
			Extensions *[]string `json:"extensions"`
		} `json:"variables"`
	}
	_ = json.Unmarshal(body, &request)
	w.Header().Set("Content-Type", "application/json")
	switch {
	case fake.refuse != "":
		_, _ = w.Write([]byte(`{"data":null,"errors":[{"message":"` + fake.refuse + `"}]}`))
	case strings.Contains(request.Query, "setUnacceptableExtensions(extensions: $extensions)"):
		if request.Variables.Extensions == nil {
			http.Error(w, "extensions missing", http.StatusBadRequest)
			return
		}
		fake.list = *request.Variables.Extensions
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"setUnacceptableExtensions": fake.list}})
	case strings.Contains(request.Query, "postProcessingSettings { unacceptableExtensions }"):
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"postProcessingSettings": map[string]any{"unacceptableExtensions": fake.list}}})
	default:
		http.Error(w, "unexpected query", http.StatusBadRequest)
	}
}

func fakeWeaverAPI(handler http.Handler) *API {
	return &API{product: &weaverAPI{baseURL: "http://weaver.invalid", client: &http.Client{Transport: handlerTransport{handler}}}}
}

// Clearing sends an empty list (not null) to setUnacceptableExtensions and
// reads the list back from postProcessingSettings.
func TestWeaverUnwantedExtensionsClearAndReadBack(t *testing.T) {
	fake := &fakeWeaverSettings{list: []string{"exe", "bat"}}
	api := fakeWeaverAPI(fake)
	saved, err := api.SetUnwantedExtensions(context.Background(), nil)
	if err != nil || saved == nil || len(saved) != 0 {
		t.Fatalf("saved %v %v", saved, err)
	}
	if !strings.Contains(fake.requests[0], `"variables":{"extensions":[]}`) {
		t.Fatalf("mutation request %s", fake.requests[0])
	}
	current, err := api.UnwantedExtensions(context.Background())
	if err != nil || current == nil || len(current) != 0 {
		t.Fatalf("read back %v %v", current, err)
	}
	fake.list = []string{"exe"}
	if current, err := api.UnwantedExtensions(context.Background()); err != nil || len(current) != 1 {
		t.Fatalf("read back %v %v", current, err)
	}
}

// A refusal from Weaver is an error, never an empty list.
func TestWeaverUnwantedExtensionsRefusalIsAnError(t *testing.T) {
	api := fakeWeaverAPI(&fakeWeaverSettings{refuse: "admin scope required"})
	if _, err := api.SetUnwantedExtensions(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "admin scope required") {
		t.Fatalf("set: %v", err)
	}
	if _, err := api.UnwantedExtensions(context.Background()); err == nil {
		t.Fatal("read accepted a refusal")
	}
}

// Only Weaver has the setting.
func TestUnwantedExtensionsOnlyForWeaver(t *testing.T) {
	api := &API{product: &sabAPI{baseURL: "http://sab.invalid", client: &http.Client{Transport: handlerTransport{http.NotFoundHandler()}}}}
	if _, err := api.SetUnwantedExtensions(context.Background(), nil); err == nil {
		t.Fatal("SABnzbd accepted an unwanted extension list")
	}
}
