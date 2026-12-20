package events

import (
	"context"
	"sync"
)

// TaskStreamHook is told of a stream of one task's events as it opens:
// the caller, the task, and whether the credential is a session token. The
// release it answers is called when the stream ends.
type TaskStreamHook func(ctx context.Context, userID string, task int64, session bool) (release func())

var (
	hooksMu         sync.Mutex
	taskStreamHooks []TaskStreamHook
)

// OnTaskStream registers fn, told of every stream of one task's events
// (?task=<n>) as it opens. A package that must know of them registers it
// from init, so that this package imports none of them.
func OnTaskStream(fn TaskStreamHook) {
	hooksMu.Lock()
	defer hooksMu.Unlock()
	taskStreamHooks = append(taskStreamHooks, fn)
}

// taskStreamOpened tells every hook of the stream and answers the release
// of them all.
func taskStreamOpened(ctx context.Context, userID string, task int64, session bool) (release func()) {
	hooksMu.Lock()
	hooks := append([]TaskStreamHook(nil), taskStreamHooks...)
	hooksMu.Unlock()
	releases := make([]func(), 0, len(hooks))
	for _, h := range hooks {
		if r := h(ctx, userID, task, session); r != nil {
			releases = append(releases, r)
		}
	}
	return func() {
		for _, r := range releases {
			r()
		}
	}
}
