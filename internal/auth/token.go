// Package auth provides cryptographic token generation and WebDAV authentication.
package auth

import (
	"crypto/rand"
	"encoding/base64"
)

// NewToken generates a cryptographically secure, URL-safe random token with n bytes of entropy.
func NewToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		// rand.Read should never fail on a healthy OS; panic if entropy is unavailable.
		panic("failed to read crypto/rand: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}
