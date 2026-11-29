package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// --baseline takes one run or a comma-separated list; each is made absolute,
// the first gives the seed and the rest follow it.
func TestBaselineList(t *testing.T) {
	paths, err := absList("kept, rest ,")
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 2 || !filepath.IsAbs(paths[0]) || !strings.HasSuffix(paths[0], "kept") || !strings.HasSuffix(paths[1], "rest") {
		t.Fatalf("paths %v", paths)
	}
	if first(paths) != paths[0] || len(rest(paths)) != 1 || rest(paths)[0] != paths[1] {
		t.Fatalf("first %q rest %v", first(paths), rest(paths))
	}
	one, _ := absList("kept")
	if rest(one) != nil || first(nil) != "" {
		t.Fatalf("one %v", one)
	}
}
