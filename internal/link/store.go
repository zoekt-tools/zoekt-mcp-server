package link

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/github"
)

// storeFileMode keeps the binding file readable by the server user only.
const storeFileMode = 0o600

// Binding keeps Email and Login for the operator. Neither is used to
// authorize.
type Binding struct {
	Issuer   string        `json:"issuer"`
	Subject  string        `json:"subject"`
	GitHubID github.UserID `json:"githubID"`
	Login    string        `json:"login"`
	Email    string        `json:"email"`
	Linked   time.Time     `json:"linked"`
}

// ErrTaken exists because two callers on one GitHub account would each read
// what the other may.
var ErrTaken = errors.New("the GitHub account is linked to another caller")

var (
	errBadDocument    = errors.New("invalid bindings document")
	errInvalidBinding = errors.New("invalid binding")
)

// Store keeps one binding per issuer and subject, and each GitHub user ID
// in at most one binding.
type Store interface {
	Lookup(ctx context.Context, issuer, subject string) (Binding, bool, error)
	// Bind replaces the binding of b's issuer and subject. It returns
	// ErrTaken when another caller holds b.GitHubID. Each binding requires an
	// issuer, a subject, and a positive GitHub user ID.
	Bind(ctx context.Context, b Binding) error
}

// document is the JSON that every store keeps. parseDocument and bind hold
// the store's rules, so that no store keeps a copy of them.
type document struct {
	Bindings []Binding `json:"bindings"`
}

func parseDocument(raw []byte) (document, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	var d document

	err := dec.Decode(&d)
	if err != nil {
		return document{}, fmt.Errorf("decode bindings: %w", err)
	}

	_, err = dec.Token()
	if !errors.Is(err, io.EOF) {
		if err != nil {
			return document{}, fmt.Errorf("trailing content after bindings: %w", err)
		}

		return document{}, fmt.Errorf("%w: unexpected content after bindings", errBadDocument)
	}

	type key struct{ issuer, subject string }

	keys := make(map[key]bool, len(d.Bindings))

	ids := make(map[github.UserID]bool, len(d.Bindings))
	for _, b := range d.Bindings {
		err := b.validate()
		if err != nil {
			return document{}, err
		}

		k := key{b.Issuer, b.Subject}
		switch {
		case keys[k]:
			return document{}, fmt.Errorf("%w: %s at %s is bound twice", errBadDocument, b.Subject, b.Issuer)
		case ids[b.GitHubID]:
			return document{}, fmt.Errorf("%w: GitHub user ID %d is bound twice", errBadDocument, b.GitHubID)
		}

		keys[k], ids[b.GitHubID] = true, true
	}

	return d, nil
}

func (b Binding) validate() error {
	switch {
	case b.Issuer == "" || b.Subject == "":
		return fmt.Errorf("%w: no issuer or subject", errInvalidBinding)
	case b.GitHubID <= 0:
		return fmt.Errorf("%w: %s at %s: want a positive GitHub user ID", errInvalidBinding, b.Subject, b.Issuer)
	}

	return nil
}

func (d document) lookup(issuer, subject string) (Binding, bool) {
	i := slices.IndexFunc(d.Bindings, func(b Binding) bool { return b.Issuer == issuer && b.Subject == subject })
	if i < 0 {
		return Binding{}, false
	}

	return d.Bindings[i], true
}

func (d document) bind(b Binding) (document, error) {
	err := b.validate()
	if err != nil {
		return document{}, err
	}

	all := slices.DeleteFunc(
		slices.Clone(d.Bindings),
		func(o Binding) bool { return o.Issuer == b.Issuer && o.Subject == b.Subject },
	)
	if slices.ContainsFunc(all, func(o Binding) bool { return o.GitHubID == b.GitHubID }) {
		return document{}, ErrTaken
	}

	return document{Bindings: append(all, b)}, nil
}

func (d document) marshal() ([]byte, error) {
	all := append([]Binding{}, d.Bindings...)
	slices.SortFunc(all, func(a, b Binding) int {
		return cmp.Or(cmp.Compare(a.Issuer, b.Issuer), cmp.Compare(a.Subject, b.Subject))
	})
	raw, err := json.MarshalIndent(document{Bindings: all}, "", "  ")

	return append(raw, '\n'), err
}

// FileStore keeps the bindings in one JSON file. It reads the file on every
// call, so an operator who deletes a binding from it is not overwritten by
// the next link. Only one process may write it.
type FileStore struct {
	path string
	mu   sync.Mutex
}

// NewFileStore reads path, or creates it when it does not exist, so that an
// invalid file or a directory the server cannot write stops it at start.
func NewFileStore(path string) (*FileStore, error) {
	s := &FileStore{path: path}

	_, err := s.read()
	if errors.Is(err, fs.ErrNotExist) {
		err = s.write(document{})
	}

	if err != nil {
		return nil, err
	}

	return s, nil
}

// Lookup reads the stored binding for an issuer and subject.
func (s *FileStore) Lookup(_ context.Context, issuer, subject string) (Binding, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	d, err := s.read()
	if err != nil {
		return Binding{}, false, err
	}

	b, ok := d.lookup(issuer, subject)

	return b, ok, nil
}

// Bind replaces the caller binding while preserving unique GitHub account ownership.
func (s *FileStore) Bind(_ context.Context, b Binding) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	d, err := s.read()
	if err != nil {
		return err
	}

	d, err = d.bind(b)
	if err != nil {
		return err
	}

	return s.write(d)
}

func (s *FileStore) read() (document, error) {
	raw, err := os.ReadFile(s.path) //nolint:gosec // The operator chooses the store path.
	if err != nil {
		return document{}, fmt.Errorf("link store: %w", err)
	}

	d, err := parseDocument(raw)
	if err != nil {
		return document{}, fmt.Errorf("link store %s: %w", s.path, err)
	}

	return d, nil
}

func (s *FileStore) write(d document) error {
	raw, err := d.marshal()
	if err != nil {
		return fmt.Errorf("link store: %w", err)
	}

	dir := filepath.Dir(s.path)

	tmp, err := os.CreateTemp(dir, "."+filepath.Base(s.path)+".*")
	if err != nil {
		return fmt.Errorf("link store: %w", err)
	}

	defer func() { _ = os.Remove(tmp.Name()) }() //nolint:gosec // A file CreateTemp made beside the store.

	_, err = tmp.Write(raw)
	if err == nil {
		err = tmp.Chmod(storeFileMode)
	}

	if err == nil {
		err = tmp.Sync()
	}

	if cerr := tmp.Close(); err == nil {
		err = cerr
	}

	if err == nil {
		err = os.Rename(tmp.Name(), s.path) //nolint:gosec // The operator chooses the store path.
	}

	if err != nil {
		return fmt.Errorf("link store %s: %w", s.path, err)
	}

	dirFile, err := os.Open(dir) //nolint:gosec // The operator chooses the store path.
	if err == nil {
		_ = dirFile.Sync()
		_ = dirFile.Close()
	}

	return nil
}
