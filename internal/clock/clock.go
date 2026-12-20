// Package clock carries the server's clock in a context, so that code
// reached from a request or a loop reads the time the server's options
// give, and tests drive it.
package clock

import (
	"context"
	"time"
)

type key struct{}

// With returns ctx carrying now as its clock.
func With(ctx context.Context, now func() time.Time) context.Context {
	if now == nil {
		return ctx
	}
	return context.WithValue(ctx, key{}, now)
}

// From returns the clock ctx carries, time.Now for a context with none.
func From(ctx context.Context) func() time.Time {
	if now, ok := ctx.Value(key{}).(func() time.Time); ok {
		return now
	}
	return time.Now
}
