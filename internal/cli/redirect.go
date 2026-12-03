package cli

import (
	"errors"
	"net/http"
	"strings"

	"github.com/Anirudhx7/marbor/internal/httpredirect"
)

// maxRedirectHops is how many same-host redirects the CLI follows.
const maxRedirectHops = 3

// reachError turns a transport error into the operator-facing message. A
// refused redirect names its target once instead of being buried inside the
// url.Error text.
func (c *Client) reachError(err error) error {
	var refused *httpredirect.RefusedError
	if errors.As(err, &refused) {
		if strings.HasPrefix(refused.Reason, "too many redirects") {
			return serverErrorf("%s from %s", refused.Error(), c.BaseURL)
		}
		return serverErrorf("%s; set the server address to the final URL", refused.Error())
	}
	return serverErrorf("could not reach %s: %v", c.BaseURL, err)
}

// redirectStatusError describes a 3xx response that was not followed, naming
// the Location header (without its query) so the operator can fix the server
// address.
func (c *Client) redirectStatusError(resp *http.Response) error {
	shown := httpredirect.LocationTarget(resp)
	if shown == "" {
		return serverErrorf("unexpected response (%d) from %s with no Location header", resp.StatusCode, c.BaseURL)
	}
	return serverErrorf("%s redirected the request (%d) to %s; set the server address to the final URL", c.BaseURL, resp.StatusCode, shown)
}
