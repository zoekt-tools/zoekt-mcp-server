package authtest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"
)

// Test tokens select the responses returned by the tokeninfo endpoint.
const (
	Valid        = "fake-token-valid-alice"
	OtherDomain  = "fake-token-valid-mallory"
	OtherClient  = "fake-token-other-client"
	Unverified   = "fake-token-unverified-email"
	Expired      = "fake-token-expired"
	NoEmailScope = "fake-token-no-email-scope"
	Revoked      = "fake-token-revoked"
	// Unavailable makes Tokeninfo fail with 503 and a body that quotes the
	// token and UnavailableBody, so a test can check that neither reaches the
	// client.
	Unavailable     = "fake-token-tokeninfo-down"
	UnavailableBody = "tokeninfo backend exploded"
)

// The default test identity uses these subject and email values.
const (
	ValidSubject = "110169484474386276334"
	ValidEmail   = "alice@example.com"
)

// AllowedDomain is the email domain accepted by authentication fixtures.
const AllowedDomain = "example.com"

// Tokeninfo serves Google token verification responses and counts requests by token.
type Tokeninfo struct {
	URL      string
	ClientID string

	mu    sync.Mutex
	calls map[string]int
}

// ServeTokeninfo starts a local tokeninfo endpoint and stops it during test cleanup.
func ServeTokeninfo(tb testing.TB, clientID string) *Tokeninfo {
	tb.Helper()
	f := &Tokeninfo{ClientID: clientID, calls: make(map[string]int)}
	ts := httptest.NewServer(f)
	tb.Cleanup(ts.Close)
	f.URL = ts.URL + "/tokeninfo"
	return f
}

// Calls returns the number of verification requests for a token.
func (f *Tokeninfo) Calls(token string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[token]
}

func (f *Tokeninfo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.RawQuery != "" {
		http.Error(w, `{"error":"invalid_request","error_description":"send the token as a POST form field"}`, http.StatusBadRequest)
		return
	}
	token := r.PostFormValue("access_token")
	f.mu.Lock()
	f.calls[token]++
	f.mu.Unlock()

	info := map[string]string{
		"azp":            f.ClientID,
		"aud":            f.ClientID,
		"sub":            ValidSubject,
		"scope":          "https://www.googleapis.com/auth/userinfo.email openid",
		"exp":            strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10),
		"expires_in":     "3599",
		"email":          ValidEmail,
		"email_verified": "true",
		"access_type":    "online",
	}
	switch token {
	case Valid:
	case OtherDomain:
		info["sub"], info["email"] = "104729384756102938475", "mallory@other.example"
	case OtherClient:
		info["aud"], info["azp"] = "999-other.apps.googleusercontent.com", "999-other.apps.googleusercontent.com"
	case Unverified:
		info["email_verified"] = "false"
	case Expired:
		info["exp"], info["expires_in"] = strconv.FormatInt(time.Now().Add(-time.Minute).Unix(), 10), "0"
	case NoEmailScope:
		info["scope"] = "openid"
	case Unavailable:
		http.Error(w, UnavailableBody+" while checking "+token, http.StatusServiceUnavailable)
		return
	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_token","error_description":"Invalid Value"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(info)
}
