package modloader

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/NodeStoneDev/magneticflux/internal/norm"
)

func factsFromBytes(data []byte) ContentFacts {
	s1 := sha1.Sum(data)
	s256 := sha256.Sum256(data)
	return ContentFacts{
		Size:      int64(len(data)),
		SizeKnown: true,
		SHA1:      hex.EncodeToString(s1[:]),
		SHA256:    hex.EncodeToString(s256[:]),
	}
}

func normalizeFacts(f ContentFacts) (ContentFacts, error) {
	if f.Size < 0 {
		return ContentFacts{}, fmt.Errorf("negative file size %d", f.Size)
	}
	if !f.SizeKnown && f.Size > 0 {
		f.SizeKnown = true
	}
	if !f.SizeKnown {
		f.Size = 0
	}
	sha1Value, err := normalizeHash("sha1", f.SHA1, 40)
	if err != nil {
		return ContentFacts{}, err
	}
	sha256Value, err := normalizeHash("sha256", f.SHA256, 64)
	if err != nil {
		return ContentFacts{}, err
	}
	f.SHA1 = sha1Value
	f.SHA256 = sha256Value
	return f, nil
}

func normalizeHash(name, value string, length int) (string, error) {
	if value == "" {
		return "", nil
	}
	lower := strings.ToLower(value)
	if len(lower) != length {
		return "", fmt.Errorf("%s %q must be %d hex characters", name, value, length)
	}
	if _, err := hex.DecodeString(lower); err != nil {
		return "", fmt.Errorf("%s %q is not hexadecimal", name, value)
	}
	return lower, nil
}

func fileFacts(f File) ContentFacts {
	return ContentFacts{Size: f.Size, SizeKnown: f.SizeKnown, SHA1: f.SHA1, SHA256: f.SHA256}
}

func applyFacts(f *File, facts ContentFacts) {
	f.Size = facts.Size
	f.SizeKnown = facts.SizeKnown
	f.SHA1 = facts.SHA1
	f.SHA256 = facts.SHA256
}

// mergeFacts combines two descriptions of the same content. Facts present in
// one side fill gaps in the other; conflicting known facts are an error.
func mergeFacts(a, b ContentFacts) (ContentFacts, error) {
	a, err := normalizeFacts(a)
	if err != nil {
		return ContentFacts{}, err
	}
	b, err = normalizeFacts(b)
	if err != nil {
		return ContentFacts{}, err
	}
	out := a
	if a.SizeKnown && b.SizeKnown && a.Size != b.Size {
		return ContentFacts{}, fmt.Errorf("conflicting sizes %d and %d", a.Size, b.Size)
	}
	if !out.SizeKnown && b.SizeKnown {
		out.Size = b.Size
		out.SizeKnown = true
	}
	if out.SHA1 == "" {
		out.SHA1 = b.SHA1
	} else if b.SHA1 != "" && out.SHA1 != b.SHA1 {
		return ContentFacts{}, fmt.Errorf("conflicting sha1 %s and %s", out.SHA1, b.SHA1)
	}
	if out.SHA256 == "" {
		out.SHA256 = b.SHA256
	} else if b.SHA256 != "" && out.SHA256 != b.SHA256 {
		return ContentFacts{}, fmt.Errorf("conflicting sha256 %s and %s", out.SHA256, b.SHA256)
	}
	return out, nil
}

func makeFile(rawURL string, facts ContentFacts) (File, error) {
	normalized, segments, err := norm.NormalizeURL(rawURL)
	if err != nil {
		return File{}, err
	}
	facts, err = normalizeFacts(facts)
	if err != nil {
		return File{}, fmt.Errorf("file %s: %w", normalized, err)
	}
	return File{
		Path:      append([]string(nil), segments...),
		URL:       normalized,
		Size:      facts.Size,
		SizeKnown: facts.SizeKnown,
		SHA1:      facts.SHA1,
		SHA256:    facts.SHA256,
	}, nil
}

func normalizeFile(raw File) (File, error) {
	normalized, segments, err := norm.NormalizeURL(raw.URL)
	if err != nil {
		return File{}, err
	}
	if len(raw.Path) != 0 && !equalSegments(raw.Path, segments) {
		return File{}, fmt.Errorf("file %s: path %v does not match URL path %v", normalized, raw.Path, segments)
	}
	facts, err := normalizeFacts(fileFacts(raw))
	if err != nil {
		return File{}, fmt.Errorf("file %s: %w", normalized, err)
	}
	raw.URL = normalized
	raw.Path = append([]string(nil), segments...)
	applyFacts(&raw, facts)
	return raw, nil
}

