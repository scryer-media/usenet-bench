package downloadoff

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/scryer-media/usenet-bench/internal/benchmark"
	"github.com/scryer-media/usenet-bench/internal/clientadapter"
)

// fakeClock moves only when the phase waits on it: each wait advances it by
// the interval and returns at once.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	c.mu.Unlock()
	ready := make(chan time.Time, 1)
	ready <- now
	return ready
}

// jobScript is how the fake client runs one entry.
type jobScript struct {
	// activePolls is how many polls the job stays active before it ends;
	// -1 never ends.
	activePolls int
	fail        bool
	// neverStarts keeps the job queued, and every job behind it.
	neverStarts bool
	// holdsExe fails the job as Weaver's unwanted-extension check does,
	// while the client's list holds .exe.
	holdsExe bool
	// partial ends the Weaver job as Weaver 0.17 ends a partial delivery:
	// one usable file delivered, status FAILED, outcome PARTIAL. SABnzbd's
	// job completes.
	partial bool
}

type fakeJob struct {
	id, stem string
	state    clientadapter.JobState
	polls    int
	bytes    int64
	script   jobScript
}

// fakeQueue is one phase's client. It runs one job at a time, in submission
// order, and moves one step per poll. A poll waits until every job it
// reported terminal has been recorded, so each step is deterministic.
type fakeQueue struct {
	env     *fakeEnv
	client  string
	suite   string
	mu      sync.Mutex
	cond    *sync.Cond
	jobs    []*fakeJob
	waiting map[string]bool
	removed []string
	stopped bool
	// extensions is the client's unwanted-extension list; events is every
	// set, read and submission in order.
	extensions []string
	failStatus map[string]string
	events     []string
	// needSample is the started jobs the last poll reported, which the next
	// poll waits to see sampled when the env has live samples on.
	needSample map[string]bool
	samples    map[string]int
}

// fakeEnv is every fake client of a test.
type fakeEnv struct {
	t       *testing.T
	scripts map[string]jobScript
	mu      sync.Mutex
	// launches is "phase:client:jobs" per launch.
	launches []string
	queues   []*fakeQueue
	// onDone runs after each outcome is recorded.
	onDone func(q *fakeQueue, client, id string)
	// setErr fails the list change; readBack replaces what the list reads
	// back as after a change.
	setErr   error
	readBack []string
	// sabQueue has the SABnzbd client report its queued jobs as SABnzbd
	// does: active, "Downloading", with no bytes of their own.
	sabQueue bool
	// live gives the SABnzbd fake a live sample, as the real adapter has;
	// sampleErr is an error each sample reports beside its parts.
	live      bool
	sampleErr string
}

func (env *fakeEnv) launch(_ context.Context, launch PhaseLaunch) (QueueClient, error) {
	if _, err := os.Stat(launch.SuiteDir); err == nil {
		env.t.Errorf("phase directory %s already existed", launch.SuiteDir)
	}
	for _, dir := range []string{"downloads/complete", "downloads/incomplete", "config/logs"} {
		if err := os.MkdirAll(filepath.Join(launch.SuiteDir, filepath.FromSlash(dir)), 0o755); err != nil {
			return nil, err
		}
	}
	// The client's configuration carries the password, as real ones do.
	_ = os.WriteFile(filepath.Join(launch.SuiteDir, "config", "client.ini"), []byte("password = "+testPassword+"\n"), 0o644)
	q := &fakeQueue{env: env, client: launch.Phase.Client, suite: launch.SuiteDir, waiting: map[string]bool{}, failStatus: map[string]string{},
		needSample: map[string]bool{}, samples: map[string]int{}}
	if q.client == ClientWeaver {
		q.extensions = []string{".exe", ".bat"}
	}
	q.cond = sync.NewCond(&q.mu)
	env.mu.Lock()
	env.launches = append(env.launches, fmt.Sprintf("%d:%s:%d", launch.Phase.Number, launch.Phase.Client, len(launch.NZBPaths)))
	env.queues = append(env.queues, q)
	env.mu.Unlock()
	return q, nil
}

func (env *fakeEnv) done(client, id string) {
	env.mu.Lock()
	q := env.queues[len(env.queues)-1]
	env.mu.Unlock()
	if env.onDone != nil {
		env.onDone(q, client, id)
	}
	q.mu.Lock()
	for _, job := range q.jobs {
		if job.stem == id {
			delete(q.waiting, job.id)
		}
	}
	q.cond.Broadcast()
	q.mu.Unlock()
}

