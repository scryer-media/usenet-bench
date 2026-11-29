package downloadoff

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A long queue's client log runs past the profile's file limit. It is taken
// whole and scrubbed; a file over the limit that is not a log is still left
// out and named.
func TestWriteProfileKeepsALogOverTheFileLimit(t *testing.T) {
	src := t.TempDir()
	line := []byte("2026-11-18T21:56:10Z INFO job_id=10071 login pw=" + testPassword + " " + strings.Repeat("x", 900) + "\n")
	var log bytes.Buffer
	for log.Len() <= profileFileLimit {
		log.Write(line)
	}
	lines := log.Len() / len(line)
	for _, name := range []string{"client-container.log", "config/logs/sabnzbd.log.1"} {
		path := filepath.Join(src, filepath.FromSlash(name))
		_ = os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, log.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(src, "payload.bin"), log.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "p.tar.zst")
	if err := WriteProfile(dst, []ProfileDir{{Prefix: "c", Root: src}}, nil, testPassword); err != nil {
		t.Fatal(err)
	}
	profile := readProfile(t, dst)
	for _, name := range []string{"c/client-container.log", "c/config/logs/sabnzbd.log.1"} {
		body, ok := profile[name]
		if !ok {
			t.Fatalf("%s was left out of the profile", name)
		}
		if got := bytes.Count(body, []byte("job_id=10071")); got != lines {
			t.Errorf("%s holds %d of %d lines", name, got, lines)
		}
		if bytes.Contains(body, []byte(testPassword)) {
			t.Errorf("%s holds the password", name)
		}
	}
	if _, ok := profile["c/payload.bin"]; ok {
		t.Error("a payload file over the limit was taken")
	}
	if skipped := string(profile["skipped.txt"]); !strings.Contains(skipped, "c/payload.bin") || strings.Contains(skipped, ".log") {
		t.Errorf("skipped.txt %q", skipped)
	}
}

// Weaver names a job as job_id=N in its text log and "job_id":N in its JSON
// log; an excerpt finds the job's lines in both.
func TestLogExcerptFindsAJobInBothWeaverLogFormats(t *testing.T) {
	suite, out := t.TempDir(), t.TempDir()
	log := `2026-11-18T21:56:10Z INFO weaver: job finished job_id=10071 status=failed
{"timestamp":"2026-11-18T21:56:10Z","level":"INFO","fields":{"message":"job finished","job_id":10071}}
{"timestamp":"2026-11-18T21:56:10Z","level":"INFO","fields":{"message":"another job","job_id":100710}}
`
	if err := os.WriteFile(filepath.Join(suite, "client-container.log"), []byte(log), 0o644); err != nil {
		t.Fatal(err)
	}
	jobs := []excerptJob{{entryID: "4768cdb936ce3a2b", jobID: "10071"}}
	if err := writeLogExcerpts(out, "weaver", suite, scrubber{}, jobs); err != nil {
		t.Fatal(err)
	}
	excerpt, err := os.ReadFile(filepath.Join(pendingDir(out, "4768cdb936ce3a2b", "weaver"), LogExcerptName))
	if err != nil {
		t.Fatal(err)
	}
	text := string(excerpt)
	if strings.Count(text, "client-container.log: ") != 2 || strings.Contains(text, "another job") || strings.Contains(text, "no line names this job") {
		t.Fatalf("excerpt:\n%s", text)
	}
}