func equalSegments(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func comparePath(a, b []string) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if a[i] < b[i] {
			return -1
		}
		if a[i] > b[i] {
			return 1
		}
	}
	switch {
	case len(a) < len(b):
		return -1
	case len(a) > len(b):
		return 1
	default:
		return 0
	}
}

// canonicalFiles applies the NCP deterministic-packaging file policy:
//   - normalize every URL/path and validate hashes;
//   - merge duplicates by normalized URL (conflicting facts are an error);
//   - on a path conflict keep the file with the lexicographically smallest
//     SHA-1, with an unknown SHA-1 sorting after any known digest;
//   - deduplicate files with the same known SHA-1, keeping the smallest path;
//   - return files sorted by path (then URL).
func canonicalFiles(raw []File) ([]File, error) {
	files := make([]File, 0, len(raw))
	byURL := make(map[string]int, len(raw))
	for _, rf := range raw {
		f, err := normalizeFile(rf)
		if err != nil {
			return nil, err
		}
		if i, ok := byURL[f.URL]; ok {
			merged, err := mergeFacts(fileFacts(files[i]), fileFacts(f))
			if err != nil {
				return nil, fmt.Errorf("duplicate URL %s: %w", f.URL, err)
			}
			applyFacts(&files[i], merged)
			continue
		}
		byURL[f.URL] = len(files)
		files = append(files, f)
	}

	// Deduplicate by file tree path.
	byPath := make(map[string]int, len(files))
	picked := make([]File, 0, len(files))
	for _, f := range files {
		key := strings.Join(f.Path, "\x00")
		if i, ok := byPath[key]; ok {
			if preferredAtPath(f, picked[i]) {
				picked[i] = f
			}
			continue
		}
		byPath[key] = len(picked)
		picked = append(picked, f)
	}

	// Deduplicate by known SHA-1. A winner can change when a smaller path
	// arrives later; its facts are merged so no information is lost.
	bySHA1 := make(map[string]int, len(picked))
	result := make([]File, 0, len(picked))
	for _, f := range picked {
		if f.SHA1 == "" {
			result = append(result, f)
			continue
		}
		if i, ok := bySHA1[f.SHA1]; ok {
			cur := result[i]
			winner, loser := cur, f
			if compareFile(winner, loser) > 0 {
				winner, loser = loser, winner
			}
			merged, err := mergeFacts(fileFacts(winner), fileFacts(loser))
			if err != nil {
				return nil, fmt.Errorf("duplicate SHA-1 %s: %w", f.SHA1, err)
			}
			applyFacts(&winner, merged)
			result[i] = winner
			continue
		}
		bySHA1[f.SHA1] = len(result)
		result = append(result, f)
	}

	sort.Slice(result, func(i, j int) bool {
		return compareFile(result[i], result[j]) < 0
	})
	return result, nil
}

func sha1SortKey(f File) string {
	if f.SHA1 == "" {
		return "\xff"
	}
	return f.SHA1
}

func preferredAtPath(candidate, current File) bool {
	candidateKey := sha1SortKey(candidate)
	currentKey := sha1SortKey(current)
	if candidateKey != currentKey {
		return candidateKey < currentKey
	}
	return candidate.URL < current.URL
}

func compareFile(a, b File) int {
	if c := comparePath(a.Path, b.Path); c != 0 {
		return c
	}
	switch {
	case a.URL < b.URL:
		return -1
	case a.URL > b.URL:
		return 1
	default:
		return 0
	}
}

func normalizeURLString(raw string) (string, error) {
	normalized, _, err := norm.NormalizeURL(raw)
	if err != nil {
		return "", err
	}
	return normalized, nil
}

func makeSources(raw []Source) ([]Source, error) {
	out := make([]Source, 0, len(raw))
	for _, s := range raw {
		if s.Kind == "" {
			return nil, fmt.Errorf("source has an empty kind")
		}
		normalized, err := normalizeURLString(s.URL)
		if err != nil {
			return nil, fmt.Errorf("%s source: %w", s.Kind, err)
		}
		out = append(out, Source{Kind: s.Kind, URL: normalized})
	}
	return out, nil
}

