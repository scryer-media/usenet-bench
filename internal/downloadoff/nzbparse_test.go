package downloadoff

import "testing"

func TestFilenameFromSubject(t *testing.T) {
	cases := map[string]string{
		`[1/9] - "show.s01e01.mkv" yEnc (1/40)`:                      "show.s01e01.mkv",
		`[0001]-[FULL]-[ Synthetic.Title ]-[19/54] - "syn.r09" yEnc`: "syn.r09",
		`Some.Release - some.release.part01.rar yEnc (1/50)`:         "some.release.part01.rar",
		`abcdef0123456789abcdef.7z.001 (1/10)`:                       "abcdef0123456789abcdef.7z.001",
	}
	for subject, want := range cases {
		if got := filenameFromSubject(subject); got != want {
			t.Errorf("filenameFromSubject(%q) = %q, want %q", subject, got, want)
		}
	}
}

func TestParseNZBRefusesNoFiles(t *testing.T) {
	if _, err := parseNZB([]byte(`<nzb></nzb>`)); err == nil {
		t.Fatal("empty NZB parsed")
	}
}
