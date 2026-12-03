package cli

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func redirectTo(target string, code int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target, code)
	}
}

func TestRedirect_CrossHostRefusedAndNamed(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	t.Cleanup(other.Close)
	// 127.0.0.1 vs localhost are different hostnames.
	target := strings.Replace(other.URL, "127.0.0.1", "localhost", 1)
	srv := httptest.NewServer(redirectTo(target+"/x?token=secret", http.StatusFound))
	t.Cleanup(srv.Close)

	c := NewClient(srv.URL, "tok")
	_, err := c.doRequest(http.MethodGet, "/health", true)
	if err == nil {
		t.Fatal("want error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "redirect to "+target+"/x refused") {
		t.Fatalf("message does not name target: %s", msg)
	}
	if strings.Contains(msg, "secret") || strings.Contains(msg, "Get \"") {
		t.Fatalf("message leaks query or url.Error noise: %s", msg)
	}
	if strings.Count(msg, target) != 1 {
		t.Fatalf("target should appear once: %s", msg)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("other host received %d requests", n)
	}
}

func TestRedirect_SameHostGetFollowed(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/old", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/new", http.StatusFound)
	})
	mux.HandleFunc("/new", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("authorization not kept on same-host hop")
		}
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := NewClient(srv.URL, "tok")
	resp, err := c.doRequest(http.MethodGet, "/old", true)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
}

func TestRedirect_LoginPostVia301Refused(t *testing.T) {
	srv := httptest.NewServer(redirectTo("/elsewhere", http.StatusMovedPermanently))
	t.Cleanup(srv.Close)
	c := NewClient(srv.URL, "")
	err := c.Login("u", "p")
	if err == nil {
		t.Fatal("want error")
	}
	for _, want := range []string{"redirect to " + srv.URL + "/elsewhere refused", "POST"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("message lacks %q: %s", want, err)
		}
	}
}

func TestRedirect_LoginPost307SameSchemeRefused(t *testing.T) {
	srv := httptest.NewServer(redirectTo("/login2", http.StatusTemporaryRedirect))
	t.Cleanup(srv.Close)
	err := NewClient(srv.URL, "").Login("u", "p")
	if err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("want refused error, got %v", err)
	}
}

func TestRedirect_BodyAndStreamingRefuse(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	t.Cleanup(other.Close)
	target := strings.Replace(other.URL, "127.0.0.1", "localhost", 1)
	srv := httptest.NewServer(redirectTo(target+"/y", http.StatusTemporaryRedirect))
	t.Cleanup(srv.Close)

	c := NewClient(srv.URL, "tok")
	for name, hc := range map[string]*http.Client{"normal": c.HTTPClient, "streaming": c.streamingClient()} {
		_, err := c.doRequestBodyWith(hc, http.MethodPost, "/admin/x", map[string]string{"a": "b"})
		if err == nil || !strings.Contains(err.Error(), "redirect to "+target+"/y refused") {
			t.Fatalf("%s: want named refusal, got %v", name, err)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("other host received %d requests", n)
	}
}

func TestRedirect_ThreeXXWithoutFollowNamesLocation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/nolocation" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Location", "http://localhost:1/zzz?k=secret")
		w.WriteHeader(http.StatusMultipleChoices)
	}))
	t.Cleanup(srv.Close)
	c := NewClient(srv.URL, "tok")

	_, err := c.doRequest(http.MethodGet, "/nolocation", true)
	if err == nil || !strings.Contains(err.Error(), "no Location header") {
		t.Fatalf("doRequest 304: %v", err)
	}
	_, err = c.doRequest(http.MethodGet, "/multi", true)
	if err == nil || !strings.Contains(err.Error(), "http://localhost:1/zzz") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("doRequest 300: %v", err)
	}
	_, err = c.doRequestBody(http.MethodPost, "/multi", nil)
	if err == nil || !strings.Contains(err.Error(), "http://localhost:1/zzz") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("doRequestBody 300: %v", err)
	}
}

// threeXXServer answers every request with the given status and, when
// withLocation is set, a relative Location carrying a query.
func threeXXServer(t *testing.T, code int, withLocation bool) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if withLocation {
			w.Header().Set("Location", "/final?k=secret")
		}
		w.WriteHeader(code)
	}))
	t.Cleanup(srv.Close)
	return NewClient(srv.URL, "tok")
}

