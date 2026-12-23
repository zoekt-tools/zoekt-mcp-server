// Package gcstest fakes the two calls of the Cloud Storage JSON API that the
// link store makes, a media download and a media upload, with the
// generation numbers and ifGenerationMatch preconditions of the real
// service. It also answers the token endpoint of an authorized_user
// credential, so a server under test can find its credentials the way it
// does in production. It can answer any call with a fault, such as a 503 or
// a slow response.
package gcstest

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	// Token is the access token the fake requires on every storage call.
	Token = "fake-gcs-token" //nolint:gosec // A test value, not a credential.
	// RefreshToken is the test credential accepted by the token endpoint.
	RefreshToken = "fake-gcs-refresh" //nolint:gosec // A test value, not a credential.
)

// Fault answers the next Times requests of Method, GET for a download or
// POST for an upload, after Delay. A zero Status answers as usual after the
// delay. Times 0 means every request.
type Fault struct {
	Method string
	Status int
	Delay  time.Duration
	Times  int
}

// Request is a storage call as the fake saw it and the status it answered.
type Request struct {
	Method string
	URL    *url.URL
	Status int
}

type object struct {
	data       []byte
	generation int64
}

// Server serves test storage objects, generation checks, and OAuth token responses.
type Server struct {
	URL string

	mu         sync.Mutex
	objects    map[string]object
	generation int64
	faults     []*Fault
	requests   []Request
}

// Serve starts the test storage server and stops it during test cleanup.
func Serve(tb testing.TB) *Server {
	tb.Helper()

	s := &Server{objects: map[string]object{}, generation: 1764316800000000}
	ts := httptest.NewServer(s)
	tb.Cleanup(ts.Close)
	s.URL = ts.URL

	return s
}

// Credentials writes an Application Default Credentials file whose token
// endpoint is the fake and returns its path, for GOOGLE_APPLICATION_CREDENTIALS.
func (s *Server) Credentials(tb testing.TB) string {
	tb.Helper()

	raw, err := json.Marshal(map[string]string{
		"type": "authorized_user", "client_id": "fake-client", "client_secret": "fake-secret",
		"refresh_token": RefreshToken, "token_uri": s.URL + "/token",
	})
	if err != nil {
		tb.Fatal(err)
	}

	path := filepath.Join(tb.TempDir(), "application_default_credentials.json")

	err = os.WriteFile(path, raw, 0o600)
	if err != nil {
		tb.Fatal(err)
	}

	return path
}

// Object returns the data and generation of an object.
func (s *Server) Object(bucket, name string) ([]byte, int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	o, ok := s.objects[bucket+"/"+name]

	return o.data, o.generation, ok
}

// Put writes an object as another writer would, with a new generation.
func (s *Server) Put(bucket, name string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.put(bucket+"/"+name, data)
}

// Delete removes an object as an operator would.
func (s *Server) Delete(bucket, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.objects, bucket+"/"+name)
}

// Fail adds a response fault for matching storage requests.
func (s *Server) Fail(f Fault) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.faults = append(s.faults, &f)
}

// Requests returns a copy of the recorded storage calls.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]Request(nil), s.requests...)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/token" {
		s.token(w, r)

		return
	}

	rec := &recorder{ResponseWriter: w, status: http.StatusOK}
	s.storage(rec, r)
	s.mu.Lock()
	defer s.mu.Unlock()

	s.requests = append(s.requests, Request{Method: r.Method, URL: r.URL, Status: rec.status})
}

func (s *Server) put(key string, data []byte) int64 {
	s.generation++
	s.objects[key] = object{data: append([]byte(nil), data...), generation: s.generation}

	return s.generation
}

func (s *Server) storage(w http.ResponseWriter, r *http.Request) {
	f := s.fault(r.Method)
	if f.Status != 0 {
		if wait(r, f.Delay) {
			fail(w, f.Status, "injected fault")
		}

		return
	}

	if r.Header.Get("Authorization") != "Bearer "+Token {
		fail(w, http.StatusUnauthorized, "Invalid Credentials")

		return
	}

	parts := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/")
	switch {
	case r.Method == http.MethodGet && matchPath(parts, "storage", "v1", "b", "*", "o", "*"):
		s.serveDownload(w, r, parts[3], parts[5], f.Delay)
	case r.Method == http.MethodPost && matchPath(parts, "upload", "storage", "v1", "b", "*", "o"):
		s.serveUpload(w, r, parts[4], f.Delay)
	default:
		fail(w, http.StatusNotFound, "Not Found")
	}
}

