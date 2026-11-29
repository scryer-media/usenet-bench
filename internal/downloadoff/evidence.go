package downloadoff

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/scryer-media/usenet-bench/internal/benchmark"
	"github.com/scryer-media/usenet-bench/internal/clientadapter"
)

// The evidence each client's job leaves in pending/<id>/<client>/ beside its
// job report and log lines, written before the job's files are deleted. Every
// file holds names, sizes, counts and log text: never downloaded content.
const (
	// DeliveredFilesName lists every delivered file: path, size, kind and
	// the sha256 taken in the one read the output hashing already makes.
	DeliveredFilesName = "delivered-files.json"
	// IncompleteFilesName lists what was left in the client's intermediate
	// folder for the job when it ended: path and size.
	IncompleteFilesName = "incomplete-files.json"
	// LiveSampleName is the client's own per-file picture of the job at the
	// last poll it was still queued (SABnzbd only; Weaver keeps its picture
	// after the job ends and its report holds it).
	LiveSampleName = "live-queue-sample.json"
	// LogSliceName is the client's log from the first line naming the job to
	// the last, with every line in between.
	LogSliceName = "client-log-slice.txt"
	// PostProcessName is the client's verify, repair and unpack record: the
	// stage log or job events, and any par2, unrar or 7-Zip output the log
	// holds.
	PostProcessName = "post-processing.txt"
	// CaptureErrorsName names each capture step that failed. The job's
	// outcome is recorded either way.
	CaptureErrorsName = "capture-errors.txt"
)

// Bounds on what the capture keeps per job.
const (
	// maxListedFiles bounds the incomplete folder listing.
	maxListedFiles = 20000
	// sliceHeadBytes and sliceTailBytes bound one log file set's span: its
	// first lines from the job's start, and the lines up to the last naming
	// line; the middle is left out with a count. sliceNamedBytes bounds the
	// lines naming the job.
	sliceHeadBytes  = 256 << 10
	sliceTailBytes  = 1792 << 10
	sliceNamedBytes = 512 << 10
	// sliceAfterLines and sliceAfterBytes bound the lines kept after the
	// last line naming the job: post-processing output that does not name it.
	sliceAfterLines = 200
	sliceAfterBytes = 64 << 10
	// maxSliceFileBytes bounds one job's whole slice file.
	maxSliceFileBytes = 8 << 20
	// maxPostProcessBytes bounds post-processing.txt.
	maxPostProcessBytes = 2 << 20
	// liveSampleTimeout bounds one live sample request.
	liveSampleTimeout = 5 * time.Second
)

// evidenceReadme describes the evidence files in a profile's README.
const evidenceReadme = "nzb-facts.json: the NZB's files with subjects, sizes, article counts, articles the subjects promise and the NZB lacks, and which files are recovery (PAR2, PAR3, .rev).\n" +
	"<client>/" + DeliveredFilesName + ": every delivered file's path, size, kind and sha256.\n" +
	"<client>/" + IncompleteFilesName + ": what the job left in the client's intermediate folder, path and size, listed before the job was removed.\n" +
	"<client>/" + LiveSampleName + ": SABnzbd only, its queue entry and per-file bytes left at the last poll before the job left its queue.\n" +
	"<client>/" + LogSliceName + ": the client's log from the first line naming the job to the last.\n" +
	"<client>/" + PostProcessName + ": the verify, repair and unpack record: SABnzbd's stage log and post-processing log lines, or Weaver's job events.\n" +
	"<client>/" + CaptureErrorsName + ": present only when a capture step failed.\n" +
	"No downloaded content is kept; the provider's password, host and account name are scrubbed.\n"

