package engine_test

import (
	"bufio"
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
	startErr  int  // a status to answer containers/{id}/start with

	execs    []*fakeExec // in the order created; exec i has the id "e<i+1>"
	execRun  func(e *fakeExec, stdin io.Reader, write func(stream byte, data string)) int
	missing  map[string]bool // containers that answer 404
	runEnded chan string     // the id of each exec whose run ended
}

// fakeExec is one exec created in the fake engine.
type fakeExec struct {
	id        string
	container string
	body      map[string]any
	pid       int
	killed    chan struct{}

	mu       sync.Mutex
	running  bool
	exitCode int
}

// frame is one write of a container: stream 1 is stdout, 2 is stderr.
type frame struct {
	stream byte
	data   string
}

const libpodPrefix = "/v4.0.0/libpod"

func startFakeLibpod(t *testing.T) *fakeLibpod {
	t.Helper()
	f := &fakeLibpod{images: map[string]bool{}, volumes: map[string]bool{}, killed: map[string]chan struct{}{},
		missing: map[string]bool{}, runEnded: make(chan string, 16)}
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
		f.mu.Lock()
		status := f.startErr
		f.mu.Unlock()
		if status != 0 {
			libpodError(w, status, "crun: cannot start the container")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET "+libpodPrefix+"/volumes/{name}/exists", f.volumeExists)
	mux.HandleFunc("POST "+libpodPrefix+"/containers/{id}/stop", f.stop)
	mux.HandleFunc("POST "+libpodPrefix+"/containers/{id}/exec", f.createExec)
	mux.HandleFunc("POST "+libpodPrefix+"/exec/{id}/start", f.startExec)
	mux.HandleFunc("GET "+libpodPrefix+"/exec/{id}/json", f.inspectExec)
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
	missing := f.missing[r.PathValue("id")]
	if !missing {
		f.removed = append(f.removed, r.PathValue("id"))
	}
	f.mu.Unlock()
	if missing {
		libpodError(w, http.StatusNotFound, "no container with name or ID \""+r.PathValue("id")+"\" found: no such container")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `[{"Id":"`+r.PathValue("id")+`","Err":null}]`)
}

func (f *fakeLibpod) volumeExists(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	exists := f.volumes[r.PathValue("name")]
	f.mu.Unlock()
	if !exists {
		libpodError(w, http.StatusNotFound, "no such volume")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeLibpod) stop(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	missing := f.missing[r.PathValue("id")]
	f.mu.Unlock()
	if missing {
		libpodError(w, http.StatusNotFound, "no such container")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeLibpod) createExec(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		libpodError(w, http.StatusBadRequest, err.Error())
		return
	}
	f.mu.Lock()
	e := &fakeExec{id: "e" + strconv.Itoa(len(f.execs)+1), container: r.PathValue("id"), body: body,
		pid: 4241 + len(f.execs) + 1, killed: make(chan struct{})}
	f.execs = append(f.execs, e)
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"Id": e.id})
}

// exec returns the exec of the id, or nil.
func (f *fakeLibpod) exec(id string) *fakeExec {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range f.execs {
		if e.id == id {
			return e
		}
	}
	return nil
}

// startExec answers an exec start as libpod does when asked to upgrade: it
// takes the connection over, reads the exec's standard input from it and
// writes its output in multiplexed frames. A root exec of kill, given the
// pid file of an exec (see Podman.Exec), kills that exec.
func (f *fakeLibpod) startExec(w http.ResponseWriter, r *http.Request) {
	e := f.exec(r.PathValue("id"))
	if e == nil {
		libpodError(w, http.StatusNotFound, "no such exec session")
		return
	}
	if r.Header.Get("Upgrade") != "tcp" || !strings.EqualFold(r.Header.Get("Connection"), "Upgrade") {
		libpodError(w, http.StatusBadRequest, "the fake engine answers only upgraded exec starts")
		return
	}
	conn, buf, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, "HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
	e.mu.Lock()
	e.running = true
	e.mu.Unlock()
	var wmu sync.Mutex
	write := func(stream byte, data string) {
		wmu.Lock()
		defer wmu.Unlock()
		header := make([]byte, 8)
		header[0] = stream
		binary.BigEndian.PutUint32(header[4:], uint32(len(data)))
		_, _ = conn.Write(append(header, data...))
	}
	var code int
	cmd, _ := e.body["Cmd"].([]any)
	if len(cmd) == 4 && strings.Contains(fmt.Sprint(cmd[2]), "kill -KILL") {
		for _, other := range f.snapshotExecs() {
			if theirs, _ := other.body["Cmd"].([]any); other != e && len(theirs) > 3 && theirs[3] == cmd[3] {
				close(other.killed)
			}
		}
	} else {
		f.mu.Lock()
		run := f.execRun
		f.mu.Unlock()
		if run == nil {
			run = echoExec
		}
		code = run(e, buf.Reader, write)
	}
	e.mu.Lock()
	e.running, e.exitCode = false, code
	e.mu.Unlock()
	f.runEnded <- e.id
}

