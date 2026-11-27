package norm

import (
	"encoding/base64"
	"fmt"
	"net/url"
	"path"
	"strings"
)

// NormalizeURL performs RFC 3986 Section 6.2.2 Syntax-Based Normalization
// and extracts the normalized URL along with the unescaped file tree segments:
// [host[:port], seg1, seg2, ...]
func NormalizeURL(rawURL string) (normalizedURL string, segments []string, err error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", nil, fmt.Errorf("parse url %q: %w", rawURL, err)
	}
	if u.Scheme == "" || u.Host == "" {
		return "", nil, fmt.Errorf("missing scheme or host in %q", rawURL)
	}
	if u.RawQuery != "" {
		return "", nil, fmt.Errorf("query string is not supported in NCP URL %q", rawURL)
	}

	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	hostPort := host
	if port != "" {
		hostPort = host + ":" + port
	}

	// Split raw path, unescape each segment (RFC 3986 6.2.2.2 Percent-Encoding Normalization)
	// and apply dot-segment removal (RFC 3986 6.2.2.3 Path Segment Normalization).
	escapedPath := u.EscapedPath()
	if escapedPath == "" {
		escapedPath = "/"
	}
	rawParts := strings.Split(escapedPath, "/")
	var unescapedParts []string
	for _, p := range rawParts {
		if p == "" || p == "." {
			continue
		}
		if p == ".." {
			if len(unescapedParts) > 0 {
				unescapedParts = unescapedParts[:len(unescapedParts)-1]
			}
			continue
		}
		dec, err := url.PathUnescape(p)
		if err != nil {
			return "", nil, fmt.Errorf("unescape path segment %q: %w", p, err)
		}
		unescapedParts = append(unescapedParts, dec)
	}

	if len(unescapedParts) == 0 {
		return "", nil, fmt.Errorf("url %q has empty file path", rawURL)
	}

	// Re-encode each segment per RFC 3986 unreserved characters: ALPHA / DIGIT / "-" / "." / "_" / "~"
	encodedParts := make([]string, len(unescapedParts))
	for i, seg := range unescapedParts {
		encodedParts[i] = EncodeRFC3986Segment(seg)
	}

	cleanEncodedPath := path.Clean("/" + strings.Join(encodedParts, "/"))
	normalizedURL = fmt.Sprintf("%s://%s%s", scheme, hostPort, cleanEncodedPath)

	segments = make([]string, 0, 1+len(unescapedParts))
	segments = append(segments, hostPort)
	segments = append(segments, unescapedParts...)

	return normalizedURL, segments, nil
}

// EncodeRFC3986Segment percent-encodes a single path segment leaving only RFC 3986 unreserved
// characters (A-Z, a-z, 0-9, '-', '.', '_', '~') unescaped, with uppercase hex digits.
func EncodeRFC3986Segment(seg string) string {
	var sb strings.Builder
	for i := 0; i < len(seg); i++ {
		b := seg[i]
		if (b >= 'A' && b <= 'Z') ||
			(b >= 'a' && b <= 'z') ||
			(b >= '0' && b <= '9') ||
			b == '-' || b == '.' || b == '_' || b == '~' {
			sb.WriteByte(b)
		} else {
			fmt.Fprintf(&sb, "%%%02X", b)
		}
	}
	return sb.String()
}

// URLToNSFID converts an official URL into an NCP v0.10.0 NSFID (`url:<Base64>`).
func URLToNSFID(rawURL string) (string, error) {
	normURL, _, err := NormalizeURL(rawURL)
	if err != nil {
		return "", err
	}
	b64 := base64.StdEncoding.EncodeToString([]byte(normURL))
	return "url:" + b64, nil
}

// SegmentsToOriginURL reconstructs the official URL from BT v2 `info["file tree"]` segments
// `[host[:port], seg1, seg2, ...]` and a scheme (e.g. "https://").
func SegmentsToOriginURL(scheme string, segments []string) (string, error) {
	if len(segments) < 2 {
		return "", fmt.Errorf("segments must contain at least host and 1 path element")
	}
	cleanScheme := strings.ToLower(strings.TrimRight(strings.TrimSpace(scheme), ":/"))
	if cleanScheme != "http" && cleanScheme != "https" {
		cleanScheme = "https"
	}
	hostPort := strings.ToLower(strings.TrimSpace(segments[0]))
	encoded := make([]string, len(segments)-1)
	for i, seg := range segments[1:] {
		encoded[i] = EncodeRFC3986Segment(seg)
	}
	return fmt.Sprintf("%s://%s/%s", cleanScheme, hostPort, strings.Join(encoded, "/")), nil
}