// EvidenceSummary is what an outcome row says about the evidence its job
// left. A row written before the evidence existed has none.
type EvidenceSummary struct {
	// IncompleteFiles and IncompleteBytes are what was left in the client's
	// intermediate folder for the job when it ended.
	IncompleteFiles     int   `json:"incomplete_files"`
	IncompleteBytes     int64 `json:"incomplete_bytes"`
	IncompleteTruncated bool  `json:"incomplete_truncated,omitempty"`
	// LiveSamples is how many queued samples were taken; LiveSampledAt the
	// time of the last one, which live-queue-sample.json holds.
	LiveSamples   int        `json:"live_samples,omitempty"`
	LiveSampledAt *time.Time `json:"live_sampled_at,omitempty"`
	// Errors names each capture step that failed; the outcome is kept.
	Errors []string `json:"errors,omitempty"`
}

// scrubber takes the provider's password, host and account name out of every
// evidence file. The host and account name are replaced as whole words only.
type scrubber struct {
	password string
	words    []*regexp.Regexp
}

// minimumScrubbedWord keeps a very short host or account name from rewriting
// ordinary words.
const minimumScrubbedWord = 3

func newScrubber(provider benchmark.ProviderEnv) scrubber {
	s := scrubber{password: provider.Password}
	for _, word := range []string{provider.Host, provider.Username} {
		if len(word) >= minimumScrubbedWord {
			s.words = append(s.words, regexp.MustCompile(`\b`+regexp.QuoteMeta(word)+`\b`))
		}
	}
	return s
}

const scrubbedWord = "<provider-redacted>"

func (s scrubber) apply(contents []byte) []byte {
	contents = benchmark.RedactSecret(contents, s.password)
	for _, word := range s.words {
		contents = word.ReplaceAll(contents, []byte(scrubbedWord))
	}
	return contents
}

// evidenceWriter writes one client's evidence files for one job and gathers
// the steps that failed. It never fails the job.
type evidenceWriter struct {
	dir     string
	scrub   scrubber
	summary EvidenceSummary
}

func (w *evidenceWriter) fail(step string, err error) {
	w.summary.Errors = append(w.summary.Errors, step+": "+err.Error())
}

func (w *evidenceWriter) write(name string, contents []byte) {
	if err := os.MkdirAll(w.dir, 0o755); err != nil {
		w.fail(name, err)
		return
	}
	if err := os.WriteFile(filepath.Join(w.dir, name), w.scrub.apply(contents), 0o644); err != nil {
		w.fail(name, err)
	}
}

func (w *evidenceWriter) writeJSON(name string, value any) {
	encoded, err := marshalIndent(value)
	if err != nil {
		w.fail(name, err)
		return
	}
	w.write(name, encoded)
}

// finishErrors writes capture-errors.txt when any step failed.
func (w *evidenceWriter) finishErrors() {
	if len(w.summary.Errors) == 0 {
		return
	}
	_ = os.MkdirAll(w.dir, 0o755)
	_ = os.WriteFile(filepath.Join(w.dir, CaptureErrorsName), w.scrub.apply([]byte(strings.Join(w.summary.Errors, "\n")+"\n")), 0o644)
}

// deliveredFiles is delivered-files.json.
type deliveredFiles struct {
	OutputFolder string       `json:"output_folder,omitempty"`
	Files        []OutputFile `json:"files"`
	Note         string       `json:"note"`
}

const deliveredNote = "path is relative to the job's output folder; sha256 is taken in the single read the output hashing makes, so no file is read twice; kind follows the download-off's usable-file rule"

// ListedFile is one file in a folder listing: name and size only.
type ListedFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// IncompleteListing is incomplete-files.json.
type IncompleteListing struct {
	// Folders are the intermediate folders found for the job, relative to the
	// client's intermediate directory.
	Folders   []string     `json:"folders"`
	Files     []ListedFile `json:"files"`
	Bytes     int64        `json:"bytes"`
	Truncated bool         `json:"truncated,omitempty"`
	// TakenAt is when the listing was made: before the client was asked to
	// remove the job.
	TakenAt time.Time `json:"taken_at"`
	Note    string    `json:"note,omitempty"`
	Error   string    `json:"error,omitempty"`
}

