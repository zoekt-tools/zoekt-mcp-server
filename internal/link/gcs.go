package link

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const (
	gcsScope   = "https://www.googleapis.com/auth/devstorage.read_write"
	gcsTimeout = 10 * time.Second
	// Another instance wins a race only when two people finish a link in
	// the same moment, so a few attempts are plenty.
	gcsAttempts = 8
	gcsBackoff  = 10 * time.Millisecond

	maxGCSErrorBytes = 4 << 10
)

var (
	errConflict      = errors.New("another writer wrote first")
	errNoGeneration  = errors.New("the download carries no x-goog-generation")
	errStorageStatus = errors.New("unexpected status")
)

// GCSStore keeps the bindings in one Cloud Storage object, in the document
// that FileStore writes. A bind uploads only if the object's generation is
// still the one it read, so instances that bind at once never lose or
// duplicate a binding. A missing object is an empty store.
type GCSStore struct {
	hc       *http.Client
	download string
	upload   string
	name     string
}

// NewGCSStore finds Application Default Credentials, reads the object and
// creates it when it is missing, so that missing credentials, a wrong
// bucket, a permission the server lacks or a corrupt object stop it at
// start.
func NewGCSStore(ctx context.Context, endpoint, bucket, object string) (*GCSStore, error) {
	// The token source refreshes with this context for the life of the
	// server, so it must outlive ctx.
	tokenCtx := context.WithValue(context.WithoutCancel(ctx), oauth2.HTTPClient, &http.Client{Timeout: gcsTimeout})

	creds, err := google.FindDefaultCredentials(tokenCtx, gcsScope)
	if err != nil {
		return nil, fmt.Errorf("link store gs://%s/%s: %w", bucket, object, err)
	}

	return newGCSStore(ctx, oauth2.NewClient(tokenCtx, creds.TokenSource), endpoint, bucket, object)
}

func newGCSStore(ctx context.Context, hc *http.Client, endpoint, bucket, object string) (*GCSStore, error) {
	c := *hc
	c.Timeout = gcsTimeout
	// The oauth2 transport would put the token on a redirected request too.
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	base := strings.TrimSuffix(endpoint, "/")
	s := &GCSStore{
		hc:       &c,
		download: base + "/storage/v1/b/" + url.PathEscape(bucket) + "/o/" + url.PathEscape(object) + "?alt=media",
		upload: base + "/upload/storage/v1/b/" + url.PathEscape(
			bucket,
		) + "/o?" + url.Values{
			"uploadType": {"media"},
			"name":       {object},
		}.Encode(),
		name: "gs://" + bucket + "/" + object,
	}

	_, gen, err := s.read(ctx)
	if err == nil && gen == 0 {
		err = s.write(ctx, document{}, 0)
		if errors.Is(err, errConflict) {
			err = nil
		}
	}

	if err != nil {
		return nil, err
	}

	return s, nil
}

// Lookup reads the stored binding for an issuer and subject.
func (s *GCSStore) Lookup(ctx context.Context, issuer, subject string) (Binding, bool, error) {
	d, _, err := s.read(ctx)
	if err != nil {
		return Binding{}, false, err
	}

	b, ok := d.lookup(issuer, subject)

	return b, ok, nil
}

// Bind saves a binding with a generation precondition and retries concurrent updates.
func (s *GCSStore) Bind(ctx context.Context, b Binding) error {
	for attempt := range gcsAttempts {
		if attempt > 0 {
			select {
			case <-time.After(rand.N(gcsBackoff << attempt)): //nolint:gosec // Jitter, not a secret.
			case <-ctx.Done():
				return fmt.Errorf("link store %s: %w", s.name, ctx.Err())
			}
		}

		d, gen, err := s.read(ctx)
		if err != nil {
			return err
		}

		d, err = d.bind(b)
		if err != nil {
			return err
		}

		err = s.write(ctx, d, gen)
		if !errors.Is(err, errConflict) {
			return err
		}
	}

	return fmt.Errorf("link store %s: %w %d times in a row", s.name, errConflict, gcsAttempts)
}

// read returns generation 0 when the object does not exist.
func (s *GCSStore) read(ctx context.Context) (document, int64, error) {
	req, err := http.NewRequestWithContext( //nolint:gosec // The operator chooses the endpoint, bucket and object.
		ctx,
		http.MethodGet,
		s.download,
		http.NoBody,
	)
	if err != nil {
		return document{}, 0, fmt.Errorf("link store %s: %w", s.name, err)
	}

	resp, err := s.hc.Do(req) //nolint:gosec // The operator chooses the endpoint, bucket and object.
	if err != nil {
		return document{}, 0, fmt.Errorf("link store %s: %w", s.name, err)
	}

	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return document{}, 0, nil
	default:
		return document{}, 0, s.refused("read", resp)
	}

	gen, err := strconv.ParseInt(resp.Header.Get("X-Goog-Generation"), 10, 64)
	if err != nil || gen <= 0 {
		return document{}, 0, fmt.Errorf("link store %s: %w", s.name, errNoGeneration)
	}

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return document{}, 0, fmt.Errorf("link store %s: %w", s.name, err)
	}

	d, err := parseDocument(raw)
	if err != nil {
		return document{}, 0, fmt.Errorf("link store %s: %w", s.name, err)
	}

	return d, gen, nil
}

// write sets no predefinedAcl, so the object has only the bucket's uniform
// access.
func (s *GCSStore) write(ctx context.Context, d document, gen int64) error {
	raw, err := d.marshal()
	if err != nil {
		return fmt.Errorf("link store %s: %w", s.name, err)
	}

	u := s.upload + "&ifGenerationMatch=" + strconv.FormatInt(gen, 10)

	req, err := http.NewRequestWithContext( //nolint:gosec // The operator chooses the endpoint, bucket and object.
		ctx,
		http.MethodPost,
		u,
		bytes.NewReader(raw),
	)
	if err != nil {
		return fmt.Errorf("link store %s: %w", s.name, err)
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := s.hc.Do(req) //nolint:gosec // The operator chooses the endpoint, bucket and object.
	if err != nil {
		return fmt.Errorf("link store %s: %w", s.name, err)
	}

	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusPreconditionFailed:
		return errConflict
	default:
		return s.refused("write", resp)
	}
}

// refused keeps Cloud Storage's message, which names the permission that
// the server's account lacks.
func (s *GCSStore) refused(op string, resp *http.Response) error {
	var body struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}

	err := json.NewDecoder(io.LimitReader(resp.Body, maxGCSErrorBytes)).Decode(&body)
	if err == nil && body.Error.Message != "" {
		return fmt.Errorf("link store %s: %s: %w %s: %s", s.name, op, errStorageStatus, resp.Status, body.Error.Message)
	}

	return fmt.Errorf("link store %s: %s: %w %s", s.name, op, errStorageStatus, resp.Status)
}
