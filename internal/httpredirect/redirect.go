// Package httpredirect provides a conservative redirect policy for the
// outbound HTTP clients that talk to operator-configured endpoints. A
// redirect is followed only when it stays on the same host, so credentials
// and request bodies are never forwarded to a different machine.
package httpredirect

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// RefusedError is returned (wrapped in a *url.Error by http.Client) when a
// redirect is not allowed. Target never includes the query or userinfo.
type RefusedError struct {
	Target string
	Reason string
}

func (e *RefusedError) Error() string {
	return "redirect to " + e.Target + " refused: " + e.Reason
}

// SameHost returns a CheckRedirect function that follows at most maxHops
// redirects, all on the host of the original request; a maxHops of zero or
// less follows none. A trailing dot on a hostname is ignored when comparing.
// The rules are:
//   - scheme must be http or https, and https is never downgraded to http
//   - hostname must match the original request (case-insensitive)
//   - port must match the previous hop, except an http to https upgrade
//     between the two default ports
//   - GET and HEAD follow under those rules; any other method is followed
//     only on a single http to https upgrade answered with 307 or 308
func SameHost(maxHops int) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) == 0 {
			return nil
		}
		target := safeTarget(req.URL)
		refuse := func(format string, a ...any) error {
			return &RefusedError{Target: target, Reason: fmt.Sprintf(format, a...)}
		}
		if len(via) > maxHops {
			return refuse("too many redirects (limit %d)", maxHops)
		}
		first, prev := via[0], via[len(via)-1]
		scheme := strings.ToLower(req.URL.Scheme)
		if scheme != "http" && scheme != "https" {
			return refuse("unsupported scheme %q", req.URL.Scheme)
		}
		host := normHost(req.URL)
		if host == "" {
			return refuse("redirect has no host")
		}
		if host != normHost(first.URL) {
			return refuse("different host from the original request %s", normHost(first.URL))
		}
		prevScheme := strings.ToLower(prev.URL.Scheme)
		if prevScheme == "https" && scheme == "http" {
			return refuse("scheme downgrade from https to http")
		}
		upgrade := prevScheme == "http" && scheme == "https"
		prevPort, port := effPort(prev.URL), effPort(req.URL)
		if upgrade {
			if prevPort != "80" || port != "443" {
				return refuse("different port (%s to %s); only http to https on the default ports is followed", prevPort, port)
			}
		} else if prevPort != port {
			return refuse("different port (%s to %s)", prevPort, port)
		}
		switch first.Method {
		case "", http.MethodGet, http.MethodHead:
			return nil
		}
		status := 0
		if req.Response != nil {
			status = req.Response.StatusCode
		}
		if upgrade && len(via) == 1 && (status == http.StatusTemporaryRedirect || status == http.StatusPermanentRedirect) {
			return nil
		}
		return refuse("%s request got status %d; use the https URL directly (only a single http to https 307 or 308 is followed for %s)",
			first.Method, status, first.Method)
	}
}

func normHost(u *url.URL) string {
	return strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
}

func effPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

func safeTarget(u *url.URL) string {
	c := url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}
	return c.String()
}

// LocationTarget returns the Location header of a 3xx response for display:
// resolved against the request URL when relative, and without its query or
// userinfo. It returns "" when the header is absent. A Location that cannot
// be parsed is returned as sent.
func LocationTarget(resp *http.Response) string {
	loc := resp.Header.Get("Location")
	if loc == "" {
		return ""
	}
	u, err := url.Parse(loc)
	if err != nil {
		return loc
	}
	if resp.Request != nil && resp.Request.URL != nil {
		u = resp.Request.URL.ResolveReference(u)
	}
	return safeTarget(u)
}
