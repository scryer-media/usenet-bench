package downloadoff

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/scryer-media/usenet-bench/internal/weaversource"
)

// ReportName is the report written beside the results.
const ReportName = "report.json"

// Matrix counts entries by class. Harness and corpus errors are counted apart:
// they say nothing about either client.
type Matrix struct {
	Entries            int `json:"entries"`
	BothCompleteMatch  int `json:"both_complete_match"`
	BothCompleteDiffer int `json:"both_complete_differ"`
	WeaverOnly         int `json:"weaver_only"`
	SABOnly            int `json:"sab_only"`
	BothFailed         int `json:"both_failed"`
	HarnessErrors      int `json:"harness_errors"`
	CorpusErrors       int `json:"corpus_errors"`
	WeaverCompleted    int `json:"weaver_completed"`
	SABCompleted       int `json:"sab_completed"`
	// WeaverPartial and SABPartial count entries the client ended as a
	// partial delivery in its own words. They are not completions; they stay
	// inside the classes above as entries the client did not complete.
	WeaverPartial int `json:"weaver_partial"`
	SABPartial    int `json:"sab_partial"`
	// WeaverRefused and SABRefused count failures that were a client setting
	// refusing the release (an unwanted extension), not a download or repair
	// failure. They stay inside the classes above; this says why.
	WeaverRefused int `json:"weaver_refused_by_setting"`
	SABRefused    int `json:"sab_refused_by_setting"`
	// WeaverCleared counts entries whose Weaver row ran with its
	// unwanted-extension list cleared. W-ref counts rows under the default
	// list only.
	WeaverCleared int `json:"weaver_ran_with_extension_list_cleared"`
	// SingleClient counts entries of a single-client run read without a
	// baseline: one client's outcome, compared with nothing.
	SingleClient int            `json:"single_client,omitempty"`
	Flags        map[string]int `json:"flags,omitempty"`
}

// Bucket is one value of one stratum.
type Bucket struct {
	Value  string `json:"value"`
	Matrix Matrix `json:"matrix"`
}

// PhaseSummary is one run of one phase: how long its client took over its
// whole queue and what it cost. A phase cut short and rerun has a row per
// run.
type PhaseSummary struct {
	Phase int `json:"phase"`
	// Rerun is set on a rerun's row; Phase is zero then.
	Rerun                   int     `json:"rerun,omitempty"`
	Client                  string  `json:"client"`
	Half                    string  `json:"half"`
	Jobs                    int     `json:"jobs"`
	Complete                bool    `json:"complete"`
	WallSeconds             float64 `json:"wall_seconds"`
	DeliveredBytes          int64   `json:"delivered_bytes"`
	DeliveredBytesPerSecond float64 `json:"delivered_bytes_per_second,omitempty"`
	CPUSeconds              float64 `json:"cpu_seconds,omitempty"`
	CPUMeasured             bool    `json:"cpu_measured"`
	Error                   string  `json:"error,omitempty"`
	// WeaverUnwantedExtensions is the setting the phase ran under.
	WeaverUnwantedExtensions ExtensionSetting `json:"weaver_unwanted_extensions"`
}

// Disagreement is an entry where the clients did not end the same way, a
// comparison flag was raised, or Weaver did not succeed.
type Disagreement struct {
	ID            string   `json:"id"`
	Title         string   `json:"title"`
	Class         string   `json:"class"`
	Flags         []string `json:"flags,omitempty"`
	WeaverStatus  string   `json:"weaver_status"`
	WeaverMessage string   `json:"weaver_message,omitempty"`
	SABStatus     string   `json:"sab_status"`
	SABMessage    string   `json:"sab_message,omitempty"`
	// WeaverFailure and SABFailure are a failed row's client message and the
	// harness's note, printed in place of the message.
	WeaverFailure *FailureText `json:"weaver_failure,omitempty"`
	SABFailure    *FailureText `json:"sab_failure,omitempty"`
	Profile       string       `json:"profile,omitempty"`
	// WeaverSetting is the unwanted-extension setting Weaver's row ran under.
	WeaverSetting ExtensionSetting `json:"weaver_unwanted_extensions"`
}

