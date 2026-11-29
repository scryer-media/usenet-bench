package downloadoff

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/scryer-media/usenet-bench/internal/benchmark"
	"github.com/scryer-media/usenet-bench/internal/clientadapter"
)

// LiveSampleSupported and LiveSample act as the SABnzbd adapter does when
// the env turns them on: a job in the queue answers its slot and file list.
// Each sample logs a line naming the provider's host and account, as a real
// client's log can, so the test sees them scrubbed.
func (q *fakeQueue) LiveSampleSupported() bool { return q.env.live && q.client == ClientSAB }

func (q *fakeQueue) LiveSample(_ context.Context, id string) clientadapter.LiveJobSample {
	q.mu.Lock()
	defer q.mu.Unlock()
	sample := clientadapter.LiveJobSample{Client: q.client, JobID: id, SampledAt: time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC), Parts: map[string]json.RawMessage{}, Errors: map[string]string{}}
	if job := q.find(id); job != nil && job.state != clientadapter.JobStateComplete && job.state != clientadapter.JobStateFailed {
		sample.InQueue = true
		sample.Parts["queue_slot"] = json.RawMessage(fmt.Sprintf(`{"nzo_id":%q,"mb":"0.01","mbleft":"0.00","mbmissing":"0.00","note":"server 127.0.0.1 account bench"}`, id))
		sample.Parts["files"] = json.RawMessage(`[{"filename":"a.bin","mb":"0.00","mbleft":"0.00","bytes":"1000.00","status":"finished","nzf_id":"SABnzbd_nzf_1"}]`)
		q.log(fmt.Sprintf("sampled %s on 127.0.0.1 as bench", q.tag(job)))
	}
	if q.env.sampleErr != "" {
		sample.Errors["files"] = q.env.sampleErr
	}
	q.samples[id]++
	delete(q.needSample, id)
	q.cond.Broadcast()
	return sample
}

// movingScripts has every job report bytes for two polls before it ends, so
// a poll sees it started and the sampler samples it.
func movingScripts(entries []Entry) map[string]jobScript {
	scripts := map[string]jobScript{}
	for _, entry := range entries {
		scripts[entry.ID] = jobScript{activePolls: 3}
	}
	return scripts
}

