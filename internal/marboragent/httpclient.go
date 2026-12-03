package marboragent

import (
	"net/http"
	"time"

	"github.com/Anirudhx7/marbor/internal/httpredirect"
)

// maxRuntimeRedirects is how many same-host redirects the agent follows when
// talking to a local runtime.
const maxRuntimeRedirects = 3

// newRuntimeHTTPClient builds the HTTP client the agent uses for runtime and
// enrollment calls. A redirect is followed only when it stays on the same
// host; a redirect anywhere else fails the request, so the call reads as
// unreachable instead of reaching a machine the operator did not configure.
// A zero timeout leaves the call bounded by its context alone.
func newRuntimeHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, CheckRedirect: httpredirect.SameHost(maxRuntimeRedirects)}
}
