package downloadoff

import (
	"bufio"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// LogExcerptName is a client's log lines for one job, kept in the entry's
// profile beside the client's job report.
const LogExcerptName = "client-log.txt"

// maxExcerptBytes bounds one job's excerpt; a job that logs more is cut with
// a note, and the whole log stays in the phase profile.
const maxExcerptBytes = 4 << 20

// excerptJob is one job whose log lines a phase extracts.
type excerptJob struct {
	entryID     string
	jobID       string
	submittedAt time.Time
	activeAt    time.Time
	terminalAt  time.Time
}

var (
	// Weaver tags each job's lines with job_id=N, or "job_id":N in its
	// JSON log format.
	weaverJobIDPattern = regexp.MustCompile(`job_id"?[=: ]+"?([0-9]+)`)
	// SABnzbd names a job by its nzo id.
	sabJobIDPattern = regexp.MustCompile(`SABnzbd_nzo_[A-Za-z0-9_]+`)
)

// writeLogExcerpts reads every log the phase's client and adapter left under
// suiteDir once and writes, for each job, the lines that name it: its job id
// as the client logs it, or the entry id, which is its submission name. A job
// no line names gets a note with its time window, so the whole log in the
// phase profile can be read at that window instead.
func writeLogExcerpts(outDir, client, suiteDir string, scrub scrubber, jobs []excerptJob) error {
	if len(jobs) == 0 {
		return nil
	}
	logs, err := phaseLogs(suiteDir)
	if err != nil {
		return err
	}
	byJobID := map[string]int{}
	for index, job := range jobs {
		if job.jobID != "" {
			byJobID[job.jobID] = index
		}
	}
	lines := make([][]string, len(jobs))
	sizes := make([]int, len(jobs))
	cut := make([]bool, len(jobs))
	add := func(index int, source, line string) {
		if cut[index] {
			return
		}
		text := source + ": " + line
		if sizes[index]+len(text) > maxExcerptBytes {
			cut[index] = true
			return
		}
		sizes[index] += len(text) + 1
		lines[index] = append(lines[index], text)
	}
	for _, path := range logs {
		source, _ := filepath.Rel(suiteDir, path)
		source = filepath.ToSlash(source)
		if err := scanLines(path, func(line string) {
			matched := map[int]bool{}
			for _, match := range weaverJobIDPattern.FindAllStringSubmatch(line, -1) {
				if index, ok := byJobID[match[1]]; ok {
					matched[index] = true
				}
			}
			for _, match := range sabJobIDPattern.FindAllString(line, -1) {
				if index, ok := byJobID[match]; ok {
					matched[index] = true
				}
			}
			for index, job := range jobs {
				if !matched[index] && strings.Contains(line, job.entryID) {
					matched[index] = true
				}
			}
			for index := range matched {
				add(index, source, line)
			}
		}); err != nil {
			return err
		}
	}
	for index, job := range jobs {
		var text strings.Builder
		fmt.Fprintf(&text, "%s log lines for entry %s, job %s\n", client, job.entryID, job.jobID)
		fmt.Fprintf(&text, "submitted %s, active %s, terminal %s\n", localTime(job.submittedAt), localTime(job.activeAt), localTime(job.terminalAt))
		fmt.Fprintf(&text, "logs read: %s\n", strings.Join(relativeAll(suiteDir, logs), ", "))
		switch {
		case len(logs) == 0:
			text.WriteString("the client left no log in its phase directory\n")
		case len(lines[index]) == 0:
			text.WriteString("no line names this job; read the whole log in the phase profile at the window above\n")
		}
		if cut[index] {
			fmt.Fprintf(&text, "cut at %d bytes; the whole log is in the phase profile\n", maxExcerptBytes)
		}
		text.WriteString("\n")
		for _, line := range lines[index] {
			text.WriteString(line)
			text.WriteByte('\n')
		}
		dir := pendingDir(outDir, job.entryID, client)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		contents := scrub.apply([]byte(text.String()))
		if err := os.WriteFile(filepath.Join(dir, LogExcerptName), contents, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// phaseLogs lists the log files under a phase directory, its downloads left
// out.
func phaseLogs(suiteDir string) ([]string, error) {
	var logs []string
	if _, err := os.Stat(suiteDir); os.IsNotExist(err) {
		return nil, nil
	}
	err := filepath.WalkDir(suiteDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path != suiteDir && entry.Name() == "downloads" && filepath.Dir(path) == suiteDir {
				return filepath.SkipDir
			}
			return nil
		}
		name := entry.Name()
		if entry.Type().IsRegular() && isLogFile(name) {
			logs = append(logs, path)
		}
		return nil
	})
	sort.Strings(logs)
	return logs, err
}

func scanLines(path string, each func(string)) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64<<10), 16<<20)
	for scanner.Scan() {
		each(scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
	return nil
}

func relativeAll(root string, paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		rel, err := filepath.Rel(root, path)
		if err != nil {
			rel = path
		}
		out = append(out, filepath.ToSlash(rel))
	}
	return out
}

// localTime is a time for a person reading the profile, in the local zone.
func localTime(value time.Time) string {
	if value.IsZero() {
		return "never"
	}
	return value.Local().Format("2006-01-02 15:04:05.000 MST")
}
