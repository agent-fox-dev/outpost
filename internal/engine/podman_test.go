package engine_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/agent-fox-dev/outpost/internal/engine"
)

// The Podman engine is an engine.Engine.
var _ engine.Engine = (*engine.Podman)(nil)

// libpodRequest is one request the fake libpod API received.
type libpodRequest struct {
	Method, Path, Query string
	Body                []byte
}

// fakeLibpod is a libpod REST API v4 with images, volumes and containers
// in memory. A container's outcome is scripted: it exits with exitCode
// after writing frames, or, with hang, runs until it is killed.
type fakeLibpod struct {
	url string

	mu        sync.Mutex
	requests  []libpodRequest
	images    map[string]bool
	volumes   map[string]bool
	pullError string
	created   []map[string]any
	exitCode  int
	frames    []frame // what the container writes, in order
	hang      bool
	killed    map[string]chan struct{}
	removed   []string
	createErr int  // a status to answer containers/create with
	createBad bool // answer containers/create with a body that is not JSON
}

// frame is one write of a container: stream 1 is stdout, 2 is stderr.
type frame struct {
	stream byte
	data   string
}

const libpodPrefix = "/v4.0.0/libpod"

func startFakeLibpod(t *testing.T) *fakeLibpod {
	t.Helper()
	f := &fakeLibpod{images: map[string]bool{}, volumes: map[string]bool{}, killed: map[string]chan struct{}{}}
	ln, url := listenEngineSocket(t)
	f.url = url
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+libpodPrefix+"/_ping", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "OK")
	})
	mux.HandleFunc("GET "+libpodPrefix+"/images/{name...}", f.imageExists)
	mux.HandleFunc("POST "+libpodPrefix+"/images/pull", f.pull)
	mux.HandleFunc("POST "+libpodPrefix+"/volumes/create", f.createVolume)
	mux.HandleFunc("DELETE "+libpodPrefix+"/volumes/{name}", f.removeVolume)
	mux.HandleFunc("POST "+libpodPrefix+"/containers/create", f.createContainer)
	mux.HandleFunc("POST "+libpodPrefix+"/containers/{id}/start", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST "+libpodPrefix+"/containers/{id}/wait", f.wait)
	mux.HandleFunc("GET "+libpodPrefix+"/containers/{id}/logs", f.logs)
	mux.HandleFunc("POST "+libpodPrefix+"/containers/{id}/kill", f.kill)
	mux.HandleFunc("DELETE "+libpodPrefix+"/containers/{id}", f.remove)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		f.mu.Lock()
		f.requests = append(f.requests, libpodRequest{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Body: body})
		f.mu.Unlock()
		mux.ServeHTTP(w, r)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return f
}

// listenEngineSocket listens on a unix socket in a short temporary
// directory and returns its unix:// URL; where the host forbids binding a
// unix socket, as a sandbox may, it listens on loopback TCP and returns a
// tcp:// URL.
func listenEngineSocket(t *testing.T) (net.Listener, string) {
	t.Helper()
	path := filepath.Join(shortTempDir(t), "podman.sock")
	ln, err := net.Listen("unix", path)
	switch {
	case err == nil:
		return ln, "unix://" + path
	case errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES):
		t.Logf("binding a unix socket is not permitted here (%v); listening on loopback TCP", err)
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return ln, "tcp://" + ln.Addr().String()
	}
	t.Fatal(err)
	return nil, ""
}

// shortTempDir is a temporary directory whose path leaves room for a unix
// socket's name within the 104 bytes macOS allows.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "eng-")
	if err == nil && len(dir) > 60 {
		os.RemoveAll(dir)
		dir, err = os.MkdirTemp("/tmp", "eng-")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func libpodError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"cause": message, "message": message, "response": status})
}

func (f *fakeLibpod) imageExists(w http.ResponseWriter, r *http.Request) {
	name, ok := strings.CutSuffix(r.PathValue("name"), "/exists")
	if !ok {
		http.NotFound(w, r)
		return
	}
	f.mu.Lock()
	exists := f.images[name]
	f.mu.Unlock()
	if !exists {
		libpodError(w, http.StatusNotFound, "failed to find image "+name)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeLibpod) pull(w http.ResponseWriter, r *http.Request) {
	ref := r.URL.Query().Get("reference")
	f.mu.Lock()
	failure := f.pullError
	if failure == "" {
		f.images[ref] = true
	}
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	_ = enc.Encode(map[string]any{"stream": "Trying to pull " + ref + "...\n"})
	if failure != "" {
		_ = enc.Encode(map[string]any{"error": failure})
		return
	}
	_ = enc.Encode(map[string]any{"images": []string{"sha256:1"}, "id": "sha256:1"})
}

func (f *fakeLibpod) createVolume(w http.ResponseWriter, r *http.Request) {
	var body struct{ Name string }
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.volumes[body.Name] {
		libpodError(w, http.StatusConflict, "volume with name "+body.Name+" already exists: volume already exists")
		return
	}
	f.volumes[body.Name] = true
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"Name": body.Name})
}

