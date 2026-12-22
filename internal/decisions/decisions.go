// Package decisions holds the choices only a person may make, once: a
// package creates a decision in its own transaction, the addressee answers
// it with one of its kind's options, and the handler the package
// registered for the kind runs once, after the answer is committed. No
// timer answers a decision: it stays open until a person answers it or
// its task is archived.
package decisions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/agent-fox-dev/outpost/internal/asks"
	"github.com/agent-fox-dev/outpost/internal/notify"
)

// Person is a member as a decision names them.
type Person = asks.Person

// Decision is a stored decision.
type Decision struct {
	ID         string
	Kind       string
	TaskNumber int64 // 0 for an item's decision
	ItemRef    string
	Title      string
	Body       string
	Options    []string
	To         Person
	State      string // open, answered or cancelled
	CreatedAt  string
	Option     string
	Comment    string
	AnsweredBy *Person
	AnsweredAt string
}

// New is a decision to create. To is a user id: the approver of an
// approval, the author of a rule, the addressee of an item's decision,
// and given for no other; a task's other decisions go to the task's
// owner.
type New struct {
	Kind       string
	TaskNumber int64
	ItemRef    string
	Title      string
	Body       string
	To         string
	// Options narrows the kind's options to these, in this order; nil
	// keeps the kind's.
	Options []string
}

// Answer is a person's answer to a decision.
type Answer struct {
	Option  string
	Comment string
	By      string // the answerer's user id
	At      time.Time
}

// Handler acts on an answered decision of its kind.
type Handler func(ctx context.Context, d Decision, a Answer) error

// SourceDecision is the source of a decision in outpost_asks.
const SourceDecision = "decision"

// maxTitleRunes is the longest title.
const maxTitleRunes = 200

var handlers = struct {
	mu sync.Mutex
	m  map[string]Handler
}{m: map[string]Handler{}}

// OnAnswer makes h the handler of the kind's answers, nil for none, and
// returns the handler it replaced.
func OnAnswer(kind string, h func(ctx context.Context, d Decision, a Answer) error) func(ctx context.Context, d Decision, a Answer) error {
	handlers.mu.Lock()
	defer handlers.mu.Unlock()
	prev := handlers.m[kind]
	if h == nil {
		delete(handlers.m, kind)
	} else {
		handlers.m[kind] = h
	}
	return prev
}

// Validator refuses an answer of its kind before it is stored, with the
// message of a 400.
type Validator func(a Answer) error

var validators = struct {
	mu sync.Mutex
	m  map[string]Validator
}{m: map[string]Validator{}}

// OnValidate makes fn check every answer of the kind before it is
// stored: its error refuses the answer with 400 and its message.
func OnValidate(kind string, fn func(a Answer) error) {
	validators.mu.Lock()
	defer validators.mu.Unlock()
	if fn == nil {
		delete(validators.m, kind)
	} else {
		validators.m[kind] = fn
	}
}

// validatorOf is the kind's validator, nil for none.
func validatorOf(kind string) Validator {
	validators.mu.Lock()
	defer validators.mu.Unlock()
	return validators.m[kind]
}

// handlerOf is the kind's handler, nil for none.
func handlerOf(kind string) Handler {
	handlers.mu.Lock()
	defer handlers.mu.Unlock()
	return handlers.m[kind]
}

