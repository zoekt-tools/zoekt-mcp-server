package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/githistory"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/index"
	scipstore "github.com/zoekt-tools/zoekt-mcp-server/internal/scip"
)

// catalog is the one list of tools. Tools, Register and the snapshots under
// schemas/ derive from it.
var catalog = []tool{
	define(KeywordSearch, "Keyword search", keywordSearchDescription, keywordSearch),
	define(ReadFile, "Read file", readFileDescription, readFile),
	define(ListFiles, "List files", listFilesDescription, listFiles),
	define(ListRepos, "List repositories", listReposDescription, listRepos),
	defineSCIP(GoToDefinition, "Go to definition", goToDefinitionDescription, goToDefinition),
	defineSCIP(FindReferences, "Find references", findReferencesDescription, findReferences),
	defineHistory(ListRefs, "List Git refs", "List branches and tags in a repository.", listRefs),
	defineHistory(CompareRevisions, "Compare Git revisions", "Show file diffs between two revisions. Use after to request the next page.", compareRevisions),
	defineHistory(CommitSearch, "Search Git commits", "Search commits in the repositories you name. Filter by message, author, changed path, or date.", commitSearch),
}

type tool struct {
	name         Tool
	def          *mcp.Tool
	run          func(ctx context.Context, c call, args json.RawMessage) (reply, error)
	needsSCIP    bool
	needsHistory bool
}

type call struct {
	index   index.View
	scip    *scipstore.View
	history *githistory.View
	limits  Limits
}

type reply struct {
	text  string
	facts Facts
}

// userError is a mistake the model can fix. Its message is shown to the
// model.
type userError struct{ msg string }

func (e *userError) Error() string { return e.msg }

func fixable(format string, args ...any) error {
	return &userError{msg: fmt.Sprintf(format, args...)}
}

const maxUserErrorBytes = 512

// UserError returns a model-fixable tool error whose message is shown to the caller.
func UserError(msg string) error {
	msg = sanitizeLine(msg, maxUserErrorBytes)
	if msg == "" {
		msg = "invalid arguments"
	}
	return &userError{msg: msg}
}

// define derives the input schema and the argument decoder from In, so the
// two cannot disagree. It panics on a struct the schema inference rejects,
// which every test catches.
func define[In any](name Tool, title, description string, body func(context.Context, call, In) (reply, error)) tool {
	schema, err := jsonschema.For[In](nil)
	if err != nil {
		panic(fmt.Sprintf("tool %s: %v", name, err))
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		panic(fmt.Sprintf("tool %s: %v", name, err))
	}
	openWorld := false
	return tool{
		name: name,
		def: &mcp.Tool{
			Name:        string(name),
			Title:       title,
			Description: description,
			InputSchema: schema,
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: &openWorld},
		},
		run: func(ctx context.Context, c call, args json.RawMessage) (reply, error) {
			in, err := decode[In](resolved, args)
			if err != nil {
				return reply{}, err
			}
			return body(ctx, c, in)
		},
	}
}

func defineSCIP[In any](name Tool, title, description string, body func(context.Context, call, In) (reply, error)) tool {
	t := define(name, title, description, body)
	t.needsSCIP = true
	return t
}

func defineHistory[In any](name Tool, title, description string, body func(context.Context, call, In) (reply, error)) tool {
	t := define(name, title, description, body)
	t.needsHistory = true
	return t
}

func decode[In any](resolved *jsonschema.Resolved, args json.RawMessage) (In, error) {
	var in In
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	var m map[string]any
	if err := json.Unmarshal(args, &m); err != nil {
		return in, fixable("invalid arguments: want a JSON object")
	}
	if err := resolved.Validate(m); err != nil {
		return in, fixable("invalid arguments: %v", err)
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return in, fixable("invalid arguments: %v", err)
	}
	return in, nil
}

type env struct {
	host    Host
	logger  *slog.Logger
	limits  Limits
	index   *index.Client
	scip    *scipstore.Store
	history *githistory.Store
}