// listIncomplete lists the job's folders in the client's intermediate
// directory: the one the client reported, and every folder whose name is the
// submission name or begins with it (Weaver adds a suffix on a name clash).
// Links are listed, never followed.
func listIncomplete(client QueueClient, stem, reported string, now time.Time) IncompleteListing {
	listing := IncompleteListing{TakenAt: now.UTC(), Files: []ListedFile{}, Folders: []string{}}
	root := client.IncompleteDir()
	if root == "" {
		listing.Note = "the client has no intermediate directory"
		return listing
	}
	folders := map[string]bool{}
	if reported != "" {
		if host, ok := client.HostPath(reported); ok && strictlyWithin(root, host) {
			if rel, err := filepath.Rel(root, host); err == nil {
				folders[strings.Split(filepath.ToSlash(rel), "/")[0]] = true
			}
		}
	}
	entries, err := os.ReadDir(root)
	if err != nil && !os.IsNotExist(err) {
		listing.Error = err.Error()
	}
	for _, entry := range entries {
		if entry.IsDir() && (entry.Name() == stem || strings.HasPrefix(entry.Name(), stem)) {
			folders[entry.Name()] = true
		}
	}
	for _, name := range sortedKeys(folders) {
		dir := filepath.Join(root, name)
		if _, err := os.Lstat(dir); err != nil {
			continue
		}
		listing.Folders = append(listing.Folders, name)
		walkErr := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if entry.IsDir() {
				return nil
			}
			if len(listing.Files) >= maxListedFiles {
				listing.Truncated = true
				return filepath.SkipAll
			}
			rel, _ := filepath.Rel(root, path)
			file := ListedFile{Path: filepath.ToSlash(rel), Size: -1}
			if entry.Type().IsRegular() {
				if info, err := entry.Info(); err == nil {
					file.Size = info.Size()
					listing.Bytes += file.Size
				}
			}
			listing.Files = append(listing.Files, file)
			return nil
		})
		if walkErr != nil && listing.Error == "" {
			listing.Error = walkErr.Error()
		}
	}
	if len(listing.Folders) == 0 {
		listing.Note = "no intermediate folder for the job was left"
	}
	if listing.Truncated {
		listing.Note = fmt.Sprintf("listing cut at %d files", maxListedFiles)
	}
	return listing
}

// reportedIncompletePath is the intermediate folder the client's report
// names: SABnzbd's history path, which for a failed job is its folder under
// the incomplete directory.
func reportedIncompletePath(detail clientadapter.JobDetail) string {
	raw, ok := detail.Parts["history"]
	if !ok {
		return ""
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return ""
	}
	return jsonString(fields["path"])
}

// liveSampleSource is a client that answers a live sample.
type liveSampleSource interface {
	LiveSampleSupported() bool
	LiveSample(ctx context.Context, jobID string) clientadapter.LiveJobSample
}

// liveSamples takes a live sample of each started job once per poll, apart
// from the poll loop so the loop's timing never waits on it, and keeps the
// last sample taken while the job was still in the queue.
type liveSamples struct {
	source liveSampleSource
	offers chan []string
	done   chan struct{}

	mu       sync.Mutex
	cond     *sync.Cond
	busy     string
	last     map[string]clientadapter.LiveJobSample
	count    map[string]int
	lastErr  map[string]string
	finished bool
	// sampled is a test hook, called after each sample.
	sampled func(id string)
}

// startLiveSamples starts the sampler, or returns nil for a client without
// live samples or when the run turned them off.
func startLiveSamples(ctx context.Context, client QueueClient, enabled bool, sampled func(string)) *liveSamples {
	source, ok := client.(liveSampleSource)
	if !enabled || !ok || !source.LiveSampleSupported() {
		return nil
	}
	s := &liveSamples{source: source, offers: make(chan []string, 1), done: make(chan struct{}),
		last: map[string]clientadapter.LiveJobSample{}, count: map[string]int{}, lastErr: map[string]string{}, sampled: sampled}
	s.cond = sync.NewCond(&s.mu)
	go s.run(ctx)
	return s
}