// Create stores the open decision n in tx, notifies its addressee, and
// answers it. It returns the
// error of the first rule n breaks, and stores nothing: a known kind;
// options, when given, among the kind's; exactly one of a task and an
// item; a task that exists; To only for an
// approval or an item's decision; an approval's and an item decision's To
// present and a member; a title of 1 to 200 characters. An approval of an
// item is held to the approval's messages.
func Create(ctx context.Context, tx *sql.Tx, n New) (Decision, error) {
	options := OptionsOf(n.Kind)
	if options == nil {
		return Decision{}, fmt.Errorf("unknown decision kind %s", n.Kind)
	}
	if n.Options != nil {
		for _, o := range n.Options {
			if !slices.Contains(options, o) {
				return Decision{}, fmt.Errorf("%s is not an option of a %s decision", o, n.Kind)
			}
		}
		if len(n.Options) == 0 {
			return Decision{}, errors.New("a decision needs an option")
		}
		options = slices.Clone(n.Options)
	}
	switch {
	case n.TaskNumber == 0 && n.ItemRef == "":
		return Decision{}, errors.New("a decision needs a task or an item")
	case n.TaskNumber != 0 && n.ItemRef != "":
		return Decision{}, errors.New("give either a task or an item")
	}
	to := n.To
	if n.TaskNumber != 0 {
		var owner string
		err := tx.QueryRowContext(ctx, `SELECT owner_id FROM outpost_tasks WHERE number = ?`, n.TaskNumber).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) {
			return Decision{}, fmt.Errorf("task %d not found", n.TaskNumber)
		}
		if err != nil {
			return Decision{}, err
		}
		if n.To != "" && !addressed(n.Kind) {
			return Decision{}, errors.New("to applies to approval")
		}
		if !addressed(n.Kind) {
			to = owner
		}
	}
	if err := checkAddressee(ctx, tx, n); err != nil {
		return Decision{}, err
	}
	if l := utf8.RuneCountInString(n.Title); l < 1 || l > maxTitleRunes {
		return Decision{}, errors.New("title must be 1 to 200 characters")
	}
	a, err := asks.Insert(ctx, tx, asks.Ask{
		ID: uuid.NewString(), Type: asks.TypeDecision, TaskNumber: n.TaskNumber, ItemRef: n.ItemRef, Kind: n.Kind,
		Text: n.Title, Body: n.Body, Options: options, ToID: to, Source: SourceDecision,
	})
	if err != nil {
		return Decision{}, err
	}
	d := fromAsk(a)
	return d, notify.Notify(ctx, tx, notify.Event{
		Type: notify.TypeDecision, Title: "Decision: " + d.Title, Body: cut(d.Body, maxNotifiedBody),
		Link: "/decisions/" + d.ID,
	}, []string{d.To.ID})
}

// maxNotifiedBody is the most of a decision's body its notification
// carries, in characters.
const maxNotifiedBody = 500

// cut is s cut at n characters.
func cut(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// addressed reports whether a task's decision of the kind goes to its To
// rather than to the task's owner.
func addressed(kind string) bool { return kind == KindApproval || kind == KindRule }

// checkAddressee checks the To of an approval, a rule or an item's
// decision.
func checkAddressee(ctx context.Context, tx *sql.Tx, n New) error {
	missing, stranger := "", ""
	switch {
	case n.Kind == KindApproval:
		missing, stranger = "approval needs the member who approves", "approver is not a member"
	case n.Kind == KindRule:
		missing, stranger = "a rule decision needs its author", "author is not a member"
	case n.ItemRef != "":
		missing, stranger = "an item decision needs its addressee", "addressee is not a member"
	default:
		return nil
	}
	if n.To == "" {
		return errors.New(missing)
	}
	member, err := isMember(ctx, tx, n.To)
	if err != nil {
		return err
	}
	if !member {
		return errors.New(stranger)
	}
	return nil
}

// isMember reports whether the user belongs to the server's team.
func isMember(ctx context.Context, q asks.Querier, userID string) (bool, error) {
	var member bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM org_members m JOIN outpost_team t ON t.org_id = m.org_id
		WHERE m.user_id = ?)`, userID).Scan(&member)
	return member, err
}

// Load reads the decision id; asks.ErrNotFound for none, or for a request.
func Load(ctx context.Context, q asks.Querier, id string) (Decision, error) {
	a, err := asks.Load(ctx, q, id)
	if err == nil && a.Type != asks.TypeDecision {
		err = asks.ErrNotFound
	}
	if err != nil {
		return Decision{}, err
	}
	return fromAsk(a), nil
}

func fromAsk(a asks.Ask) Decision {
	return Decision{
		ID: a.ID, Kind: a.Kind, TaskNumber: a.TaskNumber, ItemRef: a.ItemRef, Title: a.Text, Body: a.Body,
		Options: a.Options, To: Person{ID: a.ToID, Username: a.ToUsername}, State: a.State, CreatedAt: a.CreatedAt,
		Option: a.Answer, Comment: a.Comment, AnsweredBy: a.AnsweredBy, AnsweredAt: a.AnsweredAt,
	}
}

// isOption reports whether the option is one of the decision's.
func (d Decision) isOption(option string) bool { return slices.Contains(d.Options, option) }
