package intercept

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
)

// RefUpdate is one ref a git push asks the host to update: the ref and
// its old and new object names. A new name of zeros deletes the ref.
type RefUpdate struct{ Ref, Old, New string }

// Push is a git push an intercepted connection carries: the host and
// path it is sent to and the refs it updates. Unreadable is set when its
// command list could not be read, so the refs it updates are unknown.
type Push struct {
	Host, Path string
	Updates    []RefUpdate
	Unreadable bool
}

// PushCheck decides a task's git push through the interception: "" lets
// it through, anything else is the body of the 403 that refuses it.
type PushCheck interface {
	CheckPush(ctx context.Context, task int64, push Push) (string, error)
}

// maxCommands bounds how much of a push's command list is read.
const maxCommands = 4 << 20

// receivePackRequest is the media type of a git push's request.
const receivePackRequest = "application/x-git-receive-pack-request"

// isPush reports whether the request sends a git push: a request to
// git-receive-pack, or one with its media type, other than a read.
func isPush(req *http.Request) bool {
	if req.Method == http.MethodGet || req.Method == http.MethodHead {
		return false
	}
	media, _, _ := mime.ParseMediaType(req.Header.Get("Content-Type"))
	return strings.HasSuffix(strings.TrimRight(req.URL.Path, "/"), "git-receive-pack") || strings.EqualFold(media, receivePackRequest)
}

// readPush reads the command list at the head of a push's body, and puts
// the body back whole, so it is forwarded as it came.
func readPush(req *http.Request, host string) Push {
	p := Push{Host: host, Path: req.URL.Path}
	var seen bytes.Buffer
	var r io.Reader = io.TeeReader(req.Body, &seen)
	defer func() {
		req.Body = readCloser{io.MultiReader(bytes.NewReader(seen.Bytes()), req.Body), req.Body}
	}()
	switch enc := strings.ToLower(strings.TrimSpace(req.Header.Get("Content-Encoding"))); enc {
	case "", "identity":
	case "gzip", "x-gzip":
		zr, err := gzip.NewReader(r)
		if err != nil {
			p.Unreadable = true
			return p
		}
		r = zr
	default:
		p.Unreadable = true
		return p
	}
	updates, ok := parseCommands(io.LimitReader(r, maxCommands))
	p.Updates, p.Unreadable = updates, !ok
	return p
}

type readCloser struct {
	io.Reader
	io.Closer
}

// parseCommands reads a receive-pack request's command list, up to its
// flush packet: the shallow lines it skips, then one "<old> <new> <ref>"
// per line, the first followed by NUL and the capabilities. Anything else,
// a signed push's certificate included, makes it unreadable.
func parseCommands(r io.Reader) ([]RefUpdate, bool) {
	br := bufio.NewReader(r)
	var out []RefUpdate
	for {
		line, flush, ok := readPkt(br)
		switch {
		case !ok:
			return nil, false
		case flush:
			return out, true
		}
		line, _, _ = strings.Cut(line, "\x00")
		line = strings.TrimSuffix(line, "\n")
		if strings.HasPrefix(line, "shallow ") && len(out) == 0 {
			continue
		}
		f := strings.Split(line, " ")
		if len(f) != 3 || !isOID(f[0]) || !isOID(f[1]) || f[2] == "" {
			return nil, false
		}
		out = append(out, RefUpdate{Old: f[0], New: f[1], Ref: f[2]})
	}
}

// readPkt reads one packet line: its payload, or flush for "0000".
func readPkt(br *bufio.Reader) (line string, flush, ok bool) {
	var size [4]byte
	if _, err := io.ReadFull(br, size[:]); err != nil {
		return "", false, false
	}
	n, err := strconv.ParseUint(string(size[:]), 16, 16)
	switch {
	case err != nil:
		return "", false, false
	case n == 0:
		return "", true, true
	case n < 4:
		return "", false, false
	}
	payload := make([]byte, n-4)
	if _, err := io.ReadFull(br, payload); err != nil {
		return "", false, false
	}
	return string(payload), false, true
}

// isOID reports whether s is a full SHA-1 or SHA-256 object name.
func isOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
