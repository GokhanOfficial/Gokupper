package update

import (
	"errors"
	"testing"
)

func TestParseValid(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		pre     bool
		major   uint64
		minor   uint64
		patch   uint64
		preList []string
	}{
		{in: "1.2.3", want: "1.2.3", major: 1, minor: 2, patch: 3},
		{in: "v1.2.3", want: "1.2.3", major: 1, minor: 2, patch: 3},
		{in: "0.0.0", want: "0.0.0"},
		{in: "10.20.30", want: "10.20.30", major: 10, minor: 20, patch: 30},
		{in: "1.2.3-rc.1", want: "1.2.3-rc.1", pre: true, major: 1, minor: 2, patch: 3, preList: []string{"rc", "1"}},
		{in: "1.2.3-alpha", want: "1.2.3-alpha", pre: true, major: 1, minor: 2, patch: 3, preList: []string{"alpha"}},
		{in: "1.2.3+build.5", want: "1.2.3", major: 1, minor: 2, patch: 3},
		{in: "v1.2.3-rc.1+build.5", want: "1.2.3-rc.1", pre: true, major: 1, minor: 2, patch: 3, preList: []string{"rc", "1"}},
		{in: "1.2.3-0.3.7", want: "1.2.3-0.3.7", pre: true, major: 1, minor: 2, patch: 3, preList: []string{"0", "3", "7"}},
		{in: "1.2.3-x.7.z.92", want: "1.2.3-x.7.z.92", pre: true, major: 1, minor: 2, patch: 3},
		{in: "1.2.3-alpha-2", want: "1.2.3-alpha-2", pre: true, major: 1, minor: 2, patch: 3, preList: []string{"alpha-2"}},
		{in: "1.2.3+001", want: "1.2.3", major: 1, minor: 2, patch: 3},
		{in: "9223372036854775807.0.0", want: "9223372036854775807.0.0", major: 9223372036854775807},
	}
	for _, tc := range cases {
		v, err := Parse(tc.in)
		if err != nil {
			t.Errorf("Parse(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got := v.String(); got != tc.want {
			t.Errorf("Parse(%q).String() = %q, want %q", tc.in, got, tc.want)
		}
		if v.Raw != tc.in {
			t.Errorf("Parse(%q).Raw = %q, want raw input", tc.in, v.Raw)
		}
		if v.Major != tc.major || v.Minor != tc.minor || v.Patch != tc.patch {
			t.Errorf("Parse(%q) core = %d.%d.%d, want %d.%d.%d", tc.in, v.Major, v.Minor, v.Patch, tc.major, tc.minor, tc.patch)
		}
		if v.IsPrerelease() != tc.pre {
			t.Errorf("Parse(%q).IsPrerelease() = %v, want %v", tc.in, v.IsPrerelease(), tc.pre)
		}
		if tc.preList != nil {
			if len(v.Pre) != len(tc.preList) {
				t.Errorf("Parse(%q) prerelease idents = %v, want %v", tc.in, v.Pre, tc.preList)
			} else {
				for i, p := range tc.preList {
					if v.Pre[i].s != p {
						t.Errorf("Parse(%q) prerelease[%d] = %q, want %q", tc.in, i, v.Pre[i].s, p)
					}
				}
			}
		}
	}
}

func TestParseInvalid(t *testing.T) {
	cases := []string{
		"",
		"v",
		"1",
		"1.2",
		"1.2.3.4",
		"01.2.3",
		"1.02.3",
		"1.2.03",
		"1.2.3-01",
		"1.2.3-",
		"1.2.3+",
		"1.2.3-rc..1",
		"1.2.3-rc_1",
		"1.2.3+build..1",
		"1.2.3+build+more",
		"dev",
		"dev-abc123",
		"1.0.1-2-ge94453a",
		"-1.2.3",
		"1.2.-3",
		"1.2.3 ",
		" 1.2.3",
		"vv1.2.3",
		"1.2.3rc1",
		"a.b.c",
		"18446744073709551616.0.0",
		"1.2.3-rc.1;rm -rf /",
	}
	for _, in := range cases {
		if v, err := Parse(in); err == nil {
			t.Errorf("Parse(%q) = %v, want error", in, v)
		} else if !errors.Is(err, ErrInvalidVersion) {
			t.Errorf("Parse(%q) error = %v, want ErrInvalidVersion", in, err)
		}
	}
}

