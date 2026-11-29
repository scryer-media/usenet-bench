package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The source flags are refused where a source build cannot run, before any
// build starts and before anything is written.
func TestWeaverSourceFlagRefusals(t *testing.T) {
	dir := t.TempDir()
	providerEnv := filepath.Join(dir, "provider.env")
	if err := os.WriteFile(providerEnv, []byte("NNTP_HOST=127.0.0.1\nNNTP_PORT=1119\nNNTP_TLS=false\nNNTP_USERNAME=bench-user\nNNTP_PASSWORD=test-password\nNNTP_CONNECTIONS=4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	adapters := filepath.Join(dir, "adapters.json")
	catalog := `{"schema_version":4,"adapters":[
		{"client":"weaver","archive_toolchain":"vanilla","target":"docker-linux","command":["clientadapter"],"environment":{"CLIENT_IMAGE":"w@sha256:aaa"}},
		{"client":"sabnzbd","archive_toolchain":"vanilla","target":"docker-linux","command":["clientadapter"],"environment":{"CLIENT_IMAGE":"s@sha256:bbb"}},
		{"client":"weaver","archive_toolchain":"vanilla","target":"macos-native","command":["nativeadapter"]}]}`
	if err := os.WriteFile(adapters, []byte(catalog), 0o644); err != nil {
		t.Fatal(err)
	}
	checkout := filepath.Join(dir, "weaver")
	base := []string{"--corpus", filepath.Join(dir, "corpus"), "--provider-env", providerEnv, "--adapters", adapters}
	for name, test := range map[string]struct {
		args []string
		want string
	}{
		"companion without source": {[]string{"--weaver-source-commit", "abc"}, "go with --weaver-source"},
		"allow-dirty alone":        {[]string{"--weaver-source-allow-dirty"}, "go with --weaver-source"},
		"native target":            {[]string{"--weaver-source", checkout, "--target", "macos-native", "--clients", "weaver"}, "--target docker-linux"},
		"sabnzbd only":             {[]string{"--weaver-source", checkout, "--target", "docker-linux", "--clients", "sabnzbd"}, "a run or rerun of Weaver"},
		"sabnzbd rerun":            {[]string{"--weaver-source", checkout, "--target", "docker-linux", "--rerun", "sabnzbd", "--rerun-ids", "x"}, "a run or rerun of Weaver"},
	} {
		t.Run(name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "out")
			err := downloadOff(append(append([]string{"--out", out}, base...), test.args...))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error %v, want %q", err, test.want)
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Fatalf("the refused run wrote %s", out)
			}
		})
	}
}