func (f *fakeLibpod) snapshotExecs() []*fakeExec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.execs)
}

// echoExec writes each line of its standard input back on standard
// output, then "bye" on standard error, and exits 5.
func echoExec(_ *fakeExec, stdin io.Reader, write func(byte, string)) int {
	data, _ := io.ReadAll(stdin)
	write(1, string(data))
	write(2, "bye\n")
	return 5
}

// hangExec runs until it is killed, and exits 137.
func hangExec(e *fakeExec, _ io.Reader, write func(byte, string)) int {
	write(1, "started\n")
	<-e.killed
	return 137
}

func (f *fakeLibpod) inspectExec(w http.ResponseWriter, r *http.Request) {
	e := f.exec(r.PathValue("id"))
	if e == nil {
		libpodError(w, http.StatusNotFound, "no such exec session")
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	pid := e.pid
	if !e.running {
		pid = 0
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ID": e.id, "Running": e.running, "ExitCode": e.exitCode, "Pid": pid})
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

func TestPodman_StartCreatesAnIsolatedContainer(t *testing.T) {
	f := startFakeLibpod(t)
	p := engine.NewPodman(f.url)
	id, err := p.Start(context.Background(), engine.ContainerSpec{
		Name:     "outpost-task-7",
		Image:    "registry.test/outpost/ws:1",
		Volumes:  map[string]string{"outpost-task-7": "/outpost"},
		CPUs:     2,
		MemoryMB: 4096,
	})
	if err != nil {
		t.Fatal(err)
	}
	if id != "c1" {
		t.Fatalf("Start answered the id %q, want the engine's c1", id)
	}
	want := []string{
		"GET /images/registry.test/outpost/ws:1/exists",
		"POST /images/pull",
		"POST /containers/create",
		"POST /containers/c1/start",
	}
	if got := f.calls(); !slices.Equal(got, want) {
		t.Fatalf("requests\n%v\nwant\n%v", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	spec := f.created[0]
	got, _ := json.Marshal(spec)
	var body map[string]any
	_ = json.Unmarshal(got, &body)
	delete(body, "labels")
	got, _ = json.Marshal(body)
	wantSpec := `{"command":["sleep","infinity"],"image":"registry.test/outpost/ws:1","name":"outpost-task-7","privileged":false,` +
		`"resource_limits":{"cpu":{"period":100000,"quota":200000},"memory":{"limit":4294967296}},` +
		`"userns":{"nsmode":"auto"},"volumes":[{"Dest":"/outpost","Name":"outpost-task-7","Options":["idmap"]}]}`
	if string(got) != wantSpec {
		t.Fatalf("container spec\n%s\nwant\n%s", got, wantSpec)
	}

	t.Run("a failed pull", func(t *testing.T) {
		f := startFakeLibpod(t)
		f.pullError = "initializing source docker://registry.test/nope:1: manifest unknown"
		_, err := engine.NewPodman(f.url).Start(context.Background(), engine.ContainerSpec{Name: "outpost-task-1", Image: "registry.test/nope:1"})
		if err == nil || !strings.Contains(err.Error(), "manifest unknown") {
			t.Fatalf("Start of an image that cannot be pulled: %v, want the pull's message", err)
		}
		if slices.Contains(f.calls(), "POST /containers/create") {
			t.Fatal("a container was created after the pull failed")
		}
	})
	t.Run("fractions of a processor", func(t *testing.T) {
		for cpus, quota := range map[float64]float64{1.5: 150000, 0.29: 29000, 0.5: 50000} {
			f := startFakeLibpod(t)
			f.images["img"] = true
			if _, err := engine.NewPodman(f.url).Start(context.Background(), engine.ContainerSpec{Name: "outpost-task-1", Image: "img", CPUs: cpus}); err != nil {
				t.Fatal(err)
			}
			got, _ := json.Marshal(f.created[0])
			var body struct {
				Limits struct {
					CPU struct{ Period, Quota float64 } `json:"cpu"`
				} `json:"resource_limits"`
			}
			if err := json.Unmarshal(got, &body); err != nil || body.Limits.CPU.Period != 100000 || body.Limits.CPU.Quota != quota {
				t.Fatalf("%v processors gave the limits %s, want the quota %v in each period of 100000", cpus, got, quota)
			}
		}
	})
	t.Run("a refused start", func(t *testing.T) {
		f := startFakeLibpod(t)
		f.images["img"] = true
		f.startErr = http.StatusInternalServerError
		_, err := engine.NewPodman(f.url).Start(context.Background(), engine.ContainerSpec{Name: "outpost-task-1", Image: "img"})
		if err == nil || !strings.Contains(err.Error(), "crun: cannot start the container") {
			t.Fatalf("Start the engine refused: %v, want its message", err)
		}
		if !slices.Contains(f.removed, "c1") {
			t.Fatalf("the container that did not start was not removed: %v", f.calls())
		}
	})
}

func TestPodman_EnsureVolumeKeepsAnExistingOne(t *testing.T) {
	f := startFakeLibpod(t)
	p := engine.NewPodman(f.url)
	ctx := context.Background()
	created, err := p.EnsureVolume(ctx, "outpost-task-1")
	if err != nil || !created {
		t.Fatalf("EnsureVolume of a new volume: %v, %v", created, err)
	}
	created, err = p.EnsureVolume(ctx, "outpost-task-1")
	if err != nil || created {
		t.Fatalf("EnsureVolume of an existing volume: %v, %v, want it kept", created, err)
	}
	want := []string{"GET /volumes/outpost-task-1/exists", "POST /volumes/create", "GET /volumes/outpost-task-1/exists"}
	if got := f.calls(); !slices.Equal(got, want) {
		t.Fatalf("requests %v, want %v", got, want)
	}
}

func TestPodman_ExecStreamsAndWaits(t *testing.T) {
	f := startFakeLibpod(t)
	p := engine.NewPodman(f.url)
	ctx := context.Background()
	proc, err := p.Exec(ctx, "c1", engine.ExecSpec{
		Cmd:     []string{"sh", "-c", "cat; echo bye >&2; exit 5"},
		Env:     map[string]string{"HOME": "/outpost/home", "A": "1"},
		Workdir: "/outpost/repo",
		User:    "1000:1000",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(proc.Stdin(), "hello\n"); err != nil {
		t.Fatal(err)
	}
	if err := proc.Stdin().Close(); err != nil {
		t.Fatal(err)
	}
	var stderr []byte
	done := make(chan struct{})
	go func() { defer close(done); stderr, _ = io.ReadAll(proc.Stderr()) }()
	stdout, _ := io.ReadAll(proc.Stdout())
	<-done
	if string(stdout) != "hello\n" || string(stderr) != "bye\n" {
		t.Fatalf("standard output %q and error %q, want hello and bye", stdout, stderr)
	}
	code, err := proc.Wait()
	if err != nil || code != 5 {
		t.Fatalf("Wait: %d, %v, want the exec's exit code 5", code, err)
	}

	create, _ := f.request("POST", "/containers/c1/exec")
	var body map[string]any
	_ = json.Unmarshal(create.Body, &body)
	cmd, _ := body["Cmd"].([]any)
	delete(body, "Cmd")
	got, _ := json.Marshal(body)
	wantBody := `{"AttachStderr":true,"AttachStdin":true,"AttachStdout":true,` +
		`"Env":["A=1","HOME=/outpost/home"],"Tty":false,"User":"1000:1000","WorkingDir":"/outpost/repo"}`
	if string(got) != wantBody {
		t.Fatalf("exec create body\n%s\nwant\n%s", got, wantBody)
	}
	// The command runs behind a shell that writes its pid to a file of
	// its own, then execs it.
	if len(cmd) != 7 || cmd[0] != "sh" || cmd[1] != "-c" || !strings.Contains(fmt.Sprint(cmd[2]), `exec "$@"`) ||
		!strings.HasPrefix(fmt.Sprint(cmd[3]), "/tmp/.outpost-exec-") ||
		fmt.Sprint(cmd[4:]) != fmt.Sprint([]any{"sh", "-c", "cat; echo bye >&2; exit 5"}) {
		t.Fatalf("exec command %q, want the pid-writing shell, its pid file and the command", cmd)
	}
	start, _ := f.request("POST", "/exec/e1/start")
	if err := json.Unmarshal(start.Body, &body); err != nil || body["Detach"] != false || body["Tty"] != false {
		t.Fatalf("exec start body %s, want attached without a terminal", start.Body)
	}

	merged, err := p.Exec(ctx, "c1", engine.ExecSpec{Cmd: []string{"sh", "-c", "echo hi"}, MergeStderr: true})
	if err != nil {
		t.Fatal(err)
	}
	_ = merged.Stdin().Close()
	if merged.Stderr() != nil {
		t.Fatal("a merged exec has a standard error of its own")
	}
	if out, _ := io.ReadAll(merged.Stdout()); string(out) != "bye\n" {
		t.Fatalf("a merged exec's output %q, want standard error on it", out)
	}
	if code, _ := merged.Wait(); code != 5 {
		t.Fatalf("a merged exec's exit code %d", code)
	}
}

func TestPodman_ExecKillEndsTheProcessGroup(t *testing.T) {
	f := startFakeLibpod(t)
	f.execRun = hangExec
	p := engine.NewPodman(f.url)
	proc, err := p.Exec(context.Background(), "c1", engine.ExecSpec{Cmd: []string{"claude", "-p"}, User: "1000:1000"})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = io.Copy(io.Discard, proc.Stderr()) }()
	out := bufio.NewReader(proc.Stdout())
	if line, err := out.ReadString('\n'); err != nil || line != "started\n" {
		t.Fatalf("the exec's first output %q, %v", line, err)
	}
	if err := proc.Kill(); err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, out)
	if code, err := proc.Wait(); err != nil || code != 137 {
		t.Fatalf("Wait after Kill: %d, %v, want 137", code, err)
	}
	if !slices.Contains(f.calls(), "GET /exec/e1/json") {
		t.Fatalf("Kill did not ask whether the exec runs: %v", f.calls())
	}
	execs := f.snapshotExecs()
	if len(execs) != 2 {
		t.Fatalf("%d execs, want the agent's and the kill", len(execs))
	}
	agentCmd, _ := execs[0].body["Cmd"].([]any)
	killCmd, _ := execs[1].body["Cmd"].([]any)
	if execs[1].body["User"] != "root" || len(killCmd) != 4 || killCmd[0] != "sh" || killCmd[1] != "-c" ||
		!strings.Contains(fmt.Sprint(killCmd[2]), `kill -KILL -"$p"`) || killCmd[3] != agentCmd[3] {
		t.Fatalf("the kill exec %q as %v, want a root kill of the group in the agent's pid file %v", killCmd, execs[1].body["User"], agentCmd[3])
	}
}

func TestPodman_StopAndRemove(t *testing.T) {
	f := startFakeLibpod(t)
	f.missing["gone"] = true
	p := engine.NewPodman(f.url)
	ctx := context.Background()
	if err := p.Stop(ctx, "c1"); err != nil {
		t.Fatal(err)
	}
	if err := p.Remove(ctx, "c1"); err != nil {
		t.Fatal(err)
	}
	if err := p.Remove(ctx, "gone"); err != nil {
		t.Fatalf("removing a container that does not exist: %v, want no error", err)
	}
	if err := p.Stop(ctx, "gone"); err == nil || !strings.Contains(err.Error(), "no such container") {
		t.Fatalf("stopping a container that does not exist: %v", err)
	}
	want := []string{"POST /containers/c1/stop", "DELETE /containers/c1", "DELETE /containers/gone", "POST /containers/gone/stop"}
	if got := f.calls(); !slices.Equal(got, want) {
		t.Fatalf("requests %v, want %v", got, want)
	}
	del, _ := f.request("DELETE", "/containers/c1")
	if !strings.Contains(del.Query, "force=true") {
		t.Fatalf("the container was removed without force: %q", del.Query)
	}
	nobody := engine.NewPodman("unix://" + filepath.Join(shortTempDir(t), "nobody.sock"))
	_, startErr := nobody.Start(ctx, engine.ContainerSpec{Name: "n", Image: "img"})
	_, execErr := nobody.Exec(ctx, "c1", engine.ExecSpec{Cmd: []string{"true"}})
	_, ensureErr := nobody.EnsureVolume(ctx, "v")
	for name, err := range map[string]error{"Start": startErr, "Exec": execErr, "EnsureVolume": ensureErr, "Stop": nobody.Stop(ctx, "c1"), "Remove": nobody.Remove(ctx, "c1")} {
		if !errors.Is(err, engine.ErrUnreachable) {
			t.Errorf("%s of an engine nobody serves: %v, want ErrUnreachable", name, err)
		}
	}
}
