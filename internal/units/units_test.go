package units

import "testing"

func TestParseBytes(t *testing.T) {
	cases := map[string]int64{
		"0": 0, "4096": 4096, "1k": 1024, "1K": 1024, "64m": 64 << 20, "64MB": 64 << 20,
		"1.5g": 3 << 29, "2GiB": 2 << 30, "1t": 1 << 40, "10b": 10, "\t7k\n": 7 << 10,
	}
	for in, want := range cases {
		got, err := ParseBytes(in)
		if err != nil || got != want {
			t.Errorf("ParseBytes(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "m", "-1m", "abc", "1x", "NaN", "inf", "1e30t"} {
		if _, err := ParseBytes(bad); err == nil {
			t.Errorf("ParseBytes(%q) succeeded", bad)
		}
	}
}
