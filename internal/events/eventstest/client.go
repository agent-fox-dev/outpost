// Package eventstest is a client of GET /api/v1/events for tests: it opens
// the stream with a credential, an optional Last-Event-ID and query, and
// parses each event's id, event name and data, recording comment lines.
package eventstest

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Event is one event of the stream as the client parsed it.
type Event struct {
	ID   int64
	Name string
	Data json.RawMessage
	// Arrived is when the client parsed the event.
	Arrived time.Time
}

// Payload is the event's data decoded: {id, at, type, task_number |
// workspace_id, data}.
type Payload struct {
	ID          int64          `json:"id"`
	At          string         `json:"at"`
	Type        string         `json:"type"`
	TaskNumber  *int64         `json:"task_number"`
	WorkspaceID *string        `json:"workspace_id"`
	Data        map[string]any `json:"data"`
}

// Decode decodes the event's data, failing the test when it is not the
// payload's JSON.
func (e Event) Decode(t testing.TB) Payload {
	t.Helper()
	var p Payload
	if err := json.Unmarshal(e.Data, &p); err != nil {
		t.Fatalf("event %d: data %s: %v", e.ID, e.Data, err)
	}
	return p
}

// Options are the request's optional parts.
type Options struct {
	// LastEventID is sent as the Last-Event-ID header when not empty.
	LastEventID string
	// Query is the request's query, without "?".
	Query string
}

// Client is one open stream, or the answer that refused it.
type Client struct {
	// Status and Header are the answer's; Body is the whole body of an
	// answer other than 200.
	Status int
	Header http.Header
	Body   []byte

	cancel   context.CancelFunc
	events   chan Event
	done     chan struct{}
	mu       sync.Mutex
	comments []string
	last     atomic.Int64
}

// Open opens the stream at baseURL (http://host:port) with the credential
// (none when empty), and fails the test when the request cannot be sent.
// The stream is closed when the test ends.
func Open(t testing.TB, baseURL, credential string, o Options) *Client {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	url := baseURL + "/api/v1/events"
	if o.Query != "" {
		url += "?" + o.Query
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if credential != "" {
		req.Header.Set("Authorization", "Bearer "+credential)
	}
	if o.LastEventID != "" {
		req.Header.Set("Last-Event-ID", o.LastEventID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("opening the stream: %v", err)
	}
	c := &Client{Status: resp.StatusCode, Header: resp.Header, cancel: cancel,
		events: make(chan Event), done: make(chan struct{})}
	t.Cleanup(c.Close)
	if resp.StatusCode != http.StatusOK {
		c.Body, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		close(c.done)
		return c
	}
	go c.read(resp.Body)
	return c
}

// read parses the stream until it ends. Each event is handed to Next, so
// that a test which stops calling Next stops the client reading.
func (c *Client) read(body io.ReadCloser) {
	defer close(c.done)
	defer body.Close()
	r := bufio.NewReaderSize(body, 1<<16)
	var ev Event
	var data []string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		switch {
		case line == "":
			if len(data) == 0 {
				// A block without data is dispatched by no client; its id
				// is the stream's position.
				if ev.ID != 0 {
					c.last.Store(ev.ID)
				}
				ev = Event{}
				continue
			}
			ev.Data = json.RawMessage(strings.Join(data, "\n"))
			ev.Arrived = time.Now()
			c.last.Store(ev.ID)
			select {
			case c.events <- ev:
			case <-time.After(time.Minute):
				return
			}
			ev, data = Event{}, nil
		case strings.HasPrefix(line, ":"):
			c.mu.Lock()
			c.comments = append(c.comments, line)
			c.mu.Unlock()
		case strings.HasPrefix(line, "id: "):
			ev.ID, _ = strconv.ParseInt(strings.TrimPrefix(line, "id: "), 10, 64)
		case strings.HasPrefix(line, "event: "):
			ev.Name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			data = append(data, strings.TrimPrefix(line, "data: "))
		}
	}
}

// Next answers the next event, or false when none came within the timeout
// or the stream ended.
func (c *Client) Next(timeout time.Duration) (Event, bool) {
	select {
	case ev := <-c.events:
		return ev, true
	case <-time.After(timeout):
		return Event{}, false
	case <-c.done:
		select {
		case ev := <-c.events:
			return ev, true
		default:
			return Event{}, false
		}
	}
}

// Comments answers the comment lines received so far.
func (c *Client) Comments() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.comments...)
}

// LastID is the id of the last event the client parsed, handed to Next or
// not, or of a block that carried an id and no data (the stream's start).
func (c *Client) LastID() int64 { return c.last.Load() }

// Done is closed when the stream has ended.
func (c *Client) Done() <-chan struct{} { return c.done }

// ErrorMessage is the message of apikit's error envelope in Body, or "".
func (c *Client) ErrorMessage() string {
	var env struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(c.Body, &env)
	return env.Error.Message
}

// Close closes the stream.
func (c *Client) Close() { c.cancel() }
