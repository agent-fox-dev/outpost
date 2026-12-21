// Package specver reads the version `speca --version` prints and decides
// whether Outpost supports it.
package specver

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Version is a speca version.
type Version struct{ Major, Minor, Patch int }

func (v Version) String() string { return fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch) }

// Less reports whether v comes before w.
func (v Version) Less(w Version) bool {
	if v.Major != w.Major {
		return v.Major < w.Major
	}
	if v.Minor != w.Minor {
		return v.Minor < w.Minor
	}
	return v.Patch < w.Patch
}

// The supported range: from Min up to, not including, Below.
var (
	Min   = Version{1, 6, 3}
	Below = Version{2, 0, 0}
)

// Range is the supported range as the problems name it.
const Range = ">= 1.6.3, < 2.0"

// ErrUnreadable is the error of an output that names no version.
var ErrUnreadable = errors.New("cannot read the spec version")

// first matches the version at the start of the first line: speca
// v<major>.<minor>.<patch>, then the end or anything but a digit or dot.
var first = regexp.MustCompile(`^speca v(\d+)\.(\d+)\.(\d+)(?:$|[^0-9.])`)

// Parse reads the version from the first line of `speca --version`'s
// output alone; ErrUnreadable when it is not speca v<major>.<minor>.<patch>.
func Parse(out string) (Version, error) {
	line, _, _ := strings.Cut(out, "\n")
	m := first.FindStringSubmatch(strings.TrimRight(line, "\r"))
	if m == nil {
		return Version{}, ErrUnreadable
	}
	var parts [3]int
	for i := range parts {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return Version{}, ErrUnreadable
		}
		parts[i] = n
	}
	return Version{parts[0], parts[1], parts[2]}, nil
}

// Supported reports whether Outpost drives spec packages with speca v.
func Supported(v Version) bool { return !v.Less(Min) && v.Less(Below) }

// Problem is the problem of a version Outpost does not support.
func Problem(v Version) string {
	return "spec " + v.String() + " is not supported; supported: " + Range
}

// ProblemNotFound is the problem of an image without speca.
const ProblemNotFound = "spec not found in the workspace image"
