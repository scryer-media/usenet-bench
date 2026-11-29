// Package weaversource builds Weaver from a source tree into a container
// image, by the steps Weaver's own release workflow takes, and records where
// the image came from. The download-off runs that image through the same
// adapter, command and environment as a published release image; only the
// image reference differs.
package weaversource

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/scryer-media/usenet-bench/internal/benchmark"
)

// The build profiles: release is what Weaver ships; e2e is Weaver's own
// release-based profile with thin LTO and debug assertions.
const (
	ProfileRelease = "release"
	ProfileE2E     = "e2e"
)

const (
	// KindSource marks a provenance as a build from a source tree. A source
	// build is never a published release, whatever version its tree carries.
	KindSource = "source"
	// RustTarget and Platform are the one image the build makes: the
	// x86_64 portable musl binary in a linux/amd64 image.
	RustTarget = "x86_64-unknown-linux-musl"
	Platform   = "linux/amd64"
	// TagRepository is the local name every source image is tagged under.
	TagRepository = "weaver-source"
	// BuildLogName is the build log, appended to in the output directory.
	BuildLogName = "weaver-source-build.log"
	// Recipe names the Weaver build these steps follow.
	Recipe = "Weaver .github/workflows/deploy.yml: web-build, rust-package-linux-x86_64-portable and the image built from docker/weaver.Dockerfile, for linux/amd64 only"
)

// The labels the build puts on the image beside Weaver's own OCI labels, so
// an image can be matched to the tree it came from.
const (
	labelPrefix      = "media.scryer.usenet-bench.weaver-source."
	LabelKind        = labelPrefix + "kind"
	LabelCommit      = labelPrefix + "commit"
	LabelBranch      = labelPrefix + "branch"
	LabelDirty       = labelPrefix + "dirty"
	LabelFingerprint = labelPrefix + "dirty-fingerprint"
	LabelProfile     = labelPrefix + "profile"
	labelVersion     = "org.opencontainers.image.version"
	labelRevision    = "org.opencontainers.image.revision"
	labelCreated     = "org.opencontainers.image.created"
	labelTitle       = "org.opencontainers.image.title"
)

// cFlags are the musl C and C++ flags of the release workflow's x86_64
// portable job.
const cFlags = "-DNDEBUG -ffunction-sections -fdata-sections -fvisibility=hidden"

// Provenance is where a source-built Weaver image came from. run.json keeps
// it as weaver_source.
type Provenance struct {
	// Kind is always "source", and PublishedRelease always false: the image
	// was built here, not published.
	Kind             string `json:"kind"`
	PublishedRelease bool   `json:"published_release"`
	Checkout         string `json:"checkout"`
	Commit           string `json:"commit"`
	// Branch is the checked-out branch, empty on a detached HEAD.
	Branch string `json:"branch,omitempty"`
	// Dirty is a tree with changes to tracked files or untracked files.
	// DirtyPaths counts them, and DirtyFingerprint is the SHA-256 of the
	// status, the diff against the commit and each untracked file, so two
	// builds of one dirty tree can be told from two of different ones.
	Dirty            bool   `json:"dirty"`
	DirtyPaths       int    `json:"dirty_paths,omitempty"`
	DirtyFingerprint string `json:"dirty_fingerprint,omitempty"`
	Profile          string `json:"profile"`
	RustTarget       string `json:"rust_target"`
	Platform         string `json:"platform"`
	// Rustc and Node are the toolchains the build ran with; an image reused
	// from an earlier build keeps that build's, which are not recorded on it.
	Rustc string `json:"rustc,omitempty"`
	Node  string `json:"node,omitempty"`
	// WorkspaceVersion is the version in the tree's Cargo.toml, and Version
	// the label the image and every Weaver row carry: that version with the
	// commit as build metadata, so it never reads as the release.
	WorkspaceVersion string    `json:"workspace_version"`
	Version          string    `json:"version"`
	ImageTag         string    `json:"image_tag"`
	ImageID          string    `json:"image_id"`
	BuiltAt          time.Time `json:"built_at"`
	// Reused is an image an earlier build of the same tree made.
	Reused   bool   `json:"reused,omitempty"`
	Recipe   string `json:"recipe"`
	BuildLog string `json:"build_log,omitempty"`
}

