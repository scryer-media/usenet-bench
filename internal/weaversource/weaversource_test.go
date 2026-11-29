package weaversource

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/scryer-media/usenet-bench/internal/benchmark"
)

const (
	testCommit = "3db3c0507aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testImage  = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
)

// fakeRunner answers each step from the tree it pretends to be, records every
// step, and makes the files the real steps would. Nothing is built.
type fakeRunner struct {
	t        *testing.T
	checkout string
	commit   string
	branch   string
	status   string
	// statusAfterBuild, when set, is the status once the build has run.
	statusAfterBuild string
	rustc            string
	node             string
	linkage          string
	// existing is what docker image inspect of the tag reports, "" for none.
	existing string
	calls    []Command
	built    bool
}

func newFake(t *testing.T) *fakeRunner {
	t.Helper()
	checkout := t.TempDir()
	write := func(rel, contents string) {
		path := filepath.Join(checkout, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("Cargo.toml", "[workspace]\nmembers = []\n\n[workspace.package]\nedition = \"2024\"\nversion = \"0.16.17\"\n\n[profile.release]\nlto = \"fat\"\n")
	write("rust-toolchain.toml", "[toolchain]\nchannel = \"1.97.1\"\n")
	write(".github/workflows/deploy.yml", "env:\n  CARGO_INCREMENTAL: \"0\"\n  NODE_VERSION: \"25\"\n")
	write("docker/entrypoint.sh", "#!/bin/sh\n")
	write("docker/weaver.Dockerfile", "FROM alpine\n")
	return &fakeRunner{t: t, checkout: checkout, commit: testCommit, branch: "release-0.17.0", rustc: "rustc 1.97.1 (abc 2026-11-01)", node: "v25.2.0", linkage: "Dynamic section at offset 0x0 contains 1 entry:\n 0x0 (FLAGS) BIND_NOW\n"}
}

func (f *fakeRunner) Run(_ context.Context, c Command) (string, error) {
	f.calls = append(f.calls, c)
	args := strings.Join(c.Args, " ")
	switch {
	case c.Name == "git" && args == "rev-parse --verify HEAD^{commit}":
		return f.commit + "\n", nil
	case c.Name == "git" && strings.HasPrefix(args, "rev-parse --verify "):
		if strings.HasPrefix(c.Args[2], "release-0.17.0") || strings.HasPrefix(testCommit, strings.TrimSuffix(c.Args[2], "^{commit}")) {
			return testCommit + "\n", nil
		}
		return "ffffffffffffffffffffffffffffffffffffffff\n", nil
	case c.Name == "git" && strings.HasPrefix(args, "symbolic-ref"):
		if f.branch == "" {
			return "", errors.New("exit status 1")
		}
		return f.branch + "\n", nil
	case c.Name == "git" && strings.HasPrefix(args, "status"):
		if f.built && f.statusAfterBuild != "" {
			return f.statusAfterBuild, nil
		}
		return f.status, nil
	case c.Name == "git" && strings.HasPrefix(args, "diff"):
		return "diff --git a/x b/x\n", nil
	case c.Name == "docker" && strings.HasPrefix(args, "image inspect --format {{.Id}}|"):
		if f.existing == "" {
			return "", errors.New("No such image")
		}
		return f.existing, nil
	case c.Name == "docker" && strings.HasPrefix(args, "image inspect --format {{.Id}} "):
		return testImage + "\n", nil
	case c.Name == "docker" && c.Args[0] == "build":
		return "", nil
	case c.Name == "rustc":
		return f.rustc + "\n", nil
	case c.Name == "node":
		return f.node + "\n", nil
	case c.Name == "npm" && args == "ci":
		return "", nil
	case c.Name == "npm" && args == "run build":
		path := filepath.Join(c.Dir, "dist", "index.html")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return "", err
		}
		return "", os.WriteFile(path, []byte("<html>"), 0o644)
	case c.Name == "cargo" && c.Args[0] == "run":
		return "-C target-cpu=x86-64-v2\n", nil
	case c.Name == "bash":
		return "/stage/musl-uapi.X\n", nil
	case c.Name == "mold":
		f.built = true
		profile := "release"
		if i := slices.Index(c.Args, "--profile"); i >= 0 {
			profile = c.Args[i+1]
		}
		path := filepath.Join(f.checkout, "target", RustTarget, profile, "weaver")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return "", err
		}
		return "", os.WriteFile(path, []byte("ELF"), 0o755)
	case c.Name == "readelf":
		return f.linkage, nil
	}
	f.t.Fatalf("unexpected step %s %s", c.Name, args)
	return "", nil
}