func (s *liveSamples) run(ctx context.Context) {
	defer close(s.done)
	for ids := range s.offers {
		for _, id := range ids {
			s.mu.Lock()
			s.busy = id
			s.mu.Unlock()
			sampleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), liveSampleTimeout)
			sample := s.source.LiveSample(sampleCtx, id)
			cancel()
			s.mu.Lock()
			s.busy = ""
			if sample.InQueue {
				s.last[id] = sample
				s.count[id]++
			}
			if len(sample.Errors) > 0 {
				var parts []string
				for _, key := range sortedKeys(sample.Errors) {
					parts = append(parts, key+": "+sample.Errors[key])
				}
				s.lastErr[id] = strings.Join(parts, "; ")
			}
			s.cond.Broadcast()
			s.mu.Unlock()
			if s.sampled != nil {
				s.sampled(id)
			}
		}
	}
}

// offer hands the sampler the jobs to sample next, replacing an offer it has
// not taken yet. It never blocks.
func (s *liveSamples) offer(ids []string) {
	if s == nil || len(ids) == 0 {
		return
	}
	s.mu.Lock()
	finished := s.finished
	s.mu.Unlock()
	if finished {
		return
	}
	select {
	case <-s.offers:
	default:
	}
	select {
	case s.offers <- ids:
	default:
	}
}

// take returns the job's last queued sample, waiting out a sample of that job
// in flight (bounded by liveSampleTimeout).
func (s *liveSamples) take(id string) (clientadapter.LiveJobSample, int, string, bool) {
	if s == nil {
		return clientadapter.LiveJobSample{}, 0, "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.busy == id {
		s.cond.Wait()
	}
	sample, ok := s.last[id]
	return sample, s.count[id], s.lastErr[id], ok
}

// stop ends the sampler and waits for its sample in flight.
func (s *liveSamples) stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		return
	}
	s.finished = true
	s.mu.Unlock()
	close(s.offers)
	<-s.done
}

// liveSampleFile is live-queue-sample.json.
type liveSampleFile struct {
	Samples int                         `json:"samples"`
	Sample  clientadapter.LiveJobSample `json:"last_queued_sample"`
	// Files is the sample's file list read out: each file's bytes and the
	// bytes the client had not received. SABnzbd lowers a file's bytes left
	// only for an article it got (nzb/file.py remove_article), so a finished
	// file with bytes left is that many bytes of articles it never got.
	Files []liveFile `json:"files,omitempty"`
	// MissingBytes is the queue slot's mbmissing in bytes: SABnzbd's count of
	// bytes of non-recovery articles it could not get (nzb/object.py
	// bytes_missing).
	MissingBytes *int64 `json:"missing_bytes,omitempty"`
	Note         string `json:"note"`
}

type liveFile struct {
	Name      string `json:"name"`
	Status    string `json:"status"`
	Set       string `json:"set,omitempty"`
	Bytes     int64  `json:"bytes"`
	BytesLeft int64  `json:"bytes_left"`
}

const liveSampleNote = "taken at most one poll before the job left the queue; SABnzbd answers get_files and the queue slot only for a job in its queue (api.py build_file_list, build_queue)"

func readLiveSample(sample clientadapter.LiveJobSample, samples int) liveSampleFile {
	file := liveSampleFile{Samples: samples, Sample: sample, Note: liveSampleNote}
	var files []map[string]any
	if json.Unmarshal(sample.Parts["files"], &files) == nil {
		for _, entry := range files {
			bytes := megabytesField(entry, "bytes", 1)
			total := megabytesField(entry, "mb", 1<<20)
			if bytes < 0 {
				bytes = total
			}
			file.Files = append(file.Files, liveFile{
				Name: fmt.Sprint(entry["filename"]), Status: fmt.Sprint(entry["status"]), Set: stringOrEmpty(entry["set"]),
				Bytes: bytes, BytesLeft: megabytesField(entry, "mbleft", 1<<20),
			})
		}
	}
	var slot map[string]any
	if json.Unmarshal(sample.Parts["queue_slot"], &slot) == nil {
		if missing := megabytesField(slot, "mbmissing", 1<<20); missing >= 0 {
			file.MissingBytes = &missing
		}
	}
	return file
}