func joinURL(base string, parts ...string) (string, error) {
	base = strings.TrimSpace(base)
	if base == "" {
		return "", fmt.Errorf("empty base URL")
	}
	u, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("parse base URL %q: %w", base, err)
	}
	if u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("base URL %q has no scheme or host", base)
	}
	for _, part := range parts {
		if err := safeSegment(part); err != nil {
			return "", fmt.Errorf("invalid URL path segment: %w", err)
		}
	}
	raw := strings.TrimRight(base, "/")
	if len(parts) != 0 {
		raw += "/" + strings.Join(parts, "/")
	}
	normalized, _, err := norm.NormalizeURL(raw)
	if err != nil {
		return "", err
	}
	return normalized, nil
}

func safeSegment(s string) error {
	if s == "" {
		return fmt.Errorf("empty path segment")
	}
	if s == "." || s == ".." {
		return fmt.Errorf("dot path segment %q", s)
	}
	if len(s) > 255 {
		return fmt.Errorf("path segment longer than 255 bytes")
	}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '/':
			return fmt.Errorf("path segment %q contains '/'", s)
		case '\\':
			return fmt.Errorf("path segment %q contains '\\\\'", s)
		case 0:
			return fmt.Errorf("path segment %q contains NUL", s)
		}
	}
	return nil
}

type mavenCoordinate struct {
	Group      string
	Artifact   string
	Version    string
	Classifier string
	Extension  string
}

func parseMavenCoordinate(name string) (mavenCoordinate, error) {
	original := name
	ext := "jar"
	if i := strings.LastIndexByte(name, '@'); i >= 0 {
		ext = name[i+1:]
		name = name[:i]
		if ext == "" {
			return mavenCoordinate{}, fmt.Errorf("Maven coordinate %q has an empty extension", original)
		}
	}
	parts := strings.Split(name, ":")
	if len(parts) != 3 && len(parts) != 4 {
		return mavenCoordinate{}, fmt.Errorf("Maven coordinate %q must have 3 or 4 components", original)
	}
	for _, part := range parts {
		if part == "" {
			return mavenCoordinate{}, fmt.Errorf("Maven coordinate %q has an empty component", original)
		}
	}
	c := mavenCoordinate{Group: parts[0], Artifact: parts[1], Version: parts[2], Extension: ext}
	if len(parts) == 4 {
		c.Classifier = parts[3]
	}
	if _, err := c.pathParts(c.Classifier); err != nil {
		return mavenCoordinate{}, fmt.Errorf("Maven coordinate %q: %w", original, err)
	}
	return c, nil
}

// pathParts returns the repository-relative segments for the artifact.
func (c mavenCoordinate) pathParts(classifier string) ([]string, error) {
	if c.Group == "" || c.Artifact == "" || c.Version == "" || c.Extension == "" {
		return nil, fmt.Errorf("incomplete Maven coordinate")
	}
	groupParts := strings.Split(c.Group, ".")
	parts := make([]string, 0, len(groupParts)+3)
	for _, g := range groupParts {
		if err := safeSegment(g); err != nil {
			return nil, fmt.Errorf("group %q: %w", c.Group, err)
		}
		parts = append(parts, g)
	}
	if err := safeSegment(c.Artifact); err != nil {
		return nil, fmt.Errorf("artifact %q: %w", c.Artifact, err)
	}
	if err := safeSegment(c.Version); err != nil {
		return nil, fmt.Errorf("version %q: %w", c.Version, err)
	}
	if err := safeSegment(c.Extension); err != nil {
		return nil, fmt.Errorf("extension %q: %w", c.Extension, err)
	}
	name := c.Artifact + "-" + c.Version
	if classifier != "" {
		if err := safeSegment(classifier); err != nil {
			return nil, fmt.Errorf("classifier %q: %w", classifier, err)
		}
		name += "-" + classifier
	}
	name += "." + c.Extension
	if err := safeSegment(name); err != nil {
		return nil, fmt.Errorf("file name %q: %w", name, err)
	}
	parts = append(parts, c.Artifact, c.Version, name)
	return parts, nil
}

func mavenURL(base string, c mavenCoordinate, classifier string) (string, error) {
	parts, err := c.pathParts(classifier)
	if err != nil {
		return "", err
	}
	return joinURL(base, parts...)
}
