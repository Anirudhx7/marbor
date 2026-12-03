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
func crossHostServers(t *testing.T, code int) (redirecting *httptest.Server, hits *atomic.Int32, target string) {
	t.Helper()
	hits = new(atomic.Int32)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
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

// requireRefused checks the error is a refused redirect naming target (a
// plain connection refusal would also contain "refused", so match the
// policy's own wording).
func requireRefused(t *testing.T, err error, hits *atomic.Int32, target string) {
	t.Helper()
	if err == nil {
		t.Fatal("want error for cross-host redirect, got nil")
	}
	if !strings.Contains(err.Error(), "redirect to "+target) {
		t.Fatalf("error does not name the refused redirect to %s: %v", target, err)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("second server received %d requests, want 0", n)
	}
}

func TestRedirect_ListModelsCrossHostRefused(t *testing.T) {
	srv, hits, target := crossHostServers(t, http.StatusFound)
	_, err := listViaOllamaTags(context.Background(), srv.URL)
	requireRefused(t, err, hits, target+"/api/tags")
}

func TestRedirect_HealthChecksCrossHostRefused(t *testing.T) {
	srv, hits, target := crossHostServers(t, http.StatusFound)
	requireRefused(t, healthCheckViaOllamaTags(context.Background(), srv.URL), hits, target+"/api/tags")
	requireRefused(t, healthCheckViaHTTPGet("/health")(context.Background(), srv.URL), hits, target+"/health")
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
	t.Cleanup(srv.Close)
	if err := healthCheckViaOllamaTags(context.Background(), srv.URL); err != nil {
		t.Fatalf("same-host redirect should be followed: %v", err)
	}
}

func TestRedirect_LlamaCppUnloadPostCrossHostRefused(t *testing.T) {
	var otherHits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherHits.Add(1)
	}))
	t.Cleanup(other.Close)
	target := strings.Replace(other.URL, "127.0.0.1", "localhost", 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"data":[{"id":"m1","status":{"args":[]}}]}`))
			return
		}
		http.Redirect(w, r, target+"/models/unload", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(srv.Close)
	err := unloadViaLlamaCppRouter(context.Background(), srv.URL, "m1", "", "")
	requireRefused(t, err, &otherHits, target+"/models/unload")
}

func TestRedirect_RuntimeDetectCrossHostNotDetected(t *testing.T) {
	srv, hits, _ := crossHostServers(t, http.StatusFound)
	orig := localRuntimePorts
	localRuntimePorts = []string{srv.URL}
	t.Cleanup(func() { localRuntimePorts = orig })

	if all := newLocalhostRuntimeDetector().DetectAll(context.Background()); len(all) != 0 {
		t.Fatalf("redirected runtime must not be detected, got %+v", all)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("second server received %d requests", n)
	}
}

func TestRedirect_SchedulerClientCrossHostRefused(t *testing.T) {
	srv, hits, target := crossHostServers(t, http.StatusFound)
	// Use the client the scheduler itself holds, not a hand-built one.
	s := newSchedulerWithBackends("test", nil, nil, nil)
	_, err := fetchPrometheusSamples(context.Background(), s.runtimeClient, srv.URL)
	requireRefused(t, err, hits, target+"/metrics")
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
	if n := hits.Load(); n != 0 {
		t.Fatalf("second server received %d requests", n)
	}
}

func TestRedirect_FetchLlamaCppRouterModelsCrossHostRefused(t *testing.T) {
	srv, hits, target := crossHostServers(t, http.StatusFound)
	_, err := fetchLlamaCppRouterModels(context.Background(), srv.URL)
	requireRefused(t, err, hits, target+"/models")
}

func TestRedirect_EnrollmentPostSameHostRefused(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/admin/agent/enroll", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/enroll2", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/enroll2", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"token":"tok"}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	// A POST 307 on the same scheme is not replayed; it must fail with the
	// refusal, not silently succeed or claim the code was spent.
	_, err := exchangeEnrollmentCode(srv.URL, "code")
	if err == nil || strings.Contains(err.Error(), "spent") || !strings.Contains(err.Error(), "redirected enrollment to "+srv.URL+"/enroll2") {
		t.Fatalf("want named refusal, got %v", err)
	}
}

func TestRedirect_EnrollmentUnfollowedThreeXXNamesLocation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/enroll") {
			w.Header().Set("Location", "/elsewhere?k=secret")
		}
		w.WriteHeader(http.StatusMultipleChoices)
	}))
	t.Cleanup(srv.Close)
	_, err := exchangeEnrollmentCode(srv.URL, "code")
	if err == nil || !strings.Contains(err.Error(), srv.URL+"/elsewhere") ||
		strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "spent") {
		t.Fatalf("want Location named without query or spent text, got %v", err)
	}

	noLoc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotModified)
	}))
	t.Cleanup(noLoc.Close)
	_, err = exchangeEnrollmentCode(noLoc.URL, "code")
	if err == nil || !strings.Contains(err.Error(), "no Location") || strings.Contains(err.Error(), "spent") {
		t.Fatalf("want no-Location message, got %v", err)
	}
}

func TestRedirect_ClientFollowsThreeHopsThenStops(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		http.Redirect(w, r, "/hop", http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	c := newRuntimeHTTPClient(3 * time.Second)
	if c.Timeout != 3*time.Second {
		t.Fatalf("timeout = %v", c.Timeout)
	}
	if z := newRuntimeHTTPClient(0); z.Timeout != 0 {
		t.Fatalf("zero timeout = %v", z.Timeout)
	}
	_, err := c.Get(srv.URL + "/start")
	if err == nil || !strings.Contains(err.Error(), "too many redirects") {
		t.Fatalf("want hop cap error, got %v", err)
	}
	if got := n.Load(); got != maxRuntimeRedirects+1 {
		t.Fatalf("server saw %d requests, want %d", got, maxRuntimeRedirects+1)
	}
}