func (q *fakeQueue) log(line string) {
	path := filepath.Join(q.suite, "config", "logs", "client.log")
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		q.env.t.Error(err)
		return
	}
	_, _ = file.WriteString(line + "\n")
	_ = file.Close()
}

// tag is how the client names a job in its log.
func (q *fakeQueue) tag(job *fakeJob) string {
	if q.client == ClientSAB {
		return job.id
	}
	return "job_id=" + job.id
}

func (q *fakeQueue) Version() string { return q.client + "-test" }

func (q *fakeQueue) Submit(_ context.Context, nzbPath, name string) (string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, err := os.Stat(nzbPath); err != nil {
		q.env.t.Errorf("NZB missing at submission: %v", err)
	}
	stem := strings.TrimSuffix(name, ".nzb")
	q.events = append(q.events, "submit")
	id := fmt.Sprint(len(q.jobs) + 1)
	if q.client == ClientSAB {
		id = "SABnzbd_nzo_" + id
	}
	job := &fakeJob{id: id, stem: stem, state: clientadapter.JobStateQueued, script: q.env.scripts[stem]}
	if job.script.activePolls == 0 {
		job.script.activePolls = 1
	}
	q.jobs = append(q.jobs, job)
	q.log(fmt.Sprintf("queued %s as %s", stem, q.tag(job)))
	return id, nil
}

func (q *fakeQueue) Observe(_ context.Context, ids []string) (map[string]clientadapter.JobStatus, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.waiting) > 0 || len(q.needSample) > 0 {
		q.cond.Wait()
	}
	var active *fakeJob
	for _, job := range q.jobs {
		if job.state == clientadapter.JobStateActive {
			active = job
			break
		}
	}
	if active == nil {
		for _, job := range q.jobs {
			if job.state == clientadapter.JobStateQueued {
				if job.script.neverStarts {
					break
				}
				job.state = clientadapter.JobStateActive
				_ = os.MkdirAll(filepath.Join(q.suite, "downloads", "incomplete", job.stem), 0o755)
				_ = os.WriteFile(filepath.Join(q.suite, "downloads", "incomplete", job.stem, "part.bin"), []byte("partial"), 0o644)
				q.log(fmt.Sprintf("downloading %s with password %s", q.tag(job), testPassword))
				break
			}
		}
	} else {
		active.polls++
		active.bytes += 1000
		if active.script.activePolls >= 0 && active.polls >= active.script.activePolls {
			q.finishJob(active)
		}
	}
	statuses := map[string]clientadapter.JobStatus{}
	for _, job := range q.jobs {
		status := string(job.state)
		if text, ok := q.failStatus[job.id]; ok {
			status = text
		}
		reported := clientadapter.JobStatus{State: job.state, Status: status, DownloadedBytes: job.bytes}
		if q.client == ClientSAB && q.env.sabQueue && job.state == clientadapter.JobStateQueued {
			reported.State, reported.Status = clientadapter.JobStateActive, "Downloading"
		}
		statuses[job.id] = reported
		if q.LiveSampleSupported() && job.state == clientadapter.JobStateActive && job.bytes > 0 {
			q.needSample[job.id] = true
		}
	}
	return statuses, nil
}

func (q *fakeQueue) finishJob(job *fakeJob) {
	q.waiting[job.id] = true
	if job.script.holdsExe && slices.Contains(q.extensions, ".exe") {
		job.state = clientadapter.JobStateFailed
		q.failStatus[job.id] = "unwanted extension '.exe' in 'setup.exe'"
		q.log(fmt.Sprintf("%s failed: unwanted extension", q.tag(job)))
		return
	}
	if job.script.fail {
		job.state = clientadapter.JobStateFailed
		q.log(fmt.Sprintf("%s failed: repair needs 4 more blocks", q.tag(job)))
		return
	}
	job.state = clientadapter.JobStateComplete
	if job.script.partial && q.client == ClientWeaver {
		job.state = clientadapter.JobStatePartial
		q.failStatus[job.id] = "FAILED"
		q.log(fmt.Sprintf("%s delivered in part: 1 of 2 files", q.tag(job)))
	}
	dir := q.outputOf(job)
	_ = os.MkdirAll(dir, 0o755)
	name := "a8f3c1d9e2.mkv"
	if q.client == ClientSAB {
		name = "Synthetic.mkv"
	}
	_ = os.WriteFile(filepath.Join(dir, name), []byte("content of "+job.stem), 0o644)
	q.log(fmt.Sprintf("%s completed into %s", q.tag(job), dir))
}

