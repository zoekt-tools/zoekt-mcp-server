package github

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/githubtest"
)

const testKMSVersion = "projects/example-project/locations/global/keyRings/github/cryptoKeys/app/cryptoKeyVersions/1"

type kmsRoundTrip func(*http.Request) (*http.Response, error)

func (fn kmsRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestKMSAppInstallationToken(t *testing.T) {
	t.Parallel()
	gh := githubtest.Serve(t, 100, githubtest.Org{Login: "example-org"})

	privateKey, err := jwt.ParseRSAPrivateKeyFromPEM(gh.AppKey)
	if err != nil {
		t.Fatal(err)
	}

	var signs int

	kms := googleKMSKey{
		version: testKMSVersion,
		hc: &http.Client{Transport: kmsRoundTrip(func(r *http.Request) (*http.Response, error) {
			signs++

			want := "https://cloudkms.googleapis.com/v1/" + testKMSVersion + ":asymmetricSign"
			if r.Method != http.MethodPost || r.URL.String() != want {
				t.Fatalf("KMS request = %s %s, want POST %s", r.Method, r.URL, want)
			}

			var request struct {
				Digest   map[string][]byte `json:"digest"`
				Checksum uint32            `json:"digestCrc32c,string"`
			}

			err := json.NewDecoder(r.Body).Decode(&request)
			if err != nil {
				t.Fatal(err)
			}

			digest := request.Digest["sha256"]
			if len(digest) != sha256.Size || request.Checksum != crc32c(digest) {
				t.Fatal("KMS request lacks a valid SHA-256 digest and CRC32C checksum")
			}

			signature, err := rsa.SignPKCS1v15(rand.Reader, privateKey, crypto.SHA256, digest)
			if err != nil {
				t.Fatal(err)
			}

			body, err := json.Marshal(struct {
				Signature []byte `json:"signature"`
				Checksum  uint32 `json:"signatureCrc32c,string"`
				Verified  bool   `json:"verifiedDigestCrc32c"`
				Name      string `json:"name"`
			}{signature, crc32c(signature), true, testKMSVersion})
			if err != nil {
				t.Fatal(err)
			}

			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, nil
		})},
	}

	base, err := url.Parse(gh.URL)
	if err != nil {
		t.Fatal(err)
	}

	a := &app{
		id:     githubtest.AppID,
		sign:   kms.sign,
		api:    &client{base: base, hc: http.DefaultClient},
		tokens: map[string]installationToken{},
	}

	first, err := a.auth(t.Context(), "example-org")
	if err != nil || !strings.HasPrefix(first, "Bearer ") {
		t.Fatalf("install token request failed: %v", err)
	}

	second, err := a.auth(t.Context(), "example-org")
	if err != nil || first != second || signs != 1 {
		t.Fatalf("install token was not reused: signing requests = %d, error = %v", signs, err)
	}
}

func TestKMSSigningRejectsAnInvalidResponse(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{name: "denied", status: http.StatusForbidden, body: `response details`, want: "HTTP 403"},
		{name: "bad checksum", status: http.StatusOK, body: `{"signature":"YQ==","signatureCrc32c":"1","verifiedDigestCrc32c":true,"name":"` + testKMSVersion + `"}`, want: "integrity check failed"},
		{name: "missing checksum", status: http.StatusOK, body: `{"signature":"YQ==","verifiedDigestCrc32c":true,"name":"` + testKMSVersion + `"}`, want: "integrity check failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			k := googleKMSKey{
				version: testKMSVersion,
				hc: &http.Client{Transport: kmsRoundTrip(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
				})},
			}

			signature, err := k.sign(t.Context(), sha256.Sum256([]byte("jwt signing input")))
			if signature != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("sign returned a signature or an unexpected error: %v", err)
			}
		})
	}
}