// Each job's evidence goes into its entry profile, scrubbed, before the
// job's files are deleted; the NZB's facts are written once per entry.
func TestEvidenceSavedPerJobAndScrubbed(t *testing.T) {
	corpus, entries := writeCorpus(t, 2)
	out := t.TempDir()
	env := &fakeEnv{t: t, scripts: movingScripts(entries), live: true}
	cfg := queueConfig(t, corpus, out, env)
	// The intermediate folder of a finished job is gone before the next
	// outcome is recorded.
	env.onDone = func(q *fakeQueue, client, id string) {
		if _, err := os.Stat(filepath.Join(q.IncompleteDir(), id)); !os.IsNotExist(err) {
			t.Errorf("%s %s intermediate folder still there: %v", client, id, err)
		}
	}
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	results, _, err := ReadResults(out)
	if err != nil {
		t.Fatal(err)
	}
	outcomes, err := ReadOutcomes(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		profile := readProfile(t, filepath.Join(out, results[entry.ID].Profile))
		for _, name := range []string{"nzb-facts.json",
			"sabnzbd/" + DeliveredFilesName, "sabnzbd/" + IncompleteFilesName, "sabnzbd/" + LiveSampleName, "sabnzbd/" + LogSliceName, "sabnzbd/" + PostProcessName,
			"weaver/" + DeliveredFilesName, "weaver/" + IncompleteFilesName, "weaver/" + LogSliceName, "weaver/" + PostProcessName} {
			if _, ok := profile[name]; !ok {
				t.Errorf("%s: profile lacks %s (has %v)", entry.ID, name, sortedKeys(profile))
			}
		}
		if _, ok := profile["weaver/"+LiveSampleName]; ok {
			t.Errorf("%s: Weaver has no live sample", entry.ID)
		}
		if _, ok := profile["sabnzbd/"+CaptureErrorsName]; ok {
			t.Errorf("%s: no capture step failed: %s", entry.ID, profile["sabnzbd/"+CaptureErrorsName])
		}
		for name, contents := range profile {
			for _, secret := range []string{testPassword, "127.0.0.1"} {
				if bytes.Contains(contents, []byte(secret)) {
					t.Errorf("%s: %s holds %q", entry.ID, name, secret)
				}
			}
			if bytes.Contains(contents, []byte(" bench")) {
				t.Errorf("%s: %s holds the account name", entry.ID, name)
			}
		}
		var incomplete IncompleteListing
		if err := json.Unmarshal(profile["sabnzbd/"+IncompleteFilesName], &incomplete); err != nil {
			t.Fatal(err)
		}
		if len(incomplete.Files) != 1 || incomplete.Files[0].Path != entry.ID+"/part.bin" || incomplete.Files[0].Size != int64(len("partial")) {
			t.Errorf("%s: incomplete listing %+v", entry.ID, incomplete)
		}
		var delivered deliveredFiles
		if err := json.Unmarshal(profile["sabnzbd/"+DeliveredFilesName], &delivered); err != nil {
			t.Fatal(err)
		}
		if len(delivered.Files) != 1 || delivered.Files[0].SHA256 == "" || delivered.OutputFolder != entry.ID {
			t.Errorf("%s: delivered %+v", entry.ID, delivered)
		}
		var live liveSampleFile
		if err := json.Unmarshal(profile["sabnzbd/"+LiveSampleName], &live); err != nil {
			t.Fatal(err)
		}
		if live.Samples < 1 || !live.Sample.InQueue || len(live.Files) != 1 || live.Files[0].Bytes != 1000 || live.MissingBytes == nil || *live.MissingBytes != 0 {
			t.Errorf("%s: live sample %+v", entry.ID, live)
		}
		slice := string(profile["sabnzbd/"+LogSliceName])
		if !strings.Contains(slice, "downloading SABnzbd_nzo_") || !strings.Contains(slice, scrubbedWord) {
			t.Errorf("%s: SABnzbd log slice\n%s", entry.ID, slice)
		}
		post := string(profile["sabnzbd/"+PostProcessName])
		if !strings.Contains(post, "[Repair]") || !strings.Contains(post, "Repaired in 1 second") {
			t.Errorf("%s: SABnzbd post-processing\n%s", entry.ID, post)
		}
		if post := string(profile["weaver/"+PostProcessName]); !strings.Contains(post, "REPAIR_COMPLETE: repaired 1 block") {
			t.Errorf("%s: Weaver post-processing\n%s", entry.ID, post)
		}
		var facts NZBFacts
		if err := json.Unmarshal(profile["nzb-facts.json"], &facts); err != nil {
			t.Fatal(err)
		}
		if facts.Files != 1 || facts.Segments != 1 || facts.FileList[0].Name != "a.bin" || facts.FileList[0].ExpectedSegments != 1 {
			t.Errorf("%s: facts %+v", entry.ID, facts)
		}
		if _, err := os.Stat(nzbFactsPath(out, entry.ID)); err != nil {
			t.Errorf("%s: facts file: %v", entry.ID, err)
		}
		sab := outcomes[entry.ID][ClientSAB].Outcome
		if sab.Evidence == nil || sab.Evidence.IncompleteFiles != 1 || sab.Evidence.LiveSamples < 1 || len(sab.Evidence.Errors) != 0 {
			t.Errorf("%s: SABnzbd evidence %+v", entry.ID, sab.Evidence)
		}
		if weaver := outcomes[entry.ID][ClientWeaver].Outcome; weaver.Evidence == nil || weaver.Evidence.LiveSamples != 0 {
			t.Errorf("%s: Weaver evidence %+v", entry.ID, weaver.Evidence)
		}
	}
}