// megabytesField reads one of SABnzbd's "%.2f" fields as bytes.
func megabytesField(fields map[string]any, name string, unit float64) int64 {
	raw, ok := fields[name]
	if !ok {
		return -1
	}
	value, err := strconv.ParseFloat(strings.TrimSpace(fmt.Sprint(raw)), 64)
	if err != nil {
		return -1
	}
	return int64(value*unit + 0.5)
}

func stringOrEmpty(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	return ""
}

// logSet is one log file and its rotated copies, oldest first.
type logSet struct {
	name  string
	paths []string
}

var rotatedSuffix = regexp.MustCompile(`^(.*\.log)\.(\d+)$`)

// logSets groups a phase's logs by file, each with its rotated copies before
// it: SABnzbd rotates sabnzbd.log into sabnzbd.log.1 (newest) and up.
func logSets(paths []string) []logSet {
	type member struct {
		path string
		n    int
	}
	groups := map[string][]member{}
	for _, path := range paths {
		dir, name := filepath.Split(path)
		key, n := path, 0
		if match := rotatedSuffix.FindStringSubmatch(name); match != nil {
			key = filepath.Join(dir, match[1])
			n, _ = strconv.Atoi(match[2])
		}
		groups[key] = append(groups[key], member{path, n})
	}
	var sets []logSet
	for _, key := range sortedKeys(groups) {
		members := groups[key]
		sort.Slice(members, func(i, j int) bool { return members[i].n > members[j].n })
		set := logSet{name: key}
		for _, m := range members {
			set.paths = append(set.paths, m.path)
		}
		sets = append(sets, set)
	}
	return sets
}

// logSlice is one log set's slice: every line naming the job, and the span
// of the log around the job's own run.
type logSlice struct {
	named     []string
	namedLeft int
	head      []string
	tail      []string
	left      int
	found     bool
	// fromTime is true when the span began at the job's start by the log's
	// own timestamps, false when it began at the first line naming the job.
	fromTime bool
}

// lineTime reads a log line's leading timestamp: RFC 3339 (Weaver's
// tracing lines) or SABnzbd's "2006-01-02 15:04:05,000" in loc (SABnzbd.py
// logformat; the container lane runs it under TZ=UTC).
func lineTime(line string, loc *time.Location) (time.Time, bool) {
	if len(line) < 19 || line[4] != '-' || line[7] != '-' {
		return time.Time{}, false
	}
	if line[10] == 'T' {
		token := line
		if end := strings.IndexAny(line, " \t"); end > 0 {
			token = line[:end]
		}
		at, err := time.Parse(time.RFC3339Nano, token)
		return at, err == nil
	}
	if line[10] == ' ' {
		at, err := time.ParseInLocation("2006-01-02 15:04:05", line[:19], loc)
		return at, err == nil
	}
	return time.Time{}, false
}

