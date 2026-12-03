package updater

import (
	"fmt"
	"strconv"
	"strings"
)

// Version represents a parsed semantic version with optional prerelease identifiers.
type Version struct {
	Major      int
	Minor      int
	Patch      int
	PreRelease []string
}

// NormalizeVersion trims whitespace and strips any leading "v" or "V" prefix.
func NormalizeVersion(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "v")
	s = strings.TrimPrefix(s, "V")
	return s
}

// ParseVersion parses a semantic version string such as "1.0.0", "v1.2.3", "1.2", or "1.2.3-rc.1+build".
func ParseVersion(raw string) (Version, error) {
	s := NormalizeVersion(raw)
	if s == "" {
		return Version{}, fmt.Errorf("빈 버전 문자열입니다")
	}

	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		s = s[:idx]
	}

	var preRelease []string
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		preStr := s[idx+1:]
		s = s[:idx]
		if preStr == "" {
			return Version{}, fmt.Errorf("잘못된 프리릴리스 버전 형식입니다: %q", raw)
		}
		preRelease = strings.Split(preStr, ".")
		for _, part := range preRelease {
			if part == "" {
				return Version{}, fmt.Errorf("잘못된 프리릴리스 버전 형식입니다: %q", raw)
			}
		}
	}

	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return Version{}, fmt.Errorf("지원하지 않는 버전 형식입니다: %q", raw)
	}

	nums := make([]int, 3)
	for i, part := range parts {
		if part == "" {
			return Version{}, fmt.Errorf("잘못된 버전 숫자입니다: %q", raw)
		}
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return Version{}, fmt.Errorf("잘못된 버전 숫자입니다: %q", raw)
		}
		nums[i] = n
	}

	return Version{
		Major:      nums[0],
		Minor:      nums[1],
		Patch:      nums[2],
		PreRelease: preRelease,
	}, nil
}

// CompareVersions compares two semantic versions and returns -1 if a < b, 0 if a == b, or 1 if a > b.
func CompareVersions(a, b string) (int, error) {
	va, err := ParseVersion(a)
	if err != nil {
		return 0, err
	}
	vb, err := ParseVersion(b)
	if err != nil {
		return 0, err
	}

	if va.Major != vb.Major {
		return compareInt(va.Major, vb.Major), nil
	}
	if va.Minor != vb.Minor {
		return compareInt(va.Minor, vb.Minor), nil
	}
	if va.Patch != vb.Patch {
		return compareInt(va.Patch, vb.Patch), nil
	}

	return comparePreRelease(va.PreRelease, vb.PreRelease), nil
}

// IsNewer reports whether latest is strictly newer than current.
func IsNewer(current, latest string) (bool, error) {
	cmp, err := CompareVersions(current, latest)
	if err != nil {
		return false, err
	}
	return cmp < 0, nil
}

func compareInt(a, b int) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func comparePreRelease(a, b []string) int {
	if len(a) == 0 && len(b) == 0 {
		return 0
	}
	// A normal version has higher precedence than a prerelease version.
	if len(a) == 0 {
		return 1
	}
	if len(b) == 0 {
		return -1
	}

	minLen := len(a)
	if len(b) < minLen {
		minLen = len(b)
	}

	for i := 0; i < minLen; i++ {
		if a[i] == b[i] {
			continue
		}
		na, errA := strconv.Atoi(a[i])
		nb, errB := strconv.Atoi(b[i])
		switch {
		case errA == nil && errB == nil:
			return compareInt(na, nb)
		case errA == nil:
			// Numeric identifiers always have lower precedence than non-numeric identifiers.
			return -1
		case errB == nil:
			return 1
		default:
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}

	return compareInt(len(a), len(b))
}
