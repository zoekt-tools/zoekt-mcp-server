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
	// Definitions is how many definitions go_to_definition shows. Default 10.
	Definitions int
	// References caps the limit argument of find_references. Default 200.
	References int
	// SnippetFiles is how many unique files go_to_definition or
	// find_references fetches from Zoekt for source snippets. Default 25.
	SnippetFiles int
}

var defaultLimits = Limits{
	Files:          15,
	MatchesPerFile: 3,
	LineBytes:      256,
	ReadLines:      500,
	Entries:        1000,
	OutputBytes:    24 << 10,
	Timeout:        10 * time.Second,
	Definitions:    10,
	References:     200,
	SnippetFiles:   25,
}

// contextLines is fixed because one line on each side is enough to read a
// match, and read_file shows more.
const contextLines = 1

func (l Limits) resolve() (Limits, error) {
	var errs []error
	pick := func(name string, v, def int) int {
		switch {
		case v < 0:
			errs = append(errs, fmt.Errorf("tools: Limits.%s must not be negative", name))
		case v == 0:
			return def
		}
		return v
	}
	d := defaultLimits
	out := Limits{
		Files:          pick("Files", l.Files, d.Files),
		MatchesPerFile: pick("MatchesPerFile", l.MatchesPerFile, d.MatchesPerFile),
		LineBytes:      pick("LineBytes", l.LineBytes, d.LineBytes),
		ReadLines:      pick("ReadLines", l.ReadLines, d.ReadLines),
		Entries:        pick("Entries", l.Entries, d.Entries),
		OutputBytes:    pick("OutputBytes", l.OutputBytes, d.OutputBytes),
		Timeout:        time.Duration(pick("Timeout", int(l.Timeout), int(d.Timeout))),
		Definitions:    pick("Definitions", l.Definitions, d.Definitions),
		References:     pick("References", l.References, d.References),
		SnippetFiles:   pick("SnippetFiles", l.SnippetFiles, d.SnippetFiles),
	}
	return out, errors.Join(errs...)
}