// matchPath reports whether parts has the segments of pattern, where *
// matches any segment.
func matchPath(parts []string, pattern ...string) bool {
	if len(parts) != len(pattern) {
		return false
	}

	for i, p := range pattern {
		if p != "*" && p != parts[i] {
			return false
		}
	}

	return true
}

func (s *Server) serveDownload(w http.ResponseWriter, r *http.Request, rawBucket, rawName string, delay time.Duration) {
	if r.URL.Query().Get("alt") != "media" {
		fail(w, http.StatusBadRequest, "this fake serves only alt=media")

		return
	}

	bucket, err1 := url.PathUnescape(rawBucket)

	name, err2 := url.PathUnescape(rawName)
	if err1 != nil || err2 != nil {
		fail(w, http.StatusBadRequest, "bad path")

		return
	}

	s.download(w, r, bucket+"/"+name, delay)
}

func (s *Server) serveUpload(w http.ResponseWriter, r *http.Request, rawBucket string, delay time.Duration) {
	q := r.URL.Query()
	if q.Get("uploadType") != "media" || q.Get("name") == "" {
		fail(w, http.StatusBadRequest, "this fake serves only uploadType=media with a name")

		return
	}

	bucket, err := url.PathUnescape(rawBucket)
	if err != nil {
		fail(w, http.StatusBadRequest, "bad path")

		return
	}

	if wait(r, delay) {
		s.upload(w, r, bucket, q.Get("name"), q)
	}
}

// wait reports whether the request is still there after d.
func wait(r *http.Request, d time.Duration) bool {
	select {
	case <-time.After(d):
		return true
	case <-r.Context().Done():
		return false
	}
}

func (s *Server) fault(method string) Fault {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i, f := range s.faults {
		if f.Method != method {
			continue
		}

		if f.Times > 0 {
			if f.Times--; f.Times == 0 {
				s.faults = append(s.faults[:i:i], s.faults[i+1:]...)
			}
		}

		return *f
	}

	return Fault{}
}

// download reads the object before the delay, so two delayed downloads that
// start before either writer uploads see one generation.
func (s *Server) download(w http.ResponseWriter, r *http.Request, key string, delay time.Duration) {
	s.mu.Lock()
	o, ok := s.objects[key]
	s.mu.Unlock()

	if !wait(r, delay) {
		return
	}

	if !ok {
		fail(w, http.StatusNotFound, "No such object: "+key)

		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Goog-Generation", strconv.FormatInt(o.generation, 10))
	_, _ = w.Write(o.data)
}

func (s *Server) upload(w http.ResponseWriter, r *http.Request, bucket, name string, q url.Values) {
	data, err := io.ReadAll(r.Body)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())

		return
	}

	key := bucket + "/" + name

	s.mu.Lock()
	defer s.mu.Unlock()

	if raw, ok := q["ifGenerationMatch"]; ok {
		want, err := strconv.ParseInt(raw[0], 10, 64)
		if err != nil {
			fail(w, http.StatusBadRequest, "bad ifGenerationMatch")

			return
		}

		if s.objects[key].generation != want {
			fail(w, http.StatusPreconditionFailed, "At least one of the pre-conditions you specified did not hold.")

			return
		}
	}

	gen := s.put(key, data)

	w.Header().Set("Content-Type", "application/json")
	writeJSON(w, map[string]string{"bucket": bucket, "name": name, "generation": strconv.FormatInt(gen, 10)})
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	err := r.ParseForm()
	if err != nil || r.PostForm.Get("grant_type") != "refresh_token" || r.PostForm.Get("refresh_token") != RefreshToken {
		fail(w, http.StatusBadRequest, "invalid_grant")

		return
	}

	w.Header().Set("Content-Type", "application/json")
	writeJSON(w, map[string]any{"access_token": Token, "token_type": "Bearer", "expires_in": 3600})
}

func fail(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	writeJSON(w, map[string]any{"error": map[string]any{"code": status, "message": msg}})
}

func writeJSON(w http.ResponseWriter, v any) {
	err := json.NewEncoder(w).Encode(v)
	if err != nil {
		panic(http.ErrAbortHandler)
	}
}

type recorder struct {
	http.ResponseWriter

	status int
}

func (r *recorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}
