package downloadoff

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// statusExcluded is an outcome row for an entry the operator kept from a
// client. It is neither a success nor a failure of that client.
const statusExcluded = "excluded"

// ClassExcluded is an entry kept from at least one client. It counts for or
// against neither, and the report keeps it out of the matrix.
const ClassExcluded = "excluded"

// ExcludeBoth is the exclusion client that names every client of the run.
const ExcludeBoth = "both"

// Exclusion keeps one entry from one client for the rest of the run. run.json
// lists each one, and every resume honours it.
type Exclusion struct {
	ID     string    `json:"id"`
	Client string    `json:"client"`
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
}

// ExcludeRequest is what --exclude asks of this invocation.
type ExcludeRequest struct {
	IDs []string
	// Client is one client of the run, or ExcludeBoth (also when empty).
	Client string
	Reason string
}

func exclusionKey(id, client string) string { return id + "|" + client }

// clients checks the request on its own (a reason, a client of the run) and
// names the clients it excludes from.
func (request ExcludeRequest) clients(runClients []string) ([]string, error) {
	if len(request.IDs) == 0 {
		return nil, nil
	}
	if strings.TrimSpace(request.Reason) == "" {
		return nil, fmt.Errorf("--exclude needs --exclude-reason")
	}
	switch request.Client {
	case "", ExcludeBoth:
		return runClients, nil
	}
	for _, client := range runClients {
		if client == request.Client {
			return []string{client}, nil
		}
	}
	return nil, fmt.Errorf("--exclude-client %q is not a client of this run (%s, or %s)", request.Client, strings.Join(runClients, ", "), ExcludeBoth)
}

// readExclusions is the exclusions run.json holds.
func readExclusions(outDir string) ([]Exclusion, error) {
	contents, err := os.ReadFile(filepath.Join(outDir, "run.json"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var record RunRecord
	if err := json.Unmarshal(contents, &record); err != nil {
		return nil, fmt.Errorf("decode run.json: %w", err)
	}
	return record.Exclusions, nil
}

// settleExclusions adds this invocation's exclusions to run.json and returns
// every exclusion of the run. An id the corpus lacks is refused, and so is an
// entry and client that already has a real outcome: an exclusion keeps an
// entry from being run, it never replaces a result. An exclusion already
// recorded is kept as it was.
func settleExclusions(cfg Config, known map[string]bool, outcomes map[string]map[string]OutcomeLine) ([]Exclusion, error) {
	recorded, err := readExclusions(cfg.OutDir)
	if err != nil {
		return nil, err
	}
	clients, err := cfg.Exclude.clients(cfg.Clients)
	if err != nil || len(clients) == 0 {
		return recorded, err
	}
	have := map[string]bool{}
	for _, exclusion := range recorded {
		have[exclusionKey(exclusion.ID, exclusion.Client)] = true
	}
	now := cfg.Clock.Now().UTC()
	var added []Exclusion
	var refused []string
	for _, id := range cfg.Exclude.IDs {
		if !known[id] {
			refused = append(refused, fmt.Sprintf("%s is not in the corpus", id))
			continue
		}
		for _, client := range clients {
			if have[exclusionKey(id, client)] {
				continue
			}
			if line, ok := outcomes[id][client]; ok && line.Outcome.Status != statusExcluded {
				refused = append(refused, fmt.Sprintf("%s already has a %s outcome for %s (phase %d)", id, line.Outcome.Status, client, line.Phase))
				continue
			}
			have[exclusionKey(id, client)] = true
			added = append(added, Exclusion{ID: id, Client: client, Reason: strings.TrimSpace(cfg.Exclude.Reason), At: now})
		}
	}
	if len(refused) > 0 {
		return nil, fmt.Errorf("exclusion refused, nothing recorded: %s", strings.Join(refused, "; "))
	}
	if len(added) == 0 {
		return recorded, nil
	}
	path := filepath.Join(cfg.OutDir, "run.json")
	contents, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var record RunRecord
	if err := json.Unmarshal(contents, &record); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	record.Exclusions = append(record.Exclusions, added...)
	encoded, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, append(encoded, '\n'), 0o644); err != nil {
		return nil, err
	}
	for _, exclusion := range added {
		cfg.Log("%s: excluded from %s: %s", exclusion.ID, exclusion.Client, exclusion.Reason)
	}
	return record.Exclusions, nil
}

// excludedOutcome is the row written for an excluded entry and client.
func excludedOutcome(cfg Config, entry plannedEntry, exclusion Exclusion) OutcomeLine {
	return OutcomeLine{
		SchemaVersion: 1,
		ID:            entry.ID,
		Client:        exclusion.Client,
		Half:          entry.Half,
		Position:      entry.Position,
		Outcome: ClientOutcome{
			Client:          exclusion.Client,
			Status:          statusExcluded,
			Message:         "excluded: " + exclusion.Reason,
			BytesDownloaded: -1,
			Exclusion:       &exclusion,
		},
		RecordedAt: cfg.Clock.Now().UTC(),
	}
}

// exclusionsByKey indexes exclusions by entry and client.
func exclusionsByKey(exclusions []Exclusion) map[string]Exclusion {
	byKey := make(map[string]Exclusion, len(exclusions))
	for _, exclusion := range exclusions {
		byKey[exclusionKey(exclusion.ID, exclusion.Client)] = exclusion
	}
	return byKey
}

// sortedExclusions orders exclusions by time, then entry and client.
func sortedExclusions(exclusions []Exclusion) []Exclusion {
	sorted := append([]Exclusion(nil), exclusions...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if !sorted[i].At.Equal(sorted[j].At) {
			return sorted[i].At.Before(sorted[j].At)
		}
		return exclusionKey(sorted[i].ID, sorted[i].Client) < exclusionKey(sorted[j].ID, sorted[j].Client)
	})
	return sorted
}
