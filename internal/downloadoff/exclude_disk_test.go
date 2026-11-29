package downloadoff

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// submitted is every entry each client was given, over all launches.
func submitted(env *fakeEnv) map[string][]string {
	env.mu.Lock()
	defer env.mu.Unlock()
	byClient := map[string][]string{}
	for _, q := range env.queues {
		q.mu.Lock()
		for _, job := range q.jobs {
			byClient[q.client] = append(byClient[q.client], job.stem)
		}
		q.mu.Unlock()
	}
	return byClient
}

// Weaver has run the entry in phase 1 and SABnzbd's turn stalled the run.
// Excluding it from SABnzbd writes an excluded row, joins the entry
// as excluded, never submits it to SABnzbd, and holds on every resume.
func TestExcludeFromOneClientOnResume(t *testing.T) {
	corpus, entries := writeCorpus(t, 6)
	out := t.TempDir()
	ordered := ShuffleEntries(entries, 7)
	stuck := ordered[2].ID // half A
	env := &fakeEnv{t: t, scripts: map[string]jobScript{}}
	cfg := queueConfig(t, corpus, out, env)
	stop := make(chan struct{})
	cfg.Stop = stop
	env.onDone = func(_ *fakeQueue, client, id string) {
		if client == ClientWeaver && id == ordered[4].ID {
			close(stop)
		}
	}
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	env.onDone = nil
	cfg.Stop = nil
	cfg.Seed = 0
	env.queues = nil
	cfg.Exclude = ExcludeRequest{IDs: []string{stuck}, Client: ClientSAB, Reason: "par2 repair holds SABnzbd's post-processing slot"}
	summary, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Excluded != 1 {
		t.Fatalf("summary %+v", summary)
	}
	if slices.Contains(submitted(env)[ClientSAB], stuck) {
		t.Fatal("the excluded entry was submitted to SABnzbd")
	}
	outcomes, _ := ReadOutcomes(out)
	row := outcomes[stuck][ClientSAB]
	if row.Outcome.Status != statusExcluded || row.Outcome.Exclusion == nil || row.Outcome.Exclusion.Reason != cfg.Exclude.Reason ||
		row.Outcome.Exclusion.At.IsZero() || !strings.Contains(row.Outcome.Message, "par2 repair") {
		t.Fatalf("excluded row %+v", row.Outcome)
	}
	if outcomes[stuck][ClientWeaver].Outcome.Status != statusSucceeded {
		t.Fatalf("weaver row %+v", outcomes[stuck][ClientWeaver].Outcome)
	}
	results, _, _ := ReadResults(out)
	if results[stuck].Class != ClassExcluded || len(results) != 6 {
		t.Fatalf("class %q, %d results", results[stuck].Class, len(results))
	}
	record := readRunRecord(t, out)
	if len(record.Exclusions) != 1 || record.Exclusions[0].ID != stuck || record.Exclusions[0].Client != ClientSAB || record.Exclusions[0].Reason != cfg.Exclude.Reason {
		t.Fatalf("run.json exclusions %+v", record.Exclusions)
	}

	report, err := BuildReport(out)
	if err != nil {
		t.Fatal(err)
	}
	if report.Overall.Matrix.Entries != 5 || len(report.Exclusions) != 1 || report.Exclusions[0].OtherStatus != statusSucceeded {
		t.Fatalf("report: %d entries, exclusions %+v", report.Overall.Matrix.Entries, report.Exclusions)
	}
	for _, d := range report.Disagreements {
		if d.ID == stuck {
			t.Fatal("an excluded entry is listed to read")
		}
	}
	var text bytes.Buffer
	PrintReport(&text, report)
	for _, want := range []string{"1 exclusions keep entries from a client; those entries are not in the matrix", "Excluded (1)", "reason: par2 repair holds"} {
		if !strings.Contains(text.String(), want) {
			t.Errorf("report text lacks %q", want)
		}
	}

	// A resume without the flags keeps it, writes nothing and runs nothing.
	cfg.Exclude = ExcludeRequest{}
	env.launches = nil
	summary, err = Run(context.Background(), cfg)
	if err != nil || summary.Excluded != 0 || len(env.launches) != 0 || len(readRunRecord(t, out).Exclusions) != 1 {
		t.Fatalf("later resume %+v %v %v", summary, env.launches, err)
	}
}

