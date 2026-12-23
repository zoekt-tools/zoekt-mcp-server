// Package plugin loads and calls experimental v1alpha1 HTTP+JSON tool sidecars.
package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/config"
	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

const (
	maxToolsResponseBytes    = 1 << 20
	maxEndpointResponseBytes = 4 << 20
)

type toolsResponse struct {
	Tools []toolDescriptor `json:"tools"`
}

type toolDescriptor struct {
	Name            string                 `json:"name"`
	Title           string                 `json:"title"`
	Description     string                 `json:"description"`
	InputSchema     json.RawMessage        `json:"inputSchema"`
	RepoArg         string                 `json:"repoArg"`
	RevisionArg     string                 `json:"revisionArg"`
	ExtensionPoints []tools.ExtensionPoint `json:"extensionPoints"`
}

type headPayload struct {
	Repo   string `json:"repo"`
	Commit string `json:"commit"`
}

type preSearchRequest struct {
	Tool      string          `json:"tool"`
	HEAD      headPayload     `json:"head"`
	Arguments json.RawMessage `json:"arguments"`
}

type preSearchResponse struct {
	Paths    []string `json:"paths"`
	Query    string   `json:"query"`
	MaxFiles int      `json:"maxFiles"`
	Partial  bool     `json:"partial"`
	Notes    []string `json:"notes"`
}

type fileDigestPayload struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int    `json:"size"`
}

type annotateRequest struct {
	Tool      string              `json:"tool"`
	HEAD      headPayload         `json:"head"`
	Arguments json.RawMessage     `json:"arguments"`
	Files     []fileDigestPayload `json:"files"`
}

type annotationPayload struct {
	Start int    `json:"start"`
	End   int    `json:"end"`
	Kind  string `json:"kind"`
}

type annotateResponse struct {
	Annotations map[string][]annotationPayload `json:"annotations"`
}

type userErrorResponse struct {
	UserError string `json:"userError"`
}

var (
	errNoTools          = errors.New("at least one tool is required")
	errReservedTool     = errors.New("reserved tool")
	errDuplicateTool    = errors.New("duplicate tool")
	errNotAdvertised    = errors.New("tool not advertised by /v1alpha1/tools")
	errUnexpectedStatus = errors.New("unexpected status")
	errBodyTooLarge     = errors.New("response body too large")
	errRedirect         = errors.New("redirects are not allowed")
	errNoSchema         = errors.New("input schema is required")
	errExtensionPoints  = errors.New("invalid extension points")
	errTrailingData     = errors.New("unexpected trailing data")
)

// Load discovers tools from a configured v1alpha1 HTTP+JSON plugin sidecar and
// returns transport-neutral PluginTool registrations for the allowlisted tools.
func Load(ctx context.Context, cfg config.Plugin, client *http.Client) ([]tools.PluginTool, error) {
	err := config.CheckPluginEndpoint(cfg.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("plugin %q: endpoint: %w", cfg.Name, err)
	}

	allowed, err := allowlist(cfg)
	if err != nil {
		return nil, err
	}

	c := &httpClient{
		name:    cfg.Name,
		baseURL: strings.TrimRight(cfg.Endpoint, "/"),
		http:    noRedirectClient(client),
	}

	resp, err := c.discoverTools(ctx)
	if err != nil {
		return nil, fmt.Errorf("plugin %q: discover tools: %w", cfg.Name, err)
	}

	seen := make(map[string]bool, len(resp.Tools))

	byName := make(map[string]toolDescriptor, len(cfg.Tools))
	for _, d := range resp.Tools {
		if seen[d.Name] {
			return nil, fmt.Errorf("plugin %q: discover tools: %w %q", cfg.Name, errDuplicateTool, d.Name)
		}

		seen[d.Name] = true
		if allowed[d.Name] {
			byName[d.Name] = d
		}
	}

	out := make([]tools.PluginTool, 0, len(cfg.Tools))
	for _, name := range cfg.Tools {
		d, ok := byName[name]
		if !ok {
			return nil, fmt.Errorf("plugin %q: %w: %q", cfg.Name, errNotAdvertised, name)
		}

		pt, err := c.pluginTool(d)
		if err != nil {
			return nil, fmt.Errorf("plugin %q: tool %q: %w", cfg.Name, name, err)
		}

		out = append(out, pt)
	}

	return out, nil
}

