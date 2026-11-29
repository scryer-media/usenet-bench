package downloadoff

import (
	"context"
	"testing"
)

// A one-queue run gives its one client every planned entry in one phase, and
// is compared with a baseline made in halves entry by entry. run.json records
// it: a resume keeps it, a run recorded in halves refuses it, and so do two
// clients.
func TestOneQueue(t *testing.T) {
	if phases := PlanPhases([]string{ClientWeaver}, true); len(phases) != 1 || phases[0].Half != HalfWhole || phases[0].Number != 1 {
		t.Fatalf("phases %+v", phases)
	}
	corpus, entries := combinedCorpus(t)
	var kept []string
	for _, entry := range entries {
		if entry.Source.Corpus == "corpus-a" && entry.Source.Pick == pickManifest {
			kept = append(kept, entry.ID)
		}
	}

	// The baseline: SABnzbd over part of the corpus, in halves.
	keptRun := t.TempDir()
	keptCfg := queueConfig(t, corpus, keptRun, &fakeEnv{t: t, scripts: map[string]jobScript{}, live: true})
	keptCfg.Clients, keptCfg.Only = []string{ClientSAB}, kept
	if _, err := Run(context.Background(), keptCfg); err != nil {
		t.Fatal(err)
	}

	out := t.TempDir()
	cfg := queueConfig(t, corpus, out, &fakeEnv{t: t, scripts: map[string]jobScript{}})
	cfg.Clients, cfg.Seed, cfg.Baseline, cfg.OneQueue = []string{ClientWeaver}, 0, keptRun, true
	summary, err := Run(context.Background(), cfg)
	if err != nil || summary.Planned != len(entries) {
		t.Fatalf("run %+v %v", summary, err)
	}
	if record := readRunRecord(t, out); !record.OneQueue {
		t.Fatalf("run record %+v", record)
	}
	phases, err := ReadPhases(out)
	if err != nil || len(phases) != 1 || phases[0].Half != HalfWhole || phases[0].Planned != len(entries) || !phases[0].Complete {
		t.Fatalf("phases %+v %v", phases, err)
	}
	outcomes, err := ReadOutcomes(out)
	if err != nil || len(outcomes) != len(entries) {
		t.Fatalf("outcomes %d %v", len(outcomes), err)
	}
	for id, clients := range outcomes {
		if line := clients[ClientWeaver]; line.Half != HalfWhole {
			t.Fatalf("outcome %s is in half %q", id, line.Half)
		}
	}
	report, err := BuildReport(out)
	if err != nil {
		t.Fatal(err)
	}
	if report.Overall.Matrix.Entries != len(kept) || report.NoBaseline != len(entries)-len(kept) {
		t.Fatalf("matrix %+v, no baseline %d", report.Overall.Matrix, report.NoBaseline)
	}

	// A resume keeps the recorded setting without naming it.
	cfg.OneQueue = false
	if summary, err := Run(context.Background(), cfg); err != nil || summary.Planned != len(entries) {
		t.Fatalf("resume %+v %v", summary, err)
	}
	if record := readRunRecord(t, out); !record.OneQueue {
		t.Fatalf("resumed run record %+v", record)
	}

	// A run recorded in halves refuses it, and so do two clients.
	keptCfg.OneQueue = true
	if _, err := Run(context.Background(), keptCfg); err == nil {
		t.Fatal("a run recorded in halves resumed as one queue")
	}
	two := queueConfig(t, corpus, t.TempDir(), &fakeEnv{t: t, scripts: map[string]jobScript{}})
	two.OneQueue = true
	if _, err := Run(context.Background(), two); err == nil {
		t.Fatal("two clients ran as one queue")
	}
}