func (f *fakeLibpod) removeVolume(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.volumes[name] {
		libpodError(w, http.StatusNotFound, "no volume with name "+name+" found: no such volume")
		return
	}
	delete(f.volumes, name)
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeLibpod) createContainer(w http.ResponseWriter, r *http.Request) {
	var spec map[string]any
	if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
		libpodError(w, http.StatusBadRequest, err.Error())
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createErr != 0 {
		libpodError(w, f.createErr, "something went wrong creating the container")
		return
	}
	f.created = append(f.created, spec)
	if f.createBad {
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, "created")
		return
	}
	id := "c" + strconv.Itoa(len(f.created))
	f.killed[id] = make(chan struct{})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Warnings": []string{}})
}

func (f *fakeLibpod) wait(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	hang, code := f.hang, f.exitCode
	killed := f.killed[r.PathValue("id")]
	f.mu.Unlock()
	if hang {
		select {
		case <-killed:
			code = 137
		case <-r.Context().Done():
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, "%d\n", code)
}

func (f *fakeLibpod) logs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("stdout") != "true" || q.Get("stderr") != "true" {
		libpodError(w, http.StatusBadRequest, "ask for both streams")
		return
	}
	f.mu.Lock()
	frames := slices.Clone(f.frames)
	f.mu.Unlock()
	for _, fr := range frames {
		header := make([]byte, 8)
		header[0] = fr.stream
		binary.BigEndian.PutUint32(header[4:], uint32(len(fr.data)))
		_, _ = w.Write(header)
		_, _ = io.WriteString(w, fr.data)
	}
}

func (f *fakeLibpod) kill(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	if ch, ok := f.killed[r.PathValue("id")]; ok {
		select {
		case <-ch:
		default:
			close(ch)
		}
	}
	f.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeLibpod) remove(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.removed = append(f.removed, r.PathValue("id"))
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `[{"Id":"`+r.PathValue("id")+`","Err":null}]`)
}

// calls returns "<METHOD> <path without the API prefix>" of every request.
func (f *fakeLibpod) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.requests {
		out = append(out, r.Method+" "+strings.TrimPrefix(r.Path, libpodPrefix))
	}
	return out
}

func (f *fakeLibpod) request(method, path string) (libpodRequest, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.requests {
		if r.Method == method && r.Path == libpodPrefix+path {
			return r, true
		}
	}
	return libpodRequest{}, false
}

func TestPodman_Ping(t *testing.T) {
	f := startFakeLibpod(t)
	if err := engine.NewPodman(f.url).Ping(context.Background()); err != nil {
		t.Fatalf("Ping of an engine that answers: %v", err)
	}
	if got := f.calls(); !slices.Equal(got, []string{"GET /_ping"}) {
		t.Fatalf("requests %v, want GET /_ping", got)
	}

	nobody := "unix://" + filepath.Join(shortTempDir(t), "nobody.sock")
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	go func() {
		for {
			c, err := silent.Accept()
			if err != nil {
				return
			}
			defer c.Close()
		}
	}()
	for _, socket := range []string{nobody, "tcp://" + silent.Addr().String(), "ftp://example.com/podman"} {
		t.Run(socket, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			err := engine.NewPodman(socket).Ping(ctx)
			if !errors.Is(err, engine.ErrUnreachable) || !strings.HasPrefix(err.Error(), "container engine unreachable: ") {
				t.Fatalf("Ping of %s: %v, want an error wrapping ErrUnreachable", socket, err)
			}
		})
	}
}

