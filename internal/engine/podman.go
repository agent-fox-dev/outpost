package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// apiBase is the libpod REST API's prefix: version 4.0.0, the lowest the
// Podman versions Outpost supports accept.
const apiBase = "http://podman/v4.0.0/libpod"

// cleanupTimeout bounds the requests that stop and remove a container after
// its run, which go on when the run's own context has ended.
const cleanupTimeout = 30 * time.Second

// Podman is an Engine speaking Podman's libpod REST API v4 over a socket.
type Podman struct {
	socket string
	client *http.Client
	// network and address are what the client dials; an exec's stream
	// dials them itself, to hold the connection it takes over.
	network, address string
	// err is the reason every call fails, for a socket URL Podman cannot
	// be reached at.
	err error
}

// NewPodman returns the engine at socket, a unix:///path or
// tcp://host:port URL; a bare path is taken as a unix socket. It makes no
// call: Ping checks that the engine answers.
func NewPodman(socket string) *Podman {
	p := &Podman{socket: socket}
	network, address, err := parseSocket(socket)
	if err != nil {
		p.err = unreachable(err.Error())
		return p
	}
	p.network, p.address = network, address
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	p.client = &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, address)
		},
		MaxIdleConns:    4,
		IdleConnTimeout: 30 * time.Second,
	}}
	return p
}

func parseSocket(socket string) (network, address string, err error) {
	switch {
	case strings.HasPrefix(socket, "/"):
		return "unix", socket, nil
	case strings.HasPrefix(socket, "unix://"):
		path := strings.TrimPrefix(socket, "unix://")
		if path == "" {
			return "", "", fmt.Errorf("engine socket %s names no path", socket)
		}
		return "unix", path, nil
	case strings.HasPrefix(socket, "tcp://"):
		u, err := url.Parse(socket)
		if err != nil || u.Host == "" {
			return "", "", fmt.Errorf("engine socket %s names no host", socket)
		}
		return "tcp", u.Host, nil
	}
	return "", "", fmt.Errorf("engine socket %s is neither unix:// nor tcp://", socket)
}

// apiError is an answer of the engine with an error status.
type apiError struct {
	status  int
	message string
}

func (e *apiError) Error() string {
	return "podman answered " + strconv.Itoa(e.status) + ": " + e.message
}

// do sends one request and returns the answer when its status is below
// 400; a failure to reach the engine wraps ErrUnreachable and an error
// status is an *apiError. The caller closes the body.
func (p *Podman) do(ctx context.Context, method, path string, query url.Values, body any) (*http.Response, error) {
	if p.err != nil {
		return nil, p.err
	}
	var rd io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(data)
	}
	u := apiBase + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			// The caller gave up; the engine is not at fault.
			return nil, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, unreachable("no answer from " + p.socket + " in time")
		}
		return nil, unreachable(err.Error())
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, &apiError{status: resp.StatusCode, message: errorMessage(data)}
	}
	return resp, nil
}

// call is do for a request whose answer's body is not needed.
func (p *Podman) call(ctx context.Context, method, path string, query url.Values, body any) error {
	resp, err := p.do(ctx, method, path, query, body)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.Body.Close()
}

// Ping checks that the engine answers its _ping.
func (p *Podman) Ping(ctx context.Context) error {
	return p.call(ctx, http.MethodGet, "/_ping", nil, nil)
}

// CreateVolume creates the named volume.
func (p *Podman) CreateVolume(ctx context.Context, name string) error {
	if err := p.call(ctx, http.MethodPost, "/volumes/create", nil, map[string]any{"Name": name}); err != nil {
		return fmt.Errorf("creating the volume %s: %w", name, err)
	}
	return nil
}

// RemoveVolume removes the named volume, even while a container that was
// removed with force still held it.
func (p *Podman) RemoveVolume(ctx context.Context, name string) error {
	if err := p.call(ctx, http.MethodDelete, "/volumes/"+url.PathEscape(name), url.Values{"force": {"true"}}, nil); err != nil {
		return fmt.Errorf("removing the volume %s: %w", name, err)
	}
	return nil
}