// SameTree is true when two provenances name the same tree and profile: one
// commit, both clean or both dirty with the same changes. Their images may be
// two builds of it.
func (p Provenance) SameTree(other Provenance) bool {
	return p.Commit == other.Commit && p.Dirty == other.Dirty && p.DirtyFingerprint == other.DirtyFingerprint && p.Profile == other.Profile
}

// Describe is the tree in a few words, for messages and the report.
func (p Provenance) Describe() string {
	text := "commit " + short(p.Commit, 12)
	if p.Branch != "" {
		text += " on " + p.Branch
	}
	if p.Dirty {
		text += fmt.Sprintf(", dirty (%d paths, fingerprint %s)", p.DirtyPaths, short(p.DirtyFingerprint, 12))
	}
	return text + ", profile " + p.Profile
}

// buildMetadata is the semver build metadata a source version carries.
func (p Provenance) buildMetadata() string {
	parts := []string{KindSource, short(p.Commit, 12)}
	if p.Profile != ProfileRelease {
		parts = append(parts, p.Profile)
	}
	if p.Dirty {
		parts = append(parts, "dirty", short(p.DirtyFingerprint, 12))
	}
	return strings.Join(parts, ".")
}

// Label turns the version a source-built Weaver reports for itself into one
// that says it was built from source: "0.16.17" becomes
// "0.16.17+source.3db3c0507abc". An empty report takes the tree's version.
func (p Provenance) Label(reported string) string {
	base := strings.TrimSpace(reported)
	if base == "" {
		base = p.WorkspaceVersion
	}
	if strings.Contains(base, "+"+KindSource+".") {
		return base
	}
	if strings.Contains(base, "+") {
		return base + "." + p.buildMetadata()
	}
	return base + "+" + p.buildMetadata()
}

// Command is one step of the build.
type Command struct {
	Dir  string
	Env  []string
	Name string
	Args []string
	// Quiet keeps the step's output out of the build log (a diff or a
	// status read only for the fingerprint).
	Quiet bool
}

func (c Command) String() string {
	return strings.TrimSpace(c.Name + " " + strings.Join(c.Args, " "))
}

// Runner runs a step and returns what it wrote to standard output.
type Runner interface {
	Run(ctx context.Context, command Command) (string, error)
}

// Options is one source build.
type Options struct {
	// Checkout is the Weaver source tree, an absolute path.
	Checkout string
	// Commit, when set, is the commit the tree must be at.
	Commit string
	// AllowDirty builds a tree with uncommitted changes; the provenance says
	// so. Without it a dirty tree is refused.
	AllowDirty bool
	// Profile is release (the default) or e2e.
	Profile string
	// StageDir holds the image's build context; it is emptied first.
	StageDir string
	// BuildLog is recorded in the provenance: where the runner logs.
	BuildLog string
	Runner   Runner
	// GOOS and GOARCH are the build host; empty is this one.
	GOOS, GOARCH string
	Now          func() time.Time
	Log          func(format string, args ...any)
}

// tree is what the checkout holds at one moment.
type tree struct {
	commit      string
	branch      string
	dirtyPaths  []string
	fingerprint string
}

