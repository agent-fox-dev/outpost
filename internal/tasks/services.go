package tasks

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"go.yaml.in/yaml/v4"

	"github.com/agent-fox-dev/outpost/internal/agent"
	"github.com/agent-fox-dev/outpost/internal/engine"
)

// ServicesFile is the repository's file declaring its services.
const ServicesFile = ".agents/services.yaml"

// ServicesLogDir is where each service's output goes, as <name>.log.
const ServicesLogDir = agent.Home + "/.outpost/services"

// ServiceReadyWait bounds how long a start waits for the declared ports of
// its services to accept a connection before the agent runs; a service
// that is not listening by then is left to come up on its own.
const ServiceReadyWait = 5 * time.Second

// serviceName is the rule of a service's name.
var serviceName = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)

// Service is a service .agents/services.yaml declares: its name, the
// command run with sh -c, and its port, 0 for none.
type Service struct {
	Name    string `json:"name"`
	Command string `json:"command"`
	Port    int    `json:"port"`
}

// ServiceView is a service as the API answers it.
type ServiceView struct {
	Name    string `json:"name"`
	Port    *int   `json:"port"`
	Running bool   `json:"running"`
}

// serviceSet is the services the runner started in a task's container.
type serviceSet struct {
	containerID string
	alive       map[string]bool
	procs       []engine.Proc
}

// stopServices ends the services the runner started for task n.
func (r *Runner) stopServices(n int64) {
	r.mu.Lock()
	set := r.services[n]
	delete(r.services, n)
	r.mu.Unlock()
	if set == nil {
		return
	}
	for _, p := range set.procs {
		_ = p.Kill()
	}
}