func mustParse(t *testing.T, s string) Version {
	t.Helper()
	v, err := Parse(s)
	if err != nil {
		t.Fatalf("Parse(%q): %v", s, err)
	}
	return v
}

func TestCompare(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0.0", "1.0.0", 0},
		{"1.0.0", "2.0.0", -1},
		{"2.0.0", "1.0.0", 1},
		{"1.1.0", "1.0.0", 1},
		{"1.0.1", "1.0.0", 1},
		{"1.0.0", "1.0.0+build", 0},
		{"1.0.0-alpha", "1.0.0", -1},
		{"1.0.0", "1.0.0-alpha", 1},
		{"1.0.0-alpha", "1.0.0-alpha.1", -1},
		{"1.0.0-alpha.1", "1.0.0-alpha.beta", -1},
		{"1.0.0-alpha.beta", "1.0.0-beta", -1},
		{"1.0.0-beta", "1.0.0-beta.2", -1},
		{"1.0.0-beta.2", "1.0.0-beta.11", -1},
		{"1.0.0-beta.11", "1.0.0-rc.1", -1},
		{"1.0.0-rc.1", "1.0.0", -1},
		{"1.0.0-1", "1.0.0-2", -1},
		{"1.0.0-10", "1.0.0-9", 1},
		{"1.0.0-2", "1.0.0-alpha", -1},
		{"1.0.0-alpha", "1.0.0-2", 1},
		{"1.0.0-alpha", "1.0.0-beta", -1},
		{"1.0.0-Alpha", "1.0.0-alpha", -1}, // ASCII ordering
		{"v2.0.0", "1.9.9", 1},
		{"1.0.0-rc.1", "1.0.0-rc.1", 0},
		{"0.9.9", "0.10.0", -1},
		{"1.0.0-alpha.beta.1", "1.0.0-alpha.beta", 1},
	}
	for _, tc := range cases {
		a := mustParse(t, tc.a)
		b := mustParse(t, tc.b)
		if got := a.Compare(b); got != tc.want {
			t.Errorf("%s.Compare(%s) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
		if got := b.Compare(a); got != -tc.want {
			t.Errorf("%s.Compare(%s) = %d, want %d (antisymmetry)", tc.b, tc.a, got, -tc.want)
		}
	}
}

func TestCompareSemverPrecedenceChain(t *testing.T) {
	chain := []string{
		"1.0.0-alpha",
		"1.0.0-alpha.1",
		"1.0.0-alpha.beta",
		"1.0.0-beta",
		"1.0.0-beta.2",
		"1.0.0-beta.11",
		"1.0.0-rc.1",
		"1.0.0",
	}
	for i := 0; i+1 < len(chain); i++ {
		a := mustParse(t, chain[i])
		b := mustParse(t, chain[i+1])
		if c := a.Compare(b); c != -1 {
			t.Errorf("%s.Compare(%s) = %d, want -1", chain[i], chain[i+1], c)
		}
	}
}

func TestIsPrereleaseAndString(t *testing.T) {
	if mustParse(t, "1.2.3").IsPrerelease() {
		t.Error("1.2.3 should not be a prerelease")
	}
	if !mustParse(t, "1.2.3-rc.1").IsPrerelease() {
		t.Error("1.2.3-rc.1 should be a prerelease")
	}
	if got := mustParse(t, "v1.2.3-rc.1+build.9").String(); got != "1.2.3-rc.1" {
		t.Errorf("String() = %q, want 1.2.3-rc.1", got)
	}
	if got := (Version{}).String(); got != "0.0.0" {
		t.Errorf("zero Version String() = %q, want 0.0.0", got)
	}
}
