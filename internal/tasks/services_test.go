package tasks_test

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/outpost/internal/agent/agenttest"
	"github.com/agent-fox-dev/outpost/internal/engine/enginetest"
)

// servicesPath is where a repository declares its services.
const servicesPath = ".agents/services.yaml"

// freePort answers a TCP port of the loopback interface that nothing
// listens on.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// webService is a services.yaml entry serving HTTP on port with the fake
// web service.
func webService(name string, port int) string {
	return fmt.Sprintf("  - name: %s\n    command: fakeweb %d\n    port: %d\n", name, port, port)
}

// service is a service as GET /tasks/{n}/services answers it.
type service struct {
	Name    string `json:"name"`
	Port    *int   `json:"port"`
	Running bool   `json:"running"`
}

// services reads task n's services with the member's key.
func (f *fixture) services(t *testing.T, n int64) []service {
	t.Helper()
	r := f.s.Do(t, http.MethodGet, taskPath(n, "services"), f.memberKey, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("listing the services of task %d: status %d: %s", n, r.Status, r.Body)
	}
	var body struct {
		Services []service `json:"services"`
	}
	r.JSON(t, &body)
	return body.Services
}

// serviceExecs are the execs that started task n's service name, its
// output written to its log.
func (f *fixture) serviceExecs(n int64, name string) []enginetest.ExecRecord {
	var out []enginetest.ExecRecord
	for _, e := range f.execsOf(n) {
		if strings.Contains(strings.Join(e.Cmd, " "), homeDir+"/.outpost/services/"+name+".log") {
			out = append(out, e)
		}
	}
	return out
}

// portOf answers a service's port as text, "null" for none.
func portOf(s service) string {
	if s.Port == nil {
		return "null"
	}
	return fmt.Sprint(*s.Port)
}

// describe answers the services as name:port:running, in order.
func describe(svcs []service) []string {
	out := []string{}
	for _, s := range svcs {
		out = append(out, fmt.Sprintf("%s:%s:%t", s.Name, portOf(s), s.Running))
	}
	return out
}

func TestServices_StartOnEveryStart(t *testing.T) {
	t.Parallel()
	f, clock := newClockFixture(t)
	port := freePort(t)
	yaml := "services:\n" + webService("web", port) + "  - name: worker\n    command: sleep 600\n"
	f.gitWorkspace(t, "web", map[string]string{servicesPath: yaml, resumePath: "#!/bin/sh\necho resume\n"})
	f.sealSecret(t, "member", f.memberID, "SERVICE_TOKEN", "s3cret", nil)
	n := f.create(t, f.memberKey, taskBody("web", "hello", nil)).Number
	f.waitState(t, n, "idle")

	msgs := f.received(t, n)
	if len(msgs) == 0 || !msgs[0].Ports[port] {
		t.Fatalf("the web service did not accept a connection before the first turn: %+v", msgs)
	}
	// The services start after .agents/resume and before the agent.
	order := map[string]int{}
	for i, e := range f.execsOf(n) {
		cmd := strings.Join(e.Cmd, " ")
		for _, what := range []string{"web", "worker"} {
			if _, seen := order[what]; !seen && strings.Contains(cmd, homeDir+"/.outpost/services/"+what+".log") {
				order[what] = i
			}
		}
		if _, seen := order["resume"]; !seen && isScriptRun(e, resumePath) {
			order["resume"] = i
		}
		if _, seen := order["agent"]; !seen && len(e.Cmd) > 0 && e.Cmd[0] == "claude" {
			order["agent"] = i
		}
	}
	if len(order) != 4 || order["resume"] > order["web"] || order["resume"] > order["worker"] ||
		order["web"] > order["agent"] || order["worker"] > order["agent"] {
		t.Fatalf("the first start ran, by exec index, %v; want resume, then web and worker, then the agent", order)
	}
	for _, name := range []string{"web", "worker"} {
		execs := f.serviceExecs(n, name)
		if len(execs) != 1 {
			t.Fatalf("service %s started %d times, want once", name, len(execs))
		}
		e := execs[0]
		if e.User != agentUser || e.Workdir != repoDir || e.Env["SERVICE_TOKEN"] != "s3cret" {
			t.Fatalf("service %s ran as %q in %q with SERVICE_TOKEN %q, want %s in %s with the secret",
				name, e.User, e.Workdir, e.Env["SERVICE_TOKEN"], agentUser, repoDir)
		}
		for _, v := range []string{"ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "OPENAI_API_KEY", "CODEX_API_KEY"} {
			if _, ok := e.Env[v]; ok {
				t.Fatalf("service %s was given the agent's credential variable %s", name, v)
			}
		}
		log := filepath.Join(f.eng.VolumeDir(containerName(n)), "home/.outpost/services", name+".log")
		if _, err := os.Stat(log); err != nil {
			t.Fatalf("service %s has no log: %v", name, err)
		}
	}
	want := []string{fmt.Sprintf("web:%d:true", port), "worker:null:true"}
	if got := describe(f.services(t, n)); !slices.Equal(got, want) {
		t.Fatalf("the services are %v, want %v", got, want)
	}

	f.putToSleep(t, clock, n)
	want = []string{fmt.Sprintf("web:%d:false", port), "worker:null:false"}
	if got := describe(f.services(t, n)); !slices.Equal(got, want) {
		t.Fatalf("the services of the asleep task are %v, want %v", got, want)
	}

	f.sendMessage(t, n, "again", "")
	eventually(t, "the woken turn", func() bool { return hasAgentText(f.storedEvents(t, n), "echo: again") && f.state(t, n) == "idle" })
	if !f.lastMessage(t, n, "again").Ports[port] {
		t.Fatal("the web service did not accept a connection before the woken task's message")
	}
	for _, name := range []string{"web", "worker"} {
		if got := len(f.serviceExecs(n, name)); got != 2 {
			t.Fatalf("service %s started %d times after the wake, want twice", name, got)
		}
	}
	want = []string{fmt.Sprintf("web:%d:true", port), "worker:null:true"}
	if got := describe(f.services(t, n)); !slices.Equal(got, want) {
		t.Fatalf("the services after the wake are %v, want %v", got, want)
	}

	// The list is the one of the last start.
	file := filepath.Join(f.eng.VolumeDir(containerName(n)), "repo", servicesPath)
	if err := os.WriteFile(file, []byte("services:\n"+webService("web", port)), 0o644); err != nil {
		t.Fatal(err)
	}
	f.putToSleep(t, clock, n)
	f.sendMessage(t, n, "once more", "")
	eventually(t, "the second woken turn", func() bool {
		return hasAgentText(f.storedEvents(t, n), "echo: once more") && f.state(t, n) == "idle"
	})
	want = []string{fmt.Sprintf("web:%d:true", port)}
	if got := describe(f.services(t, n)); !slices.Equal(got, want) {
		t.Fatalf("the services after services.yaml changed are %v, want %v", got, want)
	}
	if got := len(f.serviceExecs(n, "worker")); got != 2 {
		t.Fatalf("the worker no longer declared started again: %d starts", got)
	}
}