// Run pulls spec.Image when the engine lacks it, creates and starts the
// container, waits for it to exit or for spec.Timeout, reads its output and
// removes it. A run that times out is killed, removed and answered with
// TimedOut.
func (p *Podman) Run(ctx context.Context, spec RunSpec) (Result, error) {
	if err := p.ensureImage(ctx, spec.Image); err != nil {
		return Result{}, err
	}
	id, err := p.create(ctx, spec)
	if err != nil {
		return Result{}, err
	}
	// The container goes whatever happens from here, on a context of its
	// own, since the run's may have ended.
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		_ = p.call(cctx, http.MethodDelete, "/containers/"+url.PathEscape(id), url.Values{"force": {"true"}}, nil)
	}()
	if err := p.call(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/start", nil, nil); err != nil {
		return Result{}, fmt.Errorf("starting the container: %w", err)
	}

	waitCtx, cancel := ctx, context.CancelFunc(func() {})
	if spec.Timeout > 0 {
		waitCtx, cancel = context.WithTimeout(ctx, spec.Timeout)
	}
	code, err := p.wait(waitCtx, id)
	// A container that exited as the deadline passed has its exit code.
	timedOut := spec.Timeout > 0 && err != nil && errors.Is(waitCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	cancel()
	if timedOut {
		kctx, kcancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer kcancel()
		_ = p.call(kctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/kill", url.Values{"signal": {"SIGKILL"}}, nil)
		out, _ := p.logs(kctx, id)
		return Result{ExitCode: -1, Output: LastLines(out, OutputLines), TimedOut: true}, nil
	}
	if err != nil {
		return Result{}, fmt.Errorf("waiting for the container: %w", err)
	}
	out, err := p.logs(ctx, id)
	if err != nil {
		return Result{}, fmt.Errorf("reading the container's output: %w", err)
	}
	return Result{ExitCode: code, Output: LastLines(out, OutputLines)}, nil
}

// ensureImage pulls image unless the engine has it.
func (p *Podman) ensureImage(ctx context.Context, image string) error {
	err := p.call(ctx, http.MethodGet, "/images/"+escapeImage(image)+"/exists", nil, nil)
	var ae *apiError
	switch {
	case err == nil:
		return nil
	case !errors.As(err, &ae) || ae.status != http.StatusNotFound:
		return fmt.Errorf("looking for the image %s: %w", image, err)
	}
	resp, err := p.do(ctx, http.MethodPost, "/images/pull", url.Values{"reference": {image}, "quiet": {"true"}}, nil)
	if err != nil {
		return fmt.Errorf("pulling the image %s: %w", image, err)
	}
	defer resp.Body.Close()
	// The pull answers a stream of JSON reports; a failure is a report
	// with an error, under a status of 200.
	dec := json.NewDecoder(resp.Body)
	for {
		var report struct {
			Error string `json:"error"`
		}
		err := dec.Decode(&report)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("pulling the image %s: reading the engine's answer: %w", image, err)
		}
		if report.Error != "" {
			return fmt.Errorf("pulling the image %s: %s", image, report.Error)
		}
	}
}

