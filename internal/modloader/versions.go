package modloader

import "strings"

// normalizeDecimal returns the canonical decimal spelling of a non-empty
// all-digit string, keeping "0" for zero. It reports false for non-numeric
// input.
func normalizeDecimal(s string) (string, bool) {
	if s == "" {
		return "", false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return "", false
		}
	}
	i := 0
	for i < len(s)-1 && s[i] == '0' {
		i++
	}
	return s[i:], true
}

func compareDecimal(a, b string) int {
	switch {
	case len(a) < len(b):
		return -1
	case len(a) > len(b):
		return 1
	}
	return strings.Compare(a, b)
}

// compareNumericDotted compares dot-separated numeric versions. Missing
// components are treated as zero. Non-numeric components are compared as
// strings, which keeps the function total while numeric inputs remain exact.
func compareNumericDotted(a, b string) int {
	as := strings.Split(a, ".")
	bs := strings.Split(b, ".")
	n := len(as)
	if len(bs) > n {
		n = len(bs)
	}
	for i := 0; i < n; i++ {
		av, bv := "0", "0"
		if i < len(as) {
			av = as[i]
		}
		if i < len(bs) {
			bv = bs[i]
		}
		an, aok := normalizeDecimal(av)
		bn, bok := normalizeDecimal(bv)
		if aok && bok {
			if c := compareDecimal(an, bn); c != 0 {
				return c
			}
			continue
		}
		if c := strings.Compare(av, bv); c != 0 {
			return c
		}
	}
	return 0
}

// compareVersionish compares versions by numeric core, then by pre-release
// (a release sorts after its pre-releases), and finally by the original
// string. Build metadata does not affect precedence but participates in the
// final tie-break so selection is deterministic.
func compareVersionish(a, b string) int {
	ac, apre := splitVersionSuffix(a)
	bc, bpre := splitVersionSuffix(b)
	if c := compareNumericDotted(ac, bc); c != 0 {
		return c
	}
	switch {
	case apre == "" && bpre != "":
		return 1
	case apre != "" && bpre == "":
		return -1
	case apre != bpre:
		if c := strings.Compare(apre, bpre); c != 0 {
			return c
		}
	}
	return strings.Compare(a, b)
}

func splitVersionSuffix(v string) (core, pre string) {
	if i := strings.IndexByte(v, '+'); i >= 0 {
		v = v[:i]
	}
	if i := strings.IndexByte(v, '-'); i >= 0 {
		return v[:i], v[i+1:]
	}
	return v, ""
}

// parseNeoForgeVersion maps a NeoForge Maven version to its Minecraft line
// and kind. Only stable and -beta releases are eligible; alpha/pre-release
// and unmappable snapshot versions are skipped.
func parseNeoForgeVersion(raw string) (minecraft, numeric, kind string, ok bool) {
	base := raw
	if i := strings.IndexByte(base, '+'); i >= 0 {
		base = base[:i]
	}
	core, suffix, hasSuffix := strings.Cut(base, "-")
	switch {
	case !hasSuffix:
		kind = VersionKindStable
	case suffix == "beta":
		kind = VersionKindBeta
	default:
		return "", "", "", false
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 && len(parts) != 4 {
		return "", "", "", false
	}
	nums := make([]string, len(parts))
	for i, p := range parts {
		n, valid := normalizeDecimal(p)
		if !valid {
			return "", "", "", false
		}
		nums[i] = n
	}
	switch len(nums) {
	case 3:
		minecraft = "1." + nums[0]
		if nums[1] != "0" {
			minecraft += "." + nums[1]
		}
	case 4:
		if nums[0] != "26" {
			return "", "", "", false
		}
		minecraft = "26." + nums[1]
		if nums[2] != "0" {
			minecraft += "." + nums[2]
		}
	default:
		return "", "", "", false
	}
	return minecraft, core, kind, true
}
