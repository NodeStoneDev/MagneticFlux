package norm

import (
	"encoding/base64"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
)

// maxSegments bounds the depth of a normalized URL (host + path segments). Every Mojang
// artifact URL is at most a handful of segments deep; a hard cap keeps the derived BT v2
// `file tree` shallow enough for any client and for the bencode encoder.
const maxSegments = 64

// NormalizeURL performs RFC 3986 Section 6.2.2 Syntax-Based Normalization
// and extracts the normalized URL along with the unescaped file tree segments:
// [host[:port], seg1, seg2, ...]
//
// The path is unescaped *before* dot-segment removal, and each decoded segment is then
// validated. Doing it in the other order let "%2e%2e", "..%2f" and "%5c" slip through the
// dot-segment filter and end up as real ".." / separator characters in the file tree, which
// escaped the download cache directory when joined onto a local path.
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
	// Userinfo and fragments are not part of an NCP origin URL. They used to be dropped
	// silently, which folded two different URLs onto one NSFID; reject them instead.
	if u.User != nil {
		return "", nil, fmt.Errorf("userinfo is not supported in NCP URL %q", rawURL)
	}
	if u.Fragment != "" || u.RawFragment != "" {
		return "", nil, fmt.Errorf("fragment is not supported in NCP URL %q", rawURL)
	}

	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", nil, fmt.Errorf("unsupported scheme %q in %q", scheme, rawURL)
	}

	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", nil, fmt.Errorf("missing host in %q", rawURL)
	}
	// The host becomes segments[0], i.e. the first file tree level and a real directory name in
	// the cache, so it is subject to the same rules as a path segment: "https://../x" used to
	// yield a literal ".." host.
	if err := validateSegment(host); err != nil {
		return "", nil, fmt.Errorf("url %q: invalid host: %w", rawURL, err)
	}
	// url.Parse is lenient about authorities: "http://::/0" is accepted and yields the nonsense
	// host ":". Validate the host and the port before they are folded into segments[0], otherwise
	// the normalizer can emit a URL that it (and every client) then fails to parse again.
	port := u.Port()
	if port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return "", nil, fmt.Errorf("url %q: invalid port %q", rawURL, port)
		}
	}
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	// Re-bracket IPv6 literals: url.Hostname() strips the brackets, and joining the bare
	// address with a port would produce an unparseable "host:port" such as "::1:8080".
	authority := host
	if strings.Contains(host, ":") {
		if net.ParseIP(host) == nil {
			return "", nil, fmt.Errorf("url %q: %q is not a valid IP address", rawURL, host)
		}
		authority = "[" + host + "]"
	} else if err := validateHostName(host); err != nil {
		return "", nil, fmt.Errorf("url %q: %w", rawURL, err)
	}
	if port != "" {
		authority += ":" + port
	}

	escapedPath := u.EscapedPath()
	if escapedPath == "" {
		escapedPath = "/"
	}

	// Split first, then unescape each segment once, then apply RFC 3986 6.2.2.3
	// path-segment normalization on the *decoded* values.
	var parts []string
	for _, rawPart := range strings.Split(escapedPath, "/") {
		dec, err := url.PathUnescape(rawPart)
		if err != nil {
			return "", nil, fmt.Errorf("unescape path segment %q: %w", rawPart, err)
		}
		switch dec {
		case "":
			continue
		case ".":
			continue
		case "..":
			if len(parts) > 0 {
				parts = parts[:len(parts)-1]
			}
			continue
		}
		if err := validateSegment(dec); err != nil {
			return "", nil, fmt.Errorf("url %q: %w", rawURL, err)
		}
		parts = append(parts, dec)
		if len(parts) > maxSegments {
			return "", nil, fmt.Errorf("url %q has more than %d path segments", rawURL, maxSegments)
		}
	}

	if len(parts) == 0 {
		return "", nil, fmt.Errorf("url %q has empty file path", rawURL)
	}

	// Re-encode each segment with the NCP v0.11 unreserved set so the NSFID a client computes from
	// the reconstructed URL is byte-identical to the one this provider publishes.
	encodedParts := make([]string, len(parts))
	for i, seg := range parts {
		encodedParts[i] = EncodeRFC3986Segment(seg)
	}

	// The normalized URL is rebuilt from exactly the segments that go into the file tree, so
	// the NSFID key and the torrent file tree can never disagree.
	normalizedURL = fmt.Sprintf("%s://%s/%s", scheme, authority, strings.Join(encodedParts, "/"))

	segments = make([]string, 0, 1+len(parts))
	segments = append(segments, authority)
	segments = append(segments, parts...)

	return normalizedURL, segments, nil
}

