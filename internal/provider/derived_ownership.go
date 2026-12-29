package provider

import (
	"crypto/sha256"
	"encoding/hex"
)

func tokenDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