// RerunRow is one rerun job beside the run's own row for that entry and
// client, which the rerun did not change.
type RerunRow struct {
	Rerun           int              `json:"rerun"`
	ID              string           `json:"id"`
	Title           string           `json:"title,omitempty"`
	Client          string           `json:"client"`
	OriginalPhase   int              `json:"original_phase,omitempty"`
	OriginalStatus  string           `json:"original_status,omitempty"`
	OriginalMessage string           `json:"original_message,omitempty"`
	OriginalFailure *FailureText     `json:"original_failure,omitempty"`
	OriginalSetting ExtensionSetting `json:"original_weaver_unwanted_extensions,omitempty"`
	RerunStatus     string           `json:"rerun_status"`
	RerunMessage    string           `json:"rerun_message,omitempty"`
	RerunFailure    *FailureText     `json:"rerun_failure,omitempty"`
	RerunSetting    ExtensionSetting `json:"rerun_weaver_unwanted_extensions"`
	// OtherClient's own row in the run, and the class the entry would have
	// with the rerun row in place of the original.
	OtherClient    string `json:"other_client"`
	OtherStatus    string `json:"other_status,omitempty"`
	ClassWithRerun string `json:"class_with_rerun,omitempty"`
	Profile        string `json:"profile,omitempty"`
}

// Report is report.json.
type Report struct {
	GeneratedAt   time.Time           `json:"generated_at"`
	Overall       Bucket              `json:"overall"`
	Strata        map[string][]Bucket `json:"strata"`
	Disagreements []Disagreement      `json:"disagreements"`
	Phases        []PhaseSummary      `json:"phases"`
	// SettingNote says in words which Weaver setting each Weaver phase ran
	// under when they differ, since Weaver's totals and the halves then mix
	// two settings.
	SettingNote string     `json:"setting_note,omitempty"`
	Reruns      []RerunRow `json:"reruns,omitempty"`
	// SupersededTimeouts is the SABnzbd timeouts a resume set aside to run
	// again; AwaitingRerun is the entries whose results line was set aside
	// and has no new line yet, so they are out of every count.
	SupersededTimeouts int `json:"superseded_timeouts,omitempty"`
	AwaitingRerun      int `json:"awaiting_rerun,omitempty"`
	// Exclusions is every entry kept from a client. Their entries are left
	// out of the matrix and every count.
	Exclusions []ExclusionRow `json:"exclusions,omitempty"`
	// Baseline is the stored run a single-client run was compared with, and
	// BaselineClient the client whose rows it gave. NotCompared names each
	// entry the baseline holds no verdict for; they are out of every count.
	// Baselines is every baseline, when there are more than one; Baseline
	// then joins them with commas.
	Baseline       string        `json:"baseline,omitempty"`
	Baselines      []string      `json:"baselines,omitempty"`
	BaselineClient string        `json:"baseline_client,omitempty"`
	NotCompared    []NotCompared `json:"not_compared,omitempty"`
	// NoBaseline counts the not-compared entries no baseline has a row for
	// at all, and NoBaselineStatus their own statuses: the part of a corpus
	// the baselines do not cover. They count neither for nor against the
	// baseline client.
	NoBaseline       int            `json:"no_baseline,omitempty"`
	NoBaselineStatus map[string]int `json:"no_baseline_status,omitempty"`
	// Evidence is where both clients' evidence is kept for each entry one
	// completed and the other did not.
	Evidence []EvidenceRow `json:"evidence,omitempty"`
	// WeaverSource is the source build this run's Weaver came from, and
	// BaselineWeaverSource the baseline's; absent is a published image.
	WeaverSource         *weaversource.Provenance `json:"weaver_source,omitempty"`
	BaselineWeaverSource *weaversource.Provenance `json:"baseline_weaver_source,omitempty"`
}

// ExclusionRow is one exclusion beside its entry.
type ExclusionRow struct {
	Exclusion
	Title string `json:"title,omitempty"`
	// OtherStatus is the other client's status on the entry, when it ran.
	OtherClient string `json:"other_client,omitempty"`
	OtherStatus string `json:"other_status,omitempty"`
}

// strataOrder is the order strata are printed in.
// "source" is filled for a combined corpus only.
var strataOrder = []string{"media", "age", "size", "archive", "par2", "obfuscated", "source"}

