package downloadoff

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/scryer-media/usenet-bench/internal/benchmark"
)

// A failed row records the client's own message first and the harness's
// note apart from it, on one line, cut short, with the provider's details
// and any credentials taken out.
func TestRecordFailureKeepsClientMessageAndHarnessNote(t *testing.T) {
	scrub := newScrubber(benchmark.ProviderEnv{Host: "news.example.invalid", Username: "acct", Password: "pw-long-secret"})
	detail := ClientDetail{Captured: true, Status: "Failed", FailMessage: "Aborted on news.example.invalid\n  login acct pw-long-secret\thttps://u:p@indexer.invalid/get?apikey=abc123"}
	notes := []string{`client reported output folder "/downloads/incomplete/x" outside its completion directory, and none is named x`, "output hashing: denied"}
	failure := recordFailure(detail, true, "", "Failed", notes, scrub)
	for _, secret := range []string{"news.example.invalid", "acct", "pw-long-secret", "u:p@", "abc123", "\n", "\t"} {
		if strings.Contains(failure.ClientMessage, secret) {
			t.Fatalf("client message keeps %q: %q", secret, failure.ClientMessage)
		}
	}
	if !strings.HasPrefix(failure.ClientMessage, "Aborted on <provider-redacted> login") {
		t.Fatalf("client message %q", failure.ClientMessage)
	}
	if want := strings.Join(notes, "; "); failure.HarnessNote != want {
		t.Fatalf("harness note %q, want %q", failure.HarnessNote, want)
	}

	long := recordFailure(ClientDetail{Captured: true, FailMessage: strings.Repeat("é", 1000)}, true, "", "", nil, scrub)
	if n := len([]rune(long.ClientMessage)); n != clientMessageLimit || !strings.HasSuffix(long.ClientMessage, "...") || long.HarnessNote != "" {
		t.Fatalf("long message cut to %d runes: %+v", n, long)
	}
}

// The client message falls back to Weaver's last failure event, says so when
// a whole report gave none, and is not stored when the report was not read.
func TestClientMessageFallbacks(t *testing.T) {
	scrub := scrubber{}
	weaver := ClientDetail{Captured: true, Status: "FAILED", Events: []string{"REPAIR_FAILED: first", "REPAIR_FAILED: not repairable: 1 damaged slice", "JOB_VERIFICATION_COMPLETE: verification found damage"}}
	if got := recordFailure(weaver, true, "", "", nil, scrub).ClientMessage; got != "REPAIR_FAILED: not repairable: 1 damaged slice" {
		t.Fatalf("event fallback %q", got)
	}
	if got := recordFailure(ClientDetail{Captured: true, Status: "FAILED"}, true, "", "FAILED", nil, scrub).ClientMessage; got != NoClientMessage {
		t.Fatalf("whole report without a message %q", got)
	}
	if got := recordFailure(ClientDetail{Captured: true, Status: "Failed"}, true, "", "repair needs 4 more blocks", nil, scrub).ClientMessage; got != "repair needs 4 more blocks" {
		t.Fatalf("status text fallback %q", got)
	}
	partial := ClientDetail{Captured: true, Errors: map[string]string{"job": "timeout"}}
	if got := recordFailure(partial, true, "", "", nil, scrub).ClientMessage; got != NotStored {
		t.Fatalf("report read in part %q", got)
	}
	if got := recordFailure(ClientDetail{}, false, "", "", nil, scrub).ClientMessage; got != NotStored {
		t.Fatalf("report never read %q", got)
	}
	if got := recordFailure(ClientDetail{}, false, "category refuses .iso", "", nil, scrub).ClientMessage; got != "category refuses .iso" {
		t.Fatalf("refusal reason %q", got)
	}
}

