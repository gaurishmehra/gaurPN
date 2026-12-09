package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
)

// ssKey is the Shadowsocks access key a device already holds, parsed from an
// `ss://` URI. Only the fields the relay link needs are kept: the relay link
// dials one fixed target through one server.
type ssKey struct {
	Host     string
	Port     int
	Method   string
	Password string
}

// parseSSKey accepts the shapes Outline Manager and key-sharing sites emit:
//
//	ss://BASE64URL(method:password)@host:port#name   (current Outline)
//	ss://method:password@host:port                   (percent-encoded)
//	ss://BASE64URL(method:password@host:port)#name   (legacy whole body)
//
// Plugins are refused: a SIP002 plugin would move the cipher off this code
// path, and silently ignoring one would produce a link that never connects.
func parseSSKey(raw string) (ssKey, error) {
	var key ssKey
	s := strings.TrimSpace(raw)
	if s == "" {
		return key, errors.New("empty access key")
	}
	if !strings.HasPrefix(strings.ToLower(s), "ss://") {
		return key, fmt.Errorf("access key must start with ss://, got %q", firstN(s, 8))
	}
	rest := s[len("ss://"):]

	if i := strings.IndexByte(rest, '#'); i >= 0 {
		rest = rest[:i] // tag is decoration
	}
	if i := strings.IndexByte(rest, '?'); i >= 0 {
		if strings.Contains(rest[i+1:], "plugin=") {
			return key, errors.New("access keys with a plugin are not supported")
		}
		rest = rest[:i]
	}
	// Outline's own keys carry a trailing slash before the query, as in
	// `...:443/?outline=1#Oracle`, and SIP002 allows a path after the port.
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		rest = rest[:i]
	}

	var userinfo, hostport string
	if at := strings.LastIndexByte(rest, '@'); at >= 0 {
		userinfo, hostport = rest[:at], rest[at+1:]
	} else {
		// Legacy: the whole body is base64(method:password@host:port).
		body, err := decodeB64(rest)
		if err != nil {
			return key, fmt.Errorf("decode legacy access key: %w", err)
		}
		at := strings.LastIndexByte(body, '@')
		if at < 0 {
			return key, errors.New("access key has no host")
		}
		userinfo, hostport = body[:at], body[at+1:]
	}

	method, password, err := splitUserinfo(userinfo)
	if err != nil {
		return key, err
	}
	host, port, err := splitHostPort(hostport)
	if err != nil {
		return key, err
	}
	if method == "" || password == "" {
		return key, errors.New("access key has no cipher or password")
	}

	key.Method = method
	key.Password = password
	key.Host = host
	key.Port = port
	return key, nil
}

// splitUserinfo handles both the base64 and the plain `method:password` form.
// A plain value arrives percent-encoded, and may decode to another `ss://`
// form on keys that were pasted twice.
func splitUserinfo(userinfo string) (string, string, error) {
	decoded := userinfo
	if plain, err := url.PathUnescape(userinfo); err == nil {
		decoded = plain
	}
	decoded = strings.TrimPrefix(decoded, "ss://")

	if method, password, ok := strings.Cut(decoded, ":"); ok {
		return method, password, nil
	}
	body, err := decodeB64(decoded)
	if err != nil {
		return "", "", fmt.Errorf("decode access key userinfo: %w", err)
	}
	method, password, ok := strings.Cut(body, ":")
	if !ok {
		return "", "", errors.New("access key userinfo is not method:password")
	}
	return method, password, nil
}

// splitHostPort accepts a bare host, [v6]:port, or host:port, and defaults the
// port only when the URI omitted it.
func splitHostPort(hostport string) (string, int, error) {
	if host, port, err := net.SplitHostPort(hostport); err == nil {
		n, convErr := strconv.Atoi(port)
		if convErr != nil || n <= 0 || n > 65535 {
			return "", 0, fmt.Errorf("access key port %q is not usable", port)
		}
		return strings.Trim(host, "[]"), n, nil
	}
	if ip := net.ParseIP(strings.Trim(hostport, "[]")); ip != nil {
		return ip.String(), 0, errors.New("access key has no port")
	}
	return "", 0, fmt.Errorf("access key host %q is not host:port", hostport)
}

// decodeB64 accepts both the URL-safe and the standard alphabets, with or
// without padding, because every sharing site picks a different one.
func decodeB64(s string) (string, error) {
	s = strings.TrimRight(s, "=")
	if out, err := base64.RawURLEncoding.DecodeString(s); err == nil {
		return string(out), nil
	}
	out, err := base64.RawStdEncoding.DecodeString(s)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func firstN(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