// Excluded from both clients before anything ran: neither is given it, and
// it joins as excluded at once.
func TestExcludeFromBothBeforeAnyPhase(t *testing.T) {
	corpus, entries := writeCorpus(t, 4)
	out := t.TempDir()
	ordered := ShuffleEntries(entries, 7)
	skip := ordered[1].ID
	env := &fakeEnv{t: t, scripts: map[string]jobScript{}}
	cfg := queueConfig(t, corpus, out, env)
	cfg.Exclude = ExcludeRequest{IDs: []string{skip}, Reason: "known bad"}
	summary, err := Run(context.Background(), cfg)
	if err != nil || summary.Excluded != 2 {
		t.Fatalf("summary %+v %v", summary, err)
	}
	for client, stems := range submitted(env) {
		if slices.Contains(stems, skip) {
			t.Fatalf("%s was given the excluded entry", client)
		}
	}
	results, _, _ := ReadResults(out)
	if results[skip].Class != ClassExcluded || results[skip].Clients[ClientWeaver].Status != statusExcluded || results[skip].Clients[ClientSAB].Status != statusExcluded {
		t.Fatalf("result %+v", results[skip])
	}
	if got := readRunRecord(t, out).Exclusions; len(got) != 2 {
		t.Fatalf("run.json exclusions %+v", got)
	}
}

