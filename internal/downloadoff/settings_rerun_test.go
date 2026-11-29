package downloadoff

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func readRunRecord(t *testing.T, out string) RunRecord {
	t.Helper()
	contents, err := os.ReadFile(filepath.Join(out, "run.json"))
	if err != nil {
		t.Fatal(err)
	}
	var record RunRecord
	if err := json.Unmarshal(contents, &record); err != nil {
		t.Fatal(err)
	}
	return record
}

// readFiles snapshots the run's own files, to prove a rerun left them alone.
func readFiles(t *testing.T, out string) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	for _, name := range []string{OutcomesName, ResultsName, PhasesName} {
		contents, err := os.ReadFile(filepath.Join(out, name))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		files[name] = contents
	}
	return files
}

// With the list cleared, each Weaver phase empties it and reads it back before
// its first submission; SABnzbd's phases never touch it; every phase record
// and outcome row says which setting it ran under; run.json records it.
func TestClearedExtensionListAppliedBeforeSubmission(t *testing.T) {
	corpus, entries := writeCorpus(t, 4)
	out := t.TempDir()
	ordered := ShuffleEntries(entries, 7)
	exe := ordered[0].ID
	env := &fakeEnv{t: t, scripts: map[string]jobScript{exe: {holdsExe: true}}}
	cfg := queueConfig(t, corpus, out, env)
	cfg.WeaverExtensions = ExtensionsCleared
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	for _, q := range env.queues {
		got := strings.Join(q.events, ",")
		if q.client == ClientWeaver {
			if !strings.HasPrefix(got, "set,read,submit") {
				t.Errorf("weaver events %s; want the list set and read back before the first submission", got)
			}
		} else if strings.Contains(got, "set") || strings.Contains(got, "read") {
			t.Errorf("sabnzbd events %s; its list was touched", got)
		}
	}
	outcomes, _ := ReadOutcomes(out)
	if line := outcomes[exe][ClientWeaver]; line.Outcome.Status != statusSucceeded {
		t.Fatalf("with the list cleared the .exe job %+v", line.Outcome)
	}
	for id, byClient := range outcomes {
		for client, line := range byClient {
			if line.Outcome.WeaverUnwantedExtensions != ExtensionsCleared {
				t.Errorf("%s %s row says %q", id, client, line.Outcome.WeaverUnwantedExtensions)
			}
		}
	}
	phases, _ := ReadPhases(out)
	for _, record := range phases {
		if record.WeaverUnwantedExtensions != ExtensionsCleared {
			t.Errorf("phase %d record says %q", record.Phase, record.WeaverUnwantedExtensions)
		}
	}
	if record := readRunRecord(t, out); record.WeaverUnwantedExtensions != ExtensionsCleared || len(record.SettingChanges) != 0 {
		t.Fatalf("run.json %+v", record)
	}
}

// Without the setting nothing changes: the list is never touched and the
// .exe job fails as the product default makes it.
func TestDefaultExtensionListUntouched(t *testing.T) {
	corpus, entries := writeCorpus(t, 2)
	out := t.TempDir()
	ordered := ShuffleEntries(entries, 7)
	exe := ordered[0].ID
	env := &fakeEnv{t: t, scripts: map[string]jobScript{exe: {holdsExe: true}}}
	if _, err := Run(context.Background(), queueConfig(t, corpus, out, env)); err != nil {
		t.Fatal(err)
	}
	for _, q := range env.queues {
		if strings.Contains(strings.Join(q.events, ","), "set") {
			t.Fatalf("%s list touched: %v", q.client, q.events)
		}
	}
	outcomes, _ := ReadOutcomes(out)
	line := outcomes[exe][ClientWeaver]
	if line.Outcome.Status != statusFailed || !refusedBySetting(line.Outcome) || line.Outcome.WeaverUnwantedExtensions != ExtensionsDefault {
		t.Fatalf("default-list .exe job %+v", line.Outcome)
	}
}

