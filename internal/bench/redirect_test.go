package bench

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDetectModel_SameHostRedirectFollowed(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/v1/models2", http.StatusFound)
	})
	mux.HandleFunc("/v1/models2", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"m1"}]}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	got, err := detectModel(newClient(5*time.Second), srv.URL, "k")
	if err != nil || got != "m1" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestDetectModel_CrossHostRedirectRefused(t *testing.T) {
	var hits atomic.Int32
	var gotAuth atomic.Value
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		gotAuth.Store(r.Header.Get("Authorization"))
	}))
	t.Cleanup(other.Close)
	target := strings.Replace(other.URL, "127.0.0.1", "localhost", 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target+"/v1/models", http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	_, err := detectModel(newClient(5*time.Second), srv.URL, "secret-key")
	if err == nil || !strings.Contains(err.Error(), "redirect to "+target+"/v1/models refused") {
		t.Fatalf("want refusal, got %v", err)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("other host got %d requests (auth %v)", n, gotAuth.Load())
	}
}

func TestNewClient_PolicyAndHopCap(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		http.Redirect(w, r, "/again", http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	c := newClient(2 * time.Second)
	if c.Timeout != 2*time.Second {
		t.Fatalf("timeout = %v", c.Timeout)
	}
	_, err := c.Get(srv.URL + "/start")
	if err == nil || !strings.Contains(err.Error(), "too many redirects") {
		t.Fatalf("want hop cap, got %v", err)
	}
	if got := n.Load(); got != maxRedirectHops+1 {
		t.Fatalf("server saw %d requests, want %d", got, maxRedirectHops+1)
	}
}