// An exclusion is refused, and nothing recorded, for an entry and client
// with a real outcome, an unknown id, no reason, or a client not in the run;
// and a rerun does not take one.
func TestExcludeRefusals(t *testing.T) {
	corpus, entries := writeCorpus(t, 4)
	out := t.TempDir()
	ordered := ShuffleEntries(entries, 7)
	env := &fakeEnv{t: t, scripts: map[string]jobScript{}}
	cfg := queueConfig(t, corpus, out, env)
	stop := make(chan struct{})
	cfg.Stop = stop
	env.onDone = func(_ *fakeQueue, client, id string) {
		if client == ClientWeaver && id == ordered[0].ID {
			close(stop)
		}
	}
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	env.onDone = nil
	cfg.Stop = nil
	cfg.Seed = 0
	ran := ordered[0].ID
	for name, request := range map[string]ExcludeRequest{
		"real outcome":    {IDs: []string{ran}, Reason: "r"},
		"real for weaver": {IDs: []string{ordered[2].ID, ran}, Client: ClientWeaver, Reason: "r"},
		"unknown id":      {IDs: []string{"ffffffffffffffff"}, Reason: "r"},
		"no reason":       {IDs: []string{ordered[2].ID}, Reason: "  "},
		"unknown client":  {IDs: []string{ordered[2].ID}, Client: "nzbget", Reason: "r"},
	} {
		cfg.Exclude = request
		env.launches = nil
		if _, err := Run(context.Background(), cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if len(env.launches) != 0 || len(readRunRecord(t, out).Exclusions) != 0 {
			t.Errorf("%s: launches %v, exclusions %+v", name, env.launches, readRunRecord(t, out).Exclusions)
		}
	}
	// Excluding SABnzbd only is fine for an entry only Weaver has run.
	cfg.Exclude = ExcludeRequest{IDs: []string{ran}, Client: ClientSAB, Reason: "r"}
	cfg.Rerun = &RerunSpec{Client: ClientWeaver, IDs: []string{ran}}
	if _, err := Run(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "not by a rerun") {
		t.Fatalf("rerun took an exclusion: %v", err)
	}
	cfg.Rerun = nil
	cfg.Stop = closedStop()
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if got := readRunRecord(t, out).Exclusions; len(got) != 1 {
		t.Fatalf("exclusions %+v", got)
	}
}

func closedStop() <-chan struct{} {
	stop := make(chan struct{})
	close(stop)
	return stop
}

// countingFree reads free space as a function of the fake clock and keeps
// each reading's time.
type countingFree struct {
	mu    sync.Mutex
	clock *fakeClock
	reads []time.Time
	free  func(now time.Time) uint64
}

func (c *countingFree) read(string) (uint64, error) {
	now := c.clock.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads = append(c.reads, now)
	return c.free(now), nil
}

// A phase whose jobs finish nothing still reads free space on the cadence,
// and stops near the floor with its client stopped. The job it cut short has
// no row and runs again on resume.
func TestDiskFloorReadOnCadenceWhileNothingFinishes(t *testing.T) {
	corpus, entries := writeCorpus(t, 4)
	out := t.TempDir()
	ordered := ShuffleEntries(entries, 7)
	busy := ordered[0].ID
	env := &fakeEnv{t: t, scripts: map[string]jobScript{busy: {activePolls: -1}}}
	cfg := queueConfig(t, corpus, out, env)
	cfg.Only = []string{busy}
	cfg.Timeout.Floor = time.Hour
	cfg.diskCheckEvery = 20 * time.Second
	cfg.DiskFloor = 25 << 30
	clock := cfg.Clock.(*fakeClock)
	start := clock.Now()
	drop := start.Add(95 * time.Second)
	free := &countingFree{clock: clock, free: func(now time.Time) uint64 {
		if now.Before(drop) {
			return 100 << 30
		}
		return 20 << 30
	}}
	cfg.FreeSpace = free.read
	_, err := Run(context.Background(), cfg)
	if !errors.Is(err, ErrDiskFloor) {
		t.Fatalf("err %v", err)
	}
	free.mu.Lock()
	reads := append([]time.Time(nil), free.reads...)
	free.mu.Unlock()
	last := reads[len(reads)-1]
	if last.Before(drop) || last.Sub(drop) > cfg.diskCheckEvery+cfg.PollInterval {
		t.Fatalf("stopped at %s, %s after the drop", last.Sub(start), last.Sub(drop))
	}
	// Between the readings at launch and the stop, one every cadence.
	var running []time.Time
	for _, at := range reads {
		if at.After(start) {
			running = append(running, at)
		}
	}
	for i := 1; i < len(running); i++ {
		if gap := running[i].Sub(running[i-1]); gap < cfg.diskCheckEvery || gap > cfg.diskCheckEvery+cfg.PollInterval {
			t.Fatalf("readings %v apart", gap)
		}
	}
	if len(running) < 4 {
		t.Fatalf("%d readings while the phase ran", len(running))
	}
	env.mu.Lock()
	stopped := env.queues[0].stopped
	env.mu.Unlock()
	if !stopped {
		t.Fatal("the client was left running")
	}
	if outcomes, _ := ReadOutcomes(out); len(outcomes) != 0 {
		t.Fatalf("outcomes %v", outcomes)
	}
	phases, _ := ReadPhases(out)
	if len(phases) != 1 || phases[0].Complete || !strings.Contains(phases[0].Error, "disk floor") {
		t.Fatalf("phases %+v", phases)
	}
}

// Free space is read again right before the batch is submitted: a volume
// that ran low while the client started gets nothing submitted.
func TestDiskFloorCheckedBeforeSubmission(t *testing.T) {
	corpus, entries := writeCorpus(t, 4)
	out := t.TempDir()
	ordered := ShuffleEntries(entries, 7)
	env := &fakeEnv{t: t, scripts: map[string]jobScript{}}
	cfg := queueConfig(t, corpus, out, env)
	cfg.Only = []string{ordered[0].ID}
	calls := 0
	cfg.FreeSpace = func(string) (uint64, error) {
		calls++
		if calls == 1 {
			return 100 << 30, nil
		}
		return 512 << 20, nil
	}
	if _, err := Run(context.Background(), cfg); !errors.Is(err, ErrDiskFloor) {
		t.Fatalf("err %v", err)
	}
	env.mu.Lock()
	q := env.queues[0]
	env.mu.Unlock()
	if len(q.jobs) != 0 || !q.stopped {
		t.Fatalf("%d submitted, stopped %v", len(q.jobs), q.stopped)
	}
	phases, _ := ReadPhases(out)
	if len(phases) != 1 || !strings.Contains(phases[0].Error, "disk floor") {
		t.Fatalf("phases %+v", phases)
	}
}