// sliceLog reads one log set, oldest file first. The span starts at the
// first line stamped at or after from (the job's start less a margin), or,
// in a log without timestamps or with no start known, at the first line
// naming the job; it ends at the last line naming the job, with up to
// sliceAfterLines after it. The span keeps its first sliceHeadBytes and last
// sliceTailBytes; the lines naming the job are kept apart, up to
// sliceNamedBytes, since a queue names every job once at its submission.
func sliceLog(set logSet, names []string, from time.Time, loc *time.Location) (slice logSlice, err error) {
	matches := func(line string) bool {
		for _, name := range names {
			if name != "" && strings.Contains(line, name) {
				return true
			}
		}
		return false
	}
	headBytes, namedBytes := 0, 0
	var pending []string
	ringBytes, pendingBytes := 0, 0
	inSpan, stamped := false, false
	push := func(line string) {
		if headBytes+len(line)+1 <= sliceHeadBytes && len(slice.tail) == 0 && slice.left == 0 {
			slice.head = append(slice.head, line)
			headBytes += len(line) + 1
			return
		}
		slice.tail = append(slice.tail, line)
		ringBytes += len(line) + 1
		for ringBytes > sliceTailBytes && len(slice.tail) > 0 {
			ringBytes -= len(slice.tail[0]) + 1
			slice.tail = slice.tail[1:]
			slice.left++
		}
	}
	for _, path := range set.paths {
		scanErr := scanLines(path, func(line string) {
			named := matches(line)
			if at, ok := lineTime(line, loc); ok {
				stamped = true
				if !inSpan && !from.IsZero() && !at.Before(from) {
					inSpan, slice.fromTime = true, true
				}
			}
			if named {
				slice.found = true
				if namedBytes+len(line)+1 <= sliceNamedBytes {
					slice.named = append(slice.named, line)
					namedBytes += len(line) + 1
				} else {
					slice.namedLeft++
				}
				if !inSpan && (from.IsZero() || !stamped) {
					inSpan = true
				}
			}
			if !inSpan {
				return
			}
			if named {
				for _, p := range pending {
					push(p)
				}
				pending, pendingBytes = pending[:0], 0
				push(line)
				return
			}
			pending = append(pending, line)
			pendingBytes += len(line) + 1
			for pendingBytes > sliceTailBytes && len(pending) > 0 {
				pendingBytes -= len(pending[0]) + 1
				pending = pending[1:]
				slice.left++
			}
		})
		if scanErr != nil && err == nil {
			err = scanErr
		}
	}
	// Lines after the last naming line: post-processing output that does
	// not name the job, bounded.
	after, afterBytes := 0, 0
	for _, line := range pending {
		if after >= sliceAfterLines || afterBytes+len(line)+1 > sliceAfterBytes {
			break
		}
		push(line)
		after++
		afterBytes += len(line) + 1
	}
	return slice, err
}

// sliceStart is where a job's span starts: two polls and five seconds before
// the harness first saw the job move, since the client began it up to a poll
// earlier.
func sliceStart(startedAt time.Time, poll time.Duration) time.Time {
	if startedAt.IsZero() {
		return time.Time{}
	}
	return startedAt.Add(-2*poll - 5*time.Second)
}

// writeLogSlice writes client-log-slice.txt: for each log the client and its
// adapter left, every line naming the job (by job id or submission name) and
// the span from the job's start to the last line naming it. It is taken as
// the job finishes, before the client's rotation can drop the job's lines.
func writeLogSlice(w *evidenceWriter, suiteDir, client, entryID, jobID string, from time.Time, loc *time.Location) string {
	logs, err := phaseLogs(suiteDir)
	if err != nil {
		w.fail(LogSliceName, err)
	}
	names := []string{entryID}
	if len(jobID) >= 4 {
		names = append(names, jobID)
	}
	var text strings.Builder
	fmt.Fprintf(&text, "%s log slice for entry %s, job %s.\n", client, entryID, jobID)
	fmt.Fprintf(&text, "Per log: every line naming the job (first %d KiB), then the span from the job's start (%s, by the log's own timestamps; else from the first line naming the job) to the last line naming it and up to %d lines after it, keeping its first %d KiB and last %d KiB. The whole log is in the phase profile.\n\n",
		sliceNamedBytes>>10, localTime(from), sliceAfterLines, sliceHeadBytes>>10, sliceTailBytes>>10)
	var sliced strings.Builder
	for _, set := range logSets(logs) {
		slice, sliceErr := sliceLog(set, names, from, loc)
		if sliceErr != nil {
			w.fail(LogSliceName, sliceErr)
		}
		source, _ := filepath.Rel(suiteDir, set.name)
		if !slice.found {
			fmt.Fprintf(&text, "== %s: no line names the job\n", filepath.ToSlash(source))
			continue
		}
		var section strings.Builder
		fmt.Fprintf(&section, "== %s (%d files): lines naming the job\n", filepath.ToSlash(source), len(set.paths))
		for _, line := range slice.named {
			section.WriteString(line)
			section.WriteByte('\n')
		}
		if slice.namedLeft > 0 {
			fmt.Fprintf(&section, "[... %d more lines naming the job left out ...]\n", slice.namedLeft)
		}
		begin := "the first line naming the job"
		if slice.fromTime {
			begin = "the job's start"
		}
		fmt.Fprintf(&section, "== %s: span from %s\n", filepath.ToSlash(source), begin)
		var span strings.Builder
		for _, line := range slice.head {
			span.WriteString(line)
			span.WriteByte('\n')
		}
		if slice.left > 0 {
			fmt.Fprintf(&span, "[... %d lines left out ...]\n", slice.left)
		}
		for _, line := range slice.tail {
			span.WriteString(line)
			span.WriteByte('\n')
		}
		section.WriteString(span.String())
		if text.Len()+section.Len() > maxSliceFileBytes {
			fmt.Fprintf(&text, "[slice of %s left out: the file is capped at %d MiB]\n", filepath.ToSlash(source), maxSliceFileBytes>>20)
			continue
		}
		text.WriteString(section.String())
		text.WriteByte('\n')
		sliced.WriteString(span.String())
	}
	if len(logs) == 0 {
		text.WriteString("the client left no log in its phase directory\n")
	}
	w.write(LogSliceName, []byte(text.String()))
	return sliced.String()
}

