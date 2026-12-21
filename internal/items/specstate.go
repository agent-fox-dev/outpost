package items

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// The task states speca counts as open: a package with one of them is not
// finished.
const (
	TaskPending    = "pending"
	TaskInProgress = "in_progress"
)

// SpecStatusSealed is the status of a package speca sealed.
const SpecStatusSealed = "sealed"

// SpecState is a package as `speca <id>` answers it: its id, status and
// tasks.
type SpecState struct {
	SpecID string      `json:"spec_id"`
	Status string      `json:"status"`
	Tasks  []TaskState `json:"tasks"`
}

// TaskState is a task of a package and the state speca gives it.
type TaskState struct {
	ID    int    `json:"id"`
	Title string `json:"title"`
	State string `json:"state"`
}

// Finished reports whether speca counts the package finished: sealed, or
// with no task pending or in progress.
func (s SpecState) Finished() bool {
	if s.Status == SpecStatusSealed {
		return true
	}
	for _, t := range s.Tasks {
		if t.State == TaskPending || t.State == TaskInProgress {
			return false
		}
	}
	return true
}

// SpecError is speca's answer that is not ok: the stage that refused and
// its message.
type SpecError struct{ Stage, Message string }

func (e *SpecError) Error() string { return "speca: " + e.Stage + ": " + e.Message }

// ParseSpecState reads speca's answer about a package: the last JSON
// object out holds that begins a line, compact or indented, whose result
// gives the package's status and tasks; keys it does not know are
// ignored. An answer that is not ok is its *SpecError.
func ParseSpecState(out []byte) (SpecState, error) {
	var answer struct {
		OK     bool      `json:"ok"`
		Result SpecState `json:"result"`
		Error  struct {
			Stage   string `json:"stage"`
			Message string `json:"message"`
		} `json:"error"`
	}
	raw, ok := lastObject(out)
	if !ok {
		return SpecState{}, errors.New("speca answered no JSON")
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return SpecState{}, fmt.Errorf("reading speca's answer: %w", err)
	}
	if !answer.OK {
		return SpecState{}, &SpecError{Stage: answer.Error.Stage, Message: answer.Error.Message}
	}
	return answer.Result, nil
}

// lastObject is the last JSON object of out that begins a line: speca
// prints its answer last, indented or on one line, after whatever else
// the command wrote.
func lastObject(out []byte) (json.RawMessage, bool) {
	var found json.RawMessage
	for i := 0; i < len(out); i++ {
		if out[i] != '{' || (i > 0 && out[i-1] != '\n') {
			continue
		}
		var v json.RawMessage
		dec := json.NewDecoder(bytes.NewReader(out[i:]))
		if err := dec.Decode(&v); err == nil && len(v) > 0 && v[0] == '{' {
			found = v
			i += int(dec.InputOffset()) - 1
		}
	}
	return found, found != nil
}
