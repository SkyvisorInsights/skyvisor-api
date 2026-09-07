package httpapi

import (
	"crypto/sha256"
	"encoding/base64"
)

// oauthChallengeFor computes the S256 code challenge for a verifier, mirroring
// what a real client does before starting the flow.
func oauthChallengeFor(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
