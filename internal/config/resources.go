package config

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// DefaultResources holds server-wide container quota defaults applied to new
// rooms when a request leaves a field unset, and reconciled live onto existing
// unlimited room containers at Manager startup.
type DefaultResources struct {
	Memory            int64
	MemoryReservation int64
	MemorySwap        int64
	NanoCPUs          int64
	CPUShares         int64
	PidsLimit         int64
	ShmSize           int64
	OomScoreAdj       int
}

// ParseByteSize parses a non-negative byte size expressed as an integer byte
// count or with a binary (KiB/MiB/GiB/TiB/Ki/Mi/Gi/Ti/K/M/G/T) or decimal
// (KB/MB/GB/TB) unit suffix. Empty string and "0" return 0.
func ParseByteSize(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "0" {
		return 0, nil
	}
	if strings.HasPrefix(s, "-") {
		return 0, fmt.Errorf("byte size must be non-negative: %q", raw)
	}

	idx := 0
	for idx < len(s) {
		ch := s[idx]
		if (ch >= '0' && ch <= '9') || ch == '.' {
			idx++
			continue
		}
		break
	}
	if idx == 0 {
		return 0, fmt.Errorf("invalid byte size: %q", raw)
	}

	numStr := s[:idx]
	unit := strings.ToLower(strings.TrimSpace(s[idx:]))

	var mult float64
	switch unit {
	case "", "b":
		mult = 1
	case "k", "ki", "kib":
		mult = 1024
	case "kb":
		mult = 1000
	case "m", "mi", "mib":
		mult = 1024 * 1024
	case "mb":
		mult = 1000 * 1000
	case "g", "gi", "gib":
		mult = 1024 * 1024 * 1024
	case "gb":
		mult = 1000 * 1000 * 1000
	case "t", "ti", "tib":
		mult = 1024 * 1024 * 1024 * 1024
	case "tb":
		mult = 1000 * 1000 * 1000 * 1000
	default:
		return 0, fmt.Errorf("unsupported byte size unit %q in %q", unit, raw)
	}

	if !strings.Contains(numStr, ".") {
		n, err := strconv.ParseInt(numStr, 10, 64)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("invalid byte size: %q", raw)
		}
		mInt := int64(mult)
		if n > 0 && n > math.MaxInt64/mInt {
			return 0, fmt.Errorf("byte size overflow: %q", raw)
		}
		return n * mInt, nil
	}

	f, err := strconv.ParseFloat(numStr, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return 0, fmt.Errorf("invalid byte size: %q", raw)
	}
	val := math.Round(f * mult)
	if val > float64(math.MaxInt64) {
		return 0, fmt.Errorf("byte size overflow: %q", raw)
	}
	return int64(val), nil
}

// ParseMemorySwap parses memory_swap: empty/"0" (unset), "-1" (unlimited swap),
// or a positive byte size string.
func ParseMemorySwap(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "-1" {
		return -1, nil
	}
	return ParseByteSize(s)
}
