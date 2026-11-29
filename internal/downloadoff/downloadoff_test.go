package downloadoff

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/scryer-media/usenet-bench/internal/benchmark"
	"github.com/scryer-media/usenet-bench/internal/clientadapter"
)

const testPassword = "hunter2-synthetic-secret"

// syntheticNZB is a small made-up NZB; no real post is used in tests.
func syntheticNZB(id string) []byte {
	return []byte(`<?xml version="1.0" encoding="utf-8"?>
<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">
 <file poster="bench@example.invalid" date="1700000000" subject="synthetic ` + id + ` &quot;a.bin&quot; yEnc (1/1)">
  <groups><group>alt.binaries.test</group></groups>
  <segments><segment bytes="1000" number="1">` + id + `@example.invalid</segment></segments>
 </file>
</nzb>
`)
}

// writeCorpus writes a corpus of n synthetic entries and returns it.
func writeCorpus(t *testing.T, n int) (string, []Entry) {
	t.Helper()
	dir := t.TempDir()
	var entries []Entry
	var manifest bytes.Buffer
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("%016x", 0xa000+i)
		nzb := syntheticNZB(id)
		sum := sha256.Sum256(nzb)
		rel := "nzbs/test/" + id + ".nzb.zst"
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		encoder, _ := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedBestCompression))
		if err := os.WriteFile(path, encoder.EncodeAll(nzb, nil), 0o644); err != nil {
			t.Fatal(err)
		}
		media := []string{"tv", "movie"}[i%2]
		entry := Entry{
			ID: id, File: rel, NZBSHA256: hex.EncodeToString(sum[:]), Indexer: "synthetic", GUID: "g" + id,
			Title: "Synthetic " + id, CategoryID: 5000, Category: "TV", Group: "test", SizeBytes: int64(1000 * (i + 1)),
			NZBBytes: int64(len(nzb)), PostedAt: time.Unix(1700000000, 0).UTC(), AgeDays: 10,
			Shape:  Shape{Files: 1, Archive: "none", PAR2: i%2 == 0, PAR2RecoveryPct: 8},
			Strata: Strata{Media: media, Age: "new", Size: "small"},
		}
		entries = append(entries, entry)
		line, _ := json.Marshal(entry)
		manifest.Write(append(line, '\n'))
	}
	if err := os.WriteFile(filepath.Join(dir, ManifestName), manifest.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, entries
}

