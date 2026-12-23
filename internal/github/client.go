package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const (
	apiVersion = "2022-11-28"
	perPage    = "100"
	// maxPages bounds one listing at 100,000 items, far above any org, so a
	// Link header that never ends fails the refresh instead of looping.
	maxPages     = 1000
	maxBodyBytes = 32 << 20

	maxErrorBodyBytes    = 4 << 10
	maxErrorMessageBytes = 200
)

// ErrRateLimited is wrapped by an APIError that GitHub sent for its primary
// or secondary rate limit.
var ErrRateLimited = errors.New("github rate limit")

var (
	errConfig             = errors.New("invalid github configuration")
	errUnexpectedResponse = errors.New("unexpected response")
	errCodeRefused        = errors.New("the code was refused")
	errBadIdentity        = errors.New("invalid entry")
	errIntegrity          = errors.New("integrity check failed")
)

// APIError is any answer of GitHub that is not a success. A refresh treats
// every one as a failure, never as an empty list.
type APIError struct {
	Method      string
	Path        string
	Status      int
	Message     string
	RateLimited bool
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("github: %s %s: %d", e.Method, e.Path, e.Status)
	if e.Message != "" {
		msg += " " + e.Message
	}

	return msg
}

func (e *APIError) Unwrap() error {
	if e.RateLimited {
		return ErrRateLimited
	}

	return nil
}

type client struct {
	base *url.URL
	hc   *http.Client
}

// do sends one request with the Authorization header auth and decodes a
// success into out. Redirects are errors, because GitHub redirects a renamed
// repository and the refresh must not read it under its old name.
func (c *client) do(ctx context.Context, method, rawURL, auth string, out any) (http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("github: %w", err)
	}

	return c.send(req, auth, out)
}

func (c *client) send(req *http.Request, auth string, out any) (http.Header, error) {
	method := req.Method
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-Github-Api-Version", apiVersion)
	req.Header.Set("User-Agent", "zoekt-mcp-server")
	req.Header.Set("Authorization", auth)

	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("github: %s %s: %w", method, req.URL.Path, err)
	}

	defer func() { _ = resp.Body.Close() }()

	body := io.LimitReader(resp.Body, maxBodyBytes)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, apiError(req, resp, body)
	}

	if out == nil {
		return resp.Header, nil
	}

	err = json.NewDecoder(body).Decode(out)
	if err != nil {
		return nil, fmt.Errorf("github: %s %s: decode: %w", method, req.URL.Path, err)
	}

	return resp.Header, nil
}

func apiError(req *http.Request, resp *http.Response, body io.Reader) *APIError {
	var parsed struct {
		Message string `json:"message"`
	}

	e := &APIError{Method: req.Method, Path: req.URL.Path, Status: resp.StatusCode}

	err := json.NewDecoder(io.LimitReader(body, maxErrorBodyBytes)).Decode(&parsed)
	if err == nil {
		e.Message = parsed.Message[:min(len(parsed.Message), maxErrorMessageBytes)]
	}

	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		e.RateLimited = true
	case http.StatusForbidden:
		e.RateLimited = resp.Header.Get("X-Ratelimit-Remaining") == "0" ||
			resp.Header.Get("Retry-After") != "" ||
			strings.Contains(strings.ToLower(e.Message), "rate limit")
	}

	return e
}

func (c *client) url(path string, q url.Values) string {
	u := *c.base
	u.Path = strings.TrimSuffix(u.Path, "/") + path
	u.RawQuery = q.Encode()

	return u.String()
}

// list reads every page of path. page decodes one page's body into items.
func list[T any](
	ctx context.Context,
	c *client,
	auth, path string,
	q url.Values,
	page func(json.RawMessage) ([]T, error),
) ([]T, error) {
	if q == nil {
		q = url.Values{}
	}

	q.Set("per_page", perPage)
	next := c.url(path, q)

	var all []T

	for range maxPages {
		var raw json.RawMessage

		h, err := c.do(ctx, http.MethodGet, next, auth, &raw)
		if err != nil {
			return nil, err
		}

		items, err := page(raw)
		if err != nil {
			return nil, fmt.Errorf("github: GET %s: %w", path, err)
		}

		all = append(all, items...)

		next = nextLink(h.Get("Link"))
		if next == "" {
			return all, nil
		}

		err = c.sameAPI(next)
		if err != nil {
			return nil, err
		}
	}

	return nil, fmt.Errorf("github: GET %s: %w: more than %d pages", path, errUnexpectedResponse, maxPages)
}

// sameAPI refuses a next page outside the API base, which would carry the
// token to another host.
func (c *client) sameAPI(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != c.base.Scheme || u.Host != c.base.Host ||
		!strings.HasPrefix(u.Path, strings.TrimSuffix(c.base.Path, "/")+"/") {
		return fmt.Errorf("github: %w: a Link header points outside %s: %q", errUnexpectedResponse, c.base, raw)
	}

	return nil
}

func nextLink(header string) string {
	for part := range strings.SplitSeq(header, ",") {
		target, params, ok := strings.Cut(part, ";")
		if !ok {
			continue
		}

		target = strings.TrimSpace(target)
		if !strings.HasPrefix(target, "<") || !strings.HasSuffix(target, ">") {
			continue
		}

		for p := range strings.SplitSeq(params, ";") {
			if strings.TrimSpace(p) == `rel="next"` {
				return target[1 : len(target)-1]
			}
		}
	}

	return ""
}

func array[T any](raw json.RawMessage) ([]T, error) {
	var items []T

	err := json.Unmarshal(raw, &items)
	if err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}

	return items, nil
}