// lastMessage answers the last message the fake agent received of task n
// with the text.
func (f *fixture) lastMessage(t *testing.T, n int64, text string) agenttest.Message {
	t.Helper()
	msgs := f.received(t, n)
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Text == text {
			return msgs[i]
		}
	}
	t.Fatalf("the agent of task %d never received %q", n, text)
	return agenttest.Message{}
}

func TestServices_InvalidFile(t *testing.T) {
	t.Parallel()
	f, _ := newClockFixture(t)
	name32, name33 := strings.Repeat("a", 32), strings.Repeat("a", 33)
	cases := []struct {
		name   string
		file   string // services.yaml; "" for none
		notice string // the notice; "" for none
		prefix bool   // notice is a prefix
		starts []string
	}{
		{name: "not yaml", file: "services: [web\n", notice: "services.yaml: cannot read: ", prefix: true},
		{name: "uppercase name", file: "services:\n  - name: Web\n    command: sleep 600\n",
			notice: "services.yaml: service name Web must match ^[a-z0-9-]{1,32}$"},
		{name: "port 0", file: "services:\n  - name: web\n    command: sleep 600\n    port: 0\n",
			notice: "services.yaml: port must be 1 to 65535"},
		{name: "port 65536", file: "services:\n  - name: web\n    command: sleep 600\n    port: 65536\n",
			notice: "services.yaml: port must be 1 to 65535"},
		{name: "twice", file: "services:\n  - name: web\n    command: sleep 600\n  - name: web\n    command: sleep 601\n",
			notice: "services.yaml: service web is declared twice"},
		{name: "no command", file: "services:\n  - name: web\n    command: ''\n",
			notice: "services.yaml: service web has no command"},
		{name: "name of 33", file: "services:\n  - name: " + name33 + "\n    command: sleep 600\n",
			notice: "services.yaml: service name " + name33 + " must match ^[a-z0-9-]{1,32}$"},
		{name: "port 1", file: "services:\n  - name: web\n    command: sleep 600\n    port: 1\n", starts: []string{"web:1:true"}},
		{name: "port 65535", file: "services:\n  - name: web\n    command: sleep 600\n    port: 65535\n", starts: []string{"web:65535:true"}},
		{name: "name of 32", file: "services:\n  - name: " + name32 + "\n    command: sleep 600\n", starts: []string{name32 + ":null:true"}},
		{name: "no file"},
	}
	for i, tc := range cases {
		files := map[string]string{}
		if tc.file != "" {
			files[servicesPath] = tc.file
		}
		ws := fmt.Sprintf("ws%d", i)
		f.gitWorkspace(t, ws, files)
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			n := f.create(t, f.memberKey, taskBody(ws, "hello", nil)).Number
			eventually(t, "the first turn", func() bool { return hasAgentText(f.storedEvents(t, n), "echo: hello") && f.state(t, n) == "idle" })
			var notices []string
			for _, nt := range noticesOf(f.storedEvents(t, n)) {
				if strings.HasPrefix(nt, "services.yaml") {
					notices = append(notices, nt)
				}
			}
			switch {
			case tc.notice == "" && len(notices) > 0:
				t.Fatalf("notices %q, want none", notices)
			case tc.notice != "" && (len(notices) != 1 || (tc.prefix && !strings.HasPrefix(notices[0], tc.notice)) || (!tc.prefix && notices[0] != tc.notice)):
				t.Fatalf("notices %q, want %q", notices, tc.notice)
			}
			want := tc.starts
			if want == nil {
				want = []string{}
			}
			if got := describe(f.services(t, n)); !slices.Equal(got, want) {
				t.Fatalf("the services are %v, want %v", got, want)
			}
			started := 0
			for _, e := range f.execsOf(n) {
				if strings.Contains(strings.Join(e.Cmd, " "), "/.outpost/services/") {
					started++
				}
			}
			if started != len(tc.starts) {
				t.Fatalf("%d services started, want %d", started, len(tc.starts))
			}
		})
	}
}
