//go:build unix

package clientadapter

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// fakeDocker is a docker that follows a log until the container is killed:
// `logs --follow` writes a line, blocks on a pipe that `kill` releases, and
// writes the container's last line; `logs` alone prints the whole log.
func fakeDocker(t *testing.T, followerFails bool) (binary, dir string) {
	t.Helper()
	dir = t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, "stop"), 0o600); err != nil {
		t.Fatal(err)
	}
	exit := "0"
	if followerFails {
		exit = "1"
	}
	script := `#!/bin/sh
dir=$(dirname "$0")
echo "$1" >> "$dir/calls"
case "$1 $2" in
"logs --follow") echo first; cat "$dir/stop"; echo last; exit ` + exit + `;;
"kill "*) : > "$dir/stop";;
"logs "*) echo first; echo last; echo fetched whole;;
esac
`
	binary = filepath.Join(dir, "docker")
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return binary, dir
}

func cleanedUpLog(t *testing.T, followerFails bool) (log, calls string) {
	t.Helper()
	binary, dir := fakeDocker(t, followerFails)
	suite := t.TempDir()
	configDir := filepath.Join(suite, "config")
	docker := dockerClient{binary: binary}
	path := filepath.Join(suite, containerLogName)
	container := &runningContainer{docker: docker, name: "c", configDir: configDir, logs: docker.followLogs("c", path)}
	if container.logs == nil {
		t.Fatal("the follower did not start")
	}
	container.cleanup()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	called, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil {
		t.Fatal(err)
	}
	return string(contents), string(called)
}

func TestCleanupKeepsTheLinesWrittenAsTheContainerStops(t *testing.T) {
	log, calls := cleanedUpLog(t, false)
	if log != "first\nlast\n" {
		t.Fatalf("container log %q", log)
	}
	if kill, remove := strings.Index(calls, "kill"), strings.Index(calls, "rm"); kill < 0 || remove < kill {
		t.Fatalf("the container must be killed before it is removed: %q", calls)
	}
}

func TestCleanupFetchesTheWholeLogWhenTheFollowerFails(t *testing.T) {
	log, _ := cleanedUpLog(t, true)
	if log != "first\nlast\nfetched whole\n" {
		t.Fatalf("container log %q", log)
	}
}