// BuildReport summarises the results in an output directory. A single-client
// run is compared with the baseline its run.json names.
func BuildReport(outDir string) (Report, error) {
	return BuildReportAgainst(outDir)
}

// BuildReportAgainst summarises the results in an output directory; a
// single-client run is compared with baselineDirs, or with the baselines its
// run.json names when none is given. Several baselines are read as one, each
// covering other entries. The baselines are only read.
func BuildReportAgainst(outDir string, baselineDirs ...string) (Report, error) {
	results, order, err := ReadResults(outDir)
	if err != nil {
		return Report{}, err
	}
	report := Report{GeneratedAt: time.Now().UTC(), Strata: map[string][]Bucket{}}
	merge, err := newBaselineMerge(outDir, baselineDirs)
	if err != nil {
		return Report{}, err
	}
	if merge != nil {
		report.Baseline = merge.baseline.Dir
		if len(merge.dirs) > 1 {
			report.Baselines = merge.dirs
		}
		report.BaselineClient = merge.baseline.Client
		if record, ok, err := ReadRunRecord(merge.dirs[0]); err == nil && ok {
			report.BaselineWeaverSource = record.WeaverSource
		}
	}
	if record, ok, err := ReadRunRecord(outDir); err == nil && ok {
		report.WeaverSource = record.WeaverSource
	}
	superseded, err := ReadSuperseded(outDir)
	if err != nil {
		return Report{}, err
	}
	for _, line := range superseded {
		if line.Kind == SupersededOutcome {
			report.SupersededTimeouts++
		}
	}
	var all []ResultLine
	for _, id := range order {
		line := results[id]
		if line.Class == ClassExcluded {
			continue
		}
		if _, setAside := superseded[supersededKey(SupersededResult, id, "", line.FinishedAt)]; setAside {
			report.AwaitingRerun++
			delete(results, id)
			continue
		}
		if line.Class == ClassSingleClient && merge != nil {
			merged, skipped := merge.join(line)
			if skipped != nil {
				report.NotCompared = append(report.NotCompared, *skipped)
				if skipped.NoRow {
					if report.NoBaselineStatus == nil {
						report.NoBaselineStatus = map[string]int{}
					}
					report.NoBaseline++
					report.NoBaselineStatus[skipped.Status]++
				}
				continue
			}
			line = merged
		}
		all = append(all, line)
	}
	report.Overall = summarize("all", all)
	combined := false
	for _, line := range all {
		combined = combined || line.Source != nil
	}
	for _, stratum := range strataOrder {
		if stratum == "source" && !combined {
			continue
		}
		groups := map[string][]ResultLine{}
		for _, line := range all {
			value := stratumValue(stratum, line)
			groups[value] = append(groups[value], line)
		}
		for _, value := range sortedKeys(groups) {
			report.Strata[stratum] = append(report.Strata[stratum], summarize(value, groups[value]))
		}
	}
	for _, line := range all {
		if !needsLook(line) {
			continue
		}
		weaver, sab := line.Clients[ClientWeaver], line.Clients[ClientSAB]
		report.Disagreements = append(report.Disagreements, Disagreement{
			ID: line.ID, Title: line.Title, Class: line.Class, Flags: line.Flags,
			WeaverStatus: weaver.Status, WeaverMessage: weaver.Message,
			SABStatus: sab.Status, SABMessage: sab.Message, Profile: line.Profile,
			WeaverFailure: FailureOf(weaver), SABFailure: FailureOf(sab),
			WeaverSetting: weaver.WeaverUnwantedExtensions.orDefault(),
		})
	}
	phases, err := ReadPhases(outDir)
	if err != nil {
		return Report{}, err
	}
	report.SettingNote = settingNote(phases)
	rerunPhases, err := ReadRerunPhases(outDir)
	if err != nil {
		return Report{}, err
	}
	for _, record := range append(phases, rerunPhases...) {
		row := PhaseSummary{
			Phase: record.Phase, Rerun: record.Rerun, Client: record.Client, Half: record.Half, Jobs: record.Recorded, Complete: record.Complete,
			WallSeconds: float64(record.WallNanoseconds) / 1e9, DeliveredBytes: record.DeliveredBytes,
			DeliveredBytesPerSecond: record.DeliveredBytesPerSecond, Error: record.Error,
			WeaverUnwantedExtensions: record.WeaverUnwantedExtensions.orDefault(),
		}
		if record.CPUNanoseconds != nil {
			row.CPUSeconds = float64(*record.CPUNanoseconds) / 1e9
			row.CPUMeasured = true
		}
		report.Phases = append(report.Phases, row)
	}
	if report.Reruns, err = rerunRows(outDir, results); err != nil {
		return Report{}, err
	}
	if report.Exclusions, err = exclusionRows(outDir, results); err != nil {
		return Report{}, err
	}
	run, err := readEvidenceSource(outDir)
	if err != nil {
		return Report{}, err
	}
	if merge != nil {
		report.Evidence = buildEvidenceRows(all, run, merge.sourceOf, merge.baseline.Client)
	} else {
		report.Evidence = buildEvidenceRows(all, run, nil, "")
	}
	return report, nil
}