// A SABnzbd-only run makes a baseline: two phases, half A then half B, each
// entry joined alone. A stop part way and a resume finish it without
// redoing a finished job, and a capture step that fails is recorded while
// the job's outcome stands.
func TestSABOnlyRunResumesAndRecordsCaptureErrors(t *testing.T) {
	corpus, entries := writeCorpus(t, 5)
	out := t.TempDir()
	ordered := ShuffleEntries(entries, 7)
	env := &fakeEnv{t: t, scripts: movingScripts(entries), live: true, sampleErr: "get_files refused"}
	cfg := queueConfig(t, corpus, out, env)
	cfg.Clients = []string{ClientSAB}
	stop := make(chan struct{})
	cfg.Stop = stop
	env.onDone = func(_ *fakeQueue, _, id string) {
		if id == ordered[0].ID {
			close(stop)
		}
	}
	summary, err := Run(context.Background(), cfg)
	if err != nil || !summary.Stopped {
		t.Fatalf("first run %+v %v", summary, err)
	}
	env.onDone, env.launches, cfg.Stop, cfg.Seed = nil, nil, nil, 0
	if summary, err = Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(env.launches, " "); got != "1:sabnzbd:2 2:sabnzbd:2" {
		t.Fatalf("resume launches %s", got)
	}
	results, order, err := ReadResults(out)
	if err != nil || len(order) != 5 {
		t.Fatalf("results %v %v", order, err)
	}
	for id, line := range results {
		if line.Class != ClassSingleClient || len(line.Clients) != 1 || len(line.ClientOrder) != 1 {
			t.Errorf("%s: %+v", id, line)
		}
		if sab := line.Clients[ClientSAB]; sab.Status != statusSucceeded || sab.Evidence == nil || len(sab.Evidence.Errors) == 0 {
			t.Errorf("%s: outcome %+v", id, sab)
		}
		profile := readProfile(t, filepath.Join(out, line.Profile))
		if !strings.Contains(string(profile["sabnzbd/"+CaptureErrorsName]), "get_files refused") {
			t.Errorf("%s: capture errors %q", id, profile["sabnzbd/"+CaptureErrorsName])
		}
	}
	// Every outcome row is written once: no finished job ran twice.
	lines := 0
	if err := readJSONLines(filepath.Join(out, OutcomesName), func(OutcomeLine) { lines++ }); err != nil || lines != 5 {
		t.Fatalf("%d outcome rows %v", lines, err)
	}
	record := readRunRecord(t, out)
	if strings.Join(record.Clients, ",") != ClientSAB || record.Seed != 7 {
		t.Fatalf("run record %+v", record)
	}
	report, err := BuildReport(out)
	if err != nil {
		t.Fatal(err)
	}
	if report.Overall.Matrix.SingleClient != 5 || report.Overall.Matrix.SABCompleted != 5 {
		t.Fatalf("matrix %+v", report.Overall.Matrix)
	}
}

