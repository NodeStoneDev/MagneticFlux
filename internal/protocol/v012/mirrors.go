package v012

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/NodeStoneDev/magneticflux/internal/protocol"
)

// normalizeWebSeedMirrors validates the mount table before it is written into a manifest.
// A host whose mount list is structurally invalid must not be published: clients are required to
// ignore such a host entirely, and guessing which entry was meant would silently send download
// traffic to an unintended mirror. The returned map is a deep copy with nil To lists turned into
// empty JSON arrays.
func normalizeWebSeedMirrors(in map[string][]protocol.WebSeedMirror) (map[string][]protocol.WebSeedMirror, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make(map[string][]protocol.WebSeedMirror, len(in))
	for host, list := range in {
		if host == "" || host != strings.ToLower(host) || strings.ContainsAny(host, "/?# \t\r\n") {
			return nil, fmt.Errorf("web_seed_mirrors host %q must be a lowercase host or host:port without scheme or path", host)
		}
		seenFrom := make(map[string]struct{}, len(list))
		mounts := make([]protocol.WebSeedMirror, 0, len(list))
		for i, m := range list {
			if _, dup := seenFrom[m.From]; dup {
				return nil, fmt.Errorf("web_seed_mirrors[%q] has duplicate from %q: the longest-match selection must be unique, so the host list cannot be published", host, m.From)
			}
			seenFrom[m.From] = struct{}{}
			to := make([]string, 0, len(m.To))
			for j, base := range m.To {
				if err := validateMirrorBaseURL(base); err != nil {
					return nil, fmt.Errorf("web_seed_mirrors[%q][%d].to[%d]: %w", host, i, j, err)
				}
				to = append(to, base)
			}
			mounts = append(mounts, protocol.WebSeedMirror{From: m.From, To: to, Note: m.Note})
		}
		out[host] = mounts
	}
	return out, nil
}

// validateMirrorBaseURL checks the literal constraints of a mirror base URL. ${NAME} templates
// are allowed at the start (the built-in PROVIDER_URL / MANIFEST_URL variables expand to an
// absolute URL) or inside a literal absolute URL; variables are expanded to placeholders for the
// structural URL check.
func validateMirrorBaseURL(raw string) error {
	if raw == "" {
		return fmt.Errorf("mirror base URL must not be empty")
	}
	if strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, " \t\r\n") {
		return fmt.Errorf("mirror base URL %q must not contain whitespace", raw)
	}
	if strings.HasSuffix(raw, "/") {
		return fmt.Errorf("mirror base URL %q must not end with \"/\"", raw)
	}
	if strings.ContainsAny(raw, "?#") {
		return fmt.Errorf("mirror base URL %q must not carry a query or fragment", raw)
	}

	probe := raw
	for i := 0; i < len(probe); {
		if probe[i] != '$' {
			i++
			continue
		}
		if i+1 < len(probe) && probe[i+1] == '$' {
			// $$ is a literal '$'. If the literal is followed by '{', the expanded URL still
			// contains "${", which clients must discard, so such a template is not publishable.
			if i+2 < len(probe) && probe[i+2] == '{' {
				return fmt.Errorf("mirror base URL %q expands $$ to a literal ${...} fragment, which clients must discard", raw)
			}
			probe = probe[:i] + "_" + probe[i+2:]
			continue
		}
		if i+1 >= len(probe) || probe[i+1] != '{' {
			return fmt.Errorf("mirror base URL %q has a lone '$' (write $$ for a literal dollar sign)", raw)
		}
		end := strings.IndexByte(probe[i+2:], '}')
		if end < 0 {
			return fmt.Errorf("mirror base URL %q has an unterminated ${...} variable", raw)
		}
		name := probe[i+2 : i+2+end]
		if !validVarName(name) {
			return fmt.Errorf("mirror base URL %q has invalid variable name %q", raw, name)
		}
		switch name {
		case "PROVIDER_URL", "MANIFEST_URL":
			// These built-ins expand to an absolute URL. They are the only way a template can
			// supply the scheme/host itself.
			probe = probe[:i] + "https://placeholder.invalid" + probe[i+2+end+1:]
		case "NAMESPACE", "REVISION":
			probe = probe[:i] + "placeholder" + probe[i+2+end+1:]
		default:
			return fmt.Errorf("mirror base URL %q uses unknown variable %q", raw, name)
		}
	}

	u, err := url.Parse(probe)
	if err != nil {
		return fmt.Errorf("mirror base URL %q is not a valid URL: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("mirror base URL %q must be an absolute http(s) URL", raw)
	}
	if u.Host == "" {
		return fmt.Errorf("mirror base URL %q has no host", raw)
	}
	if u.User != nil {
		return fmt.Errorf("mirror base URL %q must not carry userinfo", raw)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("mirror base URL %q must not carry a query or fragment", raw)
	}
	return nil
}

func validVarName(name string) bool {
	if name == "" || name[0] < 'A' || name[0] > 'Z' {
		return false
	}
	for i := 1; i < len(name); i++ {
		c := name[i]
		if (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}
