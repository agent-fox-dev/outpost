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
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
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
		var envelope struct {
			Message string `json:"message"`
			Cause   string `json:"cause"`
		}
		msg := strings.TrimSpace(string(data))
		if json.Unmarshal(data, &envelope) == nil && (envelope.Message != "" || envelope.Cause != "") {
			msg = envelope.Message
			if msg == "" {
				msg = envelope.Cause
			}
		}
		return nil, &apiError{status: resp.StatusCode, message: msg}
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
	limits := map[string]any{}
	if spec.CPUs > 0 {
		const period = 100000
		limits["cpu"] = map[string]any{"period": period, "quota": int64(spec.CPUs * period)}
	}
	if spec.MemoryMB > 0 {
		limits["memory"] = map[string]any{"limit": int64(spec.MemoryMB) << 20}
	}
	if len(limits) > 0 {
		body["resource_limits"] = limits
	}
	resp, err := p.do(ctx, http.MethodPost, "/containers/create", nil, body)
	if err != nil {
		return "", fmt.Errorf("creating the container: %w", err)
	}
	defer resp.Body.Close()
	var created struct {
		ID string `json:"Id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil || created.ID == "" {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		_ = p.call(cctx, http.MethodDelete, "/containers/"+url.PathEscape(name), url.Values{"force": {"true"}}, nil)
		return "", fmt.Errorf("creating the container: the engine answered no id (%v)", err)
	}
	return created.ID, nil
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
