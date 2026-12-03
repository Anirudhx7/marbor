package cli

import (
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
	var hits int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
	}))
	defer other.Close()
	// 127.0.0.1 vs localhost are different hostnames.
	target := strings.Replace(other.URL, "127.0.0.1", "localhost", 1)
	srv := httptest.NewServer(redirectTo(target+"/x?token=secret", http.StatusFound))
	defer srv.Close()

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
	if n := atomic.LoadInt32(&hits); n != 0 {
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
	defer srv.Close()
	c := NewClient(srv.URL, "tok")
	resp, err := c.doRequest(http.MethodGet, "/old", true)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
}

func TestRedirect_LoginPostVia301Refused(t *testing.T) {
	srv := httptest.NewServer(redirectTo("/elsewhere", http.StatusMovedPermanently))
	defer srv.Close()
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
	defer srv.Close()
	err := NewClient(srv.URL, "").Login("u", "p")
	if err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("want refused error, got %v", err)
	}
}

func TestRedirect_DoRequestBodyRefusedAndStreamingInherits(t *testing.T) {
	var hits int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
	}))
	defer other.Close()
	target := strings.Replace(other.URL, "127.0.0.1", "localhost", 1)
	srv := httptest.NewServer(redirectTo(target+"/y", http.StatusTemporaryRedirect))
	defer srv.Close()

	c := NewClient(srv.URL, "tok")
	for name, hc := range map[string]*http.Client{"normal": c.HTTPClient, "streaming": c.streamingClient()} {
		_, err := c.doRequestBodyWith(hc, http.MethodPost, "/admin/x", map[string]string{"a": "b"})
		if err == nil || !strings.Contains(err.Error(), "redirect to "+target+"/y refused") {
			t.Fatalf("%s: want named refusal, got %v", name, err)
		}
	}
	if n := atomic.LoadInt32(&hits); n != 0 {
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
	defer srv.Close()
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