// A clear that fails, or reads back non-empty, stops the phase before any
// submission: no outcome rows, a phase record with the reason, the client
// stopped, and Run ends with ErrSettingNotApplied.
func TestExtensionClearFailureRefusesPhase(t *testing.T) {
	for name, env := range map[string]*fakeEnv{
		"set fails":            {setErr: errors.New("admin scope required")},
		"reads back non-empty": {readBack: []string{".exe"}},
	} {
		t.Run(name, func(t *testing.T) {
			corpus, _ := writeCorpus(t, 2)
			out := t.TempDir()
			env.t = t
			env.scripts = map[string]jobScript{}
			cfg := queueConfig(t, corpus, out, env)
			cfg.WeaverExtensions = ExtensionsCleared
			_, err := Run(context.Background(), cfg)
			if !errors.Is(err, ErrSettingNotApplied) {
				t.Fatalf("err %v", err)
			}
			if len(env.queues) != 1 || strings.Contains(strings.Join(env.queues[0].events, ","), "submit") || !env.queues[0].stopped {
				t.Fatalf("queues %d events %v", len(env.queues), env.queues[0].events)
			}
			if outcomes, _ := ReadOutcomes(out); len(outcomes) != 0 {
				t.Fatalf("outcomes written: %v", outcomes)
			}
			phases, _ := ReadPhases(out)
			if len(phases) != 1 || phases[0].Complete || phases[0].Submitted != 0 || !strings.Contains(phases[0].Error, "unwanted extension list") {
				t.Fatalf("phases %+v", phases)
			}
		})
	}
}

// The setting may be switched at a resume: run.json records the change, the
// phase records before and after say which they ran under, and a later
// resume that names no setting keeps the recorded one.
func TestExtensionSettingSwitchedAtResume(t *testing.T) {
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
	cfg.WeaverExtensions = ExtensionsCleared
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	record := readRunRecord(t, out)
	if record.WeaverUnwantedExtensions != ExtensionsCleared || len(record.SettingChanges) != 1 ||
		record.SettingChanges[0].Setting != "weaver_unwanted_extensions" || record.SettingChanges[0].From != "default" || record.SettingChanges[0].To != "cleared" ||
		!record.SettingChanges[0].At.After(time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("run.json %+v", record)
	}
	phases, _ := ReadPhases(out)
	var settings []string
	for _, phase := range phases {
		settings = append(settings, string(phase.WeaverUnwantedExtensions))
	}
	if got := strings.Join(settings, " "); got != "default cleared cleared cleared cleared" {
		t.Fatalf("phase settings %s", got)
	}
	// No setting named: the recorded one holds and nothing new is recorded.
	cfg.WeaverExtensions = ""
	seed, setting, err := settleRunRecord(cfg)
	if err != nil || seed != 7 || setting != ExtensionsCleared || len(readRunRecord(t, out).SettingChanges) != 1 {
		t.Fatalf("settle %d %s %v", seed, setting, err)
	}
}

