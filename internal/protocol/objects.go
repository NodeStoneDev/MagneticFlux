package protocol

import (
	"net/url"
	"strings"
)

// SharedAssetsPrefix is the bucket directory that holds every object which is NOT version- or
// namespace-specific: torrents, entry index documents and standalone files.
//
// Only `<version>/<namespace>/latest.json` and its `.minisig` are per-manifest. Everything else is
// named after a hash of its own bytes, so the same bytes are one object no matter which namespace
// or protocol version asks for them — two namespaces publishing `minecraft-1.21-full` share a
// single `.torrent`, and v0.10 and v0.11 (which describe the same files) share it too. That also
// means the naming cannot collide: a hash names exactly one content.
const SharedAssetsPrefix = "assets"

// TorrentObjectPath returns the bucket key of a packed torrent.
//
// It deliberately does not mention the namespace or protocol version: the infohash already
// identifies the bytes, and every protocol version announces the same torrent for the same files.
func TorrentObjectPath(infoHashV2 string) string {
	return SharedAssetsPrefix + "/torrents/" + strings.ToLower(infoHashV2) + ".torrent"
}

// TorrentObjectDir returns the shared torrent directory (trailing slash) for listings and pruning.
func TorrentObjectDir() string {
	return SharedAssetsPrefix + "/torrents/"
}

// NsciObjectPath returns the bucket key of an externalised entry index document. The name is the
// SHA-256 of the document itself, so identical indexes are stored once across namespaces and
// protocol versions, and an unchanged index is never re-uploaded.
func NsciObjectPath(sha256Hex string) string {
	return SharedAssetsPrefix + "/nsci/" + strings.ToLower(sha256Hex) + ".json"
}

// DirectFileObjectPath returns the bucket key of an externalised standalone file. No extension is
// appended: a `direct_file` entry is any whole file, and its name has to be exactly the hash the
// client verifies.
func DirectFileObjectPath(sha256Hex string) string {
	return SharedAssetsPrefix + "/files/" + strings.ToLower(sha256Hex)
}

// JoinObjectPath joins the bucket key prefix and a relative path without producing double
// slashes. The same helper must be used for the object key and for the URL handed to clients:
// when they disagree every prefixed deployment serves a 404 and clients silently fall back to
// direct HTTPS, which makes P2P delivery look enabled while never being used.
func JoinObjectPath(prefix, rel string) string {
	prefix = strings.Trim(prefix, "/")
	rel = strings.TrimPrefix(rel, "/")
	if prefix == "" {
		return rel
	}
	return prefix + "/" + rel
}

// ObjectURL renders the absolute HTTP URL of a bucket object.
func ObjectURL(baseURL, prefix, rel string) string {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	return baseURL + "/" + JoinObjectPath(prefix, rel)
}

// QueryEscape escapes a magnet parameter value using RFC 3986 style percent encoding. net/url's
// QueryEscape encodes spaces as "+", which is legal in application/x-www-form-urlencoded but not
// in a URI query, and some BitTorrent clients hand it to the filesystem verbatim.
func QueryEscape(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

// BuildMagnetURI renders the BT v2 magnet link published in `delivery.magnetic`. NCP requires at
// least one `&tr=` parameter; an empty tracker list produces a link no client can use, so callers
// must have at least one tracker configured.
func BuildMagnetURI(infoHashV2, displayName string, trackers []string) string {
	var sb strings.Builder
	sb.WriteString("magnet:?xt=urn:btmh:1220")
	sb.WriteString(strings.ToLower(infoHashV2))
	if displayName != "" {
		sb.WriteString("&dn=")
		sb.WriteString(QueryEscape(displayName))
	}
	for _, tr := range trackers {
		trimmed := strings.TrimSpace(tr)
		if trimmed != "" {
			sb.WriteString("&tr=")
			sb.WriteString(QueryEscape(trimmed))
		}
	}
	return sb.String()
}
