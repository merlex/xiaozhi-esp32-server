package ota

import (
	"fmt"
	"strconv"
	"strings"
)

// ParseDotVersion parses a strict dot-separated decimal version matching ESP32's
// Ota::ParseVersion (digits and '.' only, no leading/trailing/empty segments).
func ParseDotVersion(v string) ([]int, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, fmt.Errorf("version is empty")
	}
	parts := strings.Split(v, ".")
	out := make([]int, len(parts))
	for i, p := range parts {
		if p == "" {
			return nil, fmt.Errorf("invalid version %q: empty segment", v)
		}
		for _, r := range p {
			if r < '0' || r > '9' {
				return nil, fmt.Errorf("invalid version %q: non-numeric segment %q", v, p)
			}
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, fmt.Errorf("invalid version %q: %w", v, err)
		}
		out[i] = n
	}
	return out, nil
}

// CompareDotVersion compares two dot-separated decimal versions.
// Returns -1 if a < b, 0 if a == b, +1 if a > b.
func CompareDotVersion(a, b string) (int, error) {
	pa, err := ParseDotVersion(a)
	if err != nil {
		return 0, err
	}
	pb, err := ParseDotVersion(b)
	if err != nil {
		return 0, err
	}
	n := len(pa)
	if len(pb) > n {
		n = len(pb)
	}
	for i := 0; i < n; i++ {
		var va, vb int
		if i < len(pa) {
			va = pa[i]
		}
		if i < len(pb) {
			vb = pb[i]
		}
		if va < vb {
			return -1, nil
		}
		if va > vb {
			return 1, nil
		}
	}
	return 0, nil
}