// settingNote names the Weaver phases run under each unwanted-extension
// setting, when more than one was used.
func settingNote(phases []PhaseRecord) string {
	bySetting := map[ExtensionSetting][]int{}
	seen := map[string]bool{}
	for _, record := range phases {
		if record.Client != ClientWeaver {
			continue
		}
		setting := record.WeaverUnwantedExtensions.orDefault()
		key := fmt.Sprintf("%s/%d", setting, record.Phase)
		if seen[key] {
			continue
		}
		seen[key] = true
		bySetting[setting] = append(bySetting[setting], record.Phase)
	}
	if len(bySetting) < 2 {
		return ""
	}
	describe := func(setting ExtensionSetting, what string) string {
		var names []string
		for _, phase := range bySetting[setting] {
			names = append(names, fmt.Sprintf("phase %d", phase))
		}
		return strings.Join(names, " and ") + " " + what
	}
	return "Weaver ran under two different settings: " + describe(ExtensionsDefault, "with its default unwanted-extension list") +
		", " + describe(ExtensionsCleared, "with the list cleared") +
		". Weaver's totals add rows from both settings, and half A against half B is not like for like for Weaver."
}

// rerunRows sets each rerun row beside the run's row it reran.
func rerunRows(outDir string, results map[string]ResultLine) ([]RerunRow, error) {
	lines, err := ReadRerunOutcomes(outDir)
	if err != nil || len(lines) == 0 {
		return nil, err
	}
	originals, err := ReadOutcomes(outDir)
	if err != nil {
		return nil, err
	}
	var rows []RerunRow
	for _, line := range lines {
		other := ClientSAB
		if line.Client == ClientSAB {
			other = ClientWeaver
		}
		row := RerunRow{
			Rerun: line.Rerun, ID: line.ID, Title: results[line.ID].Title, Client: line.Client,
			RerunStatus: line.Outcome.Status, RerunMessage: line.Outcome.Message, RerunFailure: FailureOf(line.Outcome),
			RerunSetting: line.Outcome.WeaverUnwantedExtensions.orDefault(), OtherClient: other, Profile: line.Profile,
		}
		if original, ok := originals[line.ID][line.Client]; ok {
			row.OriginalPhase = original.Phase
			row.OriginalStatus = original.Outcome.Status
			row.OriginalMessage = original.Outcome.Message
			row.OriginalFailure = FailureOf(original.Outcome)
			row.OriginalSetting = original.Outcome.WeaverUnwantedExtensions.orDefault()
		}
		if otherLine, ok := originals[line.ID][other]; ok {
			row.OtherStatus = otherLine.Outcome.Status
			sides := map[string]ClientSide{line.Client: sideOfOutcome(line, true), other: sideOfOutcome(otherLine, true)}
			row.ClassWithRerun = Compare(sides[ClientWeaver], sides[ClientSAB]).Class
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// needsLook is an entry worth reading by hand: the clients disagree, a flag
// was raised, or Weaver did not succeed. Both succeeding alike, and a
// corpus error, are not.
func needsLook(line ResultLine) bool {
	if len(line.Flags) > 0 {
		return true
	}
	switch line.Class {
	case ClassBothCompleteMatch, ClassCorpusError:
		return false
	}
	return true
}

// stratumValue is an entry's bucket in one stratum.
func stratumValue(stratum string, line ResultLine) string {
	orUnknown := func(value string) string {
		if value == "" {
			return "unknown"
		}
		return value
	}
	switch stratum {
	case "media":
		return orUnknown(line.Strata.Media)
	case "age":
		return orUnknown(line.Strata.Age)
	case "size":
		return orUnknown(line.Strata.Size)
	case "archive":
		return orUnknown(line.Shape.Archive)
	case "par2":
		return par2Bucket(line.Shape)
	case "obfuscated":
		if line.Shape.Obfuscated {
			return "obfuscated"
		}
		return "named"
	case "source":
		if line.Source == nil {
			return "unknown"
		}
		return line.Source.Corpus + "/" + line.Source.Pick
	}
	return "unknown"
}

// par2Bucket buckets an entry by recovery: none, or the recovery percentage.
func par2Bucket(shape Shape) string {
	if !shape.PAR2 {
		return "no-par2"
	}
	switch pct := shape.PAR2RecoveryPct; {
	case pct <= 0:
		return "par2-index-only"
	case pct < 5:
		return "par2-under-5pct"
	case pct < 10:
		return "par2-5-10pct"
	case pct < 20:
		return "par2-10-20pct"
	default:
		return "par2-20pct-plus"
	}
}

func summarize(value string, lines []ResultLine) Bucket {
	bucket := Bucket{Value: value, Matrix: Matrix{Flags: map[string]int{}}}
	for _, line := range lines {
		matrix := &bucket.Matrix
		matrix.Entries++
		switch line.Class {
		case ClassBothCompleteMatch:
			matrix.BothCompleteMatch++
		case ClassBothCompleteDiffer:
			matrix.BothCompleteDiffer++
		case ClassWeaverOnly:
			matrix.WeaverOnly++
		case ClassSABOnly:
			matrix.SABOnly++
		case ClassBothFailed:
			matrix.BothFailed++
		case ClassHarnessError:
			matrix.HarnessErrors++
		case ClassCorpusError:
			matrix.CorpusErrors++
		case ClassSingleClient:
			matrix.SingleClient++
		}
		for _, flag := range line.Flags {
			matrix.Flags[flag]++
		}
		if line.Class == ClassHarnessError || line.Class == ClassCorpusError {
			continue
		}
		weaver, sab := line.Clients[ClientWeaver], line.Clients[ClientSAB]
		if weaver.Status == statusSucceeded {
			matrix.WeaverCompleted++
		}
		if sab.Status == statusSucceeded {
			matrix.SABCompleted++
		}
		if weaver.Status == statusPartial {
			matrix.WeaverPartial++
		}
		if sab.Status == statusPartial {
			matrix.SABPartial++
		}
		if weaver.WeaverUnwantedExtensions.orDefault() == ExtensionsCleared {
			matrix.WeaverCleared++
		} else if refusedBySetting(weaver) {
			matrix.WeaverRefused++
		}
		if refusedBySetting(sab) {
			matrix.SABRefused++
		}
	}
	if len(bucket.Matrix.Flags) == 0 {
		bucket.Matrix.Flags = nil
	}
	return bucket
}

// refusedBySetting reports a failure that was the client's own setting
// refusing the release at its defaults, such as Weaver's unwanted-extension
// block, rather than missing articles or a failed repair or unpack.
func refusedBySetting(outcome ClientOutcome) bool {
	if outcome.Status == statusSucceeded {
		return false
	}
	text := strings.ToLower(outcome.Detail.FailMessage + " " + outcome.Message)
	return strings.Contains(text, "unwanted extension")
}

// WriteReport writes report.json into the output directory.
func WriteReport(outDir string, report Report) error {
	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(outDir, ReportName)
	tmp := path + ".partial"
	if err := os.WriteFile(tmp, append(encoded, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// PrintReport writes the report as text: the completion matrix, the
// entries to read by hand, the matrix by stratum, then the phases' speed and
// CPU.
func PrintReport(w io.Writer, report Report) {
	header := fmt.Sprintf("%-22s %5s %6s %6s %6s %6s %6s %5s %5s %7s %7s %6s %5s %5s %5s", "bucket", "n", "match", "differ", "W-only", "S-only", "failed", "harn", "corp", "W-done", "S-done", "W-part", "W-ref", "S-ref", "W-clr")
	row := func(bucket Bucket) string {
		m := bucket.Matrix
		return fmt.Sprintf("%-22s %5d %6d %6d %6d %6d %6d %5d %5d %7d %7d %6d %5d %5d %5d", truncate(bucket.Value, 22), m.Entries, m.BothCompleteMatch, m.BothCompleteDiffer, m.WeaverOnly, m.SABOnly, m.BothFailed, m.HarnessErrors, m.CorpusErrors, m.WeaverCompleted, m.SABCompleted, m.WeaverPartial, m.WeaverRefused, m.SABRefused, m.WeaverCleared)
	}
	note := func() {
		if report.SettingNote != "" {
			fmt.Fprintln(w, report.SettingNote)
		}
	}
	for _, source := range []struct {
		run        string
		provenance *weaversource.Provenance
	}{{"this run", report.WeaverSource}, {"the baseline", report.BaselineWeaverSource}} {
		if p := source.provenance; p != nil {
			fmt.Fprintf(w, "Weaver in %s was built from source, not a published release: %s, version %s, image %s, from %s.\n", source.run, p.Describe(), p.Version, p.ImageID, p.Checkout)
		}
	}
	fmt.Fprintln(w, "Completion matrix.")
	fmt.Fprintln(w, "W-ref and S-ref: failures that were the client's default setting refusing the release (an unwanted extension), counted inside the classes; W-ref counts Weaver rows under its default list only.")
	fmt.Fprintln(w, "W-clr: entries whose Weaver row ran with the unwanted-extension list cleared.")
	fmt.Fprintln(w, "W-part: entries Weaver ended as a partial delivery in its own words (0.17+): not in W-done, counted inside the classes as not completed, flagged weaver-partial. An earlier Weaver shows these as failed.")
	note()
	if len(report.Exclusions) > 0 {
		fmt.Fprintf(w, "%d exclusions keep entries from a client; those entries are not in the matrix, its totals or any count below (see Excluded).\n", len(report.Exclusions))
	}
	if report.SupersededTimeouts > 0 {
		fmt.Fprintf(w, "%d SABnzbd timeouts were clocked from the first active report, which SABnzbd gives every queued job, so they were set aside and run again. The old rows stay in outcomes.jsonl and results.jsonl; %s names them.", report.SupersededTimeouts, SupersededName)
		if report.AwaitingRerun > 0 {
			fmt.Fprintf(w, " %d entries are waiting for that run and are left out of every count.", report.AwaitingRerun)
		}
		fmt.Fprintln(w)
	}
	if report.Overall.Matrix.SingleClient > 0 {
		fmt.Fprintf(w, "%d entries are one client's outcome with no baseline to compare with; name one with --baseline.\n", report.Overall.Matrix.SingleClient)
	}
	fmt.Fprintln(w, header)
	fmt.Fprintln(w, row(report.Overall))
	overall := report.Overall
	if len(overall.Matrix.Flags) > 0 {
		fmt.Fprintln(w, "\nFlags:")
		for _, flag := range sortedKeys(overall.Matrix.Flags) {
			fmt.Fprintf(w, "  %-28s %d\n", flag, overall.Matrix.Flags[flag])
		}
	}
	fmt.Fprintf(w, "\nTo read (%d): the clients disagree, a flag was raised, or Weaver did not succeed. Each profile holds both job reports, each client's log lines for the job and the delivered files.\n", len(report.Disagreements))
	for _, d := range report.Disagreements {
		fmt.Fprintf(w, "  %s %-22s weaver=%s sab=%s", d.ID, d.Class, d.WeaverStatus, d.SABStatus)
		if len(d.Flags) > 0 {
			fmt.Fprintf(w, " flags=%s", strings.Join(d.Flags, ","))
		}
		fmt.Fprintf(w, "  %s\n", truncate(d.Title, 70))
		if d.WeaverSetting == ExtensionsCleared {
			fmt.Fprintln(w, "      weaver ran with the unwanted-extension list cleared")
		}
		printMessage(w, "      ", "weaver:", d.WeaverMessage, d.WeaverFailure)
		printMessage(w, "      ", "sab:   ", d.SABMessage, d.SABFailure)
		if d.Profile != "" {
			fmt.Fprintf(w, "      profile: %s\n", d.Profile)
		}
	}
	printNotCompared(w, report)
	printEvidence(w, report)
	if len(report.Strata) > 0 && report.SettingNote != "" {
		fmt.Fprintln(w)
		note()
	}
	for _, stratum := range strataOrder {
		buckets := report.Strata[stratum]
		if len(buckets) == 0 {
			continue
		}
		fmt.Fprintf(w, "\nby %s\n%s\n", stratum, header)
		for _, bucket := range buckets {
			fmt.Fprintln(w, row(bucket))
		}
	}
	if len(report.Phases) > 0 {
		fmt.Fprintln(w, "\nPhases: wall time from first submission to last finished job; MB/s is delivered bytes over it; CPU is the client's over its whole run. r<n> is rerun n. W-ext is Weaver's unwanted-extension list.")
		note()
		fmt.Fprintf(w, "%5s %-8s %4s %5s %10s %10s %8s %9s %8s  %s\n", "phase", "client", "half", "jobs", "wall", "delivered", "MB/s", "cpu s", "W-ext", "note")
		for _, phase := range report.Phases {
			cpu := "-"
			if phase.CPUMeasured {
				cpu = fmt.Sprintf("%.1f", phase.CPUSeconds)
			}
			note := ""
			if !phase.Complete {
				note = "cut short"
			}
			if phase.Error != "" {
				note = truncate(phase.Error, 80)
			}
			name := fmt.Sprint(phase.Phase)
			if phase.Rerun > 0 {
				name = fmt.Sprintf("r%d", phase.Rerun)
			}
			setting := "-"
			if phase.Client == ClientWeaver {
				setting = string(phase.WeaverUnwantedExtensions.orDefault())
			}
			fmt.Fprintf(w, "%5s %-8s %4s %5d %10s %9.2fG %8.1f %9s %8s  %s\n", name, truncate(phase.Client, 8), phase.Half, phase.Jobs,
				(time.Duration(phase.WallSeconds * 1e9)).Round(time.Second), float64(phase.DeliveredBytes)/1e9, phase.DeliveredBytesPerSecond/1e6, cpu, setting, note)
		}
	}
	if len(report.Exclusions) > 0 {
		fmt.Fprintf(w, "\nExcluded (%d): never submitted to that client, and left out of the matrix and every count.\n", len(report.Exclusions))
		for _, e := range report.Exclusions {
			fmt.Fprintf(w, "  %s excluded from %s at %s", e.ID, e.Client, localTime(e.At))
			if e.OtherStatus != "" {
				fmt.Fprintf(w, "; %s %s", e.OtherClient, e.OtherStatus)
			}
			fmt.Fprintf(w, "  %s\n      reason: %s\n", truncate(e.Title, 60), e.Reason)
		}
	}
	if len(report.Reruns) > 0 {
		fmt.Fprintf(w, "\nReruns (%d): each rerun beside the run's own row for that entry and client, which the rerun left unchanged.\n", len(report.Reruns))
		for _, r := range report.Reruns {
			fmt.Fprintf(w, "  %s rerun %d %s: original %s -> rerun %s", r.ID, r.Rerun, r.Client, orDash(r.OriginalStatus), r.RerunStatus)
			if r.OtherStatus != "" {
				fmt.Fprintf(w, "; %s %s; with the rerun: %s", r.OtherClient, r.OtherStatus, r.ClassWithRerun)
			}
			fmt.Fprintf(w, "  %s\n", truncate(r.Title, 60))
			if r.Client == ClientWeaver {
				fmt.Fprintf(w, "      unwanted-extension list: original %s (phase %d), rerun %s\n", orDash(string(r.OriginalSetting)), r.OriginalPhase, r.RerunSetting)
			}
			printMessage(w, "      ", "original:", r.OriginalMessage, r.OriginalFailure)
			printMessage(w, "      ", "rerun:   ", r.RerunMessage, r.RerunFailure)
			if r.Profile != "" {
				fmt.Fprintf(w, "      profile: %s\n", r.Profile)
			}
		}
	}
}

func orDash(text string) string {
	if text == "" {
		return "-"
	}
	return text
}

func truncate(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return text[:limit-3] + "..."
}

// exclusionRows lists run.json's exclusions with each entry's title and the
// other client's status.
func exclusionRows(outDir string, results map[string]ResultLine) ([]ExclusionRow, error) {
	exclusions, err := readExclusions(outDir)
	if err != nil || len(exclusions) == 0 {
		return nil, err
	}
	excluded := exclusionsByKey(exclusions)
	var rows []ExclusionRow
	for _, exclusion := range sortedExclusions(exclusions) {
		row := ExclusionRow{Exclusion: exclusion, Title: results[exclusion.ID].Title}
		for client, outcome := range results[exclusion.ID].Clients {
			if _, both := excluded[exclusionKey(exclusion.ID, client)]; client != exclusion.Client && !both {
				row.OtherClient, row.OtherStatus = client, outcome.Status
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// baselineMerge joins a single-client run's rows with its baselines'.
type baselineMerge struct {
	dirs     []string
	baseline BaselineOutcomes
	sources  map[string]evidenceSource
	// own is the run's outcome rows, for the delivered files a comparison
	// reads.
	own map[string]map[string]OutcomeLine
}

// newBaselineMerge reads the baseline for a single-client run, or returns
// nil for a two-client run or a single-client run with none.
func newBaselineMerge(outDir string, dirs []string) (*baselineMerge, error) {
	record, ok, err := ReadRunRecord(outDir)
	if err != nil || !ok || len(record.Clients) != 1 {
		if len(dirs) > 0 && err == nil && ok {
			return nil, fmt.Errorf("--baseline goes with a single-client run; %s ran %s", outDir, strings.Join(record.Clients, ","))
		}
		return nil, err
	}
	if len(dirs) == 0 {
		dirs = record.BaselineDirs()
	}
	if len(dirs) == 0 {
		return nil, nil
	}
	sources := map[string]evidenceSource{}
	for _, dir := range dirs {
		if _, seen := sources[dir]; seen {
			return nil, fmt.Errorf("baseline %s is named twice", dir)
		}
		if _, err := checkBaseline(dir, record.Clients[0]); err != nil {
			return nil, err
		}
		source, err := readEvidenceSource(dir)
		if err != nil {
			return nil, err
		}
		sources[dir] = source
	}
	baseline, err := ReadBaselines(dirs, otherClient(record.Clients[0]))
	if err != nil {
		return nil, err
	}
	own, err := ReadOutcomes(outDir)
	if err != nil {
		return nil, err
	}
	return &baselineMerge{dirs: dirs, baseline: baseline, sources: sources, own: own}, nil
}

// sourceOf is the evidence of the baseline that gave an entry's row.
func (m *baselineMerge) sourceOf(id string) *evidenceSource {
	source, ok := m.sources[m.baseline.From[id]]
	if !ok {
		return nil
	}
	return &source
}

// join sets the baseline's row beside a single-client line and classes the
// pair as a two-client run would, or names why it cannot.
func (m *baselineMerge) join(line ResultLine) (ResultLine, *NotCompared) {
	client := otherClient(m.baseline.Client)
	ownOutcome := line.Clients[client]
	if reason := m.baseline.missingReason(line.ID); reason != "" {
		return line, &NotCompared{ID: line.ID, Title: line.Title, Client: client, Status: ownOutcome.Status, Reason: reason, NoRow: !m.baseline.hasRow(line.ID)}
	}
	base := m.baseline.Usable[line.ID]
	own, ok := m.own[line.ID][client]
	sides := map[string]ClientSide{client: sideOfOutcome(own, ok), m.baseline.Client: sideOfOutcome(base, true)}
	comparison := Compare(sides[ClientWeaver], sides[ClientSAB])
	merged := line
	merged.Class = comparison.Class
	merged.Flags = comparison.Flags
	merged.Clients = map[string]ClientOutcome{client: ownOutcome, m.baseline.Client: base.Outcome}
	return merged, nil
}