func (q *fakeQueue) outputOf(job *fakeJob) string {
	return filepath.Join(q.suite, "downloads", "complete", job.stem)
}

func (q *fakeQueue) find(id string) *fakeJob {
	for _, job := range q.jobs {
		if job.id == id {
			return job
		}
	}
	return nil
}

func (q *fakeQueue) Detail(_ context.Context, id string) clientadapter.JobDetail {
	q.mu.Lock()
	defer q.mu.Unlock()
	job := q.find(id)
	detail := clientadapter.JobDetail{Client: q.client, JobID: id, Parts: map[string]json.RawMessage{}}
	if job == nil {
		detail.Errors = map[string]string{"job": "not found"}
		return detail
	}
	if q.client == ClientSAB {
		status := "Completed"
		if job.state != clientadapter.JobStateComplete {
			status = "Failed"
		}
		detail.Parts["history"] = json.RawMessage(fmt.Sprintf(`{"nzo_id":%q,"status":%q,"fail_message":"","bytes":2000,"downloaded":%d,"download_time":4,"postproc_time":1,"storage":%q,"stage_log":[{"name":"Repair","actions":["Repaired in 1 second"]}]}`, id, status, job.bytes, q.outputOf(job)))
	} else {
		detail.Parts["job"] = json.RawMessage(fmt.Sprintf(`{"id":%s,"status":"COMPLETE","error":null,"totalBytes":2000,"downloadedBytes":%d,"failedBytes":0,"health":1000,"outputDir":%q}`, id, job.bytes, q.outputOf(job)))
		detail.Parts["job_events"] = json.RawMessage(`[{"kind":"REPAIR_COMPLETE","message":"repaired 1 block"}]`)
	}
	return detail
}

// Remove takes the job out but, unlike a real client, leaves its files, so
// the test sees the harness delete them.
func (q *fakeQueue) Remove(_ context.Context, id string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.removed = append(q.removed, id)
	if job := q.find(id); job != nil && job.state == clientadapter.JobStateActive {
		job.state = clientadapter.JobStateFailed
	}
	return nil
}

// SetUnwantedExtensions and UnwantedExtensions act as Weaver's setting does;
// SABnzbd's fake has no such setting, as the real adapter refuses it.
func (q *fakeQueue) SetUnwantedExtensions(_ context.Context, extensions []string) ([]string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.events = append(q.events, "set")
	if q.client != ClientWeaver {
		return nil, errors.New("this client's adapter cannot set an unwanted extension list")
	}
	if q.env.setErr != nil {
		return nil, q.env.setErr
	}
	q.extensions = append([]string{}, extensions...)
	if q.env.readBack != nil {
		q.extensions = append([]string{}, q.env.readBack...)
	}
	return append([]string{}, extensions...), nil
}

func (q *fakeQueue) UnwantedExtensions(context.Context) ([]string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.events = append(q.events, "read")
	return append([]string{}, q.extensions...), nil
}

func (q *fakeQueue) HostPath(clientPath string) (string, bool) { return clientPath, true }
func (q *fakeQueue) OutputDir() string                         { return filepath.Join(q.suite, "downloads", "complete") }
func (q *fakeQueue) IncompleteDir() string                     { return filepath.Join(q.suite, "downloads", "incomplete") }

func (q *fakeQueue) Stop(context.Context) ClientStop {
	q.mu.Lock()
	q.stopped = true
	q.mu.Unlock()
	cpu := uint64(5e9)
	return ClientStop{CPUNanoseconds: &cpu}
}

