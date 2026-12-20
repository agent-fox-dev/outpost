package guard_test

import (
	"fmt"
	"net/http"
	"testing"
)

func TestAllowedHosts(t *testing.T) {
	t.Parallel()
	m := newModes(t)
	path := "/api/v1/workspaces/" + m.Workspace
	hostsOf := func(r interface{ JSON(testing.TB, any) }) []string {
		var v struct {
			AllowedHosts []string `json:"allowed_hosts"`
		}
		r.JSON(t, &v)
		return v.AllowedHosts
	}
	if r := m.Do(t, http.MethodGet, path, m.A.Key, nil); r.Status != http.StatusOK || hostsOf(r) == nil || len(hostsOf(r)) != 0 {
		t.Fatalf("a new workspace's allowed hosts: %s", r.Body)
	}
	r := m.Do(t, http.MethodPatch, path, m.Admin.Key, map[string]any{"allowed_hosts": []string{"pypi.org", "*.corp.example"}})
	if r.Status != http.StatusOK || fmt.Sprint(hostsOf(r)) != "[pypi.org *.corp.example]" {
		t.Fatalf("PATCH allowed_hosts as an Admin: status %d %s", r.Status, r.Body)
	}
	if r := m.Do(t, http.MethodGet, path, m.A.Key, nil); fmt.Sprint(hostsOf(r)) != "[pypi.org *.corp.example]" {
		t.Fatalf("GET after the PATCH: %s", r.Body)
	}
	if r := m.Do(t, http.MethodPatch, path, m.A.Key, map[string]any{"allowed_hosts": []string{"x.example"}}); r.Status != http.StatusForbidden {
		t.Fatalf("PATCH as a member: status %d", r.Status)
	}
	hundred := make([]string, 101)
	for i := range hundred {
		hundred[i] = fmt.Sprintf("h%d.example", i)
	}
	for _, tc := range []struct {
		hosts any
		msg   string
	}{
		{[]string{"bad host"}, "allowed host bad host must be a host name or *.domain"},
		{[]string{"*."}, "allowed host *. must be a host name or *.domain"},
		{[]string{"a.*.example"}, "allowed host a.*.example must be a host name or *.domain"},
		{[]string{"-a.example"}, "allowed host -a.example must be a host name or *.domain"},
		{hundred, "at most 100 allowed hosts"},
		{"pypi.org", "allowed_hosts must be a list of host names"},
	} {
		if r := m.Do(t, http.MethodPatch, path, m.Admin.Key, map[string]any{"allowed_hosts": tc.hosts}); r.Status != http.StatusBadRequest || r.ErrorMessage() != tc.msg {
			t.Fatalf("PATCH %v: status %d %q, want 400 %q", tc.hosts, r.Status, r.ErrorMessage(), tc.msg)
		}
	}
	if r := m.Do(t, http.MethodPatch, path, m.Admin.Key, map[string]any{"allowed_hosts": hundred[:100]}); r.Status != http.StatusOK || len(hostsOf(r)) != 100 {
		t.Fatalf("PATCH 100 hosts: status %d", r.Status)
	}
	if r := m.Do(t, http.MethodPatch, path, m.Admin.Key, map[string]any{"allowed_hosts": []string{}}); r.Status != http.StatusOK || len(hostsOf(r)) != 0 {
		t.Fatalf("PATCH no hosts: status %d %s", r.Status, r.Body)
	}
}