// escapeImage escapes an image reference for a path, keeping the slashes
// that separate its parts, as libpod's routes take the name with them.
func escapeImage(image string) string {
	parts := strings.Split(image, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

// create creates the container of spec and returns its id. It runs with
// the engine's defaults, rootless on a rootless engine, with the limits the
// spec gives and nothing of the host mounted but the named volumes.
func (p *Podman) create(ctx context.Context, spec RunSpec) (string, error) {
	type namedVolume struct {
		Name string `json:"Name"`
		Dest string `json:"Dest"`
	}
	// The container is named, so that it can be removed even when the
	// engine's answer does not give its id.
	name := "outpost-run-" + uuid.NewString()
	body := map[string]any{
		"name":    name,
		"image":   spec.Image,
		"command": spec.Cmd,
		"labels":  map[string]string{"dev.outpost.run": "true"},
	}
	if len(spec.Env) > 0 {
		body["env"] = spec.Env
	}
	if spec.Workdir != "" {
		body["work_dir"] = spec.Workdir
	}
	if len(spec.Volumes) > 0 {
		vols := make([]namedVolume, 0, len(spec.Volumes))
		for name, dest := range spec.Volumes {
			vols = append(vols, namedVolume{Name: name, Dest: dest})
		}
		body["volumes"] = vols
	}
	if limits := resourceLimits(spec.CPUs, spec.MemoryMB); limits != nil {
		body["resource_limits"] = limits
	}
	return p.createContainer(ctx, name, body)
}

// resourceLimits is the resource_limits of a container with the limits
// given, nil for none.
func resourceLimits(cpus float64, memoryMB int) map[string]any {
	limits := map[string]any{}
	if cpus > 0 {
		const period = 100000
		limits["cpu"] = map[string]any{"period": period, "quota": int64(math.Round(cpus * period))}
	}
	if memoryMB > 0 {
		limits["memory"] = map[string]any{"limit": int64(memoryMB) << 20}
	}
	if len(limits) == 0 {
		return nil
	}
	return limits
}

// createContainer creates the container named name of body and returns
// its id; a container whose id the answer lacks is removed by name.
func (p *Podman) createContainer(ctx context.Context, name string, body map[string]any) (string, error) {
	resp, err := p.do(ctx, http.MethodPost, "/containers/create", nil, body)
	if err != nil {
		return "", fmt.Errorf("creating the container: %w", err)
	}
	defer resp.Body.Close()
	var created struct {
		ID string `json:"Id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil || created.ID == "" {
		p.removeQuietly(ctx, name)
		return "", fmt.Errorf("creating the container: the engine answered no id (%v)", err)
	}
	return created.ID, nil
}

// removeQuietly removes the container with force on a context of its own,
// since ctx may have ended, and ignores the answer.
func (p *Podman) removeQuietly(ctx context.Context, id string) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	_ = p.call(cctx, http.MethodDelete, "/containers/"+url.PathEscape(id), url.Values{"force": {"true"}}, nil)
}

// wait waits for the container to exit and returns its exit code.
func (p *Podman) wait(ctx context.Context, id string) (int, error) {
	resp, err := p.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/wait", nil, nil)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if err != nil {
		return 0, err
	}
	code, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0, fmt.Errorf("the engine answered %q for the exit code", data)
	}
	return code, nil
}

// logs reads the container's standard output and standard error, in the
// order written.
func (p *Podman) logs(ctx context.Context, id string) (string, error) {
	resp, err := p.do(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/logs",
		url.Values{"stdout": {"true"}, "stderr": {"true"}}, nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return "", err
	}
	return demux(data), nil
}

// demux joins the payloads of a multiplexed log stream, whose frames each
// start with an 8-byte header: the stream (1 stdout, 2 stderr) and three
// zero bytes, then the payload's length, big-endian. Data that is not such
// a stream is answered as it is.
func demux(data []byte) string {
	var out strings.Builder
	r := bufio.NewReader(bytes.NewReader(data))
	for {
		header := make([]byte, 8)
		n, err := io.ReadFull(r, header)
		if n == 0 && err != nil {
			return out.String()
		}
		if err != nil || header[0] > 2 || header[1] != 0 || header[2] != 0 || header[3] != 0 {
			return string(data)
		}
		size := binary.BigEndian.Uint32(header[4:])
		payload := make([]byte, size)
		if _, err := io.ReadFull(r, payload); err != nil {
			return string(data)
		}
		out.Write(payload)
	}
}

// EnsureVolume creates the named volume unless the engine has it.
func (p *Podman) EnsureVolume(ctx context.Context, name string) (bool, error) {
	err := p.call(ctx, http.MethodGet, "/volumes/"+url.PathEscape(name)+"/exists", nil, nil)
	var ae *apiError
	switch {
	case err == nil:
		return false, nil
	case !errors.As(err, &ae) || ae.status != http.StatusNotFound:
		return false, fmt.Errorf("looking for the volume %s: %w", name, err)
	}
	if err := p.call(ctx, http.MethodPost, "/volumes/create", nil, map[string]any{"Name": name}); err != nil {
		if errors.As(err, &ae) && ae.status == http.StatusConflict {
			// Created meanwhile: it exists, as asked.
			return false, nil
		}
		return false, fmt.Errorf("creating the volume %s: %w", name, err)
	}
	return true, nil
}

// waitForever is the main process of a container Start creates.
var waitForever = []string{"sleep", "infinity"}

// Start pulls spec.Image when the engine lacks it, then creates and starts
// the container: in a user namespace of its own (userns auto), not
// privileged, with no capability added, mounting only its named volumes,
// each with the option idmap so that its files keep the ids seen inside
// any container of the task, and with the spec's limits. A container that
// does not start is removed.
func (p *Podman) Start(ctx context.Context, spec ContainerSpec) (string, error) {
	type namedVolume struct {
		Name    string   `json:"Name"`
		Dest    string   `json:"Dest"`
		Options []string `json:"Options"`
	}
	if err := p.ensureImage(ctx, spec.Image); err != nil {
		return "", err
	}
	body := map[string]any{
		"name":       spec.Name,
		"image":      spec.Image,
		"command":    waitForever,
		"labels":     map[string]string{"dev.outpost.session": "true"},
		"userns":     map[string]any{"nsmode": "auto"},
		"privileged": false,
	}
	if spec.Network != "" {
		if err := p.ensureNetwork(ctx, spec.Network); err != nil {
			return "", err
		}
		body["netns"] = map[string]any{"nsmode": "bridge"}
		body["Networks"] = map[string]any{spec.Network: map[string]any{}}
	}
	if len(spec.Volumes) > 0 {
		vols := make([]namedVolume, 0, len(spec.Volumes))
		for _, name := range slices.Sorted(maps.Keys(spec.Volumes)) {
			vols = append(vols, namedVolume{Name: name, Dest: spec.Volumes[name], Options: []string{"idmap"}})
		}
		body["volumes"] = vols
	}
	if limits := resourceLimits(spec.CPUs, spec.MemoryMB); limits != nil {
		body["resource_limits"] = limits
	}
	id, err := p.createContainer(ctx, spec.Name, body)
	if err != nil {
		return "", err
	}
	if err := p.call(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/start", nil, nil); err != nil {
		p.removeQuietly(ctx, id)
		return "", fmt.Errorf("starting the container: %w", err)
	}
	return id, nil
}

// Stop stops the container id; its main process ignores the polite
// signal, so the engine kills it after a short grace.
func (p *Podman) Stop(ctx context.Context, id string) error {
	if err := p.call(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/stop", url.Values{"timeout": {"2"}}, nil); err != nil {
		return fmt.Errorf("stopping the container: %w", err)
	}
	return nil
}

// Remove removes the container id with force; one the engine does not
// know is no error.
func (p *Podman) Remove(ctx context.Context, id string) error {
	err := p.call(ctx, http.MethodDelete, "/containers/"+url.PathEscape(id), url.Values{"force": {"true"}}, nil)
	var ae *apiError
	if err == nil || errors.As(err, &ae) && ae.status == http.StatusNotFound {
		return nil
	}
	return fmt.Errorf("removing the container: %w", err)
}

// Exec runs spec.Cmd in the container id, with its standard streams
// attached over a connection the exec's start takes over. The engine
// starts every exec as the leader of a session and a process group of its
// own, which Kill ends. The command is not wrapped in setsid: setsid forks
// when its caller already leads a group, and the exec's own process would
// end at once, taking the attached streams with it.
//
// The pid the engine reports of an exec is the host's, which names no
// process inside the container, so the command runs behind a shell that
// writes its own pid, as the container sees it, to a file of the exec's
// own in /tmp, then execs the command in its place; Kill reads that file.
func (p *Podman) Exec(ctx context.Context, id string, spec ExecSpec) (Proc, error) {
	if len(spec.Cmd) == 0 {
		return nil, errors.New("no command to run")
	}
	pidFile := "/tmp/.outpost-exec-" + uuid.NewString()
	spec.Cmd = append([]string{"sh", "-c", writePid, pidFile}, spec.Cmd...)
	proc, err := p.exec(ctx, id, spec)
	if err != nil {
		return nil, err
	}
	proc.pidFile = pidFile
	return proc, nil
}

// writePid writes the shell's pid to the file $0 and runs the command
// line "$@" in the shell's place, keeping its pid.
const writePid = `{ echo $$ > "$0"; } 2>/dev/null; exec "$@"`

// killGroup kills the process group whose leader's pid the file $0 holds,
// and removes the file.
const killGroup = `p=$(cat "$0") || exit 1
case $p in ''|*[!0-9]*) echo "no pid in $0"; exit 1;; esac
kill -KILL -"$p" || kill -KILL "$p"; c=$?
rm -f "$0"
exit $c`

func (p *Podman) exec(ctx context.Context, id string, spec ExecSpec) (*podmanProc, error) {
	if len(spec.Cmd) == 0 {
		return nil, errors.New("no command to run")
	}
	body := map[string]any{
		"AttachStdin":  true,
		"AttachStdout": true,
		"AttachStderr": true,
		"Tty":          spec.TTY,
		"Cmd":          spec.Cmd,
	}
	if len(spec.Env) > 0 {
		env := make([]string, 0, len(spec.Env))
		for _, k := range slices.Sorted(maps.Keys(spec.Env)) {
			env = append(env, k+"="+spec.Env[k])
		}
		body["Env"] = env
	}
	if spec.Workdir != "" {
		body["WorkingDir"] = spec.Workdir
	}
	if spec.User != "" {
		body["User"] = spec.User
	}
	resp, err := p.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/exec", nil, body)
	if err != nil {
		return nil, fmt.Errorf("creating the exec: %w", err)
	}
	var created struct {
		ID string `json:"Id"`
	}
	err = json.NewDecoder(resp.Body).Decode(&created)
	resp.Body.Close()
	if err != nil || created.ID == "" {
		return nil, fmt.Errorf("creating the exec: the engine answered no id (%v)", err)
	}
	conn, stream, err := p.upgrade(ctx, "/exec/"+url.PathEscape(created.ID)+"/start", map[string]any{"Detach": false, "Tty": spec.TTY})
	if err != nil {
		return nil, fmt.Errorf("starting the exec: %w", err)
	}
	return newPodmanProc(p, id, created.ID, conn, stream, spec.MergeStderr, spec.TTY), nil
}

// upgrade sends a request asking the engine to take the connection over,
// as an attached exec start does, and returns the connection and the
// stream to read from it. ctx bounds the request, not the stream.
func (p *Podman) upgrade(ctx context.Context, path string, body any) (net.Conn, io.Reader, error) {
	if p.err != nil {
		return nil, nil, p.err
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, nil, err
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(ctx, p.network, p.address)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, unreachable(err.Error())
	}
	// Ending ctx before the answer aborts the request.
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	fail := func(err error) (net.Conn, io.Reader, error) {
		stop()
		conn.Close()
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, err
	}
	req, err := http.NewRequest(http.MethodPost, apiBase+path, bytes.NewReader(data))
	if err != nil {
		return fail(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "tcp")
	if err := req.Write(conn); err != nil {
		return fail(unreachable(err.Error()))
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return fail(unreachable(err.Error()))
	}
	if resp.StatusCode >= 400 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return fail(&apiError{status: resp.StatusCode, message: errorMessage(msg)})
	}
	if !stop() {
		// ctx ended as the answer came.
		conn.Close()
		return nil, nil, ctx.Err()
	}
	if resp.StatusCode == http.StatusSwitchingProtocols {
		return conn, br, nil
	}
	// An engine that did not switch protocols sends the stream as the
	// answer's body.
	return conn, resp.Body, nil
}

// errorMessage is the message of an error answer's body: its JSON
// envelope's message or cause, else the body itself.
func errorMessage(data []byte) string {
	var envelope struct {
		Message string `json:"message"`
		Cause   string `json:"cause"`
	}
	if json.Unmarshal(data, &envelope) == nil && (envelope.Message != "" || envelope.Cause != "") {
		if envelope.Message != "" {
			return envelope.Message
		}
		return envelope.Cause
	}
	return strings.TrimSpace(string(data))
}

// podmanProc is an exec of a Podman engine: its multiplexed stream is
// split onto pipes for standard output and standard error.
type podmanProc struct {
	p         *Podman
	container string
	id        string
	pidFile   string // where the exec wrote its pid; see Exec
	conn      net.Conn
	stdin     *connStdin
	stdout    *io.PipeReader
	stderr    *io.PipeReader
	tty       bool          // the exec runs on a terminal: its stream is raw
	ended     chan struct{} // closed when the stream ended

	waitOnce sync.Once
	code     int
	err      error
}

func newPodmanProc(p *Podman, container, id string, conn net.Conn, stream io.Reader, merge, tty bool) *podmanProc {
	proc := &podmanProc{p: p, container: container, id: id, conn: conn, stdin: &connStdin{conn: conn}, tty: tty, ended: make(chan struct{})}
	outR, outW := io.Pipe()
	proc.stdout = outR
	if tty {
		// A terminal's stream is not multiplexed: it is the terminal's
		// output as written.
		go func() {
			defer close(proc.ended)
			_, err := io.Copy(unread{outW}, stream)
			if errors.Is(err, net.ErrClosed) {
				err = nil
			}
			_ = outW.CloseWithError(err)
			conn.Close()
		}()
		return proc
	}
	errW := outW
	if !merge {
		var errR *io.PipeReader
		errR, errW = io.Pipe()
		proc.stderr = errR
	}
	go func() {
		defer close(proc.ended)
		err := demuxStream(stream, outW, errW)
		_ = outW.CloseWithError(err)
		_ = errW.CloseWithError(err)
		conn.Close()
	}()
	return proc
}

// demuxStream copies a multiplexed stream's frames to stdout (stream 1)
// and stderr (stream 2) until it ends; its end is no error. A stream
// nobody reads any more is skipped.
func demuxStream(r io.Reader, stdout, stderr io.Writer) error {
	stdout, stderr = unread{stdout}, unread{stderr}
	header := make([]byte, 8)
	for {
		if _, err := io.ReadFull(r, header); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		size := int64(binary.BigEndian.Uint32(header[4:]))
		dst := io.Discard
		switch header[0] {
		case 1:
			dst = stdout
		case 2:
			dst = stderr
		}
		if _, err := io.CopyN(dst, r, size); err != nil {
			return err
		}
	}
}

// unread is a writer onto a pipe that takes what is written once its
// reader has closed it, so that the other stream goes on.
type unread struct{ w io.Writer }

func (u unread) Write(p []byte) (int, error) {
	n, err := u.w.Write(p)
	if errors.Is(err, io.ErrClosedPipe) {
		return len(p), nil
	}
	return n, err
}

func (pp *podmanProc) Stdin() io.WriteCloser { return pp.stdin }
func (pp *podmanProc) Stdout() io.Reader     { return pp.stdout }
func (pp *podmanProc) Stderr() io.Reader {
	if pp.stderr == nil {
		return nil
	}
	return pp.stderr
}

// execState is what the engine says of an exec.
type execState struct {
	Running  bool `json:"Running"`
	ExitCode int  `json:"ExitCode"`
	Pid      int  `json:"Pid"`
}

func (pp *podmanProc) inspect(ctx context.Context) (execState, error) {
	var st execState
	resp, err := pp.p.do(ctx, http.MethodGet, "/exec/"+url.PathEscape(pp.id)+"/json", nil, nil)
	if err != nil {
		return st, err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return st, fmt.Errorf("reading the exec's state: %w", err)
	}
	return st, nil
}

// Wait waits for the stream to end, then asks the engine for the exec's
// exit code, once it no longer runs.
func (pp *podmanProc) Wait() (int, error) {
	pp.waitOnce.Do(func() {
		<-pp.ended
		ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		defer cancel()
		for {
			st, err := pp.inspect(ctx)
			if err != nil {
				pp.err = fmt.Errorf("waiting for the exec: %w", err)
				return
			}
			if !st.Running {
				pp.code = st.ExitCode
				return
			}
			select {
			case <-ctx.Done():
				pp.err = errors.New("waiting for the exec: it still runs after its output ended")
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	})
	return pp.code, pp.err
}

// Kill kills the exec's process group with a root exec of kill, which
// reads the group's pid from the file the exec wrote (see Exec); an exec
// that no longer runs is left alone.
func (pp *podmanProc) Kill() error {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	st, err := pp.inspect(ctx)
	if err != nil {
		return fmt.Errorf("killing the exec: %w", err)
	}
	if !st.Running {
		return nil
	}
	if pp.pidFile == "" {
		return errors.New("killing the exec: it has no pid file")
	}
	kill, err := pp.p.exec(ctx, pp.container, ExecSpec{
		Cmd:         []string{"sh", "-c", killGroup, pp.pidFile},
		User:        "root",
		MergeStderr: true,
	})
	if err != nil {
		return fmt.Errorf("killing the exec: %w", err)
	}
	_ = kill.Stdin().Close()
	out, _ := io.ReadAll(kill.Stdout())
	code, err := kill.Wait()
	if err != nil {
		return fmt.Errorf("killing the exec: %w", err)
	}
	if code != 0 {
		if st, err := pp.inspect(ctx); err == nil && !st.Running {
			return nil
		}
		return fmt.Errorf("killing the exec: kill exited %d: %s", code, strings.TrimSpace(string(out)))
	}
	return nil
}

// connStdin is an exec's standard input on its connection: closing it
// closes the connection's writing half, which the engine passes on as the
// end of the input, while the output goes on.
type connStdin struct {
	conn net.Conn
}

func (c *connStdin) Write(p []byte) (int, error) { return c.conn.Write(p) }

func (c *connStdin) Close() error {
	if cw, ok := c.conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// ensureNetwork creates the network name unless it exists.
func (p *Podman) ensureNetwork(ctx context.Context, name string) error {
	err := p.call(ctx, http.MethodGet, "/networks/"+url.PathEscape(name)+"/exists", nil, nil)
	var ae *apiError
	if err == nil {
		return nil
	}
	if !errors.As(err, &ae) || ae.status != http.StatusNotFound {
		return fmt.Errorf("finding the network %s: %w", name, err)
	}
	err = p.call(ctx, http.MethodPost, "/networks/create", nil, map[string]any{"name": name})
	if errors.As(err, &ae) && ae.status == http.StatusConflict {
		// Created meanwhile by another start.
		return nil
	}
	if err != nil {
		return fmt.Errorf("creating the network %s: %w", name, err)
	}
	return nil
}

// Address answers the container's address on its network, with the port:
// the address of its one network with an address, the first by name when
// it has several.
func (p *Podman) Address(ctx context.Context, id string, port int) (string, error) {
	resp, err := p.do(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/json", nil, nil)
	if err != nil {
		return "", fmt.Errorf("inspecting the container: %w", err)
	}
	defer resp.Body.Close()
	var inspect struct {
		State struct {
			Running bool `json:"Running"`
		} `json:"State"`
		NetworkSettings struct {
			Networks map[string]struct {
				IPAddress string `json:"IPAddress"`
			} `json:"Networks"`
		} `json:"NetworkSettings"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&inspect); err != nil {
		return "", fmt.Errorf("inspecting the container: %w", err)
	}
	if !inspect.State.Running {
		return "", fmt.Errorf("container %s is not running", id)
	}
	for _, name := range slices.Sorted(maps.Keys(inspect.NetworkSettings.Networks)) {
		if ip := inspect.NetworkSettings.Networks[name].IPAddress; ip != "" {
			return net.JoinHostPort(ip, strconv.Itoa(port)), nil
		}
	}
	return "", fmt.Errorf("container %s has no address on a network", id)
}

// Resize sets the size of the exec's terminal through the engine.
func (pp *podmanProc) Resize(cols, rows int) error {
	if !pp.tty {
		return errors.New("the exec has no terminal")
	}
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	q := url.Values{"w": {strconv.Itoa(cols)}, "h": {strconv.Itoa(rows)}}
	if err := pp.p.call(ctx, http.MethodPost, "/exec/"+url.PathEscape(pp.id)+"/resize", q, nil); err != nil {
		return fmt.Errorf("resizing the exec's terminal: %w", err)
	}
	return nil
}