// handler is for the raw Server.AddTool. mcp.AddTool answers schema-invalid
// arguments before any handler runs, so those calls would leave no audit
// record.
func (e *env) handler(t tool) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		start := time.Now()
		rec := Record{CallID: newCallID(), Tool: t.name}
		res := e.serve(ctx, t, req, &rec)
		if t.needsHistory || (t.name == ReadFile && e.history != nil) {
			for _, content := range res.Content {
				if tc, ok := content.(*mcp.TextContent); ok && len(tc.Text) > e.limits.OutputBytes {
					tc.Text = fitHistoryOutput(tc.Text, e.limits.OutputBytes)
					rec.Facts.Truncated = true
				}
			}
		}
		rec.Duration = time.Since(start)
		e.host.Audit(ctx, rec)
		return res, nil
	}
}

func (e *env) serve(ctx context.Context, t tool, req *mcp.CallToolRequest, rec *Record) *mcp.CallToolResult {
	caller, err := e.host.Identify(ctx, req)
	if err != nil {
		rec.Outcome = Denied
		return textResult("access denied", true)
	}
	rec.Caller = caller

	access, err := e.host.Policy(ctx, caller, t.name)
	rec.Attrs = access.Audit
	switch {
	case errors.Is(err, ErrDenied):
		rec.Outcome = Denied
		return textResult(fmt.Sprintf("access denied: you may not use %s", t.name), true)
	case err != nil:
		return e.fail(ctx, rec, err)
	case access.Scope.Empty():
		rec.Outcome = OK
		return textResult(noRepositories(access.Reason), false)
	}

	ctx, cancel := context.WithTimeout(ctx, e.limits.Timeout)
	defer cancel()
	var sv *scipstore.View
	if e.scip != nil {
		sv = e.scip.View(access.Scope.s)
	}
	var hv *githistory.View
	if e.history != nil {
		hv = e.history.View(access.Scope.s)
	}
	r, err := t.run(ctx, call{index: e.index.View(access.Scope.s), scip: sv, history: hv, limits: e.limits}, req.Params.Arguments)
	if err != nil {
		if msg, ok := fixableMessage(err); ok {
			rec.Outcome = ToolError
			return textResult(msg, true)
		}
		return e.fail(ctx, rec, err)
	}
	rec.Outcome = OK
	rec.Facts = r.facts
	return textResult(r.text, false)
}

func fitHistoryOutput(text string, maxBytes int) string {
	const suffix = "\n[output truncated]"
	if maxBytes <= len(suffix) {
		return suffix[1:min(len(suffix), maxBytes+1)]
	}
	n := maxBytes - len(suffix)
	for n > 0 && !utf8.RuneStart(text[n]) {
		n--
	}
	return text[:n] + suffix
}

// reasonBytes bounds a Policy's Reason like any other text the model reads
// that the tool did not write itself.
const reasonBytes = 300

func noRepositories(reason string) string {
	if reason == "" {
		reason = "You can read no repositories."
	}
	return cutLine(reason, reasonBytes)
}

const queryHint = `Words are literal text. Quote a phrase, or a word with a colon or a leading -, as in "localhost:8080". Write a regular expression between slashes, as in /func\s+main/.`

func fixableMessage(err error) (string, bool) {
	if ue, ok := errors.AsType[*userError](err); ok {
		return ue.msg, true
	}
	if re, ok := errors.AsType[*index.RevError](err); ok {
		return re.Msg, true
	}
	if qe, ok := errors.AsType[*index.QueryError](err); ok {
		return fmt.Sprintf("invalid query: %s\n%s", qe.Msg, queryHint), true
	}
	return "", false
}

func (e *env) fail(ctx context.Context, rec *Record, err error) *mcp.CallToolResult {
	rec.Outcome = Error
	e.logger.ErrorContext(ctx, "tool call failed", "call_id", rec.CallID, "tool", string(rec.Tool), "error", err)
	if errors.Is(err, context.DeadlineExceeded) {
		return textResult(fmt.Sprintf("the search timed out; narrow the query or the repository (call %s)", rec.CallID), true)
	}
	return textResult(fmt.Sprintf("the search backend failed (call %s)", rec.CallID), true)
}

// MCP asks a tool that returns structuredContent to repeat it as text, which
// would double every result.
func textResult(text string, isError bool) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}, IsError: isError}
}
