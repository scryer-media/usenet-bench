package downloadoff

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/scryer-media/usenet-bench/internal/clientadapter"
)

// SABnzbd reports every queued job as Downloading. A job that waits behind
// others longer than its own bound still finishes: its clock starts when its
// own bytes move, not when SABnzbd first calls it active.
func TestSABQueuedJobsNeverTimeOut(t *testing.T) {
	corpus, entries := writeCorpus(t, 6)
	out := t.TempDir()
	ordered := ShuffleEntries(entries, 7)
	first, second, third := ordered[0].ID, ordered[2].ID, ordered[4].ID
	env := &fakeEnv{t: t, sabQueue: true, scripts: map[string]jobScript{
		first:  {activePolls: 5},
		second: {activePolls: 3},
		third:  {activePolls: 3},
	}}
	cfg := queueConfig(t, corpus, out, env)
	cfg.Only = []string{first, second, third}
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	outcomes, err := ReadOutcomes(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{first, second, third} {
		outcome := outcomes[id][ClientSAB].Outcome
		if outcome.Status != statusSucceeded || outcome.TimeoutClock != timeoutClockJobStarted || outcome.StartedAt == nil {
			t.Fatalf("%s: %+v", id, outcome)
		}
	}
	last := outcomes[third][ClientSAB].Outcome
	bound := cfg.Timeout.JobTimeout(ordered[4].SizeBytes)
	// SABnzbd called it active for longer than its bound, so the old clock
	// would have timed it out; its own run was well inside it.
	if last.ActiveToTerminalNanoseconds <= int64(bound) || last.StartedToTerminalNanoseconds >= int64(bound) {
		t.Fatalf("active %s, started %s, bound %s", time.Duration(last.ActiveToTerminalNanoseconds), time.Duration(last.StartedToTerminalNanoseconds), bound)
	}
}

func TestJobStarted(t *testing.T) {
	cases := []struct {
		status clientadapter.JobStatus
		want   bool
	}{
		{clientadapter.JobStatus{State: clientadapter.JobStateActive, Status: "Downloading"}, false},
		{clientadapter.JobStatus{State: clientadapter.JobStateActive, Status: "Downloading", DownloadedBytes: -1}, false},
		{clientadapter.JobStatus{State: clientadapter.JobStateActive, Status: "Downloading", DownloadedBytes: 1}, true},
		{clientadapter.JobStatus{State: clientadapter.JobStateActive, Status: "Verifying", Started: true}, true},
	}
	for _, c := range cases {
		if got := jobStarted(c.status); got != c.want {
			t.Errorf("%+v: %v", c.status, got)
		}
	}
}

func oldClockTimeout(id string) OutcomeLine {
	return OutcomeLine{ID: id, Client: ClientSAB, Outcome: ClientOutcome{Client: ClientSAB, Status: statusTimedOut, BytesDownloaded: -1,
		Message: `no terminal state within 1m0s of becoming active; last reported status "Downloading"`}}
}

// Only an SABnzbd timeout under the old clock is selected.
func TestFalseTimeoutSelection(t *testing.T) {
	falseTimeout := oldClockTimeout("a")
	weaver := oldClockTimeout("a")
	weaver.Client = ClientWeaver
	newClock := oldClockTimeout("a")
	newClock.Outcome.TimeoutClock = timeoutClockJobStarted
	newMessage := oldClockTimeout("a")
	newMessage.Outcome.Message = `no terminal state within 1m0s of starting to download; last reported status "Downloading", 5 bytes downloaded`
	failed := oldClockTimeout("a")
	failed.Outcome.Status = statusFailed
	stall := oldClockTimeout("a")
	stall.Outcome.Status = statusHarnessError
	stall.Outcome.Message = "phase stalled: no job finished and no bytes moved for 1m0s"
	for name, c := range map[string]struct {
		line OutcomeLine
		want bool
	}{
		"sabnzbd old clock":   {falseTimeout, true},
		"weaver old clock":    {weaver, false},
		"sabnzbd new marker":  {newClock, false},
		"sabnzbd new message": {newMessage, false},
		"sabnzbd failed":      {failed, false},
		"sabnzbd stall":       {stall, false},
	} {
		if got := isFalseTimeout(c.line); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// Weaver half A, SABnzbd half A with false timeouts,
// stopped in SABnzbd half B, then a Weaver rerun with the list cleared. The
// resume sets aside exactly the false SABnzbd timeouts, runs them again,
// rebuilds the joined result, keeps every old row on disk, leaves the rerun's
// rows alone and runs phase 4 under the cleared list run.json holds.
func TestResumeRedoesFalseSABTimeouts(t *testing.T) {
	corpus, entries := writeCorpus(t, 6)
	out := t.TempDir()
	ordered := ShuffleEntries(entries, 7)
	refused := ordered[0].ID // half A, refused by Weaver's list in phase 1
	joined := ordered[2].ID  // half A, false timeout already joined
	waiting := ordered[1].ID // half B, false timeout waiting for Weaver
	decoy := ordered[4].ID   // half A, a real timeout and an old Weaver row
	env := &fakeEnv{t: t, sabQueue: true, scripts: map[string]jobScript{refused: {holdsExe: true}}}
	cfg := queueConfig(t, corpus, out, env)
	stop := make(chan struct{})
	cfg.Stop = stop
	env.onDone = func(_ *fakeQueue, client, id string) {
		if client == ClientSAB && id == waiting {
			close(stop)
		}
	}
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	env.onDone = nil
	cfg.Stop = nil
	cfg.Seed = 0

	// What the old clock wrote: SABnzbd timeouts on two entries, the joined
	// one with its results line rebuilt from it.
	clock := cfg.Clock.(*fakeClock)
	results, _, _ := ReadResults(out)
	oldProfile := results[joined].Profile
	if oldProfile == "" {
		t.Fatalf("no results line for %s", joined)
	}
	for _, id := range []string{joined, waiting} {
		line := oldClockTimeout(id)
		previous, _ := ReadOutcomes(out)
		line.SchemaVersion, line.Phase, line.Half, line.Position = 1, previous[id][ClientSAB].Phase, previous[id][ClientSAB].Half, previous[id][ClientSAB].Position
		line.RecordedAt = clock.Now().Add(time.Duration(len(id)) * time.Second).UTC()
		if err := AppendOutcome(out, line); err != nil {
			t.Fatal(err)
		}
		if id == joined {
			result := results[id]
			result.Clients[ClientSAB] = line.Outcome
			result.Class = ClassWeaverOnly
			result.FinishedAt = line.RecordedAt
			if err := AppendResult(out, result); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := os.Stat(pendingDir(out, waiting, ClientSAB)); err != nil {
		t.Fatalf("the waiting entry's SABnzbd report: %v", err)
	}
	// Rows that are not false timeouts: a real SABnzbd timeout under the new
	// clock, and a Weaver row with the old message.
	realTimeout := oldClockTimeout(decoy)
	realTimeout.Outcome.TimeoutClock = timeoutClockJobStarted
	realTimeout.RecordedAt = clock.Now().UTC()
	weaverOld := oldClockTimeout(decoy)
	weaverOld.Client, weaverOld.Outcome.Client = ClientWeaver, ClientWeaver
	weaverOld.RecordedAt = clock.Now().UTC()
	for _, line := range []OutcomeLine{realTimeout, weaverOld} {
		if err := AppendOutcome(out, line); err != nil {
			t.Fatal(err)
		}
	}

	// The Weaver rerun of the refusal, which records the cleared list in
	// run.json. A rerun row shaped like a false SABnzbd timeout is in its
	// file too; the resume must not read it.
	cfg.WeaverExtensions = ExtensionsCleared
	cfg.Rerun = &RerunSpec{Client: ClientWeaver, Select: SelectSettingRefusals}
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	stray := oldClockTimeout(decoy)
	stray.Rerun = 1
	if err := AppendRerunOutcome(out, stray); err != nil {
		t.Fatal(err)
	}
	cfg.WeaverExtensions = ""
	cfg.Rerun = nil
	before := readFiles(t, out)
	rerunBefore, _ := os.ReadFile(filepath.Join(out, RerunOutcomesName))

	// A resume stopped before any phase sets the rows aside and runs nothing.
	stopped := make(chan struct{})
	close(stopped)
	cfg.Stop = stopped
	env.launches = nil
	summary, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Superseded != 2 || !summary.Stopped || len(env.launches) != 0 {
		t.Fatalf("stopped resume %+v, launches %v", summary, env.launches)
	}
	marked, _ := ReadSuperseded(out)
	if len(marked) != 3 {
		t.Fatalf("superseded %+v", marked)
	}
	var setAside string
	for _, line := range marked {
		if line.Kind == SupersededOutcome && line.ID == waiting {
			setAside = line.Pending
		}
	}
	if setAside == "" {
		t.Fatal("the waiting entry's old report was not set aside")
	}
	if _, err := os.Stat(filepath.Join(out, filepath.FromSlash(setAside))); err != nil {
		t.Fatalf("set-aside report: %v", err)
	}
	report, err := BuildReport(out)
	if err != nil {
		t.Fatal(err)
	}
	if report.SupersededTimeouts != 2 || report.AwaitingRerun != 1 || report.Overall.Matrix.Entries != 2 {
		t.Fatalf("report before the redo: superseded %d, awaiting %d, entries %d", report.SupersededTimeouts, report.AwaitingRerun, report.Overall.Matrix.Entries)
	}

	// The resume proper.
	cfg.Stop = nil
	env.launches = nil
	summary, err = Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(env.launches, " "); got != "2:sabnzbd:1 3:sabnzbd:3 4:weaver:3" || summary.Superseded != 2 {
		t.Fatalf("resume launches %q, summary %+v", got, summary)
	}
	after := readFiles(t, out)
	for _, name := range []string{OutcomesName, ResultsName, PhasesName} {
		if !bytes.HasPrefix(after[name], before[name]) {
			t.Errorf("%s lost or changed old lines", name)
		}
	}
	if rerunAfter, _ := os.ReadFile(filepath.Join(out, RerunOutcomesName)); !bytes.Equal(rerunAfter, rerunBefore) {
		t.Error("the resume changed rerun-outcomes.jsonl")
	}
	if again, _ := ReadSuperseded(out); len(again) != 3 {
		t.Fatalf("superseded named twice: %d lines", len(again))
	}
	outcomes, _ := ReadOutcomes(out)
	for _, id := range []string{joined, waiting} {
		line := outcomes[id][ClientSAB]
		if line.Outcome.Status != statusSucceeded || line.Outcome.TimeoutClock != timeoutClockJobStarted {
			t.Errorf("%s redone as %+v", id, line.Outcome)
		}
	}
	if line := outcomes[decoy][ClientSAB]; line.Outcome.Status != statusTimedOut || line.Outcome.TimeoutClock != timeoutClockJobStarted {
		t.Errorf("a real timeout was redone: %+v", line.Outcome)
	}
	if line := outcomes[decoy][ClientWeaver]; line.Outcome.Status != statusTimedOut {
		t.Errorf("a Weaver row was redone: %+v", line.Outcome)
	}
	results, _, _ = ReadResults(out)
	rebuilt := results[joined]
	if rebuilt.RebuiltFrom != oldProfile || rebuilt.Profile == oldProfile || rebuilt.Clients[ClientSAB].Status != statusSucceeded || rebuilt.Class == ClassWeaverOnly {
		t.Fatalf("rebuilt line %+v", rebuilt)
	}
	if _, err := os.Stat(filepath.Join(out, filepath.FromSlash(oldProfile))); err != nil {
		t.Fatalf("old profile: %v", err)
	}
	profile := readProfile(t, filepath.Join(out, rebuilt.Profile))
	if !strings.Contains(string(profile["README.txt"]), oldProfile) {
		t.Errorf("rebuilt profile README does not name %s", oldProfile)
	}
	if results[waiting].RebuiltFrom != "" || results[waiting].Clients[ClientSAB].Status != statusSucceeded {
		t.Errorf("waiting entry %+v", results[waiting])
	}
	// Phase 4 ran under the cleared list run.json holds from the rerun.
	for position, entry := range ordered {
		if position%2 == 0 {
			continue
		}
		if setting := outcomes[entry.ID][ClientWeaver].Outcome.WeaverUnwantedExtensions; setting != ExtensionsCleared {
			t.Errorf("phase 4 row %s ran under %q", entry.ID, setting)
		}
	}
	report, err = BuildReport(out)
	if err != nil {
		t.Fatal(err)
	}
	if report.SupersededTimeouts != 2 || report.AwaitingRerun != 0 || report.Overall.Matrix.Entries != 6 {
		t.Fatalf("report after the redo: superseded %d, awaiting %d, entries %d", report.SupersededTimeouts, report.AwaitingRerun, report.Overall.Matrix.Entries)
	}
	var text bytes.Buffer
	PrintReport(&text, report)
	if !strings.Contains(text.String(), "2 SABnzbd timeouts were clocked from the first active report") {
		t.Errorf("report text lacks the superseded note:\n%s", text.String())
	}

	// A further resume finds nothing to set aside and runs nothing.
	env.launches = nil
	summary, err = Run(context.Background(), cfg)
	if err != nil || summary.Superseded != 0 || len(env.launches) != 0 {
		t.Fatalf("finished resume %+v %v %v", summary, env.launches, err)
	}
}