// A Weaver-only run against a SABnzbd baseline takes the baseline's seed,
// is compared entry by entry in the report, counts an entry the baseline
// has no row for as no baseline, and names both clients' evidence where they
// differ.
func TestWeaverOnlyAgainstBaseline(t *testing.T) {
	corpus, entries := writeCorpus(t, 4)
	ordered := ShuffleEntries(entries, 7)
	failing := ordered[0].ID
	missing := ordered[3].ID
	baseline := t.TempDir()
	sabEnv := &fakeEnv{t: t, scripts: map[string]jobScript{failing: {activePolls: 2, fail: true}}, live: true}
	sabCfg := queueConfig(t, corpus, baseline, sabEnv)
	sabCfg.Clients = []string{ClientSAB}
	sabCfg.Only = []string{ordered[0].ID, ordered[1].ID, ordered[2].ID}
	if _, err := Run(context.Background(), sabCfg); err != nil {
		t.Fatal(err)
	}
	before := readFiles(t, baseline)

	out := t.TempDir()
	weaverEnv := &fakeEnv{t: t, scripts: map[string]jobScript{}}
	cfg := queueConfig(t, corpus, out, weaverEnv)
	cfg.Clients = []string{ClientWeaver}
	cfg.Seed = 0
	cfg.Baseline = baseline
	var logged []string
	cfg.Log = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if record := readRunRecord(t, out); record.Seed != 7 || record.Baseline != baseline {
		t.Fatalf("run record %+v", record)
	}
	if !strings.Contains(strings.Join(logged, "\n"), "has no sabnzbd row for 1 planned entries") {
		t.Fatalf("log does not count the uncovered entry:\n%s", strings.Join(logged, "\n"))
	}
	report, err := BuildReport(out)
	if err != nil {
		t.Fatal(err)
	}
	m := report.Overall.Matrix
	if m.Entries != 3 || m.WeaverOnly != 1 || m.BothCompleteMatch+m.BothCompleteDiffer != 2 || m.SingleClient != 0 {
		t.Fatalf("matrix %+v", m)
	}
	if len(report.NotCompared) != 1 || report.NotCompared[0].ID != missing || !strings.Contains(report.NotCompared[0].Reason, "no sabnzbd row") || !report.NotCompared[0].NoRow {
		t.Fatalf("not compared %+v", report.NotCompared)
	}
	if report.NoBaseline != 1 || report.NoBaselineStatus[statusSucceeded] != 1 {
		t.Fatalf("no baseline %d %v", report.NoBaseline, report.NoBaselineStatus)
	}
	if len(report.Evidence) != 1 || report.Evidence[0].ID != failing || len(report.Evidence[0].Sides) != 2 {
		t.Fatalf("evidence %+v", report.Evidence)
	}
	for _, side := range report.Evidence[0].Sides {
		run := out
		if side.Client == ClientSAB {
			run = baseline
		}
		if side.Run != run || !strings.HasPrefix(side.Archive, run) || side.PhaseArchive == "" {
			t.Errorf("side %+v", side)
		}
		if _, err := os.Stat(side.Archive); err != nil {
			t.Errorf("archive %v", err)
		}
		want := side.Client + "/" + LogSliceName
		if !strings.Contains(strings.Join(side.Members, ","), want) {
			t.Errorf("%s members %v", side.Client, side.Members)
		}
	}
	var text bytes.Buffer
	PrintReport(&text, report)
	for _, want := range []string{"No baseline (1)", "weaver here: succeeded 1", "Evidence (1)", report.Evidence[0].Sides[0].Archive, "sabnzbd/" + LiveSampleName} {
		if !strings.Contains(text.String(), want) {
			t.Errorf("report text lacks %q:\n%s", want, text.String())
		}
	}
	// The report with the baseline named on its own reads the same.
	again, err := BuildReportAgainst(out, baseline)
	if err != nil || len(again.NotCompared) != 1 || len(again.Evidence) != 1 {
		t.Fatalf("named baseline %+v %v", again, err)
	}
	// The baseline is only read.
	after := readFiles(t, baseline)
	if len(after) != len(before) {
		t.Fatalf("baseline files changed: %d -> %d", len(before), len(after))
	}
	for name, contents := range before {
		if !bytes.Equal(after[name], contents) {
			t.Fatalf("baseline %s changed", name)
		}
	}
}

