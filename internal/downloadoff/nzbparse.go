package downloadoff

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"regexp"
	"strings"
)

// nzbDocument is the subset of an NZB the facts are read from.
type nzbDocument struct {
	Files []nzbDocumentFile `xml:"file"`
}

// nzbDocumentFile is one posted file.
type nzbDocumentFile struct {
	Subject  string               `xml:"subject,attr"`
	Segments []nzbDocumentSegment `xml:"segments>segment"`
}

// nzbDocumentSegment is one article.
type nzbDocumentSegment struct {
	Bytes  int64 `xml:"bytes,attr"`
	Number int   `xml:"number,attr"`
}

// bytes is the sum of the file's article sizes.
func (f nzbDocumentFile) bytes() int64 {
	var total int64
	for _, segment := range f.Segments {
		total += segment.Bytes
	}
	return total
}

// parseNZB parses an NZB document. Unknown elements are ignored.
func parseNZB(data []byte) (*nzbDocument, error) {
	var document nzbDocument
	decoder := xml.NewDecoder(bytes.NewReader(data))
	decoder.Strict = false
	decoder.Entity = xml.HTMLEntity
	if err := decoder.Decode(&document); err != nil {
		return nil, fmt.Errorf("parse nzb: %w", err)
	}
	if len(document.Files) == 0 {
		return nil, fmt.Errorf("parse nzb: no files")
	}
	return &document, nil
}

var (
	quotedName = regexp.MustCompile(`"([^"]+)"`)
	yencTail   = regexp.MustCompile(`(?i)\s+yenc.*$`)
	partTail   = regexp.MustCompile(`\s*\(\d+/\d+\)\s*$`)
)

// filenameFromSubject extracts the posted file name from an article subject.
// Most posters quote it; otherwise the text before "yEnc" is used.
func filenameFromSubject(subject string) string {
	if m := quotedName.FindStringSubmatch(subject); m != nil {
		return strings.TrimSpace(m[1])
	}
	s := yencTail.ReplaceAllString(subject, "")
	s = partTail.ReplaceAllString(s, "")
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, " - "); i >= 0 {
		s = strings.TrimSpace(s[i+3:])
	}
	if i := strings.LastIndex(s, " "); i >= 0 && strings.Contains(s[i+1:], ".") {
		s = s[i+1:]
	}
	return s
}
