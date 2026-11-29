package downloadoff

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/klauspost/compress/zstd"
)

// NotCompared is a single-client entry the report refuses to compare: the
// baseline holds no row for it that is a verdict.
type NotCompared struct {
	ID     string `json:"id"`
	Title  string `json:"title,omitempty"`
	Client string `json:"client"`
	Status string `json:"status"`
	Reason string `json:"reason"`
	// NoRow is set when no baseline holds any row for the entry: it is
	// outside what the baselines cover, not a refused row.
	NoRow bool `json:"no_row,omitempty"`
}

// EvidenceRow is an entry one client completed and the other did not, with
// where each client's evidence is kept.
type EvidenceRow struct {
	ID    string         `json:"id"`
	Title string         `json:"title,omitempty"`
	Class string         `json:"class"`
	Sides []EvidenceSide `json:"sides"`
}

// EvidenceSide is one client's evidence on an entry: the entry archive and
// the members in it under the client's folder, and the phase archive with
// the client's whole log.
type EvidenceSide struct {
	Client  string `json:"client"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
	// Failure is a failed side's client message and the harness's note.
	Failure *FailureText `json:"failure,omitempty"`
	Run     string       `json:"run"`
	Archive string       `json:"archive,omitempty"`
	Members []string     `json:"members,omitempty"`
	// RebuiltFrom is the entry's earlier archive, when a resume joined it
	// again; it holds the job report of the client that did not run again.
	RebuiltFrom  string `json:"rebuilt_from,omitempty"`
	PhaseArchive string `json:"phase_archive,omitempty"`
	Note         string `json:"note,omitempty"`
}

// evidenceSource is one run's archives, by entry and by phase.
type evidenceSource struct {
	dir      string
	profiles map[string]string
	rebuilt  map[string]string
	phases   map[string][]PhaseRecord
}

func readEvidenceSource(dir string) (evidenceSource, error) {
	source := evidenceSource{dir: dir, profiles: map[string]string{}, rebuilt: map[string]string{}, phases: map[string][]PhaseRecord{}}
	results, _, err := ReadResults(dir)
	if err != nil {
		return source, err
	}
	for id, line := range results {
		source.profiles[id] = line.Profile
		source.rebuilt[id] = line.RebuiltFrom
	}
	phases, err := ReadPhases(dir)
	if err != nil {
		return source, err
	}
	for _, record := range phases {
		if record.Profile != "" {
			key := fmt.Sprintf("%d/%s", record.Phase, record.Client)
			source.phases[key] = append(source.phases[key], record)
		}
	}
	return source, nil
}

// side fills one client's evidence from this run.
func (source evidenceSource) side(id, client string, outcome ClientOutcome) EvidenceSide {
	side := EvidenceSide{Client: client, Status: outcome.Status, Message: outcome.Message, Failure: FailureOf(outcome), Run: source.dir}
	if profile := source.profiles[id]; profile != "" {
		side.Archive = filepath.Join(source.dir, filepath.FromSlash(profile))
		members, err := archiveMembers(side.Archive, client)
		if err != nil {
			side.Note = "reading the archive: " + err.Error()
		}
		side.Members = members
	} else {
		side.Note = "the run has no archive for the entry; its row is in " + OutcomesName
	}
	if rebuilt := source.rebuilt[id]; rebuilt != "" {
		side.RebuiltFrom = filepath.Join(source.dir, filepath.FromSlash(rebuilt))
	}
	if phase := phaseArchiveFor(source.phases[fmt.Sprintf("%d/%s", outcome.Phase, client)], outcome); phase != "" {
		side.PhaseArchive = filepath.Join(source.dir, filepath.FromSlash(phase))
	}
	return side
}

// phaseArchiveFor is the archive of the run of the phase the job ran in: a
// phase cut short and run again has one per run, and the job's is the last
// one that started before the job ended.
func phaseArchiveFor(records []PhaseRecord, outcome ClientOutcome) string {
	chosen := ""
	for _, record := range records {
		if outcome.TerminalAt.IsZero() || !record.StartedAt.After(outcome.TerminalAt) {
			chosen = record.Profile
		}
	}
	return chosen
}

// archiveMembers lists an entry archive's members under the client's folder
// and its shared files, names only.
func archiveMembers(path, client string) ([]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	decoder, err := zstd.NewReader(file, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	defer decoder.Close()
	reader := tar.NewReader(decoder)
	var members []string
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return members, err
		}
		name := header.Name
		if strings.HasPrefix(name, client+"/") || !strings.Contains(name, "/") {
			members = append(members, name)
		}
	}
	sort.Strings(members)
	return members, nil
}

// buildEvidenceRows lists, for each entry where one client completed and the
// other did not, both clients' evidence.
func buildEvidenceRows(lines []ResultLine, run evidenceSource, baseline func(id string) *evidenceSource, baselineClient string) []EvidenceRow {
	var rows []EvidenceRow
	for _, line := range lines {
		if line.Class != ClassWeaverOnly && line.Class != ClassSABOnly {
			continue
		}
		row := EvidenceRow{ID: line.ID, Title: line.Title, Class: line.Class}
		for _, client := range []string{ClientSAB, ClientWeaver} {
			outcome, ok := line.Clients[client]
			if !ok {
				continue
			}
			source := run
			if baseline != nil && client == baselineClient {
				if from := baseline(line.ID); from != nil {
					source = *from
				}
			}
			row.Sides = append(row.Sides, source.side(line.ID, client, outcome))
		}
		rows = append(rows, row)
	}
	return rows
}

// printEvidence writes the evidence paths for each entry one client
// completed and the other did not.
func printEvidence(w io.Writer, report Report) {
	if len(report.Evidence) == 0 {
		return
	}
	fmt.Fprintf(w, "\nEvidence (%d): entries one client completed and the other did not. Each archive is a .tar.zst; members are listed under the client's folder.\n", len(report.Evidence))
	for _, row := range report.Evidence {
		fmt.Fprintf(w, "  %s %s  %s\n", row.ID, row.Class, truncate(row.Title, 70))
		for _, side := range row.Sides {
			fmt.Fprintf(w, "    %s %s", side.Client, side.Status)
			if side.Failure != nil {
				fmt.Fprintln(w)
				printMessage(w, "      ", "", "", side.Failure)
			} else {
				if side.Message != "" {
					fmt.Fprintf(w, ": %s", truncate(side.Message, 140))
				}
				fmt.Fprintln(w)
			}
			if side.Archive != "" {
				fmt.Fprintf(w, "      archive: %s\n", side.Archive)
			}
			if len(side.Members) > 0 {
				fmt.Fprintf(w, "      members: %s\n", strings.Join(side.Members, ", "))
			}
			if side.RebuiltFrom != "" {
				fmt.Fprintf(w, "      earlier archive: %s\n", side.RebuiltFrom)
			}
			if side.PhaseArchive != "" {
				fmt.Fprintf(w, "      whole client log: %s\n", side.PhaseArchive)
			}
			if side.Note != "" {
				fmt.Fprintf(w, "      note: %s\n", side.Note)
			}
		}
	}
}

// printNotCompared names each single-client entry the baseline cannot be
// compared on.
func printNotCompared(w io.Writer, report Report) {
	if report.Baseline == "" {
		return
	}
	if len(report.Baselines) > 1 {
		fmt.Fprintf(w, "\nBaselines: %s (%s rows), each covering other entries. Each entry of this run is compared with the one baseline row for it.\n", strings.Join(report.Baselines, ", "), report.BaselineClient)
	} else {
		fmt.Fprintf(w, "\nBaseline: %s (%s rows). Each entry of this run is compared with the baseline's row for it.\n", report.Baseline, report.BaselineClient)
	}
	if len(report.NotCompared) == 0 {
		fmt.Fprintln(w, "Every entry has a baseline row to compare with.")
		return
	}
	if report.NoBaseline > 0 {
		var statuses []string
		for _, status := range sortedKeys(report.NoBaselineStatus) {
			statuses = append(statuses, fmt.Sprintf("%s %d", status, report.NoBaselineStatus[status]))
		}
		client := report.NotCompared[0].Client
		fmt.Fprintf(w, "No baseline (%d): no baseline has a %s row for these entries. %s here: %s. They are out of the matrix, and count neither for nor against %s.\n", report.NoBaseline, report.BaselineClient, client, strings.Join(statuses, ", "), report.BaselineClient)
	}
	refused := len(report.NotCompared) - report.NoBaseline
	if refused == 0 {
		return
	}
	fmt.Fprintf(w, "Not compared (%d): the baseline holds a row for these entries that is not a verdict, so they are out of the matrix and every count.\n", refused)
	for _, row := range report.NotCompared {
		if row.NoRow {
			continue
		}
		fmt.Fprintf(w, "  %s %s=%s  %s\n      reason: %s\n", row.ID, row.Client, row.Status, truncate(row.Title, 60), row.Reason)
	}
}