// A row written before the failure field still loads, and the report
// recovers the client's message from its saved detail and the harness's
// note from its message; with no detail kept the message is not stored.
func TestFailureOfOldRecord(t *testing.T) {
	old := `{"id":"a","client":"sabnzbd","phase":1,"outcome":{"client":"sabnzbd","status":"failed","message":"Failed; client reported output folder \"/downloads/incomplete/a\" outside its completion directory, and none is named a","bytes_downloaded":-1,"detail":{"captured":true,"status":"Failed","fail_message":"Aborted, cannot be completed - https://sabnzbd.org/not-complete"},"outputs":{}}}`
	var line OutcomeLine
	if err := json.Unmarshal([]byte(old), &line); err != nil {
		t.Fatal(err)
	}
	if line.Outcome.Failure != nil {
		t.Fatalf("old row decoded a failure: %+v", line.Outcome.Failure)
	}
	got := FailureOf(line.Outcome)
	want := FailureText{ClientMessage: "Aborted, cannot be completed - https://sabnzbd.org/not-complete", HarnessNote: `client reported output folder "/downloads/incomplete/a" outside its completion directory, and none is named a`}
	if got == nil || *got != want {
		t.Fatalf("old row failure %+v, want %+v", got, want)
	}

	bare := FailureOf(ClientOutcome{Status: statusFailed, Message: "FAILED", Detail: ClientDetail{Captured: true, Status: "FAILED"}})
	if bare == nil || *bare != (FailureText{ClientMessage: NoClientMessage}) {
		t.Fatalf("old row with only a status word %+v", bare)
	}
	unread := FailureOf(ClientOutcome{Status: statusFailed, Message: "Failed"})
	if unread == nil || *unread != (FailureText{ClientMessage: NotStored}) {
		t.Fatalf("old row without detail %+v", unread)
	}
	for _, status := range []string{statusSucceeded, statusTimedOut, statusHarnessError, statusExcluded} {
		if failure := FailureOf(ClientOutcome{Status: status, Message: "x y"}); failure != nil {
			t.Fatalf("%s row has a failure %+v", status, failure)
		}
	}
}

// The new field is written as failure.client_message and read back.
func TestFailureFieldRoundTrip(t *testing.T) {
	outcome := ClientOutcome{Client: ClientWeaver, Status: statusFailed, Failure: &FailureText{ClientMessage: "health 97.8% below critical 97.9%", HarnessNote: "note"}}
	encoded, err := json.Marshal(outcome)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(encoded, []byte(`"failure":{"client_message":"health 97.8% below critical 97.9%","harness_note":"note"}`)) {
		t.Fatalf("encoded %s", encoded)
	}
	var back ClientOutcome
	if err := json.Unmarshal(encoded, &back); err != nil {
		t.Fatal(err)
	}
	if got := FailureOf(back); got == nil || *got != *outcome.Failure {
		t.Fatalf("read back %+v", got)
	}
	success, _ := json.Marshal(ClientOutcome{Status: statusSucceeded})
	if bytes.Contains(success, []byte(`"failure"`)) {
		t.Fatalf("succeeded row carries a failure: %s", success)
	}
}

// The report prints the client's message first and the harness's note after
// it, labelled, and a row that did not fail as before.
func TestReportPrintsClientMessageThenHarnessNote(t *testing.T) {
	report := Report{
		Disagreements: []Disagreement{{
			ID: "abc", Class: ClassBothFailed, WeaverStatus: statusFailed, SABStatus: statusTimedOut,
			WeaverMessage: "FAILED; client reported output folder", WeaverFailure: &FailureText{ClientMessage: "health 89.7% below critical 89.8%", HarnessNote: "client reported output folder"},
			SABMessage: "no terminal state within 30m0s",
		}},
		Evidence: []EvidenceRow{{ID: "def", Class: ClassSABOnly, Sides: []EvidenceSide{{Client: ClientWeaver, Status: statusFailed, Message: "FAILED", Failure: &FailureText{ClientMessage: NotStored}}}}},
	}
	var out bytes.Buffer
	PrintReport(&out, report)
	text := out.String()
	for _, want := range []string{
		"      weaver: client: health 89.7% below critical 89.8%\n              harness note: client reported output folder\n",
		"      sab:    no terminal state within 30m0s\n",
		"    weaver failed\n      client: not stored\n",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("report lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "weaver: FAILED") {
		t.Fatalf("report prints the harness message for a failed row:\n%s", text)
	}
}

// A run records the failure on its failed rows only.
func TestRunRecordsFailureOnFailedRows(t *testing.T) {
	corpus, entries := writeCorpus(t, 2)
	out := t.TempDir()
	ordered := ShuffleEntries(entries, 7)
	exe := ordered[0].ID
	env := &fakeEnv{t: t, scripts: map[string]jobScript{exe: {holdsExe: true}}}
	if _, err := Run(context.Background(), queueConfig(t, corpus, out, env)); err != nil {
		t.Fatal(err)
	}
	outcomes, err := ReadOutcomes(out)
	if err != nil {
		t.Fatal(err)
	}
	failed := outcomes[exe][ClientWeaver].Outcome
	// The fake Weaver's job report has a null error and no failure event, so
	// the client's words are the status text it was polled with.
	if failed.Status != statusFailed || failed.Failure == nil || failed.Failure.ClientMessage != "unwanted extension '.exe' in 'setup.exe'" || failed.Failure.HarnessNote != "" {
		t.Fatalf("failed row %+v", failed)
	}
	for id, byClient := range outcomes {
		for client, line := range byClient {
			if line.Outcome.Status != statusFailed && line.Outcome.Failure != nil {
				t.Fatalf("%s %s %s row has a failure %+v", id, client, line.Outcome.Status, line.Outcome.Failure)
			}
		}
	}
}
