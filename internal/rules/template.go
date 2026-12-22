package rules

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/agent-fox-dev/outpost/internal/asks"
)

// maxSlug is the longest slug, in characters.
const maxSlug = 60

// Slug is the title lower-cased, every run of other characters than a-z
// and 0-9 turned into one '-', trimmed of '-' and cut to 60 characters
// without a trailing '-'; 'rule' for a title with no letters or digits.
func Slug(title string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(title) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			dash = false
			b.WriteRune(r)
			continue
		}
		dash = true
	}
	s := b.String()
	if len(s) > maxSlug {
		s = strings.TrimRight(s[:maxSlug], "-")
	}
	if s == "" {
		return "rule"
	}
	return s
}

// NextADR is the number of the next ADR among the names of the files
// under docs/adr/: the highest four-digit prefix (NNNN-) plus one,
// zero-padded to four digits; 0001 for none.
func NextADR(names []string) string {
	high := 0
	for _, n := range names {
		if len(n) < 5 || n[4] != '-' {
			continue
		}
		v, err := strconv.Atoi(n[:4])
		if err != nil || v < 0 {
			continue
		}
		high = max(high, v)
	}
	return fmt.Sprintf("%04d", high+1)
}

// entry is what a rule records: the ask's title (a decision's title, a
// request's question), its context (a decision's body, a request's
// question), the answer, the comment, who answered and when.
type entry struct {
	title, context, answer, comment, by string
	at                                  time.Time
}

// entryOf is the entry of a recorded answer by the username.
func entryOf(r asks.Recorded, by string) entry {
	context := r.Ask.Body
	if r.Ask.Type == asks.TypeRequest || strings.TrimSpace(context) == "" {
		context = r.Ask.Text
	}
	return entry{title: r.Ask.Text, context: strings.TrimSpace(context), answer: r.Answer,
		comment: strings.TrimSpace(r.Comment), by: by, at: r.At}
}

// date is the day of t in UTC, YYYY-MM-DD.
func date(t time.Time) string { return t.UTC().Format("2006-01-02") }

// footer ends a decision's or an ADR's text.
func (e entry) footer() string { return "---\nRecorded by " + e.by + " on " + date(e.at) + "\n" }

// decisionText is the text of a decision file.
func (e entry) decisionText() string {
	s := "# " + e.title + "\n\nAnswer: " + e.answer + "\n\n"
	if e.comment != "" {
		s += e.comment + "\n\n"
	}
	return s + e.footer()
}

// adrText is the text of ADR number num.
func (e entry) adrText(num string) string {
	decision := e.answer
	if e.comment != "" {
		decision += ": " + e.comment
	}
	return "# " + num + ". " + e.title + "\n\nStatus: accepted\n\n## Context\n\n" + e.context +
		"\n\n## Decision\n\n" + decision + "\n\n" + e.footer()
}

// steeringLine is the line of .specs/steering.md, with its newline: the
// comment, else the title and the answer.
func (e entry) steeringLine() string {
	what := e.comment
	if what == "" {
		what = e.title + ": " + e.answer
	}
	return "- " + oneLine(what) + " (" + e.by + ", " + date(e.at) + ")\n"
}

// oneLine is s with its line breaks turned into spaces.
func oneLine(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(s, "\n", " ")), " ")
}

// revised is the text of a rule revised with the comment by the username
// at t: a decision's and an ADR's keep their heading, an ADR its status,
// and a steering line is the comment.
func revised(form, text, comment, by string, at time.Time) string {
	e := entry{comment: strings.TrimSpace(comment), by: by, at: at}
	heading, _, _ := strings.Cut(text, "\n")
	switch form {
	case asks.FormSteering:
		return e.steeringLine()
	case asks.FormADR:
		return heading + "\n\nStatus: accepted\n\n" + e.comment + "\n\n" + e.footer()
	}
	return heading + "\n\n" + e.comment + "\n\n" + e.footer()
}

// steeringWith is the steering file content with line added at its end:
// the line alone when there is none.
func steeringWith(content string, exists bool, line string) string {
	if !exists || content == "" {
		return line
	}
	if !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	return content + line
}
