package security

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// SecretKeySize is the only accepted length of decoded secret material.
const SecretKeySize = 32

// ErrInvalidSecret indicates that a configured secret is empty, contains
// embedded whitespace, is not standard padded Base64, or does not decode to
// exactly SecretKeySize bytes.
var ErrInvalidSecret = errors.New("invalid secret")

// DecodeSecret validates and decodes a secret value. The value must be
// standard padded Base64 (RawStdEncoding and URL-safe variants are rejected),
// must not contain internal whitespace, and must decode to exactly 32 bytes.
// Surrounding whitespace is tolerated.
func DecodeSecret(value string) ([]byte, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: value must not be empty", ErrInvalidSecret)
	}
	if strings.ContainsAny(trimmed, " \t\r\n") {
		return nil, fmt.Errorf("%w: value must not contain whitespace", ErrInvalidSecret)
	}

	decoded, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: value must be standard padded Base64", ErrInvalidSecret)
	}
	if len(decoded) != SecretKeySize {
		return nil, fmt.Errorf("%w: value must decode to 32 bytes, got %d", ErrInvalidSecret, len(decoded))
	}

	return decoded, nil
}