func queueConfig(t *testing.T, corpus, out string, env *fakeEnv) Config {
	cfg := Config{
		CorpusDir:    corpus,
		OutDir:       out,
		Provider:     benchmark.ProviderEnv{Host: "127.0.0.1", Port: "1119", Username: "bench", Password: testPassword, Connections: 4},
		Target:       benchmark.MacOSNative,
		Clients:      []string{ClientWeaver, ClientSAB},
		Seed:         7,
		Timeout:      TimeoutPolicy{Floor: time.Minute, MinBytesPerSecond: 1_000_000},
		PollInterval: 10 * time.Second,
		DiskFloor:    1 << 30,
		Launch:       env.launch,
		Clock:        &fakeClock{now: time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)},
		FreeSpace:    func(string) (uint64, error) { return 100 << 30, nil },
	}
	cfg.jobDone = env.done
	return cfg
}

func TestPhaseSplitAndOrder(t *testing.T) {
	_, entries := writeCorpus(t, 7)
	ordered := ShuffleEntries(entries, 3)
	planned := planEntries(ordered, nil, 0, nil, false)
	for _, entry := range planned {
		want := HalfA
		if entry.Position%2 == 1 {
			want = HalfB
		}
		if entry.Half != want || ordered[entry.Position].ID != entry.ID {
			t.Fatalf("entry %+v", entry)
		}
	}
	// --only keeps an entry's place, so it stays in its half.
	picked := planEntries(ordered, []string{ordered[3].ID, ordered[4].ID}, 0, nil, false)
	if len(picked) != 2 || picked[0].Position != 3 || picked[0].Half != HalfB || picked[1].Half != HalfA {
		t.Fatalf("only %+v", picked)
	}
	if limited := planEntries(ordered, nil, 3, nil, false); len(limited) != 3 || limited[2].Position != 2 {
		t.Fatalf("limit %+v", limited)
	}
	var phases []string
	for _, phase := range PlanPhases([]string{ClientWeaver, ClientSAB}, false) {
		phases = append(phases, fmt.Sprintf("%d:%s:%s", phase.Number, phase.Client, phase.Half))
	}
	if got := strings.Join(phases, " "); got != "1:weaver:A 2:sabnzbd:A 3:sabnzbd:B 4:weaver:B" {
		t.Fatalf("phases %s", got)
	}
	if got := ClientOrderForHalf(HalfB, []string{ClientWeaver, ClientSAB}); got[0] != ClientSAB {
		t.Fatalf("half B order %v", got)
	}
}

