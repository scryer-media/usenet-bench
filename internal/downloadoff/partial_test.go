package downloadoff

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"
)

// A job Weaver ends as a partial delivery is recorded as "partial": not a
// success, not a harness error, and not the plain failure an earlier Weaver
// reported. Its row keeps the failure text, the entry is flagged
// weaver-partial, and the report counts it in W-part, outside W-done.
func TestPartialDeliveryIsItsOwnOutcome(t *testing.T) {
	corpus, entries := writeCorpus(t, 4)
	out := t.TempDir()
	partial := ShuffleEntries(entries, 7)[0].ID
	env := &fakeEnv{t: t, scripts: map[string]jobScript{partial: {activePolls: 2, partial: true}}}
	if _, err := Run(context.Background(), queueConfig(t, corpus, out, env)); err != nil {
		t.Fatal(err)
	}
	results, _, err := ReadResults(out)
	if err != nil {
		t.Fatal(err)
	}
	line := results[partial]
	weaver := line.Clients[ClientWeaver]
	if weaver.Status != statusPartial || weaver.Failure == nil || weaver.Outputs.UsableFiles != 1 {
		t.Fatalf("weaver outcome %+v", weaver)
	}
	if line.Class != ClassSABOnly || !slices.Contains(line.Flags, FlagWeaverPartial) || slices.Contains(line.Flags, FlagWeaverFailedWithUsable) {
		t.Fatalf("class %s flags %v", line.Class, line.Flags)
	}
	report, err := BuildReport(out)
	if err != nil {
		t.Fatal(err)
	}
	m := report.Overall.Matrix
	if m.WeaverPartial != 1 || m.WeaverCompleted != 3 || m.SABCompleted != 4 || m.HarnessErrors != 0 || m.SABOnly != 1 {
		t.Fatalf("matrix %+v", m)
	}
	var printed bytes.Buffer
	PrintReport(&printed, report)
	if !strings.Contains(printed.String(), "W-part") || !strings.Contains(printed.String(), "weaver=partial") {
		t.Fatalf("printed report:\n%s", printed.String())
	}
}

// A partial delivery is a verdict a baseline can hold, and the comparison
// with a baseline flags it the same way.
func TestComparePartialAgainstSuccess(t *testing.T) {
	file := OutputFile{Path: "a.mkv", Size: 1, SHA256: "aa", Kind: KindUsable}
	got := Compare(ClientSide{Partial: true, Files: []OutputFile{file}}, ClientSide{Succeeded: true, Files: []OutputFile{file}})
	if got.Class != ClassSABOnly || !slices.Equal(got.Flags, []string{FlagWeaverPartial}) {
		t.Fatalf("comparison %+v", got)
	}
}
