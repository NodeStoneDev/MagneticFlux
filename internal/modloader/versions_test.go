package modloader

import "testing"

func TestParseNeoForgeVersion(t *testing.T) {
	tests := []struct {
		raw     string
		mc      string
		numeric string
		kind    string
		ok      bool
	}{
		{"21.4.161", "1.21.4", "21.4.161", VersionKindStable, true},
		{"21.0.167", "1.21", "21.0.167", VersionKindStable, true},
		{"20.4.253", "1.20.4", "20.4.253", VersionKindStable, true},
		{"26.3.0.119", "26.3", "26.3.0.119", VersionKindStable, true},
		{"26.4.1.5-beta", "26.4.1", "26.4.1.5", VersionKindBeta, true},
		{"26.1.1.15-beta", "26.1.1", "26.1.1.15", VersionKindBeta, true},
		{"26.1.0.19-beta", "26.1", "26.1.0.19", VersionKindBeta, true},
		{"26.1.0.0-alpha.9+snapshot-6", "", "", "", false},
		{"26.1.0.5-beta.1", "", "", "", false},
		{"0.25w14craftmine.3-beta", "", "", "", false},
		{"20.4.253+snapshot-1", "1.20.4", "20.4.253", VersionKindStable, true},
		{"1.21.4", "1.1.21", "1.21.4", VersionKindStable, true},
		{"not-a-version", "", "", "", false},
		{"", "", "", "", false},
	}
	for _, tc := range tests {
		mc, numeric, kind, ok := parseNeoForgeVersion(tc.raw)
		if ok != tc.ok || mc != tc.mc || numeric != tc.numeric || kind != tc.kind {
			t.Errorf("parseNeoForgeVersion(%q) = (%q,%q,%q,%v), want (%q,%q,%q,%v)", tc.raw, mc, numeric, kind, ok, tc.mc, tc.numeric, tc.kind, tc.ok)
		}
	}
}

func TestCompareVersions(t *testing.T) {
	tests := []struct {
		a, b string
		want int
	}{
		{"1.21.10", "1.21.9", 1},
		{"1.21", "1.21.4", -1},
		{"1.21.4", "1.21.4", 0},
		{"26.4.1", "1.21.4", 1},
		{"0.20.1", "0.20.0", 1},
		{"0.20.1", "0.21.0-beta", -1},
		{"0.20.1", "0.20.1-beta", 1},
		{"0.20.1-beta", "0.20.1-beta", 0},
		{"21.4.170-beta", "21.4.161", 1},
		{"21.4.170-beta", "21.4.170", -1},
		{"0.10.0", "0.9.9", 1},
		{"1.5.2", "1.5.10", -1},
		{"1.21.0", "1.21", 1},
	}
	for _, tc := range tests {
		if got := compareVersionish(tc.a, tc.b); got != tc.want {
			t.Errorf("compareVersionish(%q,%q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
	if got := compareNumericDotted("1.21.10", "1.21.9"); got != 1 {
		t.Errorf("compareNumericDotted numeric comparison = %d", got)
	}
}