func TestQueueRunJoinsOutcomesAndKeepsEvidence(t *testing.T) {
	corpus, entries := writeCorpus(t, 4)
	out := t.TempDir()
	ordered := ShuffleEntries(entries, 7)
	failing := ordered[1].ID // half B
	env := &fakeEnv{t: t, scripts: map[string]jobScript{failing: {activePolls: 2, fail: true}}}
	cfg := queueConfig(t, corpus, out, env)
	summary, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Finished != 4 || summary.Planned != 4 {
		t.Fatalf("summary %+v", summary)
	}
	if got := strings.Join(env.launches, " "); got != "1:weaver:2 2:sabnzbd:2 3:sabnzbd:2 4:weaver:2" {
		t.Fatalf("launches %s", got)
	}
	outcomes, err := ReadOutcomes(out)
	if err != nil || len(outcomes) != 4 {
		t.Fatalf("outcomes %d %v", len(outcomes), err)
	}
	results, order, err := ReadResults(out)
	if err != nil || len(order) != 4 {
		t.Fatalf("results %v %v", order, err)
	}
	for _, entry := range ordered {
		line := results[entry.ID]
		want := ClassBothCompleteMatch
		if entry.ID == failing {
			want = ClassBothFailed
		}
		if line.Class != want {
			t.Errorf("%s: class %s, want %s", entry.ID, line.Class, want)
		}
		if line.Phases[ClientWeaver] == 0 || line.Phases[ClientSAB] == 0 || line.Half == "" {
			t.Errorf("%s: phases %v half %q", entry.ID, line.Phases, line.Half)
		}
		weaver := line.Clients[ClientWeaver]
		if weaver.ActiveAt == nil || weaver.JobID == "" || weaver.ClientVersion != "weaver-test" || weaver.Connections != 4 {
			t.Errorf("%s: weaver outcome %+v", entry.ID, weaver)
		}
		if sab := line.Clients[ClientSAB]; sab.ClientActiveNanoseconds != int64(5*time.Second) {
			t.Errorf("%s: sab active %d", entry.ID, sab.ClientActiveNanoseconds)
		}
	}
	// The failing entry's profile holds both job reports, each client's log
	// lines for that job only, and no password.
	profile := readProfile(t, filepath.Join(out, results[failing].Profile))
	for _, name := range []string{"profile.json", "README.txt", "weaver/" + clientadapter.JobDetailFileName, "sabnzbd/" + clientadapter.JobDetailFileName, "weaver/" + LogExcerptName, "sabnzbd/" + LogExcerptName} {
		if _, ok := profile[name]; !ok {
			t.Errorf("profile lacks %s; has %v", name, sortedKeys(profile))
		}
	}
	weaverLog := string(profile["weaver/"+LogExcerptName])
	if !strings.Contains(weaverLog, "repair needs 4 more blocks") || !strings.Contains(weaverLog, "queued "+failing) {
		t.Errorf("weaver excerpt:\n%s", weaverLog)
	}
	for _, other := range ordered {
		if other.ID != failing && strings.Contains(weaverLog, other.ID) {
			t.Errorf("weaver excerpt names %s:\n%s", other.ID, weaverLog)
		}
	}
	for name, body := range profile {
		if bytes.Contains(body, []byte(testPassword)) {
			t.Errorf("%s holds the password", name)
		}
	}
	// The phase profile holds the whole log, scrubbed, and no payload.
	phaseProfile := readProfile(t, filepath.Join(out, "profiles", "phase-1-weaver.tar.zst"))
	if _, ok := phaseProfile["client/config/logs/client.log"]; !ok {
		t.Errorf("phase profile lacks the client log; has %v", sortedKeys(phaseProfile))
	}
	for name, body := range phaseProfile {
		if bytes.Contains(body, []byte(testPassword)) || strings.Contains(name, "downloads") {
			t.Errorf("phase profile entry %s holds the password or payload", name)
		}
	}
	phases, err := ReadPhases(out)
	if err != nil || len(phases) != 4 {
		t.Fatalf("phases %d %v", len(phases), err)
	}
	for _, record := range phases {
		if !record.Complete || record.CPUNanoseconds == nil || record.WallNanoseconds <= 0 || record.Recorded != 2 {
			t.Errorf("phase record %+v", record)
		}
	}
	if pending, _ := os.ReadDir(filepath.Join(out, pendingDirName)); len(pending) != 0 {
		t.Errorf("pending kept %d entries", len(pending))
	}
	if work, _ := os.ReadDir(filepath.Join(out, "work")); len(work) != 0 {
		t.Errorf("work kept %d entries", len(work))
	}
}

// A finished job's files are gone while the jobs after it are still queued.
func TestJobFilesDeletedWhileLaterJobsQueued(t *testing.T) {
	corpus, entries := writeCorpus(t, 6)
	out := t.TempDir()
	ordered := ShuffleEntries(entries, 7)
	env := &fakeEnv{t: t, scripts: map[string]jobScript{}}
	cfg := queueConfig(t, corpus, out, env)
	cfg.Only = []string{ordered[0].ID, ordered[2].ID, ordered[4].ID} // half A
	checked := 0
	env.onDone = func(q *fakeQueue, client, id string) {
		if client != ClientWeaver || id != ordered[0].ID {
			return
		}
		checked++
		for _, dir := range []string{filepath.Join(q.OutputDir(), id), filepath.Join(q.IncompleteDir(), id)} {
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Errorf("%s still exists after the job was recorded", dir)
			}
		}
		q.mu.Lock()
		defer q.mu.Unlock()
		if len(q.removed) != 1 || q.removed[0] != q.jobs[0].id {
			t.Errorf("removed %v", q.removed)
		}
		for _, job := range q.jobs[1:] {
			if job.state != clientadapter.JobStateQueued {
				t.Errorf("job %s is %s, want queued", job.stem, job.state)
			}
		}
	}
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if checked != 1 {
		t.Fatalf("checked %d times", checked)
	}
}