// writeIDs writes an ids file with a comment and a blank line.
func writeIDs(t *testing.T, ids ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ids.txt")
	if err := os.WriteFile(path, []byte("# chosen\n\n"+strings.Join(ids, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// The selector picks exactly the client's setting refusals; named ids and a
// file add to it; an unknown id or selector is refused.
func TestSelectRerun(t *testing.T) {
	corpus, entries := writeCorpus(t, 6)
	out := t.TempDir()
	ordered := ShuffleEntries(entries, 7)
	refusedA, refusedB, plainFail := ordered[0].ID, ordered[1].ID, ordered[2].ID
	env := &fakeEnv{t: t, scripts: map[string]jobScript{refusedA: {holdsExe: true}, refusedB: {holdsExe: true}, plainFail: {fail: true}}}
	if _, err := Run(context.Background(), queueConfig(t, corpus, out, env)); err != nil {
		t.Fatal(err)
	}
	ids, err := SelectRerun(out, entries, RerunSpec{Client: ClientWeaver, Select: SelectSettingRefusals})
	want := []string{refusedA, refusedB}
	if want[0] > want[1] {
		want[0], want[1] = want[1], want[0]
	}
	if err != nil || strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("selected %v %v, want %v", ids, err, want)
	}
	// SABnzbd refused nothing.
	if ids, err := SelectRerun(out, entries, RerunSpec{Client: ClientSAB, Select: SelectSettingRefusals}); err != nil || len(ids) != 0 {
		t.Fatalf("sab selected %v %v", ids, err)
	}
	fileIDs, err := ReadRerunIDsFile(writeIDs(t, plainFail))
	if err != nil {
		t.Fatal(err)
	}
	ids, err = SelectRerun(out, entries, RerunSpec{Client: ClientWeaver, IDs: append(fileIDs, refusedA), Select: SelectSettingRefusals})
	if err != nil || len(ids) != 3 {
		t.Fatalf("union %v %v", ids, err)
	}
	if _, err := SelectRerun(out, entries, RerunSpec{Client: ClientWeaver, IDs: []string{"ffffffffffffffff"}}); err == nil || !strings.Contains(err.Error(), "ffffffffffffffff") {
		t.Fatalf("unknown id: %v", err)
	}
	if _, err := SelectRerun(out, entries, RerunSpec{Client: ClientWeaver, Select: "all"}); err == nil {
		t.Fatal("unknown selector accepted")
	}
	if _, err := SelectRerun(out, entries, RerunSpec{Client: "nzbget", Select: SelectSettingRefusals}); err == nil {
		t.Fatal("unknown client accepted")
	}
}

// A rerun on a run stopped part way runs only the chosen entries for one
// client under the current setting, through the phase machinery: its rows go
// to their own files with their own profiles; the run's outcomes, results
// and phase records are byte for byte unchanged; no phase is resumed. The
// report sets each rerun beside the original.
func TestRerunKeepsRowsApartOnAStoppedRun(t *testing.T) {
	corpus, entries := writeCorpus(t, 6)
	out := t.TempDir()
	ordered := ShuffleEntries(entries, 7)
	refused := ordered[0].ID // half A, first in phase 1
	env := &fakeEnv{t: t, scripts: map[string]jobScript{refused: {holdsExe: true}}}
	cfg := queueConfig(t, corpus, out, env)
	// Stop in phase 2.
	stop := make(chan struct{})
	cfg.Stop = stop
	env.onDone = func(_ *fakeQueue, client, id string) {
		if client == ClientSAB && id == ordered[0].ID {
			close(stop)
		}
	}
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	env.onDone = nil
	before := readFiles(t, out)
	if len(before[PhasesName]) == 0 {
		t.Fatal("no phase records before the rerun")
	}

	env.launches = nil
	cfg.Stop = nil
	cfg.Seed = 0
	cfg.WeaverExtensions = ExtensionsCleared
	cfg.Rerun = &RerunSpec{Client: ClientWeaver, Select: SelectSettingRefusals}
	summary, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(env.launches, " "); got != "0:weaver:1" || summary.Planned != 1 || summary.Finished != 1 {
		t.Fatalf("rerun launches %q summary %+v", got, summary)
	}
	rerunQueue := env.queues[len(env.queues)-1]
	if got := strings.Join(rerunQueue.events, ","); !strings.HasPrefix(got, "set,read,submit") {
		t.Fatalf("rerun events %s", got)
	}
	after := readFiles(t, out)
	for name := range before {
		if !bytes.Equal(before[name], after[name]) {
			t.Errorf("%s changed under the rerun", name)
		}
	}
	lines, err := ReadRerunOutcomes(out)
	if err != nil || len(lines) != 1 {
		t.Fatalf("rerun rows %v %v", lines, err)
	}
	line := lines[0]
	if line.ID != refused || line.Rerun != 1 || line.Outcome.Status != statusSucceeded || line.Outcome.WeaverUnwantedExtensions != ExtensionsCleared || line.Profile != "profiles/rerun-1-"+refused+".tar.zst" {
		t.Fatalf("rerun row %+v", line)
	}
	profile := readProfile(t, filepath.Join(out, line.Profile))
	for _, name := range []string{"outcome.json", "README.txt", "weaver/client-job-detail.json", "weaver/" + LogExcerptName} {
		if _, ok := profile[name]; !ok {
			t.Errorf("rerun profile lacks %s; has %v", name, sortedKeys(profile))
		}
	}
	for name, body := range profile {
		if bytes.Contains(body, []byte(testPassword)) {
			t.Errorf("%s holds the password", name)
		}
	}
	if _, err := os.Stat(filepath.Join(out, "profiles", "rerun-1-weaver.tar.zst")); err != nil {
		t.Fatalf("rerun phase profile: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, rerunPendingDirName)); !os.IsNotExist(err) {
		t.Errorf("rerun pending folder left: %v", err)
	}
	rerunPhases, _ := ReadRerunPhases(out)
	if len(rerunPhases) != 1 || rerunPhases[0].Rerun != 1 || rerunPhases[0].Phase != 0 || !rerunPhases[0].Complete || rerunPhases[0].WeaverUnwantedExtensions != ExtensionsCleared {
		t.Fatalf("rerun phases %+v", rerunPhases)
	}

	report, err := BuildReport(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Reruns) != 1 {
		t.Fatalf("report reruns %+v", report.Reruns)
	}
	row := report.Reruns[0]
	if row.OriginalStatus != statusFailed || row.OriginalSetting != ExtensionsDefault || row.OriginalPhase != 1 ||
		row.RerunStatus != statusSucceeded || row.RerunSetting != ExtensionsCleared || row.OtherStatus != statusSucceeded || row.ClassWithRerun != ClassBothCompleteMatch {
		t.Fatalf("rerun row %+v", row)
	}
	var text bytes.Buffer
	PrintReport(&text, report)
	for _, want := range []string{
		"Reruns (1): each rerun beside the run's own row",
		refused + " rerun 1 weaver: original failed -> rerun succeeded; sabnzbd succeeded; with the rerun: both-complete-match",
		"unwanted-extension list: original default (phase 1), rerun cleared",
		"original: client: unwanted extension '.exe' in 'setup.exe'",
	} {
		if !strings.Contains(text.String(), want) {
			t.Errorf("report lacks %q:\n%s", want, text.String())
		}
	}

	// A second rerun is numbered on, and the first stays.
	cfg.Rerun = &RerunSpec{Client: ClientWeaver, IDs: []string{refused}}
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if lines, _ := ReadRerunOutcomes(out); len(lines) != 2 || lines[0].Rerun != 1 || lines[1].Rerun != 2 {
		t.Fatalf("second rerun rows %+v", lines)
	}

	// The run then resumes where it stopped, its rows untouched by either
	// rerun, and runs Weaver's phase 4 with the list cleared.
	cfg.Rerun = nil
	env.launches = nil
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(env.launches, " "); got != "2:sabnzbd:2 3:sabnzbd:3 4:weaver:3" {
		t.Fatalf("resume launches %s", got)
	}
	outcomes, _ := ReadOutcomes(out)
	if original := outcomes[refused][ClientWeaver]; original.Outcome.Status != statusFailed || original.Phase != 1 {
		t.Fatalf("the original row changed: %+v", original)
	}
}

// The report marks rows run with the list cleared, keeps W-ref to rows under
// the default list, and says in words that Weaver's phases ran under
// different settings wherever Weaver is totalled or the phases compared.
func TestReportMarksExtensionSettings(t *testing.T) {
	out := t.TempDir()
	refused := ClientOutcome{Client: ClientWeaver, Status: statusFailed, Message: "unwanted extension '.exe' in 'a.exe'"}
	cleared := ClientOutcome{Client: ClientWeaver, Status: statusSucceeded, WeaverUnwantedExtensions: ExtensionsCleared}
	sab := ClientOutcome{Client: ClientSAB, Status: statusSucceeded}
	lines := []ResultLine{
		{ID: "a", Half: HalfA, Class: ClassSABOnly, Clients: map[string]ClientOutcome{ClientWeaver: refused, ClientSAB: sab}},
		{ID: "b", Half: HalfB, Class: ClassWeaverOnly, Clients: map[string]ClientOutcome{ClientWeaver: cleared, ClientSAB: {Client: ClientSAB, Status: statusFailed}}},
	}
	for _, line := range lines {
		if err := AppendResult(out, line); err != nil {
			t.Fatal(err)
		}
	}
	for _, record := range []PhaseRecord{
		{Phase: 1, Client: ClientWeaver, Half: HalfA, Complete: true},
		{Phase: 2, Client: ClientSAB, Half: HalfA, Complete: true, WeaverUnwantedExtensions: ExtensionsCleared},
		{Phase: 4, Client: ClientWeaver, Half: HalfB, Complete: true, WeaverUnwantedExtensions: ExtensionsCleared},
	} {
		if err := appendJSONLine(filepath.Join(out, PhasesName), record); err != nil {
			t.Fatal(err)
		}
	}
	report, err := BuildReport(out)
	if err != nil {
		t.Fatal(err)
	}
	if m := report.Overall.Matrix; m.WeaverRefused != 1 || m.WeaverCleared != 1 {
		t.Fatalf("matrix %+v", m)
	}
	const note = "Weaver ran under two different settings: phase 1 with its default unwanted-extension list, phase 4 with the list cleared. Weaver's totals add rows from both settings, and half A against half B is not like for like for Weaver."
	if report.SettingNote != note {
		t.Fatalf("note %q", report.SettingNote)
	}
	var text bytes.Buffer
	PrintReport(&text, report)
	printed := text.String()
	if strings.Count(printed, note) != 3 {
		t.Errorf("note printed %d times, want at the matrix, the strata and the phases:\n%s", strings.Count(printed, note), printed)
	}
	if !strings.Contains(printed, "weaver ran with the unwanted-extension list cleared") || !strings.Contains(printed, "W-clr") {
		t.Errorf("cleared rows not marked:\n%s", printed)
	}
	// One setting throughout says nothing.
	if settingNote([]PhaseRecord{{Phase: 1, Client: ClientWeaver}, {Phase: 4, Client: ClientWeaver}}) != "" {
		t.Fatal("a note for a single setting")
	}
}
