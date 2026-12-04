package config

import (
	"math"
	"strconv"
	"testing"
)

func TestParseByteSize(t *testing.T) {
	tests := []struct {
		in   string
		want ByteSize
	}{
		{"0", 0}, {"1", 1}, {"1048576", MiB}, {"10B", 10}, {"10b", 10},
		{"1KiB", KiB}, {"1kib", KiB}, {"1MiB", MiB}, {"4MiB", 4 * MiB}, {"1GiB", GiB}, {"2TiB", 2 * TiB},
		{"1KB", 1000}, {"512KB", 512000}, {"1MB", 1e6}, {"1GB", 1e9}, {"1TB", 1e12},
		{" 1 MiB ", MiB}, {"1.5KiB", 1536}, {"0.5MiB", 512 * KiB}, {"2.5KB", 2500},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := ParseByteSize(tt.in)
			if err != nil || got != tt.want {
				t.Errorf("ParseByteSize(%q) = %d, %v; want %d", tt.in, got, err, tt.want)
			}
		})
	}
}

func TestParseByteSizeErrors(t *testing.T) {
	for _, in := range []string{
		"", "  ", "MiB", "abc", "-1", "-1MiB", "-0.5KiB", "1.3B", "0.1KiB", "1XB", "NaN", "Inf",
		"9223372036854775807KiB", strconv.FormatFloat(math.MaxInt64, 'f', 0, 64) + "0", "1e30TiB",
	} {
		if got, err := ParseByteSize(in); err == nil {
			t.Errorf("ParseByteSize(%q) = %d, want an error", in, got)
		}
	}
}

func TestByteSizeString(t *testing.T) {
	for b, want := range map[ByteSize]string{
		0: "0B", 1: "1B", 1000: "1000B", KiB: "1KiB", 1536: "1536B", MiB: "1MiB", 4 * MiB: "4MiB",
		GiB: "1GiB", TiB: "1TiB", 1024 * TiB: "1024TiB",
	} {
		if got := b.String(); got != want {
			t.Errorf("%d.String() = %q, want %q", int64(b), got, want)
		}
		if back, err := ParseByteSize(want); err != nil || back != b {
			t.Errorf("round trip %q: %d %v", want, back, err)
		}
	}
}

func TestByteSizeFlagValue(t *testing.T) {
	var b ByteSize
	if err := b.Set("2MiB"); err != nil || b != 2*MiB {
		t.Errorf("Set: %d %v", b, err)
	}
	if err := b.Set("bad"); err == nil || b != 2*MiB {
		t.Errorf("Set(bad): %d %v", b, err)
	}
	if b.Type() != "size" {
		t.Errorf("Type = %q", b.Type())
	}
}