func allowlist(cfg config.Plugin) (map[string]bool, error) {
	if len(cfg.Tools) == 0 {
		return nil, fmt.Errorf("plugin %q: %w", cfg.Name, errNoTools)
	}

	allowed := make(map[string]bool, len(cfg.Tools))
	for _, name := range cfg.Tools {
		if tools.IsReserved(tools.Tool(name)) {
			return nil, fmt.Errorf("plugin %q: %w %q", cfg.Name, errReservedTool, name)
		}

		if allowed[name] {
			return nil, fmt.Errorf("plugin %q: %w %q", cfg.Name, errDuplicateTool, name)
		}

		allowed[name] = true
	}

	return allowed, nil
}

type httpClient struct {
	name    string
	baseURL string
	http    *http.Client
}

type httpRequest struct {
	method   string
	path     string
	payload  []byte
	maxBytes int64
}

type rpcCall struct {
	op      string
	tool    tools.Tool
	path    string
	payload any
}

var (
	_ tools.PreSearcher = (*httpClient)(nil)
	_ tools.Annotator   = (*httpClient)(nil)
)

func (c *httpClient) PreSearch(ctx context.Context, req tools.PreSearchRequest) (tools.PreSearchResult, error) {
	var resp preSearchResponse

	err := c.postJSON(ctx, rpcCall{
		op:   "pre-search",
		tool: req.Tool,
		path: "/v1alpha1/pre-search",
		payload: preSearchRequest{
			Tool:      string(req.Tool),
			HEAD:      headPayload{Repo: req.HEAD.Repo, Commit: req.HEAD.Commit},
			Arguments: normalizeRawJSON(req.Arguments),
		},
	}, &resp)
	if err != nil {
		return tools.PreSearchResult{}, err
	}

	return tools.PreSearchResult{
		Paths:    resp.Paths,
		Query:    resp.Query,
		MaxFiles: resp.MaxFiles,
		Partial:  resp.Partial,
		Notes:    resp.Notes,
	}, nil
}

func (c *httpClient) Annotate(ctx context.Context, req tools.AnnotateRequest) (map[string][]tools.Annotation, error) {
	files := make([]fileDigestPayload, len(req.Files))
	for i, f := range req.Files {
		files[i] = fileDigestPayload{Path: f.Path, SHA256: f.SHA256, Size: f.Size}
	}

	var resp annotateResponse

	err := c.postJSON(ctx, rpcCall{
		op:   "annotate",
		tool: req.Tool,
		path: "/v1alpha1/annotate",
		payload: annotateRequest{
			Tool:      string(req.Tool),
			HEAD:      headPayload{Repo: req.HEAD.Repo, Commit: req.HEAD.Commit},
			Arguments: normalizeRawJSON(req.Arguments),
			Files:     files,
		},
	}, &resp)
	if err != nil {
		return nil, err
	}

	out := make(map[string][]tools.Annotation, len(resp.Annotations))
	for path, list := range resp.Annotations {
		annotations := make([]tools.Annotation, len(list))
		for i, a := range list {
			annotations[i] = tools.Annotation{Start: a.Start, End: a.End, Kind: a.Kind}
		}

		out[path] = annotations
	}

	return out, nil
}

func (c *httpClient) pluginTool(d toolDescriptor) (tools.PluginTool, error) {
	schema, err := parseSchema(d.InputSchema)
	if err != nil {
		return tools.PluginTool{}, err
	}

	hasAnnotate, err := parseExtensionPoints(d.ExtensionPoints)
	if err != nil {
		return tools.PluginTool{}, err
	}

	pt := tools.PluginTool{
		Name:        tools.Tool(d.Name),
		Title:       d.Title,
		Description: d.Description,
		InputSchema: schema,
		RepoArg:     d.RepoArg,
		RevisionArg: d.RevisionArg,
		PreSearch:   c,
	}
	if hasAnnotate {
		pt.Annotate = c
	}

	err = pt.Validate()
	if err != nil {
		return tools.PluginTool{}, err
	}

	return pt, nil
}

func (c *httpClient) discoverTools(ctx context.Context) (toolsResponse, error) {
	body, status, err := c.do(ctx, httpRequest{
		method:   http.MethodGet,
		path:     "/v1alpha1/tools",
		maxBytes: maxToolsResponseBytes,
	})
	if err != nil {
		return toolsResponse{}, err
	}

	if status != http.StatusOK {
		return toolsResponse{}, fmt.Errorf("%w %d", errUnexpectedStatus, status)
	}

	var resp toolsResponse

	err = decodeStrict(body, &resp)
	if err != nil {
		return toolsResponse{}, err
	}

	return resp, nil
}

