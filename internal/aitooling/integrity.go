package aitooling

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// verifyReleaseSHA256 binds a single release digest to the requested archive.
func verifyReleaseSHA256(body []byte, archive, got string) error {
	fields := strings.Fields(string(body))
	if len(fields) != 2 || strings.TrimPrefix(fields[1], "*") != archive {
		return fmt.Errorf("checksum asset does not name %s", archive)
	}
	digest, err := hex.DecodeString(fields[0])
	if err != nil || len(digest) != sha256.Size {
		return fmt.Errorf("invalid SHA-256 for %s", archive)
	}
	if !strings.EqualFold(fields[0], got) {
		return fmt.Errorf("checksum mismatch for %s", archive)
	}
	return nil
}