// The bound runs from when a job started to move: a job that waited its turn
// longer than its bound still finishes, and one that runs past it is
// removed with its evidence kept.
func TestJobTimeoutStartsWhenJobStarts(t *testing.T) {
	corpus, entries := writeCorpus(t, 6)
	out := t.TempDir()
	ordered := ShuffleEntries(entries, 7)
	first, waited, hung := ordered[0].ID, ordered[2].ID, ordered[4].ID
	env := &fakeEnv{t: t, scripts: map[string]jobScript{
		first:  {activePolls: 5},
		waited: {activePolls: 3},
		hung:   {activePolls: -1},
	}}
	cfg := queueConfig(t, corpus, out, env)
	cfg.Only = []string{first, waited, hung}
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	outcomes, err := ReadOutcomes(out)
	if err != nil {
		t.Fatal(err)
	}
	waitedOutcome := outcomes[waited][ClientWeaver].Outcome
	if waitedOutcome.Status != statusSucceeded || waitedOutcome.SubmissionToTerminalNanoseconds <= int64(time.Minute) {
		t.Fatalf("waited job %+v", waitedOutcome)
	}
	hungOutcome := outcomes[hung][ClientWeaver].Outcome
	if hungOutcome.Status != statusTimedOut || hungOutcome.StartedAt == nil || hungOutcome.TimeoutClock != timeoutClockJobStarted ||
		hungOutcome.StartedToTerminalNanoseconds < int64(time.Minute) || hungOutcome.StartedToTerminalNanoseconds >= int64(time.Minute+cfg.PollInterval) ||
		!strings.Contains(hungOutcome.Message, "of starting to download") {
		t.Fatalf("hung job %+v", hungOutcome)
	}
	if !hungOutcome.Detail.Captured {
		t.Fatalf("timed-out job lost its report: %+v", hungOutcome.Detail)
	}
	results, _, _ := ReadResults(out)
	profile := readProfile(t, filepath.Join(out, results[hung].Profile))
	if _, ok := profile["weaver/"+LogExcerptName]; !ok {
		t.Errorf("timed-out profile lacks the log excerpt; has %v", sortedKeys(profile))
	}
	phases, _ := ReadPhases(out)
	for _, record := range phases {
		if record.Error != "" {
			t.Errorf("phase %d ended with %s", record.Phase, record.Error)
		}
	}
}

// A queue where nothing starts and nothing moves ends the phase as a stall,
// naming the job at its head, with its report kept.
func TestPhaseStallNamesTheJob(t *testing.T) {
	corpus, entries := writeCorpus(t, 4)
	out := t.TempDir()
	ordered := ShuffleEntries(entries, 7)
	stuck := ordered[0].ID
	env := &fakeEnv{t: t, scripts: map[string]jobScript{stuck: {neverStarts: true}}}
	cfg := queueConfig(t, corpus, out, env)
	cfg.Only = []string{stuck, ordered[2].ID}
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	outcomes, _ := ReadOutcomes(out)
	line := outcomes[stuck][ClientWeaver]
	if line.Outcome.Status != statusHarnessError || !strings.Contains(line.Outcome.Message, stuck) || !line.Outcome.Detail.Captured {
		t.Fatalf("stuck job %+v", line.Outcome)
	}
	phases, _ := ReadPhases(out)
	if len(phases) == 0 || !strings.Contains(phases[0].Error, "stalled") {
		t.Fatalf("phases %+v", phases)
	}
}

// A run stopped mid-phase keeps what finished and, on resume, reruns only the
// rest of that phase before the later phases.
func TestResumeMidPhase(t *testing.T) {
	corpus, entries := writeCorpus(t, 6)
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
	summary, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !summary.Stopped || summary.Finished != 0 {
		t.Fatalf("summary %+v", summary)
	}
	outcomes, _ := ReadOutcomes(out)
	if len(outcomes) != 1 || outcomes[ordered[0].ID][ClientWeaver].Phase != 1 {
		t.Fatalf("outcomes %v", outcomes)
	}
	phases, _ := ReadPhases(out)
	if len(phases) != 1 || !phases[0].Stopped || phases[0].Complete {
		t.Fatalf("phases %+v", phases)
	}
	env.onDone = nil
	env.launches = nil
	cfg.Stop = nil
	cfg.Seed = 0
	summary, err = Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(env.launches, " "); got != "1:weaver:2 2:sabnzbd:3 3:sabnzbd:3 4:weaver:3" {
		t.Fatalf("resume launches %s", got)
	}
	results, _, _ := ReadResults(out)
	if summary.Finished != 6 || len(results) != 6 {
		t.Fatalf("summary %+v, %d results", summary, len(results))
	}
	if _, err := os.Stat(filepath.Join(out, "profiles", "phase-1-weaver-2.tar.zst")); err != nil {
		t.Fatalf("rerun phase profile: %v", err)
	}
	// A resume of a finished run does nothing.
	env.launches = nil
	summary, err = Run(context.Background(), cfg)
	if err != nil || summary.Skipped != 6 || len(env.launches) != 0 {
		t.Fatalf("finished resume %+v %v %v", summary, env.launches, err)
	}
}