func (c *httpClient) postJSON(ctx context.Context, call rpcCall, dst any) error {
	payload, err := json.Marshal(call.payload)
	if err != nil {
		return fmt.Errorf("plugin %q: marshal %s request: %w", c.name, call.op, err)
	}

	body, status, err := c.do(ctx, httpRequest{
		method:   http.MethodPost,
		path:     call.path,
		payload:  payload,
		maxBytes: maxEndpointResponseBytes,
	})
	if err != nil {
		return fmt.Errorf("plugin %q: %s %s: %w", c.name, call.op, call.tool, err)
	}

	if status == http.StatusBadRequest {
		if ue, ok := parseUserError(body); ok {
			return tools.UserError(ue)
		}

		return fmt.Errorf("plugin %q: %s %s: %w %d", c.name, call.op, call.tool, errUnexpectedStatus, status)
	}

	if status != http.StatusOK {
		return fmt.Errorf("plugin %q: %s %s: %w %d", c.name, call.op, call.tool, errUnexpectedStatus, status)
	}

	err = decodeStrict(body, dst)
	if err != nil {
		return fmt.Errorf("plugin %q: %s %s: %w", c.name, call.op, call.tool, err)
	}

	return nil
}

func (c *httpClient) do(ctx context.Context, r httpRequest) ([]byte, int, error) {
	var bodyReader io.Reader = http.NoBody
	if r.payload != nil {
		bodyReader = bytes.NewReader(r.payload)
	}

	req, err := http.NewRequestWithContext(ctx, r.method, c.baseURL+r.path, bodyReader)
	if err != nil {
		return nil, 0, fmt.Errorf("build request: %w", err)
	}

	req.Header.Set("Accept", "application/json")

	if r.payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("send request: %w", err)
	}

	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(resp.Body, r.maxBytes+1))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("read response: %w", err)
	}

	if int64(len(data)) > r.maxBytes {
		return nil, resp.StatusCode, fmt.Errorf("%w: exceeds %d bytes", errBodyTooLarge, r.maxBytes)
	}

	return data, resp.StatusCode, nil
}

func noRedirectClient(base *http.Client) *http.Client {
	var c http.Client
	if base != nil {
		c = *base
	}

	c.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errRedirect
	}

	return &c
}

func parseSchema(raw json.RawMessage) (*jsonschema.Schema, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, errNoSchema
	}

	var schema *jsonschema.Schema

	err := json.Unmarshal(raw, &schema)
	if err != nil {
		return nil, fmt.Errorf("invalid input schema: %w", err)
	}

	return schema, nil
}

func parseExtensionPoints(points []tools.ExtensionPoint) (bool, error) {
	if len(points) == 0 {
		return false, fmt.Errorf("%w: must not be empty", errExtensionPoints)
	}

	var hasPreSearch, hasAnnotate bool

	for _, ep := range points {
		switch ep {
		case tools.PreSearch:
			if hasPreSearch {
				return false, fmt.Errorf("%w: duplicate extension point %q", errExtensionPoints, ep)
			}

			hasPreSearch = true
		case tools.Annotate:
			if hasAnnotate {
				return false, fmt.Errorf("%w: duplicate extension point %q", errExtensionPoints, ep)
			}

			hasAnnotate = true
		default:
			return false, fmt.Errorf("%w: unknown extension point %q", errExtensionPoints, ep)
		}
	}

	if !hasPreSearch {
		return false, fmt.Errorf("%w: must include %q", errExtensionPoints, tools.PreSearch)
	}

	return hasAnnotate, nil
}

func decodeStrict(body []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()

	err := dec.Decode(dst)
	if err != nil {
		return fmt.Errorf("decode json: %w", err)
	}

	err = dec.Decode(&struct{}{})
	if !errors.Is(err, io.EOF) {
		return fmt.Errorf("decode json: %w", errTrailingData)
	}

	return nil
}

func parseUserError(body []byte) (string, bool) {
	var resp userErrorResponse

	err := decodeStrict(body, &resp)
	if err != nil {
		return "", false
	}

	if strings.TrimSpace(resp.UserError) == "" {
		return "", false
	}

	return resp.UserError, true
}

func normalizeRawJSON(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return json.RawMessage("{}")
	}

	return raw
}