func TestPodman_RunPullsAMissingImageRunsAndRemovesTheContainer(t *testing.T) {
	f := startFakeLibpod(t)
	f.exitCode = 3
	f.frames = []frame{{1, "one\n"}, {2, "two\n"}, {1, "three\n"}}
	p := engine.NewPodman(f.url)
	res, err := p.Run(context.Background(), engine.RunSpec{
		Image:    "docker.io/library/alpine:3.21",
		Cmd:      []string{"sh", "-c", "test -f README.md"},
		Env:      map[string]string{"A": "1"},
		Volumes:  map[string]string{"vol-1": "/workspace"},
		Workdir:  "/workspace",
		Timeout:  10 * time.Second,
		CPUs:     1.5,
		MemoryMB: 256,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 3 || res.TimedOut || res.Output != "one\ntwo\nthree\n" {
		t.Fatalf("result %+v, want exit 3 and the output interleaved", res)
	}
	want := []string{
		"GET /images/docker.io/library/alpine:3.21/exists",
		"POST /images/pull",
		"POST /containers/create",
		"POST /containers/c1/start",
		"POST /containers/c1/wait",
		"GET /containers/c1/logs",
		"DELETE /containers/c1",
	}
	if got := f.calls(); !slices.Equal(got, want) {
		t.Fatalf("requests\n%v\nwant\n%v", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	pull, _ := f.request("POST", "/images/pull")
	if !strings.Contains(pull.Query, "reference=docker.io%2Flibrary%2Falpine%3A3.21") {
		t.Errorf("the pull's query %q does not name the image", pull.Query)
	}
	del, _ := f.request("DELETE", "/containers/c1")
	if !strings.Contains(del.Query, "force=true") {
		t.Errorf("the container was removed without force: %q", del.Query)
	}

	spec := f.created[0]
	got, _ := json.Marshal(map[string]any{
		"image": spec["image"], "command": spec["command"], "env": spec["env"],
		"work_dir": spec["work_dir"], "volumes": spec["volumes"], "resource_limits": spec["resource_limits"],
	})
	wantSpec := `{"command":["sh","-c","test -f README.md"],"env":{"A":"1"},"image":"docker.io/library/alpine:3.21",` +
		`"resource_limits":{"cpu":{"period":100000,"quota":150000},"memory":{"limit":268435456}},` +
		`"volumes":[{"Dest":"/workspace","Name":"vol-1"}],"work_dir":"/workspace"}`
	if string(got) != wantSpec {
		t.Fatalf("container spec\n%s\nwant\n%s", got, wantSpec)
	}
	for _, key := range []string{"mounts", "privileged", "devices"} {
		if _, ok := spec[key]; ok {
			t.Errorf("the container spec sets %s: %v", key, spec[key])
		}
	}
}

func TestPodman_RunUsesAnImageItHasWithoutPulling(t *testing.T) {
	f := startFakeLibpod(t)
	f.images["outpost-test-git"] = true
	res, err := engine.NewPodman(f.url).Run(context.Background(), engine.RunSpec{Image: "outpost-test-git", Cmd: []string{"true"}})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("Run: %+v, %v", res, err)
	}
	if slices.Contains(f.calls(), "POST /images/pull") {
		t.Fatalf("an image the engine has was pulled: %v", f.calls())
	}
	spec := f.created[0]
	for _, key := range []string{"resource_limits", "work_dir", "volumes"} {
		if _, ok := spec[key]; ok {
			t.Errorf("a spec without %s sets it: %v", key, spec[key])
		}
	}
}

func TestPodman_RunKeepsTheLastLinesOfOutput(t *testing.T) {
	f := startFakeLibpod(t)
	f.images["img"] = true
	var all strings.Builder
	for i := 1; i <= 230; i++ {
		fmt.Fprintf(&all, "%d\n", i)
	}
	f.frames = []frame{{1, all.String()}}
	res, err := engine.NewPodman(f.url).Run(context.Background(), engine.RunSpec{Image: "img", Cmd: []string{"seq", "1", "230"}})
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(res.Output, "\n"), "\n")
	if len(lines) != engine.OutputLines || lines[0] != "31" || lines[len(lines)-1] != "230" {
		t.Fatalf("output holds %d lines from %q to %q, want 200 from 31 to 230", len(lines), lines[0], lines[len(lines)-1])
	}
}

func TestPodman_RunTimesOut(t *testing.T) {
	f := startFakeLibpod(t)
	f.images["img"] = true
	f.hang = true
	start := time.Now()
	res, err := engine.NewPodman(f.url).Run(context.Background(), engine.RunSpec{Image: "img", Cmd: []string{"sleep", "30"}, Timeout: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut {
		t.Fatalf("result %+v, want TimedOut", res)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("the timed-out run took %v", took)
	}
	calls := f.calls()
	if !slices.Contains(calls, "POST /containers/c1/kill") || calls[len(calls)-1] != "DELETE /containers/c1" {
		t.Fatalf("the timed-out container was not killed and removed: %v", calls)
	}
}

func TestPodman_Volumes(t *testing.T) {
	f := startFakeLibpod(t)
	p := engine.NewPodman(f.url)
	ctx := context.Background()
	if err := p.CreateVolume(ctx, "outpost-check-1"); err != nil {
		t.Fatal(err)
	}
	create, _ := f.request("POST", "/volumes/create")
	var body map[string]any
	if err := json.Unmarshal(create.Body, &body); err != nil || body["Name"] != "outpost-check-1" {
		t.Fatalf("volume create body %s", create.Body)
	}
	err := p.CreateVolume(ctx, "outpost-check-1")
	if err == nil || errors.Is(err, engine.ErrUnreachable) || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("creating a volume twice: %v, want the engine's refusal", err)
	}
	if err := p.RemoveVolume(ctx, "outpost-check-1"); err != nil {
		t.Fatal(err)
	}
	if f.volumes["outpost-check-1"] {
		t.Fatal("the volume remains")
	}
	if err := p.RemoveVolume(ctx, "outpost-check-1"); err == nil || !strings.Contains(err.Error(), "no such volume") {
		t.Fatalf("removing a volume that does not exist: %v", err)
	}
}

func TestPodman_EngineErrors(t *testing.T) {
	t.Run("a failed pull", func(t *testing.T) {
		f := startFakeLibpod(t)
		f.pullError = "initializing source docker://nope: manifest unknown"
		_, err := engine.NewPodman(f.url).Run(context.Background(), engine.RunSpec{Image: "nope", Cmd: []string{"true"}})
		if err == nil || errors.Is(err, engine.ErrUnreachable) || !strings.Contains(err.Error(), "manifest unknown") {
			t.Fatalf("Run of an image that cannot be pulled: %v", err)
		}
		if slices.Contains(f.calls(), "POST /containers/create") {
			t.Fatal("a container was created after the pull failed")
		}
	})
	t.Run("a refused create", func(t *testing.T) {
		f := startFakeLibpod(t)
		f.images["img"] = true
		f.createErr = http.StatusInternalServerError
		_, err := engine.NewPodman(f.url).Run(context.Background(), engine.RunSpec{Image: "img", Cmd: []string{"true"}})
		if err == nil || errors.Is(err, engine.ErrUnreachable) || !strings.Contains(err.Error(), "something went wrong creating the container") {
			t.Fatalf("Run whose create the engine refused: %v", err)
		}
	})
	t.Run("an engine that stops answering", func(t *testing.T) {
		nobody := "unix://" + filepath.Join(shortTempDir(t), "nobody.sock")
		p := engine.NewPodman(nobody)
		ctx := context.Background()
		_, runErr := p.Run(ctx, engine.RunSpec{Image: "img", Cmd: []string{"true"}})
		for name, err := range map[string]error{
			"Run": runErr, "CreateVolume": p.CreateVolume(ctx, "v"), "RemoveVolume": p.RemoveVolume(ctx, "v"),
		} {
			if !errors.Is(err, engine.ErrUnreachable) {
				t.Errorf("%s of an engine nobody serves: %v, want ErrUnreachable", name, err)
			}
		}
	})
}

func TestPodman_RunRemovesAContainerWhoseIDItCannotRead(t *testing.T) {
	f := startFakeLibpod(t)
	f.images["outpost-test-git"] = true
	f.createBad = true
	_, err := engine.NewPodman(f.url).Run(context.Background(), engine.RunSpec{Image: "outpost-test-git", Cmd: []string{"true"}})
	if err == nil {
		t.Fatal("Run succeeded although the engine answered no container id")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.created) != 1 {
		t.Fatalf("%d containers created, want 1", len(f.created))
	}
	name, _ := f.created[0]["name"].(string)
	if name == "" || !slices.Contains(f.removed, name) {
		t.Fatalf("the container created as %q was not removed (removed: %v)", name, f.removed)
	}
}

func TestPodman_CancelledRunIsNotUnreachable(t *testing.T) {
	f := startFakeLibpod(t)
	f.images["outpost-test-git"] = true
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := engine.NewPodman(f.url).Run(cancelled, engine.RunSpec{Image: "outpost-test-git", Cmd: []string{"true"}})
	if !errors.Is(err, context.Canceled) || errors.Is(err, engine.ErrUnreachable) {
		t.Fatalf("Run with a cancelled context = %v, want context.Canceled and not unreachable", err)
	}
}