func TestRedirect_UnfollowedThreeXXIsNeverSuccess(t *testing.T) {
	sites := map[string]func(c *Client) error{
		"DeleteNodeModel": func(c *Client) error { _, err := c.DeleteNodeModel("n", "m"); return err },
		"SetModelConfig":  func(c *Client) error { _, err := c.SetModelConfig(json.RawMessage(`{}`)); return err },
		"ChangePassword":  func(c *Client) error { return c.ChangePassword("a", "b") },
		"SkipPassword":    func(c *Client) error { return c.SkipPasswordChange() },
		"SetModelAlias":   func(c *Client) error { _, err := c.SetModelAlias("a", "b"); return err },
		"Suggestions":     func(c *Client) error { _, err := c.suggestionRequest(http.MethodPost, "fp", "confirm"); return err },
	}
	for name, call := range sites {
		for _, code := range []int{http.StatusMultipleChoices, http.StatusNotModified} {
			c := threeXXServer(t, code, code == http.StatusMultipleChoices)
			err := call(c)
			if err == nil {
				t.Fatalf("%s %d: unfollowed redirect treated as success", name, code)
			}
			if code == http.StatusMultipleChoices && (!strings.Contains(err.Error(), c.BaseURL+"/final") || strings.Contains(err.Error(), "secret")) {
				t.Fatalf("%s: want resolved Location without query, got %v", name, err)
			}
			if code == http.StatusNotModified && !strings.Contains(err.Error(), "no Location header") {
				t.Fatalf("%s: want no-Location message, got %v", name, err)
			}
		}
	}
}

func TestRedirect_NonReplayablePostNamesLocation(t *testing.T) {
	srv := httptest.NewServer(redirectTo("/login2?k=secret", http.StatusTemporaryRedirect))
	t.Cleanup(srv.Close)
	err := NewClient(srv.URL, "").ChangePassword("a", "b")
	if err == nil || !strings.Contains(err.Error(), "redirect to "+srv.URL+"/login2 refused") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("got %v", err)
	}
}

func TestRedirect_TooManyHopsDoesNotAdviseFinalURL(t *testing.T) {
	srv := httptest.NewServer(redirectTo("/loop", http.StatusFound))
	t.Cleanup(srv.Close)
	_, err := NewClient(srv.URL, "tok").doRequest(http.MethodGet, "/x", true)
	if err == nil || !strings.Contains(err.Error(), "too many redirects") || strings.Contains(err.Error(), "final URL") {
		t.Fatalf("got %v", err)
	}
}

// The default-port rule (80 to 443) cannot be reached with httptest, so the
// transport below maps those two addresses onto local test servers. This
// exercises a real http to https 307 POST upgrade, body replay included.
func TestRedirect_LoginPostHTTPToHTTPSUpgradeReplaysBody(t *testing.T) {
	var gotBody atomic.Pointer[string]
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body := string(b)
		gotBody.Store(&body)
		http.SetCookie(w, &http.Cookie{Name: "marbor_session", Value: "tok2"})
		_, _ = w.Write([]byte(`{"username":"u","role":"admin"}`))
	}))
	t.Cleanup(tlsSrv.Close)
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://127.0.0.1"+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(plain.Close)

	c := NewClient("http://127.0.0.1", "")
	c.HTTPClient.Transport = &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			target := plain.Listener.Addr().String()
			if addr == "127.0.0.1:443" {
				target = tlsSrv.Listener.Addr().String()
			}
			return (&net.Dialer{}).DialContext(ctx, network, target)
		},
	}
	if err := c.Login("u", "p"); err != nil {
		t.Fatal(err)
	}
	if c.Token != "tok2" {
		t.Fatalf("token = %q", c.Token)
	}
	if b := gotBody.Load(); b == nil || !strings.Contains(*b, `"password":"p"`) {
		t.Fatalf("body not replayed over the upgrade hop: %v", b)
	}
}

func TestRedirect_ClientPolicyIsSameHost(t *testing.T) {
	c := NewClient("http://h", "")
	if c.HTTPClient.CheckRedirect == nil {
		t.Fatal("no redirect policy")
	}
	req, err := http.NewRequest(http.MethodGet, "http://other/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	first, err := http.NewRequest(http.MethodGet, "http://h/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.HTTPClient.CheckRedirect(req, []*http.Request{first}); err == nil {
		t.Fatal("cross-host redirect allowed by default client")
	}

	// Hop cap on the real client: 3 same-host hops followed, 4th refused.
	via := []*http.Request{first}
	for i := 1; i <= 3; i++ {
		next, err := http.NewRequest(http.MethodGet, "http://h/x", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.HTTPClient.CheckRedirect(next, via); err != nil {
			t.Fatalf("hop %d refused: %v", i, err)
		}
		via = append(via, next)
	}
	fourth, err := http.NewRequest(http.MethodGet, "http://h/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.HTTPClient.CheckRedirect(fourth, via); err == nil || !strings.Contains(err.Error(), "too many redirects") {
		t.Fatalf("4th hop: want too many redirects, got %v", err)
	}
}