// Outcome rows written before the evidence existed load, and a baseline of
// a two-client run gives its SABnzbd rows; a false timeout and an excluded
// row are refused by name.
func TestBaselineReadsRowsWithoutEvidence(t *testing.T) {
	dir := t.TempDir()
	record := `{"schema_version":2,"seed":11,"clients":["weaver","sabnzbd"],"target":"docker-linux","connections":18,"transport":"tls"}`
	if err := os.WriteFile(filepath.Join(dir, "run.json"), []byte(record), 0o644); err != nil {
		t.Fatal(err)
	}
	rows := []string{
		`{"schema_version":1,"id":"a","client":"sabnzbd","phase":2,"half":"A","position":0,"outcome":{"client":"sabnzbd","status":"failed","message":"Aborted, cannot be completed","bytes_downloaded":10,"timeout_clock":"job_started"},"recorded_at":"2026-11-16T10:00:00Z"}`,
		`{"schema_version":1,"id":"a","client":"weaver","phase":1,"half":"A","position":0,"outcome":{"client":"weaver","status":"succeeded"},"recorded_at":"2026-11-16T09:00:00Z"}`,
		`{"schema_version":1,"id":"b","client":"sabnzbd","phase":3,"half":"B","position":1,"outcome":{"client":"sabnzbd","status":"timed_out","message":"no terminal state within 31m of becoming active"},"recorded_at":"2026-11-16T11:00:00Z"}`,
		`{"schema_version":1,"id":"c","client":"sabnzbd","phase":2,"half":"A","position":2,"outcome":{"client":"sabnzbd","status":"excluded"},"recorded_at":"2026-11-16T11:00:00Z"}`,
	}
	if err := os.WriteFile(filepath.Join(dir, OutcomesName), []byte(strings.Join(rows, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := checkBaseline(dir, ClientWeaver); err != nil {
		t.Fatal(err)
	}
	if _, err := checkBaseline(dir, ClientSAB); err != nil {
		t.Fatalf("a two-client baseline gives either client's rows: %v", err)
	}
	baseline, err := ReadBaseline(dir, ClientSAB)
	if err != nil {
		t.Fatal(err)
	}
	if len(baseline.Usable) != 1 || baseline.Usable["a"].Outcome.Evidence != nil || baseline.Usable["a"].Outcome.Status != statusFailed {
		t.Fatalf("usable %+v", baseline.Usable)
	}
	if !strings.Contains(baseline.missingReason("b"), "not a verdict") || !strings.Contains(baseline.missingReason("c"), "excluded") || !strings.Contains(baseline.missingReason("d"), "no sabnzbd row") {
		t.Fatalf("reasons b=%q c=%q d=%q", baseline.missingReason("b"), baseline.missingReason("c"), baseline.missingReason("d"))
	}
}

func TestSingleClientValidation(t *testing.T) {
	base := Config{CorpusDir: "c", OutDir: "o", Provider: benchmark.ProviderEnv{Connections: 1}, Timeout: TimeoutPolicy{Floor: time.Minute, MinBytesPerSecond: 1}}
	for _, tc := range []struct {
		clients  []string
		baseline string
		ok       bool
	}{
		{[]string{ClientSAB}, "", true},
		{[]string{ClientWeaver}, "b", true},
		{[]string{"nzbget"}, "", false},
		{[]string{ClientWeaver, ClientSAB}, "b", false},
		{[]string{ClientWeaver, ClientSAB, ClientSAB}, "", false},
	} {
		cfg := base
		cfg.Clients, cfg.Baseline = tc.clients, tc.baseline
		if err := cfg.validate(); (err == nil) != tc.ok {
			t.Errorf("%v baseline %q: %v", tc.clients, tc.baseline, err)
		}
	}
	two := base
	two.Clients, two.OnlyMissingFrom = []string{ClientWeaver, ClientSAB}, "b"
	if err := two.validate(); err == nil {
		t.Error("--only-missing-from was taken with two clients")
	}
	var phases []string
	for _, phase := range PlanPhases([]string{ClientSAB}, false) {
		phases = append(phases, fmt.Sprintf("%d:%s:%s", phase.Number, phase.Client, phase.Half))
	}
	if got := strings.Join(phases, " "); got != "1:sabnzbd:A 2:sabnzbd:B" {
		t.Fatalf("phases %s", got)
	}
}

// A log slice runs from the first line naming the job to the last, across
// rotated files oldest first, with the lines after it bounded.
func TestLogSliceAcrossRotation(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, lines ...string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	paths := []string{
		write("sabnzbd.log", "added nzo_X done", "after 1", "after 2"),
		write("sabnzbd.log.1", "middle line", "nzo_X post-processing"),
		write("sabnzbd.log.2", "before", "nzo_X queued"),
	}
	sets := logSets(paths)
	if len(sets) != 1 || len(sets[0].paths) != 3 || filepath.Base(sets[0].paths[0]) != "sabnzbd.log.2" || filepath.Base(sets[0].paths[2]) != "sabnzbd.log" {
		t.Fatalf("sets %+v", sets)
	}
	slice, err := sliceLog(sets[0], []string{"nzo_X"}, time.Time{}, time.UTC)
	if err != nil || !slice.found || slice.left != 0 || slice.fromTime {
		t.Fatalf("slice %+v %v", slice, err)
	}
	got := strings.Join(append(slice.head, slice.tail...), "|")
	if got != "nzo_X queued|middle line|nzo_X post-processing|added nzo_X done|after 1|after 2" {
		t.Fatalf("slice %s", got)
	}
	if len(slice.named) != 3 {
		t.Fatalf("named %v", slice.named)
	}
	// With timestamps, the span starts at the job's own start, not at its
	// submission line; every line naming the job is still kept.
	stamped := logSet{name: "sab.log", paths: []string{write("sab.log",
		"2026-11-17 12:00:00,000::INFO::[nzbqueue:1] added nzo_X",
		"2026-11-17 12:00:01,000::INFO::[nzbqueue:1] other job busy",
		"2026-11-17 12:10:00,000::INFO::[downloader:1] article missing",
		"2026-11-17 12:11:00,000::INFO::[newsunpack:1] par2 nzo_X needs 4 blocks",
		"  continuation of par2 output",
	)}}
	slice, err = sliceLog(stamped, []string{"nzo_X"}, time.Date(2026, 11, 17, 12, 9, 0, 0, time.UTC), time.UTC)
	if err != nil || !slice.fromTime {
		t.Fatalf("stamped %+v %v", slice, err)
	}
	if got := strings.Join(slice.head, "|"); strings.Contains(got, "other job busy") || !strings.HasPrefix(got, "2026-11-17 12:10:00,000") || !strings.HasSuffix(got, "continuation of par2 output") {
		t.Fatalf("stamped span %s", got)
	}
	if len(slice.named) != 2 || !strings.Contains(slice.named[0], "added nzo_X") {
		t.Fatalf("stamped named %v", slice.named)
	}
	// Weaver's tracing lines carry RFC 3339 times.
	if at, ok := lineTime("2026-11-17T12:00:00.5Z  INFO weaver: job 3", time.Local); !ok || !at.Equal(time.Date(2026, 11, 17, 12, 0, 0, 5e8, time.UTC)) {
		t.Fatalf("rfc3339 %v %v", at, ok)
	}
}

func TestNZBFacts(t *testing.T) {
	nzb := `<?xml version="1.0" encoding="utf-8"?>
<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">
 <file poster="p@example.invalid" date="1700000000" subject="post &quot;a.rar&quot; yEnc (1/3)">
  <groups><group>alt.binaries.test</group></groups>
  <segments><segment bytes="100" number="1">1@example.invalid</segment><segment bytes="100" number="3">3@example.invalid</segment></segments>
 </file>
 <file poster="p@example.invalid" date="1700000000" subject="post &quot;a.vol03+04.par2&quot; yEnc (1/1)">
  <groups><group>alt.binaries.test</group></groups>
  <segments><segment bytes="50" number="1">4@example.invalid</segment></segments>
 </file>
 <file poster="p@example.invalid" date="1700000000" subject="post &quot;a.par2&quot; yEnc (1/1)">
  <groups><group>alt.binaries.test</group></groups>
  <segments><segment bytes="5" number="1">5@example.invalid</segment></segments>
 </file>
</nzb>`
	facts := ReadNZBFacts("x", []byte(nzb), time.Unix(0, 0))
	if facts.Error != "" || facts.Files != 3 || facts.Segments != 4 || facts.SegmentsShort != 1 || facts.RecoveryFiles != 2 || facts.RecoveryBlocks != 4 || facts.RecoveryBytes != 55 {
		t.Fatalf("facts %+v", facts)
	}
	first := facts.FileList[0]
	if first.Name != "a.rar" || first.ExpectedSegments != 3 || first.MissingCount != 1 || len(first.MissingNumbers) != 1 || first.MissingNumbers[0] != 2 || first.Recovery != "" {
		t.Fatalf("first %+v", first)
	}
	if facts.FileList[1].Recovery != recoveryPAR2Volume || facts.FileList[2].Recovery != recoveryPAR2Index {
		t.Fatalf("recovery %+v", facts.FileList)
	}
	for _, name := range []string{"a.par3", "a.part01.rev", "A.REV"} {
		if kind, _ := recoveryKind(name); kind == "" {
			t.Errorf("%s is recovery", name)
		}
	}
	if bad := ReadNZBFacts("y", []byte("not xml"), time.Unix(0, 0)); bad.Error == "" {
		t.Fatal("a broken NZB records its error")
	}
}

func TestScrubberWholeWords(t *testing.T) {
	s := newScrubber(benchmark.ProviderEnv{Host: "news.example.invalid", Username: "acct", Password: "pw-long-secret"})
	got := string(s.apply([]byte("news.example.invalid:563 user acct pass pw-long-secret account acctx")))
	if strings.Contains(got, "news.example.invalid") || strings.Contains(got, " acct ") || strings.Contains(got, "pw-long-secret") || !strings.Contains(got, "acctx") || !strings.Contains(got, "account") {
		t.Fatalf("scrubbed %q", got)
	}
}