func TestManifestParseAndValidate(t *testing.T) {
	corpus, entries := writeCorpus(t, 3)
	loaded, err := LoadManifest(corpus)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 3 || loaded[1].ID != entries[1].ID || loaded[1].Shape.Archive != "none" || loaded[1].Strata.Media != "movie" {
		t.Fatalf("loaded %+v", loaded)
	}
	line, _ := json.Marshal(entries[0])
	if _, err := ParseManifest(strings.NewReader(string(line) + "\n" + string(line) + "\n")); err == nil {
		t.Fatal("a duplicate id was accepted")
	}
	for name, mutate := range map[string]func(*Entry){
		"short id":       func(e *Entry) { e.ID = "abc" },
		"bad sha":        func(e *Entry) { e.NZBSHA256 = "zz" },
		"escaping path":  func(e *Entry) { e.File = "../x.nzb.zst" },
		"absolute path":  func(e *Entry) { e.File = "/etc/x.nzb.zst" },
		"unknown kind":   func(e *Entry) { e.Shape.Archive = "tarball" },
		"not compressed": func(e *Entry) { e.File = "nzbs/test/x.nzb" },
	} {
		entry := entries[0]
		mutate(&entry)
		if err := entry.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestDecompressChecksDigest(t *testing.T) {
	corpus, entries := writeCorpus(t, 1)
	dst := filepath.Join(t.TempDir(), "a.nzb")
	written, err := DecompressNZB(corpus, entries[0], dst)
	if err != nil {
		t.Fatal(err)
	}
	contents, _ := os.ReadFile(dst)
	if !bytes.Equal(contents, syntheticNZB(entries[0].ID)) || written != int64(len(contents)) {
		t.Fatal("decompressed NZB differs")
	}
	bad := entries[0]
	bad.NZBSHA256 = strings.Repeat("0", 64)
	dst2 := filepath.Join(t.TempDir(), "b.nzb")
	if _, err := DecompressNZB(corpus, bad, dst2); !IsDigestMismatch(err) {
		t.Fatalf("mismatch not reported: %v", err)
	}
	if _, err := os.Stat(dst2); !os.IsNotExist(err) {
		t.Fatal("a mismatched NZB was left on disk")
	}
}

func TestShuffleIsSeeded(t *testing.T) {
	_, entries := writeCorpus(t, 8)
	reversed := append([]Entry(nil), entries...)
	sort.Slice(reversed, func(i, j int) bool { return reversed[i].ID > reversed[j].ID })
	a, b := ShuffleEntries(entries, 42), ShuffleEntries(reversed, 42)
	for i := range a {
		if a[i].ID != b[i].ID {
			t.Fatal("the shuffle depends on manifest order")
		}
	}
	c := ShuffleEntries(entries, 43)
	same := true
	for i := range a {
		same = same && a[i].ID == c[i].ID
	}
	if same {
		t.Fatal("different seeds gave the same order")
	}
}

func TestTimeoutSizing(t *testing.T) {
	policy := TimeoutPolicy{Floor: 30 * time.Minute, MinBytesPerSecond: 2_000_000}
	if got := policy.JobTimeout(0); got != 30*time.Minute {
		t.Fatalf("empty: %s", got)
	}
	if got := policy.JobTimeout(10_000_000_000); got != 30*time.Minute+5000*time.Second {
		t.Fatalf("10 GB: %s", got)
	}
	if got := policy.JobTimeout(1); got%time.Second != 0 {
		t.Fatalf("not whole seconds: %s", got)
	}
}

func TestHashOutputsAndClassify(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, contents string) {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		_ = os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("Show/episode.mkv", "video")
	write("Show/sub/episode.srt", "subs")
	write("Show/episode.nfo", "info")
	write("Show/episode.part01.rar", "rar")
	write("Show/episode.r00", "rar")
	write("Show/episode.vol00+01.par2", "par")
	files, err := HashOutputs(benchmark.Weaver, dir)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]string{}
	for _, file := range files {
		kinds[file.Path] = file.Kind
	}
	want := map[string]string{
		"Show/episode.mkv": KindUsable, "Show/sub/episode.srt": KindUsable, "Show/episode.nfo": KindSidecar,
		"Show/episode.part01.rar": KindIntermediate, "Show/episode.r00": KindIntermediate, "Show/episode.vol00+01.par2": KindIntermediate,
	}
	for path, kind := range want {
		if kinds[path] != kind {
			t.Errorf("%s: kind %q, want %q", path, kinds[path], kind)
		}
	}
	sum := sha256.Sum256([]byte("video"))
	for _, file := range files {
		if file.Path == "Show/episode.mkv" && (file.SHA256 != hex.EncodeToString(sum[:]) || file.Size != 5) {
			t.Fatalf("hash %+v", file)
		}
	}
	if summary := Summarize(files); summary.UsableFiles != 2 || summary.Files != 6 {
		t.Fatalf("summary %+v", summary)
	}
	if missing, err := HashOutputs(benchmark.Weaver, filepath.Join(dir, "absent")); err != nil || missing != nil {
		t.Fatalf("absent directory: %v %v", missing, err)
	}
}

func usable(path, contents string) OutputFile {
	sum := sha256.Sum256([]byte(contents))
	return OutputFile{Path: path, Size: int64(len(contents)), SHA256: hex.EncodeToString(sum[:]), Kind: KindUsable}
}

func TestCompareClasses(t *testing.T) {
	a, b, c := usable("Show.S01E01.mkv", "one"), usable("Show.S01E02.mkv", "two"), usable("x.mkv", "three")
	renamed := usable("a8f3c1d9e2.mkv", "one")
	par := OutputFile{Path: "x.par2", Size: 3, SHA256: "p", Kind: KindIntermediate}
	cases := []struct {
		name   string
		weaver ClientSide
		sab    ClientSide
		class  string
		flags  []string
	}{
		{"renamed obfuscated match", ClientSide{Succeeded: true, Files: []OutputFile{a, b}}, ClientSide{Succeeded: true, Files: []OutputFile{usable("q.mkv", "two"), renamed, par}}, ClassBothCompleteMatch, nil},
		{"differ", ClientSide{Succeeded: true, Files: []OutputFile{a, b}}, ClientSide{Succeeded: true, Files: []OutputFile{a, c}}, ClassBothCompleteDiffer, nil},
		{"duplicate content counts twice", ClientSide{Succeeded: true, Files: []OutputFile{a, renamed}}, ClientSide{Succeeded: true, Files: []OutputFile{a}}, ClassBothCompleteDiffer, []string{FlagSABFewerUsable}},
		{"weaver only", ClientSide{Succeeded: true, Files: []OutputFile{a}}, ClientSide{}, ClassWeaverOnly, nil},
		{"sab only, weaver partial", ClientSide{Files: []OutputFile{a}}, ClientSide{Succeeded: true, Files: []OutputFile{a, b}}, ClassSABOnly, []string{FlagWeaverFailedWithUsable}},
		{"both failed", ClientSide{}, ClientSide{}, ClassBothFailed, nil},
		{"success with nothing usable", ClientSide{Succeeded: true, Files: []OutputFile{par}}, ClientSide{Succeeded: true, Files: []OutputFile{a}}, ClassBothCompleteDiffer, []string{FlagWeaverFewerUsable, FlagWeaverNoUsable}},
		{"harness", ClientSide{HarnessError: true}, ClientSide{Succeeded: true}, ClassHarnessError, nil},
	}
	for _, tc := range cases {
		got := Compare(tc.weaver, tc.sab)
		if got.Class != tc.class || strings.Join(got.Flags, ",") != strings.Join(tc.flags, ",") {
			t.Errorf("%s: %s", tc.name, got)
		}
	}
	got := Compare(ClientSide{Succeeded: true, Files: []OutputFile{a, b}}, ClientSide{Succeeded: true, Files: []OutputFile{a, c}})
	if len(got.WeaverOnlyFiles) != 1 || got.WeaverOnlyFiles[0].Path != b.Path || len(got.SABOnlyFiles) != 1 || got.SABOnlyFiles[0].Path != c.Path || got.MatchedUsable != 1 {
		t.Fatalf("differing files %+v", got)
	}
}

// fakeClients is a RunJob that plays both clients on synthetic outputs.
func readProfile(t *testing.T, path string) map[string][]byte {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	decoder, err := zstd.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer decoder.Close()
	archive := tar.NewReader(decoder)
	contents := map[string][]byte{}
	for {
		header, err := archive.Next()
		if err == io.EOF {
			return contents
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(archive)
		contents[header.Name] = body
	}
}

func TestWriteProfileRedactsThePassword(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "p.tar.zst")
	src := t.TempDir()
	_ = os.WriteFile(filepath.Join(src, "log.txt"), []byte("pw="+testPassword), 0o644)
	if err := WriteProfile(dst, []ProfileDir{{Prefix: "c", Root: src}}, []ProfileFile{{Path: "x.json", Contents: []byte(testPassword)}}, testPassword); err != nil {
		t.Fatal(err)
	}
	for name, body := range readProfile(t, dst) {
		if bytes.Contains(body, []byte(testPassword)) {
			t.Errorf("%s holds the password", name)
		}
	}
}

func TestReadResultsSkipsTornLine(t *testing.T) {
	out := t.TempDir()
	if err := AppendResult(out, ResultLine{ID: "aaaaaaaaaaaaaaaa", Class: ClassBothFailed}); err != nil {
		t.Fatal(err)
	}
	f, _ := os.OpenFile(filepath.Join(out, ResultsName), os.O_APPEND|os.O_WRONLY, 0)
	_, _ = f.WriteString(`{"id":"bbbbbbbbbbbbbbbb","cla`)
	_ = f.Close()
	if err := AppendResult(out, ResultLine{ID: "cccccccccccccccc", Class: ClassSABOnly}); err != nil {
		t.Fatal(err)
	}
	results, order, err := ReadResults(out)
	if err != nil || len(order) != 2 || results["cccccccccccccccc"].Class != ClassSABOnly {
		t.Fatalf("results %v %v", order, err)
	}
}

func TestExtractWeaverAndNZBGetDetail(t *testing.T) {
	events := `[`
	for i := 0; i < 60; i++ {
		if i > 0 {
			events += ","
		}
		events += fmt.Sprintf(`{"kind":"ARTICLE_MISSING","message":"segment %d"}`, i)
	}
	events += `]`
	detail := ExtractClientDetail(clientadapter.JobDetail{Parts: map[string]json.RawMessage{
		"job":        json.RawMessage(`{"status":"FAILED","error":"not enough recovery","totalBytes":"2000","failedBytes":400,"health":0.8,"optionalRecoveryBytes":100,"optionalRecoveryDownloadedBytes":100}`),
		"job_events": json.RawMessage(events),
	}})
	if detail.Status != "FAILED" || detail.FailMessage != "not enough recovery" || *detail.TotalBytes != 2000 || *detail.FailedBytes != 400 || detail.EventKinds["ARTICLE_MISSING"] != 60 || len(detail.Events) != maxDetailEvents+1 {
		t.Fatalf("weaver detail %+v", detail)
	}
	nzbget := ExtractClientDetail(clientadapter.JobDetail{Parts: map[string]json.RawMessage{
		"history": json.RawMessage(`{"NZBID":3,"Status":"FAILURE/PAR","FileSizeMB":3,"Health":900,"ParStatus":"FAILURE"}`),
	}})
	if nzbget.Status != "FAILURE/PAR" || *nzbget.TotalBytes != 3<<20 || len(nzbget.StageLog) != 1 {
		t.Fatalf("nzbget detail %+v", nzbget)
	}
}

func TestReport(t *testing.T) {
	out := t.TempDir()
	line := func(id, class, media string, flags ...string) ResultLine {
		status := func(ok bool) string {
			if ok {
				return "succeeded"
			}
			return "failed"
		}
		weaverOK := class == ClassBothCompleteMatch || class == ClassBothCompleteDiffer || class == ClassWeaverOnly
		sabOK := class == ClassBothCompleteMatch || class == ClassBothCompleteDiffer || class == ClassSABOnly
		return ResultLine{ID: id, Title: "t" + id, Class: class, Flags: flags,
			Strata: Strata{Media: media, Age: "new", Size: "small"}, Shape: Shape{Archive: "rar-part", PAR2: true, PAR2RecoveryPct: 12},
			Clients: map[string]ClientOutcome{
				ClientWeaver: {Status: status(weaverOK)},
				ClientSAB:    {Status: status(sabOK), Message: "sab says"},
			}}
	}
	for _, result := range []ResultLine{
		line("0000000000000001", ClassBothCompleteMatch, "tv"),
		line("0000000000000002", ClassBothCompleteMatch, "tv"),
		line("0000000000000003", ClassWeaverOnly, "movie"),
		line("0000000000000004", ClassBothCompleteDiffer, "movie", FlagSABFewerUsable),
		{ID: "0000000000000005", Class: ClassHarnessError},
	} {
		if err := AppendResult(out, result); err != nil {
			t.Fatal(err)
		}
	}
	cpu := uint64(90e9)
	for _, record := range []PhaseRecord{
		{Phase: 1, Client: ClientWeaver, Half: HalfA, Recorded: 3, Complete: true, WallNanoseconds: 100e9, DeliveredBytes: 5e9, DeliveredBytesPerSecond: 5e7, CPUNanoseconds: &cpu},
		{Phase: 2, Client: ClientSAB, Half: HalfA, Recorded: 3, Error: "phase stalled"},
	} {
		if err := appendJSONLine(filepath.Join(out, PhasesName), record); err != nil {
			t.Fatal(err)
		}
	}
	report, err := BuildReport(out)
	if err != nil {
		t.Fatal(err)
	}
	m := report.Overall.Matrix
	if m.Entries != 5 || m.BothCompleteMatch != 2 || m.WeaverOnly != 1 || m.BothCompleteDiffer != 1 || m.HarnessErrors != 1 || m.WeaverCompleted != 4 || m.SABCompleted != 3 {
		t.Fatalf("matrix %+v", m)
	}
	if len(report.Phases) != 2 || report.Phases[0].Phase != 1 || !report.Phases[0].CPUMeasured || report.Phases[0].CPUSeconds != 90 || report.Phases[1].CPUMeasured {
		t.Fatalf("phases %+v", report.Phases)
	}
	media := report.Strata["media"]
	if len(media) != 3 || media[0].Value != "movie" || media[0].Matrix.Entries != 2 {
		t.Fatalf("media %+v", media)
	}
	if par := report.Strata["par2"]; len(par) != 2 || par[0].Value != "no-par2" || par[1].Value != "par2-10-20pct" || par[1].Matrix.Entries != 4 {
		t.Fatalf("par2 %+v", par)
	}
	if len(report.Disagreements) != 3 || report.Disagreements[0].ID != "0000000000000003" {
		t.Fatalf("disagreements %+v", report.Disagreements)
	}
	if err := WriteReport(out, report); err != nil {
		t.Fatal(err)
	}
	var text bytes.Buffer
	PrintReport(&text, report)
	for _, want := range []string{"by media", "To read (3)", "sab says", "50.0", "phase stalled"} {
		if !strings.Contains(text.String(), want) {
			t.Errorf("text lacks %q:\n%s", want, text.String())
		}
	}
}

// A failure that is a client's default setting refusing the release is counted
// as a refusal; a missing-article failure is not.
func TestReportCountsSettingRefusals(t *testing.T) {
	refused := ClientOutcome{Status: "failed", Message: "FAILED", Detail: ClientDetail{FailMessage: "unwanted extension '.exe' in 'setup.exe'"}}
	missing := ClientOutcome{Status: "failed", Message: "Failed", Detail: ClientDetail{FailMessage: "Aborted, cannot be completed"}}
	done := ClientOutcome{Status: "succeeded"}
	lines := []ResultLine{
		{ID: "a", Class: ClassSABOnly, Clients: map[string]ClientOutcome{ClientWeaver: refused, ClientSAB: done}},
		{ID: "b", Class: ClassBothFailed, Clients: map[string]ClientOutcome{ClientWeaver: missing, ClientSAB: missing}},
	}
	m := summarize("all", lines).Matrix
	if m.WeaverRefused != 1 || m.SABRefused != 0 {
		t.Fatalf("refusals weaver=%d sab=%d, want 1 and 0", m.WeaverRefused, m.SABRefused)
	}
	if m.SABOnly != 1 || m.BothFailed != 1 {
		t.Fatalf("classes changed: sab-only=%d both-failed=%d", m.SABOnly, m.BothFailed)
	}
}
