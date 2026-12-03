package marboragent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// crossHostServers returns a server that redirects every request to a
// second server on a different hostname, plus that second server's hit
// counter. 127.0.0.1 and localhost are different hostnames to the policy.
func crossHostServers(t *testing.T, code int) (redirecting *httptest.Server, hits *int32, target string) {
	t.Helper()
	hits = new(int32)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(hits, 1)
		_, _ = w.Write([]byte(`{"models":[],"data":[]}`))
	}))
	t.Cleanup(other.Close)
	target = strings.Replace(other.URL, "127.0.0.1", "localhost", 1)
	redirecting = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target+r.URL.Path, code)
	}))
	t.Cleanup(redirecting.Close)
	return redirecting, hits, target
}

func requireRefused(t *testing.T, err error, hits *int32) {
	t.Helper()
	if err == nil {
		t.Fatal("want error for cross-host redirect, got nil")
	}
	if !strings.Contains(err.Error(), "refused") {
		t.Fatalf("error does not mention refusal: %v", err)
	}
	if n := atomic.LoadInt32(hits); n != 0 {
		t.Fatalf("second server received %d requests, want 0", n)
	}
}

func TestRedirect_ListModelsCrossHostRefused(t *testing.T) {
	srv, hits, _ := crossHostServers(t, http.StatusFound)
	_, err := listViaOllamaTags(context.Background(), srv.URL)
	requireRefused(t, err, hits)
}

func TestRedirect_HealthChecksCrossHostRefused(t *testing.T) {
	srv, hits, _ := crossHostServers(t, http.StatusFound)
	requireRefused(t, healthCheckViaOllamaTags(context.Background(), srv.URL), hits)
	requireRefused(t, healthCheckViaHTTPGet("/health")(context.Background(), srv.URL), hits)
}

func TestRedirect_SameHostStillFollowed(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/tags", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/api/tags2", http.StatusFound)
	})
	mux.HandleFunc("/api/tags2", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"models":[]}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	if err := healthCheckViaOllamaTags(context.Background(), srv.URL); err != nil {
		t.Fatalf("same-host redirect should be followed: %v", err)
	}
}

func TestRedirect_LlamaCppUnloadPostCrossHostRefused(t *testing.T) {
	var otherHits int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&otherHits, 1)
	}))
	defer other.Close()
	target := strings.Replace(other.URL, "127.0.0.1", "localhost", 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"data":[{"id":"m1","status":{"args":[]}}]}`))
			return
		}
		http.Redirect(w, r, target+"/models/unload", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	err := unloadViaLlamaCppRouter(context.Background(), srv.URL, "m1", "", "")
	requireRefused(t, err, &otherHits)
}

func TestRedirect_RuntimeDetectCrossHostNotDetected(t *testing.T) {
	srv, hits, _ := crossHostServers(t, http.StatusFound)
	orig := localRuntimePorts
	localRuntimePorts = []string{srv.URL}
	t.Cleanup(func() { localRuntimePorts = orig })

	if all := newLocalhostRuntimeDetector().DetectAll(context.Background()); len(all) != 0 {
		t.Fatalf("redirected runtime must not be detected, got %+v", all)
	}
	if n := atomic.LoadInt32(hits); n != 0 {
		t.Fatalf("second server received %d requests", n)
	}
}

func TestRedirect_SchedulerClientCrossHostRefused(t *testing.T) {
	srv, hits, _ := crossHostServers(t, http.StatusFound)
	c := newRuntimeHTTPClient(5 * time.Second)
	_, err := fetchPrometheusSamples(context.Background(), c, srv.URL)
	requireRefused(t, err, hits)
}

func TestRedirect_EnrollmentRefusedMessage(t *testing.T) {
	srv, hits, target := crossHostServers(t, http.StatusTemporaryRedirect)
	_, err := exchangeEnrollmentCode(srv.URL, "code")
	if err == nil {
		t.Fatal("want error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "marbor redirected enrollment to "+target+"/admin/agent/enroll") ||
		!strings.Contains(msg, "set the marbor address to its final URL") {
		t.Fatalf("unexpected message: %s", msg)
	}
	if strings.Contains(msg, "spent") {
		t.Fatalf("message must not suggest a spent code: %s", msg)
	}
	if n := atomic.LoadInt32(hits); n != 0 {
		t.Fatalf("second server received %d requests", n)
	}
}

func TestRedirect_ClientPolicyAndTimeout(t *testing.T) {
	c := newRuntimeHTTPClient(3 * time.Second)
	if c.Timeout != 3*time.Second || c.CheckRedirect == nil {
		t.Fatalf("client = %+v", c)
	}
	if z := newRuntimeHTTPClient(0); z.Timeout != 0 || z.CheckRedirect == nil {
		t.Fatalf("zero-timeout client = %+v", z)
	}
}
