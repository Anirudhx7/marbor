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
	defer srv.Close()
	got, err := detectModel(newClient(5*time.Second), srv.URL, "k")
	if err != nil || got != "m1" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestDetectModel_CrossHostRedirectRefused(t *testing.T) {
	var hits int32
	var gotAuth atomic.Value
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		gotAuth.Store(r.Header.Get("Authorization"))
	}))
	defer other.Close()
	target := strings.Replace(other.URL, "127.0.0.1", "localhost", 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target+"/v1/models", http.StatusFound)
	}))
	defer srv.Close()
	_, err := detectModel(newClient(5*time.Second), srv.URL, "secret-key")
	if err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("want refusal, got %v", err)
	}
	if n := atomic.LoadInt32(&hits); n != 0 {
		t.Fatalf("other host got %d requests (auth %v)", n, gotAuth.Load())
	}
}
