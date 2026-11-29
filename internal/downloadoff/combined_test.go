package downloadoff

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

// The two picks a combined corpus's entries name.
const (
	pickManifest = "manifest"
	pickPool     = "pool"
)

// combinedCorpus is a corpus made of two others: corpus-a gave three manifest
// picks and one pool leftover, corpus-b one of each.
func combinedCorpus(t *testing.T) (string, []Entry) {
	t.Helper()
	dir := t.TempDir()
	encoder, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	var manifest bytes.Buffer
	for _, source := range []struct {
		corpus, pick string
		first, count int
	}{
		{"corpus-a", pickManifest, 0xa000, 3},
		{"corpus-a", pickPool, 0xa003, 1},
		{"corpus-b", pickManifest, 0xb000, 1},
		{"corpus-b", pickPool, 0xb001, 1},
	} {
		for i := range source.count {
			id := fmt.Sprintf("%016x", source.first+i)
			nzb := syntheticNZB(id)
			sum := sha256.Sum256(nzb)
			entry := Entry{ID: id, File: "nzbs/test/" + id + ".nzb.zst", NZBSHA256: hex.EncodeToString(sum[:]), Indexer: "synthetic", GUID: "g" + id,
				Title: "Synthetic " + id, CategoryID: 5000, Category: "TV", Group: "test", SizeBytes: int64(1000 * (i + 1)), NZBBytes: int64(len(nzb)),
				PostedAt: time.Unix(1700000000, 0).UTC(), AgeDays: 10, Strata: Strata{Media: "tv", Age: "new", Size: "small"},
				Source: &EntrySource{Corpus: source.corpus, Pick: source.pick}}
			entry.Shape.Files, entry.Shape.Archive = 1, "none"
			path := filepath.Join(dir, filepath.FromSlash(entry.File))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, encoder.EncodeAll(nzb, nil), 0o644); err != nil {
				t.Fatal(err)
			}
			line, err := json.Marshal(entry)
			if err != nil {
				t.Fatal(err)
			}
			manifest.Write(append(line, '\n'))
		}
	}
	if err := os.WriteFile(filepath.Join(dir, ManifestName), manifest.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	entries, err := LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	return dir, entries
}

// A combined corpus loads as any corpus, each entry naming its source, and a
// run over it reports a stratum by source.
func TestCombinedCorpusRuns(t *testing.T) {
	corpus, entries := combinedCorpus(t)
	counts := map[string]int{}
	for _, entry := range entries {
		if entry.Source == nil {
			t.Fatalf("entry %s has no source", entry.ID)
		}
		counts[entry.Source.Corpus+"/"+entry.Source.Pick]++
	}
	if len(entries) != 6 || counts["corpus-a/manifest"] != 3 || counts["corpus-a/pool"] != 1 || counts["corpus-b/manifest"] != 1 || counts["corpus-b/pool"] != 1 {
		t.Fatalf("%d entries, sources %v", len(entries), counts)
	}
	out := t.TempDir()
	cfg := queueConfig(t, corpus, out, &fakeEnv{t: t, scripts: map[string]jobScript{}})
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	report, err := BuildReport(out)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, bucket := range report.Strata["source"] {
		got[bucket.Value] = bucket.Matrix.Entries
	}
	if len(got) != 4 || got["corpus-a/manifest"] != 3 || got["corpus-b/pool"] != 1 {
		t.Fatalf("source stratum %v", got)
	}
}