// Build makes the image for the tree in opts.Checkout, or finds the one an
// earlier build of the same tree made, and returns its provenance. It refuses
// a dirty tree unless AllowDirty, a tree not at opts.Commit, a host other
// than Linux x86_64, and a tree that changes while it builds.
func Build(ctx context.Context, opts Options) (Provenance, error) {
	if opts.Profile == "" {
		opts.Profile = ProfileRelease
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Log == nil {
		opts.Log = func(string, ...any) {}
	}
	if opts.GOOS == "" {
		opts.GOOS, opts.GOARCH = runtime.GOOS, runtime.GOARCH
	}
	if opts.Profile != ProfileRelease && opts.Profile != ProfileE2E {
		return Provenance{}, fmt.Errorf("Weaver source profile is %s or %s, not %q", ProfileRelease, ProfileE2E, opts.Profile)
	}
	if !filepath.IsAbs(opts.Checkout) {
		return Provenance{}, fmt.Errorf("the Weaver checkout %q must be an absolute path", opts.Checkout)
	}
	if strings.HasPrefix(opts.Commit, "-") {
		return Provenance{}, fmt.Errorf("the expected Weaver commit %q is not a revision", opts.Commit)
	}
	if opts.Runner == nil || opts.StageDir == "" {
		return Provenance{}, fmt.Errorf("a Weaver source build needs a runner and a staging directory")
	}
	if opts.GOOS != "linux" || opts.GOARCH != "amd64" {
		return Provenance{}, fmt.Errorf("Weaver's image build makes a %s binary with musl-gcc, mold and nasm on Linux x86_64; this host is %s/%s, so build where the docker-linux download-off runs", RustTarget, opts.GOOS, opts.GOARCH)
	}
	b := builder{opts: opts}
	before, err := b.inspect(ctx)
	if err != nil {
		return Provenance{}, err
	}
	if opts.Commit != "" {
		want, err := b.git(ctx, true, "rev-parse", "--verify", opts.Commit+"^{commit}")
		if err != nil {
			return Provenance{}, fmt.Errorf("resolve --weaver-source-commit %s in %s: %w", opts.Commit, opts.Checkout, err)
		}
		if want != before.commit {
			return Provenance{}, fmt.Errorf("%s is at %s, not %s (%s); check out that commit or drop the expected commit", opts.Checkout, short(before.commit, 12), opts.Commit, short(want, 12))
		}
	}
	if len(before.dirtyPaths) > 0 && !opts.AllowDirty {
		return Provenance{}, fmt.Errorf("%s has %d uncommitted or untracked paths (%s); commit them, or allow a dirty tree explicitly, which run.json then records", opts.Checkout, len(before.dirtyPaths), listSome(before.dirtyPaths, 5))
	}
	version, err := workspaceVersion(filepath.Join(opts.Checkout, "Cargo.toml"))
	if err != nil {
		return Provenance{}, err
	}
	p := Provenance{
		Kind:             KindSource,
		Checkout:         filepath.Base(opts.Checkout),
		Commit:           before.commit,
		Branch:           before.branch,
		Dirty:            len(before.dirtyPaths) > 0,
		DirtyPaths:       len(before.dirtyPaths),
		DirtyFingerprint: before.fingerprint,
		Profile:          opts.Profile,
		RustTarget:       RustTarget,
		Platform:         Platform,
		WorkspaceVersion: version,
		Recipe:           Recipe,
		BuildLog:         filepath.Base(opts.BuildLog),
	}
	p.Version = p.Label(version)
	p.ImageTag = TagRepository + ":" + short(p.Commit, 12) + "-" + p.Profile
	if p.Dirty {
		p.ImageTag += "-dirty-" + short(p.DirtyFingerprint, 12)
	}
	if id, built, ok := b.existing(ctx, p); ok {
		p.ImageID, p.BuiltAt, p.Reused = id, built, true
		opts.Log("Weaver from source: %s is already built as %s (%s); reusing it", p.Describe(), p.ImageTag, short(id, 19))
		return p, nil
	}
	opts.Log("Weaver from source: building %s as %s; the log is %s", p.Describe(), p.ImageTag, opts.BuildLog)
	if err := b.build(ctx, &p); err != nil {
		return Provenance{}, err
	}
	after, err := b.inspect(ctx)
	if err != nil {
		return Provenance{}, err
	}
	if after.commit != before.commit || after.fingerprint != before.fingerprint || len(after.dirtyPaths) != len(before.dirtyPaths) {
		return Provenance{}, fmt.Errorf("%s changed while Weaver was building (now %s, %d changed paths); the image is not recorded, so build again from a tree nothing else is writing to", opts.Checkout, short(after.commit, 12), len(after.dirtyPaths))
	}
	p.BuiltAt = opts.Now().UTC()
	labels := map[string]string{
		labelTitle:       "weaver",
		labelVersion:     p.Version,
		labelRevision:    p.Commit,
		labelCreated:     p.BuiltAt.Format(time.RFC3339),
		LabelKind:        KindSource,
		LabelCommit:      p.Commit,
		LabelBranch:      p.Branch,
		LabelDirty:       fmt.Sprint(p.Dirty),
		LabelFingerprint: p.DirtyFingerprint,
		LabelProfile:     p.Profile,
	}
	args := []string{"build", "--platform", Platform, "--file", filepath.Join(opts.Checkout, "docker", "weaver.Dockerfile"), "--tag", p.ImageTag}
	keys := make([]string, 0, len(labels))
	for key := range labels {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		args = append(args, "--label", key+"="+labels[key])
	}
	args = append(args, b.contextDir())
	if _, err := b.run(ctx, Command{Dir: opts.Checkout, Name: "docker", Args: args}); err != nil {
		return Provenance{}, err
	}
	id, err := b.run(ctx, Command{Dir: opts.Checkout, Name: "docker", Args: []string{"image", "inspect", "--format", "{{.Id}}", p.ImageTag}})
	if err != nil {
		return Provenance{}, err
	}
	if !imageID.MatchString(id) {
		return Provenance{}, fmt.Errorf("docker gave %q as the id of %s, not sha256:<64 hex>", id, p.ImageTag)
	}
	p.ImageID = id
	opts.Log("Weaver from source: built %s, image %s", p.ImageTag, short(id, 19))
	return p, nil
}

var imageID = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

type builder struct {
	opts Options
}

func (b builder) run(ctx context.Context, command Command) (string, error) {
	out, err := b.opts.Runner.Run(ctx, command)
	if err != nil {
		return "", fmt.Errorf("Weaver source build: %s: %w", command, err)
	}
	return strings.TrimSpace(out), nil
}

func (b builder) git(ctx context.Context, quiet bool, args ...string) (string, error) {
	return b.run(ctx, Command{Dir: b.opts.Checkout, Name: "git", Args: args, Quiet: quiet})
}

// inspect reads the tree's commit, branch and changes.
func (b builder) inspect(ctx context.Context) (tree, error) {
	var t tree
	var err error
	if t.commit, err = b.git(ctx, true, "rev-parse", "--verify", "HEAD^{commit}"); err != nil {
		return t, err
	}
	if len(t.commit) != 40 {
		return t, fmt.Errorf("%s: HEAD is %q, not a commit id", b.opts.Checkout, t.commit)
	}
	// A detached HEAD has no branch; symbolic-ref says so by failing.
	if branch, err := b.opts.Runner.Run(ctx, Command{Dir: b.opts.Checkout, Name: "git", Args: []string{"symbolic-ref", "--quiet", "--short", "HEAD"}, Quiet: true}); err == nil {
		t.branch = strings.TrimSpace(branch)
	}
	status, err := b.git(ctx, true, "status", "--porcelain=v1", "--untracked-files=all")
	if err != nil {
		return t, err
	}
	var untracked []string
	for _, line := range strings.Split(status, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		path := strings.TrimSpace(line[min(3, len(line)):])
		t.dirtyPaths = append(t.dirtyPaths, path)
		if strings.HasPrefix(line, "??") {
			untracked = append(untracked, path)
		}
	}
	if len(t.dirtyPaths) == 0 {
		return t, nil
	}
	diff, err := b.opts.Runner.Run(ctx, Command{Dir: b.opts.Checkout, Name: "git", Args: []string{"diff", "HEAD", "--binary"}, Quiet: true})
	if err != nil {
		return t, fmt.Errorf("Weaver source build: git diff HEAD --binary: %w", err)
	}
	hash := sha256.New()
	_, _ = io.WriteString(hash, status+"\x00"+diff)
	for _, path := range untracked {
		contents, err := os.ReadFile(filepath.Join(b.opts.Checkout, filepath.FromSlash(strings.Trim(path, `"`))))
		if err != nil {
			return t, fmt.Errorf("read untracked %s for the dirty fingerprint: %w", path, err)
		}
		_, _ = io.WriteString(hash, "\x00"+path+"\x00")
		_, _ = hash.Write(contents)
	}
	t.fingerprint = hex.EncodeToString(hash.Sum(nil))
	return t, nil
}

// existing is the image an earlier build of the same tree and profile left
// under the tag, when its labels say so.
func (b builder) existing(ctx context.Context, p Provenance) (string, time.Time, bool) {
	format := fmt.Sprintf(`{{.Id}}|{{index .Config.Labels %q}}|{{index .Config.Labels %q}}|{{index .Config.Labels %q}}|{{index .Config.Labels %q}}|{{index .Config.Labels %q}}`,
		LabelKind, LabelCommit, LabelProfile, LabelFingerprint, labelCreated)
	out, err := b.opts.Runner.Run(ctx, Command{Dir: b.opts.Checkout, Name: "docker", Args: []string{"image", "inspect", "--format", format, p.ImageTag}, Quiet: true})
	if err != nil {
		return "", time.Time{}, false
	}
	fields := strings.Split(strings.TrimSpace(out), "|")
	if len(fields) != 6 || !imageID.MatchString(fields[0]) || fields[1] != KindSource || fields[2] != p.Commit || fields[3] != p.Profile || fields[4] != p.DirtyFingerprint {
		return "", time.Time{}, false
	}
	built, _ := time.Parse(time.RFC3339, fields[5])
	return fields[0], built.UTC(), true
}

func (b builder) contextDir() string { return filepath.Join(b.opts.StageDir, "docker-ctx") }

// build runs the release workflow's steps for the x86_64 portable binary and
// stages the image's build context.
func (b builder) build(ctx context.Context, p *Provenance) error {
	checkout := b.opts.Checkout
	toolchain, err := pinnedToolchain(filepath.Join(checkout, "rust-toolchain.toml"))
	if err != nil {
		return err
	}
	if p.Rustc, err = b.run(ctx, Command{Dir: checkout, Name: "rustc", Args: []string{"--version"}}); err != nil {
		return err
	}
	if !strings.HasPrefix(p.Rustc, "rustc "+toolchain+" ") && p.Rustc != "rustc "+toolchain {
		return fmt.Errorf("the tree pins Rust %s and rustc here is %q; install that toolchain with rustup", toolchain, p.Rustc)
	}
	nodeMajor, err := workflowNodeMajor(filepath.Join(checkout, ".github", "workflows", "deploy.yml"))
	if err != nil {
		return err
	}
	if p.Node, err = b.run(ctx, Command{Dir: checkout, Name: "node", Args: []string{"--version"}}); err != nil {
		return err
	}
	if !strings.HasPrefix(p.Node, "v"+nodeMajor+".") {
		return fmt.Errorf("Weaver's release builds its web app with Node %s and node here is %s", nodeMajor, p.Node)
	}
	// web-build: the embedded web app.
	web := filepath.Join(checkout, "apps", "weaver-web")
	for _, args := range [][]string{{"ci"}, {"run", "build"}} {
		if _, err := b.run(ctx, Command{Dir: web, Name: "npm", Args: args}); err != nil {
			return err
		}
	}
	if _, err := os.Stat(filepath.Join(web, "dist", "index.html")); err != nil {
		return fmt.Errorf("the web build left no apps/weaver-web/dist/index.html: %w", err)
	}
	// rust-package-linux-x86_64-portable.
	targetDir := filepath.Join(checkout, "target")
	env := []string{
		"CARGO_TARGET_DIR=" + targetDir,
		"CARGO_INCREMENTAL=0",
		"WEAVER_ENABLE_DIAGNOSTICS=0",
		"AWS_LC_SYS_USE_SYSTEM=0",
		"AWS_LC_SYS_STATIC=1",
		"AWS_LC_SYS_SMALL=0",
		"AWS_LC_SYS_CMAKE_BUILDER=0",
		"CFLAGS_x86_64_unknown_linux_musl=" + cFlags,
		"CXXFLAGS_x86_64_unknown_linux_musl=" + cFlags,
	}
	rustflags, err := b.run(ctx, Command{Dir: checkout, Env: env, Name: "cargo", Args: []string{"run", "-p", "xtask", "--locked", "--", "print-rustflags", "--ci", "--target", RustTarget, "--lane", "portable"}})
	if err != nil {
		return err
	}
	if err := os.RemoveAll(b.opts.StageDir); err != nil {
		return err
	}
	if err := os.MkdirAll(b.opts.StageDir, 0o755); err != nil {
		return err
	}
	headers, err := b.run(ctx, Command{Dir: checkout, Name: "bash", Args: []string{filepath.Join(".github", "scripts", "prepare-musl-entropy.sh"), b.opts.StageDir}})
	if err != nil {
		return err
	}
	if lines := strings.Split(headers, "\n"); len(lines) > 0 {
		headers = strings.TrimSpace(lines[len(lines)-1])
	}
	env = append(env,
		"RUSTFLAGS="+rustflags,
		"CC_x86_64_unknown_linux_musl=musl-gcc",
		// jemalloc fixes its page size at compile time; the workflow pins 4 KiB.
		"JEMALLOC_SYS_WITH_LG_PAGE=12",
		"AWS_LC_SYS_CFLAGS="+cFlags+" -idirafter "+headers,
	)
	args := []string{"-run", "cargo", "build", "-p", "weaver"}
	if p.Profile == ProfileRelease {
		args = append(args, "--release")
	} else {
		args = append(args, "--profile", p.Profile)
	}
	args = append(args, "--locked", "--target", RustTarget)
	if _, err := b.run(ctx, Command{Dir: checkout, Env: env, Name: "mold", Args: args}); err != nil {
		return err
	}
	binary := filepath.Join(targetDir, RustTarget, p.Profile, "weaver")
	linkage, err := b.run(ctx, Command{Dir: checkout, Name: "readelf", Args: []string{"-d", binary}})
	if err != nil {
		return err
	}
	if strings.Contains(linkage, "(NEEDED)") {
		return fmt.Errorf("%s has dynamic native dependencies; Weaver's release refuses such a binary", binary)
	}
	// The image's build context, as docker/prepare-build-context.sh lays it
	// out for amd64. That script needs the arm64 binary too, so it is not run.
	contextDir := b.contextDir()
	if err := os.MkdirAll(filepath.Join(contextDir, "amd64"), 0o755); err != nil {
		return err
	}
	if err := copyFile(binary, filepath.Join(contextDir, "amd64", "weaver"), 0o755); err != nil {
		return err
	}
	return copyFile(filepath.Join(checkout, "docker", "entrypoint.sh"), filepath.Join(contextDir, "entrypoint.sh"), 0o644)
}

func copyFile(from, to string, mode os.FileMode) error {
	contents, err := os.ReadFile(from)
	if err != nil {
		return fmt.Errorf("stage %s: %w", filepath.Base(from), err)
	}
	if err := os.WriteFile(to, contents, mode); err != nil {
		return err
	}
	return os.Chmod(to, mode)
}

var (
	workspaceSection = regexp.MustCompile(`^\s*\[workspace\.package\]\s*$`)
	sectionHeader    = regexp.MustCompile(`^\s*\[`)
	versionLine      = regexp.MustCompile(`^\s*version\s*=\s*"([^"]+)"`)
	channelLine      = regexp.MustCompile(`^\s*channel\s*=\s*"([^"]+)"`)
	nodeVersionLine  = regexp.MustCompile(`^\s*NODE_VERSION:\s*"?([0-9]+)"?\s*$`)
)

// workspaceVersion is [workspace.package] version in the tree's Cargo.toml.
func workspaceVersion(path string) (string, error) {
	contents, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read the Weaver version: %w", err)
	}
	inSection := false
	for _, line := range strings.Split(string(contents), "\n") {
		if workspaceSection.MatchString(line) {
			inSection = true
			continue
		}
		if inSection && sectionHeader.MatchString(line) {
			break
		}
		if match := versionLine.FindStringSubmatch(line); inSection && match != nil {
			return match[1], nil
		}
	}
	return "", fmt.Errorf("%s has no [workspace.package] version", path)
}

