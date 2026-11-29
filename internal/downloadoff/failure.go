package downloadoff

import (
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"
)

// FailureText is a failed job's two messages: the client's own, and the
// harness's note on the job after it.
type FailureText struct {
	// ClientMessage is the client's own failure message on one line, cut to
	// clientMessageLimit, with credentials taken out. It is NoClientMessage
	// when the client's report gave none, and NotStored when the report was
	// not read or a row written before this field kept nothing to recover it.
	ClientMessage string `json:"client_message"`
	// HarnessNote is the harness's own note on the job, such as where it
	// looked for the delivered files.
	HarnessNote string `json:"harness_note,omitempty"`
}

const (
	// NoClientMessage is a client report read whole that gave no message.
	NoClientMessage = "no client message"
	// NotStored is a client message the row cannot give.
	NotStored = "not stored"
	// clientMessageLimit bounds a client message, in characters.
	clientMessageLimit = 240
	// harnessNoteLimit bounds the harness's note, in characters.
	harnessNoteLimit = 400
)

// recordFailure builds a failed row's messages as it is recorded. The
// client's message is the reason it gave for refusing the job, else the one
// in its report, else the status text it was polled with when that is more
// than a status word. The provider's password, host and account name are
// scrubbed from both messages.
func recordFailure(detail ClientDetail, collected bool, clientMessage, statusText string, notes []string, scrub scrubber) *FailureText {
	failure := &FailureText{HarnessNote: oneLine(string(scrub.apply([]byte(strings.Join(notes, "; ")))), harnessNoteLimit)}
	switch {
	case clientMessage != "":
		failure.ClientMessage = oneLine(clientMessage, clientMessageLimit)
	case collected:
		failure.ClientMessage = withStatusText(clientMessageOf(detail), statusText, detail.Status)
	default:
		failure.ClientMessage = NotStored
	}
	failure.ClientMessage = oneLine(string(scrub.apply([]byte(failure.ClientMessage))), clientMessageLimit)
	return failure
}

// withStatusText is the client's report message, or its polled status text
// when the report gave none and the text is more than its status word.
func withStatusText(message, statusText, statusWord string) string {
	if message != NoClientMessage && message != NotStored {
		return message
	}
	text := strings.TrimSpace(statusText)
	if strings.ContainsAny(text, " \t") && text != strings.TrimSpace(statusWord) {
		return oneLine(text, clientMessageLimit)
	}
	return message
}

// FailureOf is a failed or partial row's messages, or nil for a row that did
// not fall short. A row written before Failure existed has them rebuilt from
// what it kept: the client's message from its saved report detail, and the
// harness's note from the row's message after the client's status word.
func FailureOf(outcome ClientOutcome) *FailureText {
	if !fellShort(outcome.Status) {
		return nil
	}
	if outcome.Failure != nil {
		failure := *outcome.Failure
		failure.ClientMessage = oneLine(failure.ClientMessage, clientMessageLimit)
		if failure.ClientMessage == "" {
			failure.ClientMessage = NoClientMessage
		}
		failure.HarnessNote = oneLine(failure.HarnessNote, harnessNoteLimit)
		return &failure
	}
	// The row's message was the client's status text, then "; " and the
	// harness's notes.
	head, notes, _ := strings.Cut(strings.TrimSpace(outcome.Message), "; ")
	return &FailureText{
		ClientMessage: withStatusText(clientMessageOf(outcome.Detail), head, outcome.Detail.Status),
		HarnessNote:   oneLine(notes, harnessNoteLimit),
	}
}

// clientMessageOf is the client's own failure message in its report:
// SABnzbd's fail_message or Weaver's job error, else Weaver's last failure
// event. A report read whole with none says so; one not read, or read only in
// part, is NotStored.
func clientMessageOf(detail ClientDetail) string {
	if text := oneLine(detail.FailMessage, clientMessageLimit); text != "" {
		return text
	}
	for i := len(detail.Events) - 1; i >= 0; i-- {
		kind, _, _ := strings.Cut(detail.Events[i], ": ")
		if strings.Contains(strings.ToUpper(kind), "FAIL") {
			if text := oneLine(detail.Events[i], clientMessageLimit); text != "" {
				return text
			}
		}
	}
	if detail.Captured && len(detail.Errors) == 0 {
		return NoClientMessage
	}
	return NotStored
}

// printMessage writes a row's message after label. A failed row's client
// message comes first and the harness's note after it, each labelled; any
// other row's message is written as it is.
func printMessage(w io.Writer, indent, label, message string, failure *FailureText) {
	lead := indent
	pad := indent
	if label != "" {
		lead += label + " "
		pad += strings.Repeat(" ", len(label)+1)
	}
	if failure == nil {
		if message != "" {
			fmt.Fprintf(w, "%s%s\n", lead, truncate(message, 160))
		}
		return
	}
	fmt.Fprintf(w, "%sclient: %s\n", lead, failure.ClientMessage)
	if failure.HarnessNote != "" {
		fmt.Fprintf(w, "%sharness note: %s\n", pad, failure.HarnessNote)
	}
}

var (
	// urlCredentials is the user and password part of a URL.
	urlCredentials = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^/\s:@]+:[^/\s@]*@`)
	// credentialField is a key, password, token or account name given as
	// name=value or name: value.
	credentialField = regexp.MustCompile(`(?i)\b(api[_-]?key|apikey|nzbkey|password|passwd|pass|pwd|token|secret|username|user)(\s*[=:]\s*)("[^"]*"|'[^']*'|[^\s&;,"']+)`)
)

const redactedValue = "REDACTED"

// redactCredentials takes credentials a message carries out of it.
func redactCredentials(text string) string {
	text = urlCredentials.ReplaceAllString(text, "${1}"+redactedValue+"@")
	return credentialField.ReplaceAllString(text, "${1}${2}"+redactedValue)
}

// oneLine puts text on one line, takes credentials out and cuts it to limit
// characters.
func oneLine(text string, limit int) string {
	text = redactCredentials(strings.Join(strings.Fields(text), " "))
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	runes := []rune(text)
	return string(runes[:limit-3]) + "..."
}
