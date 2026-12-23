package tools

import (
	"errors"
	"fmt"
	"time"
)

// Limits are server-side ceilings on one call. A model may ask for less with
// a tool's limit argument, never for more. A result that hits a ceiling says
// so.
type Limits struct {
	// Files is how many files keyword_search shows. Default 15.
	Files int
	// MatchesPerFile is how many matching lines one file shows. The rest are
	// counted. Default 3.
	MatchesPerFile int
	// LineBytes cuts longer lines and marks the cut. Default 256.
	LineBytes int
	// ReadLines is how many lines one read_file call returns. Default 500.
	ReadLines int
	// Entries is how many paths list_files shows, how many repositories
	// list_repos shows, and the most that count: in keyword_search asks for.
	// Default 1000.
	Entries int
	// OutputBytes caps the text of one result. Default 24 KiB.
	OutputBytes int
	// Timeout bounds one call. Default 10s.
	Timeout time.Duration
}

const (
	defaultFiles          = 15
	defaultMatchesPerFile = 3
	defaultLineBytes      = 256
	defaultReadLines      = 500
	defaultEntries        = 1000
	defaultOutputBytes    = 24 << 10
	defaultTimeout        = 10 * time.Second
)

func defaultLimits() Limits {
	return Limits{
		Files:          defaultFiles,
		MatchesPerFile: defaultMatchesPerFile,
		LineBytes:      defaultLineBytes,
		ReadLines:      defaultReadLines,
		Entries:        defaultEntries,
		OutputBytes:    defaultOutputBytes,
		Timeout:        defaultTimeout,
	}
}

// contextLines is fixed because one line on each side is enough to read a
// match, and read_file shows more.
const contextLines = 1

func (l Limits) resolve() (Limits, error) {
	var errs []error

	pick := func(name string, v, def int) int {
		switch {
		case v < 0:
			errs = append(errs, fmt.Errorf("%w: Limits.%s must not be negative", errRegister, name))
		case v == 0:
			return def
		}

		return v
	}
	d := defaultLimits()
	out := Limits{
		Files:          pick("Files", l.Files, d.Files),
		MatchesPerFile: pick("MatchesPerFile", l.MatchesPerFile, d.MatchesPerFile),
		LineBytes:      pick("LineBytes", l.LineBytes, d.LineBytes),
		ReadLines:      pick("ReadLines", l.ReadLines, d.ReadLines),
		Entries:        pick("Entries", l.Entries, d.Entries),
		OutputBytes:    pick("OutputBytes", l.OutputBytes, d.OutputBytes),
		Timeout:        time.Duration(pick("Timeout", int(l.Timeout), int(d.Timeout))),
	}

	return out, errors.Join(errs...)
}
