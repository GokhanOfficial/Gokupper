// Package update implements a zero-dependency GitHub Releases self-updater:
// strict SemVer parsing, host-scoped API access, checksum-verified downloads and
// an atomic binary swap with a bounded rollback copy.
package update

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// ErrInvalidVersion is returned by Parse for anything that is not strict SemVer 2.0.0.
var ErrInvalidVersion = errors.New("invalid semantic version")

// gitDescribeRe matches the prerelease tail of a `git describe` version such as
// 1.0.1-2-ge94453a. Those are build stamps, not comparable releases, so Parse
// rejects them instead of silently ordering them below 1.0.1.
var gitDescribeRe = regexp.MustCompile(`^[0-9]+-g[0-9a-f]{7,}$`)

// ident is one dot-separated prerelease identifier: numeric or alphanumeric.
type ident struct {
	num bool
	s   string
}

func (i ident) String() string { return i.s }

// Version is a parsed SemVer 2.0.0 version. Build metadata is validated but not
// stored, because it takes no part in precedence.
type Version struct {
	Major, Minor, Patch uint64
	Pre                 []ident
	Raw                 string
}

// Parse parses a strict SemVer 2.0.0 string. An optional leading "v" is
// accepted; prerelease ("-rc.1") and build metadata ("+build.5") are optional.
// Empty identifiers, numeric identifiers with leading zeros, a missing patch
// component and dev/git-describe stamps are rejected.
func Parse(s string) (Version, error) {
	raw := s
	t := s
	if t == "" {
		return Version{}, fmt.Errorf("%w: empty string", ErrInvalidVersion)
	}
	if t[0] == 'v' || t[0] == 'V' {
		t = t[1:]
	}
	if t == "" {
		return Version{}, fmt.Errorf("%w: %q has no version core", ErrInvalidVersion, raw)
	}

	build := ""
	if idx := strings.IndexByte(t, '+'); idx >= 0 {
		build = t[idx+1:]
		t = t[:idx]
		if err := validateIdents(build, true); err != nil {
			return Version{}, fmt.Errorf("%w: %q: bad build metadata: %v", ErrInvalidVersion, raw, err)
		}
	}

	pre := ""
	if idx := strings.IndexByte(t, '-'); idx >= 0 {
		pre = t[idx+1:]
		t = t[:idx]
		if err := validateIdents(pre, false); err != nil {
			return Version{}, fmt.Errorf("%w: %q: bad prerelease: %v", ErrInvalidVersion, raw, err)
		}
		if gitDescribeRe.MatchString(pre) {
			return Version{}, fmt.Errorf("%w: %q looks like a git describe stamp, not a release", ErrInvalidVersion, raw)
		}
	}

	parts := strings.Split(t, ".")
	if len(parts) != 3 {
		return Version{}, fmt.Errorf("%w: %q must have exactly major.minor.patch", ErrInvalidVersion, raw)
	}
	num := func(p string) (uint64, error) {
		if p == "" {
			return 0, fmt.Errorf("%w: %q has an empty component", ErrInvalidVersion, raw)
		}
		if len(p) > 1 && p[0] == '0' {
			return 0, fmt.Errorf("%w: %q has a leading zero in %q", ErrInvalidVersion, raw, p)
		}
		for i := 0; i < len(p); i++ {
			if p[i] < '0' || p[i] > '9' {
				return 0, fmt.Errorf("%w: %q has a non-numeric component %q", ErrInvalidVersion, raw, p)
			}
		}
		n, err := strconv.ParseUint(p, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("%w: %q has an out-of-range component %q", ErrInvalidVersion, raw, p)
		}
		return n, nil
	}
	major, err := num(parts[0])
	if err != nil {
		return Version{}, err
	}
	minor, err := num(parts[1])
	if err != nil {
		return Version{}, err
	}
	patch, err := num(parts[2])
	if err != nil {
		return Version{}, err
	}

	v := Version{Major: major, Minor: minor, Patch: patch, Raw: raw}
	if pre != "" {
		for _, p := range strings.Split(pre, ".") {
			if isNumericIdent(p) {
				v.Pre = append(v.Pre, ident{num: true, s: p})
				continue
			}
			v.Pre = append(v.Pre, ident{s: p})
		}
	}
	return v, nil
}

// validateIdents checks a dot-separated identifier list for strict SemVer.
// numeric tells whether leading zeros are allowed (only for build metadata).
func validateIdents(s string, numeric bool) error {
	if s == "" {
		return errors.New("empty identifier list")
	}
	for _, p := range strings.Split(s, ".") {
		if p == "" {
			return errors.New("empty identifier")
		}
		for i := 0; i < len(p); i++ {
			c := p[i]
			ok := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-'
			if !ok {
				return fmt.Errorf("invalid character %q in %q", c, p)
			}
		}
		if !numeric && isNumericIdent(p) && len(p) > 1 && p[0] == '0' {
			return fmt.Errorf("leading zero in numeric identifier %q", p)
		}
	}
	return nil
}

func isNumericIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// Compare returns -1, 0 or +1 following SemVer 2.0.0 section 11.
func (v Version) Compare(o Version) int {
	if c := cmpUint(v.Major, o.Major); c != 0 {
		return c
	}
	if c := cmpUint(v.Minor, o.Minor); c != 0 {
		return c
	}
	if c := cmpUint(v.Patch, o.Patch); c != 0 {
		return c
	}
	return comparePre(v.Pre, o.Pre)
}

func cmpUint(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

// comparePre orders prerelease identifier lists. A version without prerelease
// identifiers has higher precedence than the same core with any of them.
func comparePre(a, b []ident) int {
	switch {
	case len(a) == 0 && len(b) == 0:
		return 0
	case len(a) == 0:
		return 1
	case len(b) == 0:
		return -1
	}
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if c := compareIdent(a[i], b[i]); c != 0 {
			return c
		}
	}
	return cmpUint(uint64(len(a)), uint64(len(b))) // shorter sorts first when it is a prefix
}

func compareIdent(a, b ident) int {
	switch {
	case a.num && b.num:
		// No leading zeros are allowed, so a longer digit string is a larger number.
		if c := cmpUint(uint64(len(a.s)), uint64(len(b.s))); c != 0 {
			return c
		}
		return strings.Compare(a.s, b.s)
	case a.num:
		return -1 // numeric identifiers have lower precedence than alphanumeric ones
	case b.num:
		return 1
	default:
		return strings.Compare(a.s, b.s)
	}
}

// IsPrerelease reports whether the version carries prerelease identifiers.
func (v Version) IsPrerelease() bool { return len(v.Pre) > 0 }

// String renders the canonical version without a leading "v" and without build
// metadata.
func (v Version) String() string {
	var b strings.Builder
	b.WriteString(strconv.FormatUint(v.Major, 10))
	b.WriteByte('.')
	b.WriteString(strconv.FormatUint(v.Minor, 10))
	b.WriteByte('.')
	b.WriteString(strconv.FormatUint(v.Patch, 10))
	if len(v.Pre) > 0 {
		b.WriteByte('-')
		for i, p := range v.Pre {
			if i > 0 {
				b.WriteByte('.')
			}
			b.WriteString(p.s)
		}
	}
	return b.String()
}
