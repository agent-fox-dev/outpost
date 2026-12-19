package server_test

import (
	"context"
	"errors"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/engine"
	"github.com/agent-fox-dev/outpost/internal/engine/enginetest"
	"github.com/agent-fox-dev/outpost/internal/servertest"
)

func TestServer_UsesTheEngineItIsGiven(t *testing.T) {
	local := enginetest.New()
	s := servertest.New(t, servertest.WithEngine(local))
	if got := s.Engine(); got != local {
		t.Fatalf("the server's engine is %T %p, want the one given %p", got, got, local)
	}
	if s.LocalEngine() != local {
		t.Fatal("LocalEngine does not answer the local engine given")
	}
}

func TestServer_DefaultsToAFreshLocalEngineInTests(t *testing.T) {
	s := servertest.New(t)
	local := s.LocalEngine()
	if local == nil {
		t.Fatalf("a test server's engine is %T, want a local test engine", s.Engine())
	}
	if err := local.Ping(context.Background()); err != nil {
		t.Fatalf("the local engine's Ping: %v", err)
	}
}

func TestServer_WithoutAnEngineEveryCallIsUnreachable(t *testing.T) {
	s := servertest.New(t, servertest.WithEngine(nil))
	if s.LocalEngine() != nil {
		t.Fatal("a server given no engine answers a local engine")
	}
	err := s.Engine().Ping(context.Background())
	if !errors.Is(err, engine.ErrUnreachable) || err.Error() != "container engine unreachable: no container engine configured" {
		t.Fatalf("Ping of a server's missing engine: %v", err)
	}
}
