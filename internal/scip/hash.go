package scip

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"strconv"
)

// HashesFile is the JSON shape of hashes.json produced alongside a .scip index.
type HashesFile struct {
	Files map[string]string `json:"files"`
}

// ContentHash normalizes CRLF line endings to LF, computes SHA-256, and returns
// the first 64 bits as a big-endian uint64.
func ContentHash(data []byte) uint64 {
	if bytes.Contains(data, []byte("\r\n")) {
		data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
	}
	sum := sha256.Sum256(data)
	return binary.BigEndian.Uint64(sum[:8])
}

// FormatContentHashHex formats a content hash as 16 lowercase hexadecimal characters.
func FormatContentHashHex(h uint64) string {
	return fmt.Sprintf("%016x", h)
}

// ParseContentHashHex parses a 16-character hexadecimal content hash string.
func ParseContentHashHex(s string) (uint64, error) {
	if len(s) != 16 {
		return 0, fmt.Errorf("scip: invalid content hash %q: want 16 hex characters", s)
	}
	h, err := strconv.ParseUint(s, 16, 64)
	if err != nil {
		return 0, fmt.Errorf("scip: invalid content hash %q: %w", s, err)
	}
	return h, nil
}
