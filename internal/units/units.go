// Package units parses human-friendly resource sizes such as "512m" or "1.5g".
package units

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// ParseBytes parses a size with an optional binary suffix (b, k, m, g, t,
// optionally followed by "b" or "ib"; case-insensitive), e.g. "64m",
// "1.5GiB", "4096".
func ParseBytes(s string) (int64, error) {
	in := strings.ToLower(strings.TrimSpace(s))
	if in == "" {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	in = strings.TrimSuffix(in, "ib")
	in = strings.TrimSuffix(in, "b")
	mult := float64(1)
	if n := len(in); n > 0 {
		switch in[n-1] {
		case 'k':
			mult = 1 << 10
		case 'm':
			mult = 1 << 20
		case 'g':
			mult = 1 << 30
		case 't':
			mult = 1 << 40
		}
		if mult != 1 {
			in = in[:n-1]
		}
	}
	v, err := strconv.ParseFloat(in, 64)
	if err != nil || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	total := v * mult
	if total > math.MaxInt64/2 {
		return 0, fmt.Errorf("size %q too large", s)
	}
	return int64(total), nil
}
