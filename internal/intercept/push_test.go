package intercept

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

// pkt is s as a packet line.
func pkt(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

const (
	oldOID = "1111111111111111111111111111111111111111"
	newOID = "2222222222222222222222222222222222222222"
)

func pushRequest(t *testing.T, path, body, encoding string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "https://github.com"+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", receivePackRequest)
	if encoding != "" {
		req.Header.Set("Content-Encoding", encoding)
	}
	return req
}

// A push's command list is read from its body, which is forwarded whole.
func TestReadPush(t *testing.T) {
	t.Parallel()
	commands := pkt("shallow "+oldOID+"\n") + pkt(oldOID+" "+newOID+" refs/heads/main\x00report-status side-band-64k\n") +
		pkt(newOID+" "+strings.Repeat("0", 40)+" refs/heads/x\n") + "0000"
	body := commands + "PACK the pack"
	var zipped bytes.Buffer
	zw := gzip.NewWriter(&zipped)
	_, _ = zw.Write([]byte(body))
	_ = zw.Close()
	want := []RefUpdate{{Ref: "refs/heads/main", Old: oldOID, New: newOID}, {Ref: "refs/heads/x", Old: newOID, New: strings.Repeat("0", 40)}}

	for _, tc := range []struct{ name, body, encoding string }{{"plain", body, ""}, {"gzip", zipped.String(), "gzip"}} {
		req := pushRequest(t, "/o/r.git/git-receive-pack", tc.body, tc.encoding)
		if !isPush(req) {
			t.Fatalf("%s: not a push", tc.name)
		}
		p := readPush(req, "github.com")
		if p.Unreadable || fmt.Sprint(p.Updates) != fmt.Sprint(want) || p.Host != "github.com" || p.Path != "/o/r.git/git-receive-pack" {
			t.Fatalf("%s: read %+v, want the updates %v", tc.name, p, want)
		}
		if got, _ := io.ReadAll(req.Body); string(got) != tc.body {
			t.Fatalf("%s: the body forwarded is %q, want it whole", tc.name, got)
		}
	}

	// The probe of a large push updates nothing.
	if p := readPush(pushRequest(t, "/o/r.git/git-receive-pack", "0000", ""), "github.com"); p.Unreadable || len(p.Updates) != 0 {
		t.Fatalf("the probe read as %+v", p)
	}
	// A signed push, a short body and an encoding not read are unreadable.
	for _, tc := range []struct{ name, body, encoding string }{
		{"signed", pkt("push-cert\x00report-status\n") + pkt("certificate version 0.1\n") + "0000", ""},
		{"short", pkt(oldOID + " " + newOID + " refs/heads/main\n"), ""},
		{"garbage", "zzzz", ""},
		{"br", commands, "br"},
	} {
		req := pushRequest(t, "/o/r.git/git-receive-pack", tc.body, tc.encoding)
		if p := readPush(req, "github.com"); !p.Unreadable {
			t.Errorf("%s: read as %+v, want unreadable", tc.name, p)
		}
		if got, _ := io.ReadAll(req.Body); string(got) != tc.body {
			t.Errorf("%s: the body forwarded is %q, want it whole", tc.name, got)
		}
	}

	// The fetch side and the refs advertisement are no push.
	get, _ := http.NewRequest(http.MethodGet, "https://github.com/o/r.git/info/refs?service=git-receive-pack", nil)
	fetch := pushRequest(t, "/o/r.git/git-upload-pack", "0000", "")
	fetch.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	if isPush(get) || isPush(fetch) {
		t.Fatal("a read counted as a push")
	}
}