// pinnedToolchain is the channel rust-toolchain.toml pins.
func pinnedToolchain(path string) (string, error) {
	contents, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read the pinned Rust toolchain: %w", err)
	}
	for _, line := range strings.Split(string(contents), "\n") {
		if match := channelLine.FindStringSubmatch(line); match != nil {
			return match[1], nil
		}
	}
	return "", fmt.Errorf("%s pins no channel", path)
}

// workflowNodeMajor is the Node version the release workflow builds the web
// app with.
func workflowNodeMajor(path string) (string, error) {
	contents, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read the release workflow's Node version: %w", err)
	}
	for _, line := range strings.Split(string(contents), "\n") {
		if match := nodeVersionLine.FindStringSubmatch(line); match != nil {
			return match[1], nil
		}
	}
	return "", fmt.Errorf("%s names no NODE_VERSION", path)
}

// PinCatalog returns the catalog with every Weaver adapter for target running
// image in place of its CLIENT_IMAGE. Nothing else in an adapter changes, so
// the image runs exactly as the published one would. The catalog passed in is
// not modified.
func PinCatalog(catalog benchmark.AdapterCatalog, target benchmark.ExecutionTarget, image string) (benchmark.AdapterCatalog, error) {
	pinned := catalog
	pinned.Adapters = make([]benchmark.Adapter, len(catalog.Adapters))
	found := false
	for index, adapter := range catalog.Adapters {
		if adapter.Client == benchmark.Weaver && adapter.Target == target {
			environment := make(map[string]string, len(adapter.Environment)+1)
			for key, value := range adapter.Environment {
				environment[key] = value
			}
			environment["CLIENT_IMAGE"] = image
			adapter.Environment = environment
			adapter.Command = slices.Clone(adapter.Command)
			found = true
		}
		pinned.Adapters[index] = adapter
	}
	if !found {
		return benchmark.AdapterCatalog{}, fmt.Errorf("the adapter catalog has no Weaver adapter for %s to run the source-built image", target)
	}
	return pinned, nil
}

