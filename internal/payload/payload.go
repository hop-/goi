// Package payload converts message payloads to and from the text forms
// that goi's agent-facing surfaces use (R-32): the MCP tools and the CLI's
// output print a payload as text when it is valid UTF-8, else as base64,
// and MCP inputs take a string with an encoding.
package payload

import (
	"encoding/base64"
	"fmt"
	"unicode/utf8"
)

// Encodings of a payload string.
const (
	Text   = "text"   // the payload is the string's UTF-8 bytes
	Base64 = "base64" // the payload is the string's standard base64 decoding
)

// Encode returns b as text when it is valid UTF-8, else as standard
// base64, with the encoding used.
func Encode(b []byte) (string, string) {
	if utf8.Valid(b) {
		return string(b), Text
	}
	return base64.StdEncoding.EncodeToString(b), Base64
}

// Decode returns the bytes of s in encoding enc: Text (or "") for the
// string's UTF-8 bytes, Base64 for its standard base64 decoding. An
// unknown encoding or invalid base64 is an error.
func Decode(s, enc string) ([]byte, error) {
	switch enc {
	case "", Text:
		return []byte(s), nil
	case Base64:
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return nil, fmt.Errorf("invalid base64 payload: %w", err)
		}
		return b, nil
	default:
		return nil, fmt.Errorf("unknown payload encoding %q: use %s or %s", enc, Text, Base64)
	}
}
