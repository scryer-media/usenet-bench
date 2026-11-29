package downloadoff

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/scryer-media/usenet-bench/internal/weaversource"
)

func sourceBuild(commit, image string) *weaversource.Provenance {
	return &weaversource.Provenance{
		Kind: weaversource.KindSource, Checkout: "/src/weaver", Commit: commit, Branch: "release-0.17.0",
		Profile: weaversource.ProfileRelease, RustTarget: weaversource.RustTarget, Platform: weaversource.Platform,
		WorkspaceVersion: "0.16.17", Version: "0.16.17+source." + commit[:12], ImageTag: "weaver-source:" + commit[:12] + "-release",
		ImageID: image, BuiltAt: time.Date(2026, 11, 18, 21, 0, 0, 0, time.UTC), Recipe: weaversource.Recipe,
	}
}

const (
	sourceCommit = "3db3c0507aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	otherCommit  = "fd7376c89bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	sourceImage  = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	rebuiltImage = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

// A run of Weaver built from source records the build in run.json, labels
// every Weaver row and phase with the source commit and leaves SABnzbd's
// alone, and the report says it is not a published release.
func TestWeaverFromSourceIsRecordedAsSource(t *testing.T) {
	corpus, _ := writeCorpus(t, 4)
	out := t.TempDir()
	cfg := queueConfig(t, corpus, out, &fakeEnv{t: t})
	cfg.WeaverSource = sourceBuild(sourceCommit, sourceImage)
	if _, err := Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	record, ok, err := ReadRunRecord(out)
	if err != nil || !ok {
		t.Fatalf("run.json %v %v", ok, err)
	}
	source := record.WeaverSource
	if source == nil || source.Kind != weaversource.KindSource || source.PublishedRelease || source.Commit != sourceCommit || source.ImageID != sourceImage {
		t.Fatalf("run.json weaver_source %+v", source)
	}
	raw, err := os.ReadFile(filepath.Join(out, "run.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"weaver_source"`, `"kind": "source"`, `"published_release": false`, `"commit": "` + sourceCommit + `"`, `"dirty": false`, `"profile": "release"`} {
		if !bytes.Contains(raw, []byte(field)) {
			t.Fatalf("run.json lacks %s:\n%s", field, raw)
		}
	}
	results, _, err := ReadResults(out)
	if err != nil {
		t.Fatal(err)
	}
	for id, line := range results {
		if got := line.Clients[ClientWeaver].ClientVersion; got != "weaver-test+source.3db3c0507aaa" {
			t.Fatalf("%s weaver version %q", id, got)
		}
		if got := line.Clients[ClientSAB].ClientVersion; got != "sabnzbd-test" {
			t.Fatalf("%s sabnzbd version %q", id, got)
		}
	}
	phases, err := ReadPhases(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, phase := range phases {
		if phase.Client == ClientWeaver && !strings.Contains(phase.ClientVersion, "+source.3db3c0507aaa") {
			t.Fatalf("phase %d version %q", phase.Phase, phase.ClientVersion)
		}
	}
	report, err := BuildReport(out)
	if err != nil {
		t.Fatal(err)
	}
	if report.WeaverSource == nil || report.WeaverSource.Commit != sourceCommit {
		t.Fatalf("report weaver_source %+v", report.WeaverSource)
	}
	var printed bytes.Buffer
	PrintReport(&printed, report)
	if !strings.Contains(printed.String(), "Weaver in this run was built from source, not a published release: commit 3db3c0507aaa on release-0.17.0, profile release") {
		t.Fatalf("printed report:\n%s", printed.String())
	}
}

// A resume names the same Weaver as run.json: another tree, the published
// image in place of a source build, or a source build in place of the
// published image is refused. The same tree built again into another image
// is recorded as a setting change.
func TestResumeKeepsTheWeaverSource(t *testing.T) {
	corpus, _ := writeCorpus(t, 2)
	out := t.TempDir()
	cfg := queueConfig(t, corpus, out, &fakeEnv{t: t})
	cfg.WeaverSource = sourceBuild(sourceCommit, sourceImage)
	if _, err := settleRunRecordOnly(cfg); err != nil {
		t.Fatal(err)
	}
	other := cfg
	other.WeaverSource = sourceBuild(otherCommit, rebuiltImage)
	if _, err := settleRunRecordOnly(other); err == nil || !strings.Contains(err.Error(), "recorded commit 3db3c0507aaa") {
		t.Fatalf("another tree: %v", err)
	}
	published := cfg
	published.WeaverSource = nil
	if _, err := settleRunRecordOnly(published); err == nil || !strings.Contains(err.Error(), "--weaver-source") {
		t.Fatalf("published image on a source run: %v", err)
	}
	rebuilt := cfg
	rebuilt.WeaverSource = sourceBuild(sourceCommit, rebuiltImage)
	if _, err := settleRunRecordOnly(rebuilt); err != nil {
		t.Fatalf("same tree, new image: %v", err)
	}
	record, _, err := ReadRunRecord(out)
	if err != nil {
		t.Fatal(err)
	}
	if record.WeaverSource.ImageID != rebuiltImage || len(record.SettingChanges) != 1 || record.SettingChanges[0].Setting != settingWeaverSourceImage ||
		record.SettingChanges[0].From != sourceImage || record.SettingChanges[0].To != rebuiltImage {
		t.Fatalf("run.json %+v", record)
	}

	releaseOut := t.TempDir()
	release := queueConfig(t, corpus, releaseOut, &fakeEnv{t: t})
	if _, err := settleRunRecordOnly(release); err != nil {
		t.Fatal(err)
	}
	release.WeaverSource = sourceBuild(sourceCommit, sourceImage)
	if _, err := settleRunRecordOnly(release); err == nil || !strings.Contains(err.Error(), "recorded Weaver from the published image") {
		t.Fatalf("source build on a published-image run: %v", err)
	}
}

// A source build is for a run of Weaver.
func TestWeaverSourceNeedsWeaver(t *testing.T) {
	corpus, _ := writeCorpus(t, 2)
	cfg := queueConfig(t, corpus, t.TempDir(), &fakeEnv{t: t})
	cfg.Clients = []string{ClientSAB}
	cfg.WeaverSource = sourceBuild(sourceCommit, sourceImage)
	if _, err := Run(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "goes with a run of Weaver") {
		t.Fatalf("sabnzbd-only with a source build: %v", err)
	}
}

func settleRunRecordOnly(cfg Config) (int64, error) {
	cfg.Log = func(string, ...any) {}
	seed, _, err := settleRunRecord(cfg)
	return seed, err
}
