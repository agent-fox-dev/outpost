package asks

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/labstack/echo/v4"
)

// The forms of a record: an ADR, a steering line or a decision file.
const (
	FormADR      = "adr"
	FormSteering = "steering"
	FormDecision = "decision"
)

// Live holds, for the ask a, unless its task is archived; a rule
// decision outlives its task, so it always holds for one.
const Live = `(a.kind = '` + KindRule + `' OR NOT EXISTS
	(SELECT 1 FROM outpost_tasks x WHERE x.number = a.task_number AND x.archived_at IS NOT NULL))`

// KindRule is the kind of the decision that asks an answer's author to
// approve the rule it was recorded as.
const KindRule = "rule"

// MsgRecordForm refuses a record whose form is missing or unknown.
const MsgRecordForm = "record form must be adr, steering or decision"

// RecordForm reads the record of an answer's body, {form}: "" when the
// body has none (or null), the form when it is one of the three, else
// 400 MsgRecordForm.
func RecordForm(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var r struct {
		Form string `json:"form"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return "", echo.NewHTTPError(http.StatusBadRequest, MsgRecordForm)
	}
	switch r.Form {
	case FormADR, FormSteering, FormDecision:
		return r.Form, nil
	}
	return "", echo.NewHTTPError(http.StatusBadRequest, MsgRecordForm)
}

// Recorded is an answer to write down as a rule: the ask as answered,
// who answered, the answer (a decision's option, a request's answer), a
// decision's comment, the form and when.
type Recorded struct {
	Ask        Ask
	AnswererID string
	Answer     string
	Comment    string
	Form       string
	At         time.Time
}

// Recorder writes the rule of an answer and answers its view, nil when
// it was not written.
type Recorder func(ctx context.Context, r Recorded) any

var recorder struct {
	mu sync.Mutex
	fn Recorder
}

// OnRecord makes fn the writer of the rules answers are recorded as, so
// that the package that writes them, which this one does not import,
// acts on them.
func OnRecord(fn Recorder) {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	recorder.fn = fn
}

// Record writes the answer down as a rule through the writer OnRecord
// set and answers the rule's view; nil without a writer or a rule.
func Record(ctx context.Context, r Recorded) any {
	recorder.mu.Lock()
	fn := recorder.fn
	recorder.mu.Unlock()
	if fn == nil {
		return nil
	}
	return fn(ctx, r)
}

// WithRule is the view v with the field rule set to rule, null for nil.
func WithRule(v any, rule any) (any, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	if m["rule"], err = json.Marshal(rule); err != nil {
		return nil, err
	}
	return m, nil
}
