package main

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestServe_LocalEngineForTests(t *testing.T) {
	// The test binary is built with the tag e2e_local: OUTPOST_ENGINE=local
	// gives it the local test engine, which answers its ping without
	// Podman; the engine socket is then not called.
	fake := startFakeLibpod(t)
	s := startServe(t, newInstallDirs(t), []string{"--admin-email", "admin@example.com", "--engine-socket", fake.url}, "OUTPOST_ENGINE=local")
	if code := getJSON(t, s.url+"/healthz", "", nil); code != http.StatusOK {
		t.Fatalf("GET /healthz: status %d", code)
	}
	if waitFor(time.Second, fake.pinged) {
		t.Fatal("a server on the local engine pinged the engine socket")
	}
	if strings.Contains(s.stderr.String(), "container engine unreachable") {
		t.Fatalf("a server on the local engine warns of an unreachable engine:\n%s", s.stderr)
	}
}
