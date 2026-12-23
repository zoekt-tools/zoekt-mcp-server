package tools

import (
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"time"
)

// Outcome classifies the result of a tool call.
type Outcome string

const (
	// OK is a normal result, including an empty one.
	OK Outcome = "ok"
	// ToolError is a result the model can act on, such as a query that does
	// not parse, a missing file, or invalid arguments.
	ToolError Outcome = "tool_error"
	// Error is a failure outside the caller's control, such as Zoekt being
	// unreachable, a timeout, or a Policy error. Host.Logger gets the cause.
	Error Outcome = "error"
	// Denied is a call that Identify or Policy refused. Its arguments were
	// not read and Zoekt was not called.
	Denied Outcome = "denied"
)

// Record holds caller identifiers, result counts, and timing for one tool call.
type Record struct {
	// CallID is random per call. An Error result shows it to the model, so a
	// user can quote it.
	CallID   string
	Tool     Tool
	Caller   Caller
	Outcome  Outcome
	Duration time.Duration
	Facts    Facts
	// Attrs are what the Policy added in Access.Audit.
	Attrs []slog.Attr
}

// Facts describe what the result showed. They are zero unless the outcome is
// OK.
type Facts struct {
	// Results counts the files, lines, paths or repositories shown.
	Results int
	// Repos are the repositories the shown items came from, sorted, at most
	// maxAuditRepos of them.
	Repos []string
	// Truncated is true when the result says it left items out.
	Truncated bool
}

const maxAuditRepos = 20

// LogAttrs is the audit line with snake_case keys: call_id, tool,
// caller_subject, caller_email, outcome, duration_ms, results, repos and
// truncated, followed by Attrs.
func (r Record) LogAttrs() []slog.Attr {
	return append([]slog.Attr{
		slog.String("call_id", r.CallID),
		slog.String("tool", string(r.Tool)),
		slog.String("caller_subject", r.Caller.Subject),
		slog.String("caller_email", r.Caller.Email),
		slog.String("outcome", string(r.Outcome)),
		slog.Int64("duration_ms", r.Duration.Milliseconds()),
		slog.Int("results", r.Facts.Results),
		slog.Any("repos", r.Facts.Repos),
		slog.Bool("truncated", r.Facts.Truncated),
	}, r.Attrs...)
}

// callIDBytes random bytes encode to a 16-character call ID.
const callIDBytes = 8

func newCallID() string {
	b := make([]byte, callIDBytes)
	_, _ = rand.Read(b)

	return hex.EncodeToString(b)
}