func (f *fakeRunner) options(t *testing.T) Options {
	return Options{
		Checkout: f.checkout,
		StageDir: filepath.Join(t.TempDir(), "stage"),
		BuildLog: "/out/" + BuildLogName,
		Runner:   f,
		GOOS:     "linux",
		GOARCH:   "amd64",
		Now:      func() time.Time { return time.Date(2026, 11, 18, 21, 0, 0, 0, time.UTC) },
	}
}

func (f *fakeRunner) find(name string, first string) *Command {
	for i := range f.calls {
		if f.calls[i].Name == name && (first == "" || (len(f.calls[i].Args) > 0 && f.calls[i].Args[0] == first)) {
			return &f.calls[i]
		}
	}
	return nil
}

func envOf(c *Command) map[string]string {
	env := map[string]string{}
	for _, entry := range c.Env {
		name, value, _ := strings.Cut(entry, "=")
		env[name] = value
	}
	return env
}

// A clean tree is built by the release workflow's steps, in its order, with
// cargo --locked, and the provenance says it came from source.
func TestCleanTreeBuildsByTheReleaseSteps(t *testing.T) {
	f := newFake(t)
	opts := f.options(t)
	p, err := Build(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, c := range f.calls {
		if !c.Quiet {
			order = append(order, c.Name+" "+c.Args[0])
		}
	}
	want := []string{"rustc --version", "node --version", "npm ci", "npm run", "cargo run", "bash .github/scripts/prepare-musl-entropy.sh", "mold -run", "readelf -d", "docker build", "docker image"}
	if !slices.Equal(order, want) {
		t.Fatalf("steps %v\nwant %v", order, want)
	}
	for _, c := range f.calls {
		if (c.Name == "cargo" || slices.Contains(c.Args, "cargo")) && !slices.Contains(c.Args, "--locked") {
			t.Fatalf("cargo without --locked: %s", c)
		}
	}
	build := f.find("mold", "")
	if got := strings.Join(build.Args, " "); got != "-run cargo build -p weaver --release --locked --target x86_64-unknown-linux-musl" {
		t.Fatalf("build %q", got)
	}
	env := envOf(build)
	for name, value := range map[string]string{
		"RUSTFLAGS":                    "-C target-cpu=x86-64-v2",
		"CARGO_INCREMENTAL":            "0",
		"WEAVER_ENABLE_DIAGNOSTICS":    "0",
		"AWS_LC_SYS_STATIC":            "1",
		"CC_x86_64_unknown_linux_musl": "musl-gcc",
		"JEMALLOC_SYS_WITH_LG_PAGE":    "12",
		"AWS_LC_SYS_CFLAGS":            cFlags + " -idirafter /stage/musl-uapi.X",
	} {
		if env[name] != value {
			t.Fatalf("%s = %q, want %q", name, env[name], value)
		}
	}
	if got := strings.Join(f.find("cargo", "run").Args, " "); got != "run -p xtask --locked -- print-rustflags --ci --target x86_64-unknown-linux-musl --lane portable" {
		t.Fatalf("rustflags %q", got)
	}
	docker := strings.Join(f.find("docker", "build").Args, " ")
	for _, part := range []string{"--platform linux/amd64", "--file " + filepath.Join(f.checkout, "docker", "weaver.Dockerfile"), "--tag weaver-source:3db3c0507aaa-release",
		"--label org.opencontainers.image.version=0.16.17+source.3db3c0507aaa", "--label org.opencontainers.image.revision=" + testCommit, "--label " + LabelDirty + "=false"} {
		if !strings.Contains(docker, part) {
			t.Fatalf("docker build %q lacks %q", docker, part)
		}
	}
	staged, err := os.Stat(filepath.Join(opts.StageDir, "docker-ctx", "amd64", "weaver"))
	if err != nil || staged.Mode().Perm() != 0o755 {
		t.Fatalf("staged binary %v %v", staged, err)
	}
	if _, err := os.Stat(filepath.Join(opts.StageDir, "docker-ctx", "entrypoint.sh")); err != nil {
		t.Fatal(err)
	}
	if p.Kind != KindSource || p.PublishedRelease || p.Commit != testCommit || p.Branch != "release-0.17.0" || p.Dirty || p.Profile != ProfileRelease ||
		p.WorkspaceVersion != "0.16.17" || p.Version != "0.16.17+source.3db3c0507aaa" || p.ImageID != testImage || p.ImageTag != "weaver-source:3db3c0507aaa-release" ||
		p.Reused || p.Rustc == "" || p.Node == "" || p.BuiltAt.IsZero() || p.Recipe != Recipe {
		t.Fatalf("provenance %+v", p)
	}
}

// A dirty tree is refused unless it is allowed; allowed, the provenance and
// the tag say it was dirty and fingerprint the changes.
func TestDirtyTreeIsRefusedUnlessAllowed(t *testing.T) {
	f := newFake(t)
	f.status = " M server/app/weaver/src/main.rs\n?? notes.txt\n"
	if err := os.WriteFile(filepath.Join(f.checkout, "notes.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	opts := f.options(t)
	_, err := Build(context.Background(), opts)
	if err == nil || !strings.Contains(err.Error(), "2 uncommitted or untracked paths") {
		t.Fatalf("dirty tree: %v", err)
	}
	if f.find("mold", "") != nil || f.find("docker", "") != nil {
		t.Fatal("a refused tree was built")
	}
	opts.AllowDirty = true
	p, err := Build(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Dirty || p.DirtyPaths != 2 || len(p.DirtyFingerprint) != 64 || !strings.HasSuffix(p.ImageTag, "-dirty-"+p.DirtyFingerprint[:12]) ||
		p.Version != "0.16.17+source.3db3c0507aaa.dirty."+p.DirtyFingerprint[:12] {
		t.Fatalf("provenance %+v", p)
	}
	// Another change to the untracked file is another fingerprint.
	if err := os.WriteFile(filepath.Join(f.checkout, "notes.txt"), []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	again, err := Build(context.Background(), opts)
	if err != nil || again.DirtyFingerprint == p.DirtyFingerprint || again.SameTree(p) {
		t.Fatalf("changed untracked file kept the fingerprint: %v", err)
	}
}

// The tree must be at the commit asked for.
func TestCommitMismatchIsRefused(t *testing.T) {
	f := newFake(t)
	opts := f.options(t)
	opts.Commit = "deadbeef"
	if _, err := Build(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "not deadbeef") {
		t.Fatalf("mismatch: %v", err)
	}
	opts.Commit = "release-0.17.0"
	if _, err := Build(context.Background(), opts); err != nil {
		t.Fatalf("matching commit: %v", err)
	}
}

// Only a Linux x86_64 host runs the musl build; anything else is refused
// before a step runs.
func TestOtherHostsAreRefused(t *testing.T) {
	f := newFake(t)
	opts := f.options(t)
	opts.GOOS, opts.GOARCH = "darwin", "arm64"
	if _, err := Build(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "darwin/arm64") {
		t.Fatalf("mac host: %v", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("steps ran on a refused host: %v", f.calls)
	}
}

// An image an earlier build of the same tree and profile made is reused, and
// one whose labels name another tree is not.
func TestImageOfTheSameTreeIsReused(t *testing.T) {
	f := newFake(t)
	f.existing = testImage + "|source|" + testCommit + "|release||2026-11-17T10:00:00Z"
	p, err := Build(context.Background(), f.options(t))
	if err != nil {
		t.Fatal(err)
	}
	if !p.Reused || p.ImageID != testImage || !p.BuiltAt.Equal(time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)) || f.find("mold", "") != nil {
		t.Fatalf("reuse %+v", p)
	}
	f = newFake(t)
	f.existing = testImage + "|source|" + testCommit + "|e2e||2026-11-17T10:00:00Z"
	p, err = Build(context.Background(), f.options(t))
	if err != nil || p.Reused || f.find("mold", "") == nil {
		t.Fatalf("an image of another profile was reused: %+v %v", p, err)
	}
}

// The e2e profile builds with --profile e2e and says so in its version.
func TestE2EProfile(t *testing.T) {
	f := newFake(t)
	opts := f.options(t)
	opts.Profile = ProfileE2E
	p, err := Build(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.find("mold", "").Args, " "); !strings.Contains(got, "--profile e2e --locked") {
		t.Fatalf("build %q", got)
	}
	if p.Version != "0.16.17+source.3db3c0507aaa.e2e" || p.ImageTag != "weaver-source:3db3c0507aaa-e2e" {
		t.Fatalf("provenance %+v", p)
	}
	opts.Profile = "debug"
	if _, err := Build(context.Background(), opts); err == nil {
		t.Fatal("an unknown profile was accepted")
	}
}

// The wrong toolchain, a dynamically linked binary and a tree that changed
// during the build each stop it with no image recorded.
func TestBuildRefusals(t *testing.T) {
	for name, set := range map[string]func(*fakeRunner){
		"rustc":   func(f *fakeRunner) { f.rustc = "rustc 1.90.0 (x)" },
		"node":    func(f *fakeRunner) { f.node = "v22.1.0" },
		"dynamic": func(f *fakeRunner) { f.linkage = " 0x1 (NEEDED) Shared library: [libc.so.6]\n" },
		"changed": func(f *fakeRunner) { f.statusAfterBuild = "?? stray.txt\n" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			set(f)
			if name == "changed" {
				if err := os.WriteFile(filepath.Join(f.checkout, "stray.txt"), []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if p, err := Build(context.Background(), f.options(t)); err == nil {
				t.Fatalf("built %+v", p)
			}
			if f.find("docker", "build") != nil {
				t.Fatal("an image was built")
			}
		})
	}
}

// The label a row carries keeps the version Weaver reports and adds the
// source commit, so no row reads as the release.
func TestLabel(t *testing.T) {
	p := Provenance{Commit: testCommit, Profile: ProfileRelease, WorkspaceVersion: "0.16.17"}
	for reported, want := range map[string]string{
		"0.16.17":                     "0.16.17+source.3db3c0507aaa",
		"":                            "0.16.17+source.3db3c0507aaa",
		"0.17.0+abc":                  "0.17.0+abc.source.3db3c0507aaa",
		"0.16.17+source.3db3c0507aaa": "0.16.17+source.3db3c0507aaa",
	} {
		if got := p.Label(reported); got != want {
			t.Fatalf("Label(%q) = %q, want %q", reported, got, want)
		}
	}
}

// Pinning the catalog changes only the Weaver adapters' image for the target,
// and leaves the catalog it was given alone.
func TestPinCatalog(t *testing.T) {
	catalog := benchmark.AdapterCatalog{SchemaVersion: 1, Adapters: []benchmark.Adapter{
		{Client: benchmark.Weaver, Target: benchmark.DockerLinux, Command: []string{"clientadapter"}, Environment: map[string]string{"CLIENT_IMAGE": "ghcr.io/w@sha256:old", "KEEP": "1"}},
		{Client: benchmark.SABnzbd, Target: benchmark.DockerLinux, Environment: map[string]string{"CLIENT_IMAGE": "sab@sha256:s"}},
		{Client: benchmark.Weaver, Target: benchmark.MacOSNative, Environment: map[string]string{"CLIENT_BINARY": "/w"}},
	}}
	pinned, err := PinCatalog(catalog, benchmark.DockerLinux, testImage)
	if err != nil {
		t.Fatal(err)
	}
	if pinned.Adapters[0].Environment["CLIENT_IMAGE"] != testImage || pinned.Adapters[0].Environment["KEEP"] != "1" || !slices.Equal(pinned.Adapters[0].Command, []string{"clientadapter"}) {
		t.Fatalf("weaver adapter %+v", pinned.Adapters[0])
	}
	if pinned.Adapters[1].Environment["CLIENT_IMAGE"] != "sab@sha256:s" || pinned.Adapters[2].Environment["CLIENT_IMAGE"] != "" {
		t.Fatalf("other adapters changed: %+v", pinned.Adapters)
	}
	if catalog.Adapters[0].Environment["CLIENT_IMAGE"] != "ghcr.io/w@sha256:old" {
		t.Fatal("the catalog passed in was changed")
	}
	if _, err := PinCatalog(catalog, benchmark.WindowsNative, testImage); err == nil {
		t.Fatal("a target with no Weaver adapter was accepted")
	}
}

func TestMergeEnv(t *testing.T) {
	got := mergeEnv([]string{"PATH=/bin", "RUSTFLAGS=old"}, []string{"RUSTFLAGS=new"})
	if !slices.Equal(got, []string{"PATH=/bin", "RUSTFLAGS=new"}) {
		t.Fatalf("merged %v", got)
	}
}