// ExecRunner runs each step on this host and writes the step and its output
// to Log.
type ExecRunner struct {
	Log io.Writer
}

func (r ExecRunner) Run(ctx context.Context, command Command) (string, error) {
	log := r.Log
	if log == nil {
		log = io.Discard
	}
	process := exec.CommandContext(ctx, command.Name, command.Args...)
	process.Dir = command.Dir
	process.Env = mergeEnv(os.Environ(), command.Env)
	var stdout bytes.Buffer
	if command.Quiet {
		process.Stdout = &stdout
		process.Stderr = io.Discard
	} else {
		fmt.Fprintf(log, "%s $ %s\n", time.Now().Format(time.RFC3339), command)
		for _, entry := range command.Env {
			fmt.Fprintf(log, "    env %s\n", entry)
		}
		process.Stdout = io.MultiWriter(&stdout, log)
		process.Stderr = log
	}
	if err := process.Run(); err != nil {
		return stdout.String(), fmt.Errorf("%w (the build log has its output)", err)
	}
	return stdout.String(), nil
}

// mergeEnv sets each of overrides in base, replacing a variable base has.
func mergeEnv(base, overrides []string) []string {
	set := map[string]bool{}
	for _, entry := range overrides {
		name, _, _ := strings.Cut(entry, "=")
		set[name] = true
	}
	merged := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		name, _, _ := strings.Cut(entry, "=")
		if !set[name] {
			merged = append(merged, entry)
		}
	}
	return append(merged, overrides...)
}

func short(value string, n int) string {
	if len(value) <= n {
		return value
	}
	return value[:n]
}

func listSome(paths []string, n int) string {
	if len(paths) <= n {
		return strings.Join(paths, ", ")
	}
	return strings.Join(paths[:n], ", ") + fmt.Sprintf(" and %d more", len(paths)-n)
}