// The kept baseline covers part of a combined corpus. A SABnzbd pass with
// --only-missing-from plans only the rest, a Weaver run over the whole corpus
// is compared with both baselines as one, and an entry neither covers is
// counted as no baseline. Two baselines with a verdict on one entry are
// refused.
func TestWeaverAgainstTwoBaselines(t *testing.T) {
	corpus, entries := combinedCorpus(t)
	var kept, rest []string
	for _, entry := range entries {
		if entry.Source.Corpus == "corpus-a" && entry.Source.Pick == pickManifest {
			kept = append(kept, entry.ID)
		} else {
			rest = append(rest, entry.ID)
		}
	}
	slices.Sort(rest)
	failingKept, failingRest := kept[0], rest[0]

	keptRun := t.TempDir()
	keptCfg := queueConfig(t, corpus, keptRun, &fakeEnv{t: t, scripts: map[string]jobScript{failingKept: {activePolls: 1, fail: true}}, live: true})
	keptCfg.Clients, keptCfg.Only = []string{ClientSAB}, kept
	if _, err := Run(context.Background(), keptCfg); err != nil {
		t.Fatal(err)
	}

	// The pass over the rest plans only the entries the kept run holds no
	// row for.
	restRun := t.TempDir()
	restCfg := queueConfig(t, corpus, restRun, &fakeEnv{t: t, scripts: map[string]jobScript{failingRest: {activePolls: 1, fail: true}}, live: true})
	restCfg.Clients, restCfg.OnlyMissingFrom = []string{ClientSAB}, keptRun
	summary, err := Run(context.Background(), restCfg)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Planned != len(rest) {
		t.Fatalf("planned %d, want the %d uncovered entries", summary.Planned, len(rest))
	}
	if record := readRunRecord(t, restRun); record.OnlyMissingFrom != keptRun {
		t.Fatalf("run record %+v", record)
	}
	// A resume keeps the recorded --only-missing-from, and refuses another.
	restCfg.OnlyMissingFrom = ""
	if summary, err := Run(context.Background(), restCfg); err != nil || summary.Planned != len(rest) {
		t.Fatalf("resume %+v %v", summary, err)
	}
	restCfg.OnlyMissingFrom = restRun
	if _, err := Run(context.Background(), restCfg); err == nil {
		t.Fatal("a resume took another --only-missing-from")
	}

	// A SABnzbd run of all but the last of the rest leaves that one with no
	// row in either baseline.
	partRun := t.TempDir()
	partCfg := queueConfig(t, corpus, partRun, &fakeEnv{t: t, scripts: map[string]jobScript{failingRest: {activePolls: 1, fail: true}}, live: true})
	partCfg.Clients, partCfg.Only = []string{ClientSAB}, rest[:len(rest)-1]
	if _, err := Run(context.Background(), partCfg); err != nil {
		t.Fatal(err)
	}
	uncovered := rest[len(rest)-1]

	out := t.TempDir()
	cfg := queueConfig(t, corpus, out, &fakeEnv{t: t, scripts: map[string]jobScript{}})
	cfg.Clients, cfg.Seed = []string{ClientWeaver}, 0
	cfg.Baseline, cfg.MoreBaselines = keptRun, []string{partRun}
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if record := readRunRecord(t, out); record.Seed != 7 || record.Baseline != keptRun || strings.Join(record.MoreBaselines, ",") != partRun {
		t.Fatalf("run record %+v", record)
	}
	report, err := BuildReport(out)
	if err != nil {
		t.Fatal(err)
	}
	m := report.Overall.Matrix
	if m.Entries != len(entries)-1 || m.WeaverOnly != 2 || m.SingleClient != 0 {
		t.Fatalf("matrix %+v", m)
	}
	if report.NoBaseline != 1 || len(report.NotCompared) != 1 || report.NotCompared[0].ID != uncovered || report.NoBaselineStatus[statusSucceeded] != 1 {
		t.Fatalf("no baseline %d %v %+v", report.NoBaseline, report.NoBaselineStatus, report.NotCompared)
	}
	if strings.Join(report.Baselines, ",") != keptRun+","+partRun {
		t.Fatalf("baselines %v", report.Baselines)
	}
	runs := map[string]string{}
	for _, row := range report.Evidence {
		for _, side := range row.Sides {
			if side.Client == ClientSAB {
				runs[row.ID] = side.Run
			}
		}
	}
	if runs[failingKept] != keptRun || runs[failingRest] != partRun {
		t.Fatalf("evidence runs %v", runs)
	}
	var text bytes.Buffer
	PrintReport(&text, report)
	for _, want := range []string{"Baselines: " + keptRun + ", " + partRun, "No baseline (1)", "count neither for nor against sabnzbd"} {
		if !strings.Contains(text.String(), want) {
			t.Errorf("report text lacks %q:\n%s", want, text.String())
		}
	}
	// The SABnzbd pass over the rest, named as the second baseline, covers
	// the entry too.
	whole, err := BuildReportAgainst(out, keptRun, restRun)
	if err != nil || whole.NoBaseline != 0 || len(whole.NotCompared) != 0 || whole.Overall.Matrix.Entries != len(entries) {
		t.Fatalf("against the whole rest pass: %+v %v", whole.Overall.Matrix, err)
	}

	// Baselines that both hold a verdict on an entry are refused, in the
	// report and at the start of a run.
	if _, err := BuildReportAgainst(out, keptRun, restRun, partRun); err == nil || !strings.Contains(err.Error(), "both hold") {
		t.Fatalf("overlap in the report: %v", err)
	}
	again := queueConfig(t, corpus, t.TempDir(), &fakeEnv{t: t, scripts: map[string]jobScript{}})
	again.Clients, again.Baseline, again.MoreBaselines = []string{ClientWeaver}, restRun, []string{partRun}
	if _, err := Run(context.Background(), again); err == nil || !strings.Contains(err.Error(), "both hold") {
		t.Fatalf("overlap at the start: %v", err)
	}
}