// parseServices reads a services.yaml: the services it declares in order,
// or the problem that makes it start none.
func parseServices(data []byte) ([]Service, string) {
	var file struct {
		Services []struct {
			Name    string `yaml:"name"`
			Command string `yaml:"command"`
			Port    *int   `yaml:"port"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &file); err != nil {
		return nil, "cannot read: " + err.Error()
	}
	out := []Service{}
	seen := map[string]bool{}
	for _, s := range file.Services {
		if !serviceName.MatchString(s.Name) {
			return nil, fmt.Sprintf("service name %s must match %s", s.Name, serviceName)
		}
		if s.Port != nil && (*s.Port < 1 || *s.Port > 65535) {
			return nil, "port must be 1 to 65535"
		}
		if seen[s.Name] {
			return nil, "service " + s.Name + " is declared twice"
		}
		seen[s.Name] = true
		if strings.TrimSpace(s.Command) == "" {
			return nil, "service " + s.Name + " has no command"
		}
		svc := Service{Name: s.Name, Command: s.Command}
		if s.Port != nil {
			svc.Port = *s.Port
		}
		out = append(out, svc)
	}
	return out, ""
}

// storedServices are the services of task t's last start.
func (t *task) storedServices() []Service {
	var out []Service
	_ = json.Unmarshal([]byte(t.services), &out)
	return out
}

// readServices reads .agents/services.yaml in the container id: none,
// silently, when the repository lacks it; the problem when it cannot be
// read or breaks a rule.
func (r *Runner) readServices(ctx context.Context, id string) ([]Service, string, error) {
	path := agent.Workdir + "/" + ServicesFile
	code, _, err := r.runExec(ctx, id, engine.ExecSpec{
		Cmd: []string{"test", "-f", path}, Env: baseEnv(nil), Workdir: agent.Workdir, User: agent.User,
	}, 0)
	if err != nil || code != 0 {
		return []Service{}, "", err
	}
	code, out, err := r.runExec(ctx, id, engine.ExecSpec{
		Cmd: []string{"cat", path}, Env: baseEnv(nil), Workdir: agent.Workdir, User: agent.User,
	}, time.Minute)
	if err != nil {
		return nil, "", err
	}
	if code != 0 {
		return nil, "cannot read: " + strings.TrimSpace(engine.LastLines(out, 1)), nil
	}
	svcs, problem := parseServices([]byte(out))
	return svcs, problem, nil
}

// startServices starts the services of .agents/services.yaml in task t's
// container id, after resume: each command with sh -c in the background as
// the agent's user in the repository, with resume's environment (the
// secrets given and HOME and PATH; never the agent's credential), its
// output written to its log. A file that cannot be read or breaks a rule
// starts none and appends the notice "services.yaml: <problem>". The
// services declared become the task's, and the start waits up to
// ServiceReadyWait for their ports.
func (r *Runner) startServices(ctx context.Context, t *task, id string, given map[string]string) error {
	r.mu.Lock()
	delete(r.services, t.number)
	r.mu.Unlock()
	svcs, problem, err := r.readServices(ctx, id)
	if err != nil {
		return err
	}
	if problem != "" {
		r.notice(ctx, t, "services.yaml: "+problem)
		svcs = []Service{}
	}
	data, err := json.Marshal(svcs)
	if err != nil {
		return err
	}
	if err := r.exec(ctx, `UPDATE outpost_tasks SET services = ? WHERE id = ?`, string(data), t.id); err != nil {
		return err
	}
	t.services = string(data)
	if len(svcs) == 0 {
		return nil
	}
	if _, _, err := r.runExec(ctx, id, engine.ExecSpec{
		Cmd: []string{"mkdir", "-p", ServicesLogDir}, Env: baseEnv(nil), User: agent.User,
	}, time.Minute); err != nil {
		return err
	}
	set := &serviceSet{containerID: id, alive: map[string]bool{}}
	r.mu.Lock()
	r.services[t.number] = set
	r.mu.Unlock()
	for _, s := range svcs {
		proc, err := r.engine().Exec(ctx, id, engine.ExecSpec{
			Cmd:         []string{"sh", "-c", `exec sh -c "$0" > "$1" 2>&1`, s.Command, ServicesLogDir + "/" + s.Name + ".log"},
			Env:         baseEnv(given),
			Workdir:     agent.Workdir,
			User:        agent.User,
			MergeStderr: true,
		})
		if err != nil {
			return err
		}
		_ = proc.Stdin().Close()
		r.mu.Lock()
		set.alive[s.Name] = true
		set.procs = append(set.procs, proc)
		r.mu.Unlock()
		go func(name string) {
			_, _ = io.Copy(io.Discard, proc.Stdout())
			_, _ = proc.Wait()
			r.mu.Lock()
			set.alive[name] = false
			r.mu.Unlock()
		}(s.Name)
	}
	r.awaitPorts(ctx, id, svcs)
	return nil
}

// awaitPorts waits, up to ServiceReadyWait in all, for each declared port
// of the services to accept a connection.
func (r *Runner) awaitPorts(ctx context.Context, id string, svcs []Service) {
	deadline := time.Now().Add(ServiceReadyWait)
	for _, s := range svcs {
		if s.Port == 0 {
			continue
		}
		for time.Now().Before(deadline) && ctx.Err() == nil {
			if r.dial(ctx, id, s.Port) == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
}

// dial connects to port of the container id once and closes the
// connection; it answers the container's address on the port.
func (r *Runner) dial(ctx context.Context, id string, port int) error {
	addr, err := r.engine().Address(ctx, id, port)
	if err != nil {
		return err
	}
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return err
	}
	return conn.Close()
}

// servicesOf answers task t's services as the API gives them: those of
// its last start, each running while the task is awake in the container
// that started it and its process lives.
func (r *Runner) servicesOf(t *task) []ServiceView {
	awake := t.containerID != "" && t.state != StateAsleep && !t.archivedAt.Valid
	r.mu.Lock()
	set := r.services[t.number]
	r.mu.Unlock()
	out := []ServiceView{}
	for _, s := range t.storedServices() {
		v := ServiceView{Name: s.Name}
		if s.Port != 0 {
			port := s.Port
			v.Port = &port
		}
		if awake && set != nil && set.containerID == t.containerID {
			r.mu.Lock()
			v.Running = set.alive[s.Name]
			r.mu.Unlock()
		}
		out = append(out, v)
	}
	return out
}

// listServices serves GET /tasks/:n/services for the task's owner:
// {services: [{name, port, running}]}.
func (h *Handlers) listServices(c echo.Context) error {
	t, err := h.at(c, RoleWatcher)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, map[string]any{"services": h.Runner.servicesOf(t)})
}