var (
	// sabLogLine is the start of a SABnzbd log line (SABnzbd.py logformat
	// "%(asctime)s::%(levelname)s::[%(module)s:%(lineno)d] %(message)s").
	sabLogLine = regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2},\d{3}::[A-Z]+::\[([a-z_]+):\d+\]`)
	// sabPostModules log verification, repair and unpacking; newsunpack
	// logs par2cmdline's, unrar's and 7-Zip's own output at debug level.
	sabPostModules = map[string]bool{"newsunpack": true, "postproc": true, "par2file": true, "directunpacker": true, "assembler": true}
)

// writePostProcess writes post-processing.txt: SABnzbd's whole stage log and
// every line its post-processing modules logged in the job's slice, their
// continuation lines (a tool's output) included; or Weaver's job events.
func writePostProcess(w *evidenceWriter, client string, detail clientadapter.JobDetail, slice string) {
	var text strings.Builder
	switch client {
	case ClientSAB:
		text.WriteString("SABnzbd stage log (history stage_log, every stage and every line):\n")
		if raw, ok := detail.Parts["history"]; ok {
			var fields map[string]json.RawMessage
			var stages []struct {
				Name    string   `json:"name"`
				Actions []string `json:"actions"`
			}
			if json.Unmarshal(raw, &fields) == nil && json.Unmarshal(fields["stage_log"], &stages) == nil {
				for _, stage := range stages {
					fmt.Fprintf(&text, "[%s]\n", stage.Name)
					for _, action := range stage.Actions {
						for _, part := range strings.Split(action, "<br/>") {
							fmt.Fprintf(&text, "  %s\n", part)
						}
					}
				}
				if script := jsonString(fields["script_log"]); script != "" {
					fmt.Fprintf(&text, "[script_log]\n%s\n", script)
				}
				if line := jsonString(fields["script_line"]); line != "" {
					fmt.Fprintf(&text, "[script_line]\n  %s\n", line)
				}
			}
		} else {
			text.WriteString("  SABnzbd's history gave no row for the job\n")
		}
		text.WriteString("\nSABnzbd post-processing log lines in the job's slice (newsunpack, postproc, par2file, directunpacker, assembler), with their continuation lines:\n")
		kept, inBlock := 0, false
		for _, line := range strings.Split(slice, "\n") {
			if match := sabLogLine.FindStringSubmatch(line); match != nil {
				inBlock = sabPostModules[match[1]]
			} else if line == "" || strings.HasPrefix(line, "[... ") {
				inBlock = false
			}
			if !inBlock {
				continue
			}
			if text.Len()+len(line)+1 > maxPostProcessBytes {
				fmt.Fprintf(&text, "[cut at %d MiB]\n", maxPostProcessBytes>>20)
				break
			}
			text.WriteString(line)
			text.WriteByte('\n')
			kept++
		}
		if kept == 0 {
			text.WriteString("  none; SABnzbd writes par2cmdline's and unrar's own output only at its debug log level (newsunpack.py \"par2cmdline output was\", \"UNRAR output\"), which --sab-log-level debug turns on\n")
		}
	default:
		text.WriteString("Weaver job events (kind, file, message), oldest first:\n")
		var events []struct {
			Kind    string  `json:"kind"`
			Message string  `json:"message"`
			FileID  *string `json:"fileId"`
		}
		if json.Unmarshal(detail.Parts["job_events"], &events) == nil {
			for _, event := range events {
				file := ""
				if event.FileID != nil {
					file = " [" + *event.FileID + "]"
				}
				line := event.Kind + file + ": " + event.Message
				if text.Len()+len(line)+1 > maxPostProcessBytes {
					fmt.Fprintf(&text, "[cut at %d MiB]\n", maxPostProcessBytes>>20)
					break
				}
				text.WriteString(line)
				text.WriteByte('\n')
			}
		} else {
			text.WriteString("  the report holds no job events\n")
		}
		text.WriteString("\nThe archive tree, recovery outcome per set and article counts are in client-job-detail.json, part job_detail_snapshot.\n")
	}
	w.write(PostProcessName, []byte(text.String()))
}

// captureBeforeRemove lists what the job left in the intermediate folder
// (unless the poller listed it before removing the job) and writes the last
// live sample taken while the job was queued.
func (p *phaseRun) captureBeforeRemove(w *evidenceWriter, item finishedJob, detail clientadapter.JobDetail) {
	job := item.job
	listing := item.incomplete
	if listing == nil {
		taken := listIncomplete(p.client, job.entry.ID, reportedIncompletePath(detail), p.cfg.Clock.Now())
		listing = &taken
	}
	if listing.Error != "" {
		w.fail(IncompleteFilesName, errors.New(listing.Error))
	}
	w.writeJSON(IncompleteFilesName, listing)
	w.summary.IncompleteFiles = len(listing.Files)
	w.summary.IncompleteBytes = listing.Bytes
	w.summary.IncompleteTruncated = listing.Truncated
	if p.samples == nil || job.jobID == "" {
		return
	}
	sample, count, lastErr, ok := p.samples.take(job.jobID)
	if lastErr != "" {
		w.fail(LiveSampleName, errors.New("last sample: "+lastErr))
	}
	if !ok {
		w.writeJSON(LiveSampleName, liveSampleFile{Note: "no sample was taken while the job was in the queue: it left the queue before a poll sampled it"})
		return
	}
	w.writeJSON(LiveSampleName, readLiveSample(sample, count))
	w.summary.LiveSamples = count
	at := sample.SampledAt
	w.summary.LiveSampledAt = &at
}

// maxSampledPerPoll bounds the jobs sampled per poll. SABnzbd downloads one
// job at a time, so the started jobs in its queue are few.
const maxSampledPerPoll = 4

// sampleIDs is the started, unfinished jobs to sample after a poll.
func sampleIDs(pending []*phaseJob) []string {
	var ids []string
	for _, job := range pending {
		if job.terminal || job.jobID == "" || job.startedAt.IsZero() {
			continue
		}
		ids = append(ids, job.jobID)
		if len(ids) == maxSampledPerPoll {
			break
		}
	}
	return ids
}

// relativeOutput is the job's output folder relative to the client's
// completion directory.
func relativeOutput(root, dir string) string {
	if dir == "" {
		return ""
	}
	if rel, err := filepath.Rel(root, dir); err == nil {
		return filepath.ToSlash(rel)
	}
	return filepath.Base(dir)
}

func nonNil(files []OutputFile) []OutputFile {
	if files == nil {
		return []OutputFile{}
	}
	return files
}