// validateSegment rejects decoded path segments that cannot safely become a single file tree
// entry: path separators, NUL bytes, and Windows-specific hazards are refused outright.
func validateSegment(seg string) error {
	for i := 0; i < len(seg); i++ {
		switch seg[i] {
		case '/':
			return fmt.Errorf("path segment %q contains '/'", seg)
		case '\\':
			return fmt.Errorf("path segment %q contains '\\'", seg)
		case 0:
			return fmt.Errorf("path segment %q contains NUL", seg)
		}
	}
	if seg == "." || seg == ".." {
		return fmt.Errorf("path segment %q is a dot segment", seg)
	}
	if len(seg) > 255 {
		return fmt.Errorf("path segment is longer than 255 bytes")
	}
	return nil
}

// validateHostName rejects authorities that would not survive the trip back through url.Parse, and
// keeps segments[0] to something a filesystem can represent on every platform.
func validateHostName(host string) error {
	if host == "" || len(host) > 253 {
		return fmt.Errorf("invalid host %q", host)
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" {
			return fmt.Errorf("host %q has an empty label", host)
		}
		if len(label) > 63 {
			return fmt.Errorf("host %q has a label longer than 63 bytes", host)
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return fmt.Errorf("host %q has a label that starts or ends with '-'", host)
		}
		for i := 0; i < len(label); i++ {
			ch := label[i]
			switch {
			case ch >= 'a' && ch <= 'z', ch >= '0' && ch <= '9', ch == '-', ch == '_':
			case ch >= 0x80:
				// Internationalized labels arrive here already punycoded by url.Parse; raw
				// non-ASCII is tolerated rather than rejected so IDN origins keep working.
			default:
				return fmt.Errorf("host %q contains an invalid character %q", host, ch)
			}
		}
	}
	return nil
}

// unreservedExtra are the sub-delimiters NCP v0.11 added to the set a path segment keeps
// unescaped ("A-Za-z0-9 - _ . ~ ! * ( )"). They appear in real Mojang artefact names such as the
// snapshot library versions `1.0(2024)*`; escaping them produced an NSFID that a v0.11 client
// never asks for. Rule 9 of the specification keeps the change safe: a segment made only of the
// older set encodes identically under both rule sets, so torrents packed before this change need
// no repack.
const unreservedExtra = "!*()"

// EncodeRFC3986Segment percent-encodes a single path segment leaving only the characters NCP
// v0.11 declares unreserved (A-Z, a-z, 0-9, '-', '.', '_', '~' and the sub-delimiters '!', '*',
// '(', ')'), with uppercase hex digits.
func EncodeRFC3986Segment(seg string) string {
	var sb strings.Builder
	for i := 0; i < len(seg); i++ {
		b := seg[i]
		if (b >= 'A' && b <= 'Z') ||
			(b >= 'a' && b <= 'z') ||
			(b >= '0' && b <= '9') ||
			b == '-' || b == '.' || b == '_' || b == '~' ||
			strings.IndexByte(unreservedExtra, b) >= 0 {
			sb.WriteByte(b)
		} else {
			fmt.Fprintf(&sb, "%%%02X", b)
		}
	}
	return sb.String()
}

// URLToNSFID converts an official URL into an NCP v0.11 NSFID (`url:<Base64>`).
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
