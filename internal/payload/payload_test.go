package payload

import (
	"bytes"
	"testing"
)

// R-32: text when valid UTF-8, else base64; Decode is Encode's inverse.
func TestEncodeDecode(t *testing.T) {
	tests := []struct {
		in      []byte
		want    string
		wantEnc string
	}{
		{[]byte("hello"), "hello", Text},
		{[]byte(""), "", Text},
		{[]byte("héllo ✓"), "héllo ✓", Text},
		{[]byte{0xff, 0xfe}, "//4=", Base64},
		{[]byte{'a', 0xc3}, "YcM=", Base64}, // truncated UTF-8 sequence
	}
	for _, tt := range tests {
		got, enc := Encode(tt.in)
		if got != tt.want || enc != tt.wantEnc {
			t.Errorf("Encode(%q) = %q %q, want %q %q", tt.in, got, enc, tt.want, tt.wantEnc)
		}
		back, err := Decode(got, enc)
		if err != nil || !bytes.Equal(back, tt.in) {
			t.Errorf("Decode(Encode(%q)) = %q, %v", tt.in, back, err)
		}
	}
}

func TestDecode(t *testing.T) {
	tests := []struct {
		s, enc string
		want   string
		err    bool
	}{
		{"x", "", "x", false},
		{"x", Text, "x", false},
		{"aGk=", Base64, "hi", false},
		{"aGk=", Text, "aGk=", false},
		{"!!", Base64, "", true},
		{"aGk", Base64, "", true}, // standard encoding needs padding
		{"x", "hex", "", true},
	}
	for _, tt := range tests {
		got, err := Decode(tt.s, tt.enc)
		if (err != nil) != tt.err || (!tt.err && string(got) != tt.want) {
			t.Errorf("Decode(%q, %q) = %q, %v", tt.s, tt.enc, got, err)
		}
	}
}
