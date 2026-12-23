package github

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const (
	kmsScope   = "https://www.googleapis.com/auth/cloudkms"
	kmsTimeout = 10 * time.Second

	maxKMSReplyBytes = 4 << 10
)

func crc32c(data []byte) uint32 {
	return crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli))
}

type googleKMSKey struct {
	hc      *http.Client
	version string
}

func googleKMSSigner(ctx context.Context, version string) (appSigner, error) {
	// The token source uses this client for ADC exchanges throughout the server's lifetime.
	tokenCtx := context.WithValue(context.WithoutCancel(ctx), oauth2.HTTPClient, &http.Client{
		Timeout:       kmsTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	})

	hc, err := google.DefaultClient(tokenCtx, kmsScope)
	if err != nil {
		return nil, fmt.Errorf("github app Cloud KMS credentials: %w", err)
	}

	key := googleKMSKey{hc: hc, version: version}

	return key.sign, nil
}

func (k googleKMSKey) sign(ctx context.Context, digest [sha256.Size]byte) ([]byte, error) {
	payload := struct {
		Digest       map[string][]byte `json:"digest"`
		DigestCRC32C uint32            `json:"digestCrc32c,string"`
	}{
		Digest:       map[string][]byte{"sha256": digest[:]},
		DigestCRC32C: crc32c(digest[:]),
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode Cloud KMS signing request: %w", err)
	}

	endpoint := "https://cloudkms.googleapis.com/v1/" + k.version + ":asymmetricSign"

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("request Cloud KMS signature: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := k.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request Cloud KMS signature: %w", err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("sign with Cloud KMS: %w: HTTP %d", errUnexpectedResponse, resp.StatusCode)
	}

	var signed struct {
		Signature            []byte  `json:"signature"`
		SignatureCRC32C      *uint32 `json:"signatureCrc32c,string"`
		VerifiedDigestCRC32C bool    `json:"verifiedDigestCrc32c"`
		Name                 string  `json:"name"`
	}

	err = json.NewDecoder(io.LimitReader(resp.Body, maxKMSReplyBytes)).Decode(&signed)
	if err != nil {
		return nil, fmt.Errorf("decode Cloud KMS signing response: %w", err)
	}

	if signed.Name != k.version || !signed.VerifiedDigestCRC32C || len(signed.Signature) == 0 ||
		signed.SignatureCRC32C == nil || *signed.SignatureCRC32C != crc32c(signed.Signature) {
		return nil, fmt.Errorf("verify Cloud KMS signing response: %w", errIntegrity)
	}

	return signed.Signature, nil
}
