package httpredirect

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func mkReq(t *testing.T, method, rawURL string) *http.Request {
	t.Helper()
	r, err := http.NewRequest(method, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// check builds the via slice from all but the last URL; the last URL is the
// request about to be made, answered by a response with the given status.
func check(t *testing.T, method string, status int, urls ...string) error {
	t.Helper()
	var via []*http.Request
	for _, u := range urls[:len(urls)-1] {
		via = append(via, mkReq(t, method, u))
	}
	req := mkReq(t, method, urls[len(urls)-1])
	req.Response = &http.Response{StatusCode: status}
	return SameHost(3)(req, via)
}

func TestSameHost(t *testing.T) {
	tests := []struct {
		name    string
		method  string
		status  int
		urls    []string
		wantErr string // substring; empty means allowed
	}{
		{"same host get", "GET", 302, []string{"http://h:8080/a", "http://h:8080/b"}, ""},
		{"head follows", "HEAD", 301, []string{"http://h/a", "http://h/b"}, ""},
		{"uppercase host", "GET", 302, []string{"http://Example.COM/a", "http://example.com/b"}, ""},
		{"trailing dot", "GET", 302, []string{"http://example.com/a", "http://example.com./b"}, ""},
		{"cross host", "GET", 302, []string{"http://a/x", "http://b/x"}, "different host"},
		{"cross port", "GET", 302, []string{"http://h:8080/x", "http://h:9090/x"}, "different port"},
		{"ftp scheme", "GET", 302, []string{"http://h/x", "ftp://h/x"}, "scheme"},
		{"empty host", "GET", 302, []string{"http://h/x", "http:///x"}, "host"},
		{"ipv6 same", "GET", 302, []string{"http://[::1]:8080/a", "http://[::1]:8080/b"}, ""},
		{"ipv6 default ports upgrade", "GET", 302, []string{"http://[::1]/a", "https://[::1]/b"}, ""},
		{"ipv6 other host", "GET", 302, []string{"http://[::1]:8080/a", "http://[::2]:8080/b"}, "different host"},
		{"upgrade default ports", "GET", 301, []string{"http://h/a", "https://h/a"}, ""},
		{"upgrade explicit default ports", "GET", 301, []string{"http://h:80/a", "https://h:443/a"}, ""},
		{"upgrade non-default port refused", "GET", 301, []string{"http://h:8080/a", "https://h:8080/a"}, "port"},
		{"upgrade to other port refused", "GET", 301, []string{"http://h:8080/a", "https://h:8443/a"}, "port"},
		{"downgrade refused", "GET", 301, []string{"https://h/a", "http://h/a"}, "downgrade"},
		{"http https http refused", "GET", 301, []string{"http://h/a", "https://h/a", "http://h/a"}, "downgrade"},
		{"http https https get ok", "GET", 301, []string{"http://h/a", "https://h/a", "https://h/b"}, ""},
		{"hop cap 3 followed", "GET", 302, []string{"http://h/1", "http://h/2", "http://h/3", "http://h/4"}, ""},
		{"hop cap 4th refused", "GET", 302, []string{"http://h/1", "http://h/2", "http://h/3", "http://h/4", "http://h/5"}, "too many"},
		{"post 307 upgrade ok", "POST", 307, []string{"http://h/a", "https://h/a"}, ""},
		{"post 308 upgrade ok", "POST", 308, []string{"http://h/a", "https://h/a"}, ""},
		{"post 302 upgrade refused", "POST", 302, []string{"http://h/a", "https://h/a"}, "POST"},
		{"post 301 upgrade refused names method", "POST", 301, []string{"http://h/a", "https://h/a"}, "POST"},
		{"post same scheme refused", "POST", 307, []string{"http://h/a", "http://h/b"}, "POST"},
		{"post https https refused", "POST", 307, []string{"https://h/a", "https://h/b"}, "POST"},
		{"post upgrade then more refused", "POST", 307, []string{"http://h/a", "https://h/a", "https://h/b"}, "POST"},
		{"post upgrade non-default port refused", "POST", 307, []string{"http://h:8080/a", "https://h:8080/a"}, "port"},
		{"post cross host refused", "POST", 307, []string{"http://a/a", "https://b/a"}, "different host"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := check(t, tc.method, tc.status, tc.urls...)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("want allowed, got %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("want refusal containing %q, got nil", tc.wantErr)
			}
			var re *RefusedError
			if !errors.As(err, &re) {
				t.Fatalf("want *RefusedError, got %T", err)
			}
			if errors.Is(err, http.ErrUseLastResponse) {
				t.Fatal("must not be ErrUseLastResponse")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q lacks %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestRefusedErrorHidesQueryAndUserinfo(t *testing.T) {
	err := check(t, "GET", 302, "http://h/a", "http://user:pw@other/path?token=secret")
	if err == nil {
		t.Fatal("want refusal")
	}
	msg := err.Error()
	if strings.Contains(msg, "secret") || strings.Contains(msg, "pw") || strings.Contains(msg, "user") {
		t.Fatalf("leaked: %s", msg)
	}
	if !strings.HasPrefix(msg, "redirect to http://other/path refused: ") {
		t.Fatalf("unexpected message: %s", msg)
	}
	var re *RefusedError
	if !errors.As(err, &re) || re.Target != "http://other/path" {
		t.Fatalf("target = %+v", re)
	}
}

func TestRelativeLocationResolved(t *testing.T) {
	base, _ := url.Parse("http://h/a/b")
	loc, _ := base.Parse("../c")
	req := &http.Request{Method: "GET", URL: loc, Response: &http.Response{StatusCode: 302}}
	via := []*http.Request{{Method: "GET", URL: base}}
	if err := SameHost(3)(req, via); err != nil {
		t.Fatal(err)
	}
}
