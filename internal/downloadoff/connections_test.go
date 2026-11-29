package downloadoff

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// A resume may change the connection count; run.json then records the change,
// and any other difference is still refused.
func TestResumeRecordsConnectionChange(t *testing.T) {
	out := t.TempDir()
	cfg := Config{OutDir: out, Seed: 7, Clients: []string{ClientWeaver, ClientSAB}, Log: func(string, ...any) {}}
	cfg.Provider.Connections = 20
	if _, _, err := settleRunRecord(cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Provider.Connections = 18
	if _, _, err := settleRunRecord(cfg); err != nil {
		t.Fatalf("a changed connection count was refused: %v", err)
	}
	contents, err := os.ReadFile(filepath.Join(out, "run.json"))
	if err != nil {
		t.Fatal(err)
	}
	var record RunRecord
	if err := json.Unmarshal(contents, &record); err != nil {
		t.Fatal(err)
	}
	if record.Connections != 18 || len(record.ConnectionChanges) != 1 || record.ConnectionChanges[0].From != 20 || record.ConnectionChanges[0].To != 18 {
		t.Fatalf("run.json records %d connections and changes %+v", record.Connections, record.ConnectionChanges)
	}
	cfg.Seed = 8
	if _, _, err := settleRunRecord(cfg); err == nil {
		t.Fatal("a changed seed was accepted")
	}
}
