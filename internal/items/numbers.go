package items

import (
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// prefixed matches a package directory's name: <number>_<name>.
var prefixed = regexp.MustCompile(`^([0-9]+)_[a-z0-9_]+$`)

// ParsePrefixes answers the numbers of the package directories that the
// output of `git ls-tree --name-only` names, one path a line, in order;
// any other entry, such as .specs/archive or .specs/prd, is left out.
func ParsePrefixes(lsTree string) []int {
	var out []int
	for _, line := range strings.Split(lsTree, "\n") {
		m := prefixed.FindStringSubmatch(path.Base(strings.TrimSpace(line)))
		if m == nil {
			continue
		}
		if n, err := strconv.Atoi(m[1]); err == nil {
			out = append(out, n)
		}
	}
	return out
}

// NextNumber is the package number to reserve: one more than the highest
// of the prefixes on the default branch and in its archive and of the
// numbers items hold, zero-padded to two digits.
func NextNumber(branch, archive, held []int) string {
	highest := 0
	for _, set := range [][]int{branch, archive, held} {
		for _, n := range set {
			highest = max(highest, n)
		}
	}
	return fmt.Sprintf("%02d", highest+1)
}

// reservations serializes the reservation of package numbers by
// workspace, from listing the prefixes to storing the number reserved.
var reservations = struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}{locks: map[string]*sync.Mutex{}}

// reserving locks the workspace's reservations and answers the unlock.
func reserving(workspaceID string) func() {
	reservations.mu.Lock()
	l := reservations.locks[workspaceID]
	if l == nil {
		l = &sync.Mutex{}
		reservations.locks[workspaceID] = l
	}
	reservations.mu.Unlock()
	l.Lock()
	return l.Unlock
}