// Low free space stops the run cleanly after the job that crossed the floor,
// and a resume with room finishes it.
func TestDiskFloorStops(t *testing.T) {
	corpus, entries := writeCorpus(t, 4)
	out := t.TempDir()
	ordered := ShuffleEntries(entries, 7)
	env := &fakeEnv{t: t, scripts: map[string]jobScript{}}
	cfg := queueConfig(t, corpus, out, env)
	var free sync.Map
	free.Store("bytes", uint64(100<<30))
	cfg.FreeSpace = func(string) (uint64, error) {
		value, _ := free.Load("bytes")
		return value.(uint64), nil
	}
	env.onDone = func(_ *fakeQueue, client, id string) {
		if client == ClientWeaver && id == ordered[0].ID {
			free.Store("bytes", uint64(1<<20))
		}
	}
	_, err := Run(context.Background(), cfg)
	if !errors.Is(err, ErrDiskFloor) || !strings.Contains(err.Error(), "resume") {
		t.Fatalf("err %v", err)
	}
	outcomes, _ := ReadOutcomes(out)
	if len(outcomes) != 1 {
		t.Fatalf("outcomes %v", outcomes)
	}
	env.mu.Lock()
	stopped := env.queues[0].stopped
	env.mu.Unlock()
	if !stopped {
		t.Fatal("the client was left running")
	}
	phases, _ := ReadPhases(out)
	if len(phases) != 1 || phases[0].Complete || !strings.Contains(phases[0].Error, "disk floor") {
		t.Fatalf("phases %+v", phases)
	}
	// Below the floor at the start, nothing is launched.
	env.launches = nil
	env.onDone = nil
	if _, err := Run(context.Background(), cfg); !errors.Is(err, ErrDiskFloor) || len(env.launches) != 0 {
		t.Fatalf("start below floor: %v %v", err, env.launches)
	}
	free.Store("bytes", uint64(100<<30))
	summary, err := Run(context.Background(), cfg)
	if err != nil || summary.Finished != 4 {
		t.Fatalf("resume %+v %v", summary, err)
	}
}

func TestStrictlyWithinAndMapClientPath(t *testing.T) {
	root := filepath.Join(t.TempDir(), "complete")
	if strictlyWithin(root, root) || !strictlyWithin(root, filepath.Join(root, "a")) || strictlyWithin(root, filepath.Join(root, "..", "x")) || strictlyWithin(root, "") {
		t.Fatal("strictlyWithin")
	}
	mapped, ok := benchmark.MapClientPath([]benchmark.PathMapping{{Client: "/downloads", Host: "/host/dl"}}, "/downloads/complete/x")
	if !ok || mapped != filepath.Join("/host/dl", "complete", "x") {
		t.Fatalf("mapped %q %v", mapped, ok)
	}
	if _, ok := benchmark.MapClientPath([]benchmark.PathMapping{{Client: "/downloads", Host: "/host/dl"}}, "/downloadsx/y"); ok {
		t.Fatal("a sibling prefix was mapped")
	}
}

// An NZB that fails its check is recorded once and never submitted.
func TestCorpusErrorIsRecordedOnce(t *testing.T) {
	corpus, entries := writeCorpus(t, 1)
	path, _ := entries[0].NZBPath(corpus)
	encoder, _ := zstd.NewWriter(nil)
	_ = os.WriteFile(path, encoder.EncodeAll([]byte("<nzb/>"), nil), 0o644)
	out := t.TempDir()
	env := &fakeEnv{t: t, scripts: map[string]jobScript{}}
	if _, err := Run(context.Background(), queueConfig(t, corpus, out, env)); err != nil {
		t.Fatal(err)
	}
	contents, _ := os.ReadFile(filepath.Join(out, ResultsName))
	results, _, _ := ReadResults(out)
	if results[entries[0].ID].Class != ClassCorpusError || bytes.Count(contents, []byte("\n")) != 1 || len(env.launches) != 0 {
		t.Fatalf("results %s launches %v", contents, env.launches)
	}
}
