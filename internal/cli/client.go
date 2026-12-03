// Package cli implements the marbor CLI - a thin client of the Admin API.
// The CLI never talks to a Marbor Agent directly; every command is exactly
// one Admin API request.
package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Exit codes: 0 ok, 1 user error, 2 server error, 3 the command worked but found
// something that needs attention (only `marbor backup list --check` today),
// 4 auth error.
const (
	ExitOK          = 0
	ExitUserError   = 1
	ExitServerError = 2
	ExitAttention   = 3
	ExitAuthError   = 4
)

// CLIError carries the exit code a failure should produce, so cli.go's
// dispatcher is the only place that translates errors into os.Exit calls.
type CLIError struct {
	Code int
	Msg  string

	// Raw is the response body of a 409, kept so a caller can read fields beyond
	// the message (the sole-replica lists). Nil for every other error.
	Raw []byte

	// BodyCut is true when a 409 body was cut short, by a read error or by the
	// size cap, so Raw (if set) is not the whole body.
	BodyCut bool
}

func (e *CLIError) Error() string { return e.Msg }

func userErrorf(format string, args ...interface{}) error {
	return &CLIError{Code: ExitUserError, Msg: fmt.Sprintf(format, args...)}
}

func serverErrorf(format string, args ...interface{}) error {
	return &CLIError{Code: ExitServerError, Msg: fmt.Sprintf(format, args...)}
}

func authErrorf(format string, args ...interface{}) error {
	return &CLIError{Code: ExitAuthError, Msg: fmt.Sprintf(format, args...)}
}

// Client is a thin wrapper over the Admin API's HTTP surface.
type Client struct {
	BaseURL    string
	Token      string
	HTTPClient *http.Client

	// Warn receives non-fatal warnings (a temporary file that could not be
	// removed, a directory that could not be flushed); nil means standard error.
	Warn io.Writer

	// Username, Role, and ExpiresAt are populated by Login from the
	// /admin/v1/login response body - empty when the client was instead
	// built from a --token flag/env or a saved session (neither of those
	// paths calls Login, and the Admin API has no session-introspection
	// endpoint today to recover identity from a bare token - see the
	// runWhoami doc comment in auth_cmds.go).
	Username  string
	Role      string
	ExpiresAt string

	// usingSavedSession is set by authenticatedClient when Token came from
	// the persisted session file (internal/cli/session.go), not a --token
	// flag/env or a fresh --username/--password login. doRequest and
	// doRequestBody use it to append a "run marbor login again" hint
	// to a 401/403 for an expired saved session, produced from a real
	// server response rather
	// than a local expiry guess (the saved session intentionally carries no
	// expiry timestamp - the server is the sole source of truth for that).
	usingSavedSession bool
}

// NewClient builds a Client for baseURL. token may be empty; Login can be
// used to obtain one.
func NewClient(baseURL, token string) *Client {
	return &Client{
		BaseURL:    strings.TrimSuffix(baseURL, "/"),
		Token:      token,
		HTTPClient: &http.Client{Timeout: 10 * time.Second},
	}
}

// Login calls POST /admin/v1/login with username/password and captures the
// session token from the Set-Cookie response (the token is never echoed in
// the JSON body - admin.go:handleLoginForRole only sets it via cookie).
// On success it also stores the token on the Client for subsequent calls.
func (c *Client) Login(username, password string) error {
	payload, err := json.Marshal(struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}{username, password})
	if err != nil {
		return userErrorf("building login request: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, c.BaseURL+"/admin/v1/login", bytes.NewReader(payload))
	if err != nil {
		return userErrorf("building login request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return serverErrorf("could not reach %s: %v", c.BaseURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return authErrorf("login failed: %s", readErrorMessage(resp.Body))
	}
	if resp.StatusCode != http.StatusOK {
		return serverErrorf("login failed with status %d: %s", resp.StatusCode, readErrorMessage(resp.Body))
	}

	var respBody struct {
		Username           string `json:"username"`
		Role               string `json:"role"`
		ExpiresAt          string `json:"expires_at"`
		MustChangePassword bool   `json:"must_change_password"`
	}
	// Best-effort: a malformed body here doesn't invalidate a successful
	// login (the cookie is still authoritative), so decode errors are not
	// fatal - just skip the must-change-password fast-path and identity
	// fields below.
	bodyBytes, _ := io.ReadAll(resp.Body)
	_ = json.Unmarshal(bodyBytes, &respBody)

	for _, cookie := range resp.Cookies() {
		if cookie.Name == "marbor_session" {
			c.Token = cookie.Value
			c.Username = respBody.Username
			c.Role = respBody.Role
			c.ExpiresAt = respBody.ExpiresAt
			if respBody.MustChangePassword {
				return authErrorf("password change required: log in via the web dashboard once to set a new password before using the CLI")
			}
			return nil
		}
	}
	return serverErrorf("login succeeded but no session cookie was returned")
}

// doRequest performs an HTTP request against the Admin API, attaching the
// bearer token when authed is true. It classifies the response into the
// CLI's exit-code taxonomy.
func (c *Client) doRequest(method, path string, authed bool) (*http.Response, error) {
	req, err := http.NewRequest(method, c.BaseURL+path, nil)
	if err != nil {
		return nil, userErrorf("building request: %v", err)
	}
	if authed {
		if c.Token == "" {
			return nil, userErrorf("authentication required: run marbor login, or pass --username/--password (or MARBOR_USERNAME+MARBOR_PASSWORD)")
		}
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, serverErrorf("could not reach %s: %v", c.BaseURL, err)
	}

	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		defer resp.Body.Close()
		return nil, authErrorf("%s%s", readErrorMessage(resp.Body), c.savedSessionHint())
	case resp.StatusCode == http.StatusServiceUnavailable:
		// GET /health returns 503 with a still-decodable body to signal a
		// degraded (not down) marbor, not a hard failure - let the caller
		// decode it instead of discarding it as a generic server error.
		return resp, nil
	case resp.StatusCode >= 500:
		defer resp.Body.Close()
		return nil, serverErrorf("server error (%d): %s", resp.StatusCode, readErrorMessage(resp.Body))
	case resp.StatusCode >= 400:
		defer resp.Body.Close()
		return nil, serverErrorf("unexpected response (%d): %s", resp.StatusCode, readErrorMessage(resp.Body))
	}
	return resp, nil
}

// doRequestBody performs an authed HTTP request with a JSON body against
// the Admin API, classified into the same exit-code taxonomy as doRequest.
// Every mutating CLI command (runtime start/stop/restart, node control
// accept) goes through this - the CLI is always exactly one Admin API
// request, never a direct Marbor Agent call.
func (c *Client) doRequestBody(method, path string, body interface{}) (*http.Response, error) {
	return c.doRequestBodyWith(c.HTTPClient, method, path, body)
}

// streamingClient is c.HTTPClient without the overall request timeout, for
// transfers (backup download and upload) whose duration scales with database
// size. Dial and header timeouts still come from the shared transport.
func (c *Client) streamingClient() *http.Client {
	cp := *c.HTTPClient
	cp.Timeout = 0
	return &cp
}

func (c *Client) doRequestBodyWith(hc *http.Client, method, path string, body interface{}) (*http.Response, error) {
	if c.Token == "" {
		return nil, userErrorf("authentication required: run 'marbor login', or pass --username/--password (or set MARBOR_USERNAME+MARBOR_PASSWORD)")
	}
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return nil, userErrorf("building request body: %v", err)
		}
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequest(method, c.BaseURL+path, reader)
	if err != nil {
		return nil, userErrorf("building request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)

	resp, err := hc.Do(req)
	if err != nil {
		return nil, serverErrorf("could not reach %s: %v", c.BaseURL, err)
	}

	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		defer resp.Body.Close()
		return nil, authErrorf("%s%s", readErrorMessage(resp.Body), c.savedSessionHint())
	case resp.StatusCode == http.StatusUnprocessableEntity:
		// 422 (e.g. "no control driver configured") is a user error, not a
		// server error - the request reached the server fine, the operator
		// just needs to configure something first.
		defer resp.Body.Close()
		return nil, userErrorf("%s", readErrorMessage(resp.Body))
	case resp.StatusCode == http.StatusConflict:
		// 409 is a rejection the operator can act on (for example a runtime
		// stop on a replica member that needs --acknowledge-replica), not a
		// server fault. The body is kept for callers that read more than the
		// message.
		defer resp.Body.Close()
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxConflictBodyBytes+1))
		capped := len(raw) > maxConflictBodyBytes
		if capped {
			raw = raw[:maxConflictBodyBytes]
		}
		conflict := &CLIError{Code: ExitUserError, Msg: conflictMessage(readErrorMessage(bytes.NewReader(raw))), BodyCut: capped || readErr != nil}
		switch {
		case readErr != nil:
			// A body that could not be read in full is not trusted for its lists.
			conflict.Msg += " (the response body was cut off)"
		case capped:
			// A body cut at the cap is not trusted for its lists, so Raw stays nil.
			conflict.Msg += " (the response body was cut off at the size limit)"
		default:
			conflict.Raw = raw
		}
		return nil, conflict
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusNotImplemented:
		defer resp.Body.Close()
		return nil, userErrorf("%s", readErrorMessage(resp.Body))
	case resp.StatusCode >= 400:
		defer resp.Body.Close()
		return nil, serverErrorf("unexpected response (%d): %s", resp.StatusCode, readErrorMessage(resp.Body))
	}
	return resp, nil
}

// Logout calls POST /logout to end the current session server-side. It uses
// the role-agnostic "/logout" route (sessionAuth, any valid session) rather
// than the admin-only "/admin/logout", since a CLI session may belong to any
// authenticated role, not just admin - "/admin/v1/logout" does not exist as
// a registered route (only "/admin/logout" and "/logout" do; see admin.go's
// mux registration), so this is the closest real endpoint that identifies
// and invalidates the bearer token's session the way logout needs.
// Deliberately just another doRequestBody call, classified the same as
// every other mutating call - the caller (runLogout) is what treats any
// error here as a soft, non-fatal warning, not this method.
func (c *Client) Logout() error {
	resp, err := c.doRequestBody(http.MethodPost, "/logout", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// RuntimeAction calls POST /admin/nodes/{name}/runtime/{action} (action is
// "start", "stop", or "restart") - the CLI's first mutating command,
// mirroring the Admin API's own dispatch-to-agent contract exactly (no
// business logic lives in the CLI). acknowledgeReplica sends
// acknowledge_replica=true, which the server requires for a stop or restart
// on a multi-host replica head, worker or unresolved member. force sends
// force=true, which a restart needs when it would leave a model with no other
// node able to serve it. ackSole, sent only with force, is the list of models
// the operator was shown: nil sends no acknowledge_sole key (a bare force),
// while a non-nil list, even an empty one, sends the key so the server checks
// that list is still the whole current list. The returned Replica is nil for a
// standalone node.
func (c *Client) RuntimeAction(node, action string, acknowledgeReplica, force bool, ackSole []string) (*RuntimeActionResult, error) {
	path := "/admin/nodes/" + urlPathEscape(node) + "/runtime/" + action
	query, err := soleActionQuery(acknowledgeReplica, force, ackSole)
	if err != nil {
		return nil, err
	}
	path += query
	resp, err := c.doRequestBody(http.MethodPost, path, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var out RuntimeActionResult
	// An undecodable body is not a failure: the action already succeeded. It is
	// reported as ErrReplicaDetailUnavailable so the caller can say the replica
	// detail could not be read; an empty body just means there is none.
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil && !errors.Is(err, io.EOF) {
		return nil, ErrReplicaDetailUnavailable
	}
	return &out, nil
}

// RuntimeActionResult is the optional detail on a successful runtime action:
// the replica the node belongs to, and any models the action took out of
// service. Both are nil when there is nothing to report.
type RuntimeActionResult struct {
	Replica     *ReplicaInfo     `json:"replica,omitempty"`
	SoleReplica *SoleReplicaBody `json:"sole_replica,omitempty"`
}

// SoleReplicaModel is a model the node is the only possible server of.
type SoleReplicaModel struct {
	Model   string `json:"model"`
	Runtime string `json:"runtime"`
}

// ColdLoadModel is a model only an Ollama peer could load on demand.
type ColdLoadModel struct {
	Model   string   `json:"model"`
	Runtime string   `json:"runtime"`
	Peers   []string `json:"peers"`
}

// SoleReplicaUnknown is a place where replica data could not be verified.
type SoleReplicaUnknown struct {
	Node   string `json:"node"`
	Model  string `json:"model,omitempty"`
	Reason string `json:"reason"`
}

// SoleReplicaImpact mirrors the Admin API's sole_replica lists.
type SoleReplicaImpact struct {
	Models       []SoleReplicaModel   `json:"models"`
	ColdLoadOnly []ColdLoadModel      `json:"cold_load_only"`
	Unknown      []SoleReplicaUnknown `json:"unknown"`
}

// SoleReplicaBody is the sole_replica object on a drain or restart response.
type SoleReplicaBody struct {
	SoleReplicaImpact
	Forced bool `json:"forced"`
}

// SoleReplica calls GET /admin/nodes/{name}/sole-replica - the read-only
// check a drain or runtime restart runs before changing anything.
func (c *Client) SoleReplica(node string) (*SoleReplicaImpact, error) {
	resp, err := c.doRequestBody(http.MethodGet, "/admin/nodes/"+urlPathEscape(node)+"/sole-replica", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var out struct {
		SoleReplica SoleReplicaImpact `json:"sole_replica"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse sole-replica response: %v", err)
	}
	return &out.SoleReplica, nil
}

// ErrReplicaDetailUnavailable is returned by RuntimeAction, together with a
// nil ReplicaInfo, when the action succeeded but the response body could not
// be decoded. It is not a failure of the action.
var ErrReplicaDetailUnavailable = errors.New("runtime action succeeded, but the response could not be read, so replica details are unavailable")

// ReplicaInfo mirrors the Admin API's "replica" object: the multi-host
// replica a node belongs to. Absent (nil) for a standalone node.
type ReplicaInfo struct {
	Role    string   `json:"role"`
	Head    string   `json:"head,omitempty"`
	Members []string `json:"members,omitempty"`
	Warning string   `json:"warning,omitempty"`
}

// RuntimeLogs calls POST /admin/nodes/{name}/runtime/logs?lines=N - a pure
// read, still a POST since marbor injects driver/identifier into
// the agent-side request body, same as start/stop/restart. lines<=0 means
// "use the server-side default" - omitted from the query string.
func (c *Client) RuntimeLogs(node string, lines int) ([]string, error) {
	path := "/admin/nodes/" + urlPathEscape(node) + "/runtime/logs"
	if lines > 0 {
		path += fmt.Sprintf("?lines=%d", lines)
	}
	resp, err := c.doRequestBody(http.MethodPost, path, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var out struct {
		Lines []string `json:"lines"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse runtime logs response: %v", err)
	}
	return out.Lines, nil
}

// NodeControlDiscovery mirrors the "discovered" object in GET
// /admin/nodes/{name}/control's response.
type NodeControlDiscovery struct {
	Driver     string   `json:"driver"`
	Identifier string   `json:"identifier"`
	Evidence   []string `json:"evidence"`
}

// NodeControlInfo mirrors admin.go's handleGetNodeControl response shape.
type NodeControlInfo struct {
	Node         string               `json:"node"`
	Configured   bool                 `json:"configured"`
	Driver       string               `json:"driver"`
	Identifier   string               `json:"identifier"`
	StartCommand string               `json:"start_command"`
	Discovered   NodeControlDiscovery `json:"discovered"`
}

// NodeControlProbe calls GET /admin/nodes/{name}/control - a read, so it
// uses doRequest's GET path rather than doRequestBody.
func (c *Client) NodeControlProbe(node string) (*NodeControlInfo, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/nodes/"+urlPathEscape(node)+"/control", true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var out NodeControlInfo
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse control status response: %v", err)
	}
	return &out, nil
}

// NodeControlAccept calls POST /admin/nodes/{name}/control/accept - the
// operator's explicit confirmation of a discovered (or manually typed)
// control driver + identifier. startCommand is only meaningful for the
// Process driver's Start action; pass "" for every other driver.
func (c *Client) NodeControlAccept(node, driver, identifier, startCommand string) error {
	body := map[string]string{"driver": driver, "identifier": identifier}
	if startCommand != "" {
		body["start_command"] = startCommand
	}
	resp, err := c.doRequestBody(http.MethodPost, "/admin/nodes/"+urlPathEscape(node)+"/control/accept", body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// urlPathEscape escapes name for use as a single path segment - node names
// don't contain "/" the way model names do, so no per-segment splitting is
// needed (unlike escapeModelPathSegments on the admin side).
func urlPathEscape(name string) string {
	return url.PathEscape(name)
}

// escapeModelPathSegments mirrors admin.go's function of the same name - a
// model name may itself contain "/" (e.g. an HF-style "namespace/repo" tag),
// which must survive as path separators, not be percent-encoded into %2F.
func escapeModelPathSegments(model string) string {
	parts := strings.Split(model, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// PullResult mirrors handleNodePull's 202-Accepted response body - the pull
// itself runs async server-side, so this only confirms the job started,
// same "one Admin API request" contract as RuntimeAction.
type PullResult struct {
	OK    bool   `json:"ok"`
	Node  string `json:"node"`
	Model string `json:"model"`
}

// PullModel calls POST /admin/nodes/{name}/pull - starts an async model pull,
// mirroring the UI's Models.tsx pull flow. Like the UI, this does not block
// for completion; the caller should poll `models list` or watch the
// dashboard's pull progress for the terminal outcome.
func (c *Client) PullModel(node, model string) (*PullResult, error) {
	resp, err := c.doRequestBody(http.MethodPost, "/admin/nodes/"+urlPathEscape(node)+"/pull", map[string]string{"model": model})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var out PullResult
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse pull response: %v", err)
	}
	return &out, nil
}

// NodeDeleteModelResult mirrors admin.go's handleNodeDeleteModel/
// handleReplicaWideModelDelete response shape. Replica/Head/Members/Results
// are only populated when Replica is true (a delete issued against a
// resolved replica head, expanded server-side into one delete per member) -
// a standalone-node delete's response is just {"ok":true}, matching today's
// unchanged behavior. Error carries the server's message on a non-2xx
// response (409 worker/unresolved/invalid-component rejection, or 502
// partial replica-wide failure) - populated alongside Replica/Head/Members/
// Results even when DeleteNodeModel also returns a non-nil error, so a
// caller that wants the structured per-member breakdown on a partial
// failure (not just the flattened error string) can still read it.
type NodeDeleteModelResult struct {
	OK      bool                     `json:"ok"`
	Error   string                   `json:"error,omitempty"`
	Replica bool                     `json:"replica,omitempty"`
	Head    string                   `json:"head,omitempty"`
	Members []string                 `json:"members,omitempty"`
	Results []NodeDeleteMemberResult `json:"results,omitempty"`
}

// NodeDeleteMemberResult is one replica member's outcome inside a
// replica-wide delete's Results, mirroring admin.go's nodeDeleteMemberResult.
type NodeDeleteMemberResult struct {
	Node  string `json:"node"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// DeleteNodeModel calls DELETE /admin/nodes/{name}/models/{model} -
// capability "models.delete", mirroring the UI's Models.tsx delete action.
//
// Deliberately bypasses doRequestBody (unlike every other mutating Client
// method): a replica-wide delete's 409/502 response body itself carries
// structured per-member detail (Members/Results) a caller may want, but
// doRequestBody's shared >=400 branch reads and discards the body before
// any caller can see it - fine for every other endpoint, where the body is
// just a flat error string, but it would make this endpoint's structured
// detail permanently unreachable through the CLI. 401/403 classification is
// still replicated here (same authErrorf + savedSessionHint as
// doRequestBody) so an expired session behaves identically to every other
// command.
func (c *Client) DeleteNodeModel(node, model string) (*NodeDeleteModelResult, error) {
	req, err := http.NewRequest(http.MethodDelete, c.BaseURL+"/admin/nodes/"+urlPathEscape(node)+"/models/"+escapeModelPathSegments(model), nil)
	if err != nil {
		return nil, userErrorf("building request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, serverErrorf("could not reach %s: %v", c.BaseURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, authErrorf("%s%s", readErrorMessage(resp.Body), c.savedSessionHint())
	}

	var out NodeDeleteModelResult
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse delete response: %v", err)
	}
	if resp.StatusCode >= 400 {
		msg := out.Error
		if msg == "" {
			msg = fmt.Sprintf("unexpected response (%d)", resp.StatusCode)
		}
		return &out, serverErrorf("%s", msg)
	}
	return &out, nil
}

// NodeModelEntry mirrors admin.go's nodeModelEntry - a single model in a
// node's local inventory (distinct from ModelEntry, which is the fleet-wide
// aggregate `models` uses).
type NodeModelEntry struct {
	Name      string `json:"name"`
	SizeBytes int64  `json:"sizeBytes,omitempty"`
	Source    string `json:"source"`
	Family    string `json:"family,omitempty"`
}

// NodeModelsRaw calls GET /admin/nodes/{name}/models - capability
// "models.list", the per-node local inventory (as opposed to Models(), the
// fleet-wide summary). It also returns the response body as received, which
// is what --json prints.
func (c *Client) NodeModelsRaw(node string) ([]NodeModelEntry, json.RawMessage, error) {
	body, err := c.getRaw("/admin/nodes/"+urlPathEscape(node)+"/models", "node models")
	if err != nil {
		return nil, nil, err
	}
	var out struct {
		Models []NodeModelEntry `json:"models"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, nil, serverErrorf("could not parse node models response: %v", err)
	}
	return out.Models, body, nil
}

// maxAdminBodyBytes caps how much of a raw admin response is read (32 MiB,
// far above any real list). adminBodyLimit is the value in force, a variable
// only so a test can lower it; a test that lowers it must not use t.Parallel.
const maxAdminBodyBytes = 32 << 20

var adminBodyLimit int64 = maxAdminBodyBytes

// getRaw GETs a session-authed admin path and returns the response body
// untouched. what names the response in the read-error message.
func (c *Client) getRaw(path, what string) (json.RawMessage, error) {
	resp, err := c.doRequest(http.MethodGet, path, true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, adminBodyLimit+1))
	if err != nil {
		return nil, serverErrorf("could not read %s response: %v", what, err)
	}
	if int64(len(body)) > adminBodyLimit {
		return nil, serverErrorf("the %s response is larger than the %d byte limit", what, adminBodyLimit)
	}
	return body, nil
}

// UnloadModel calls POST /admin/nodes/{name}/unload - evicts a model from a
// node's warm state, mirroring the UI's GPUNodes.tsx card action.
func (c *Client) UnloadModel(node, model string) error {
	resp, err := c.doRequestBody(http.MethodPost, "/admin/nodes/"+urlPathEscape(node)+"/unload", map[string]string{"model": model})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// DrainResult mirrors handleDrainNode/handleUndrainNode's response body.
type DrainResult struct {
	Node               string `json:"node"`
	Draining           bool   `json:"draining"`
	Reason             string `json:"reason,omitempty"`
	GracePeriodSeconds int    `json:"grace_period_seconds,omitempty"`
	// Replica is set when the drained node is a multi-host replica head,
	// worker or unresolved member; its Warning states what the drain does.
	Replica *ReplicaInfo `json:"replica,omitempty"`
	// SoleReplica lists models the drain took out of service, or that could not
	// be checked. Nil when there was nothing to report.
	SoleReplica *SoleReplicaBody `json:"sole_replica,omitempty"`
}

// DrainNode calls POST /admin/nodes/{name}/drain - marks a node as draining
// (marbor-internal routing state; never sent to the Marbor Agent), mirroring the
// UI's GPUNodes.tsx "Drain" action. graceSeconds < 0 means "not set" (absent
// from the request body - infinite drain, today's frozen default). force sends
// force=true, which a drain needs when the node is the only server of a model;
// ackSole works as for RuntimeAction.
func (c *Client) DrainNode(node, reason string, graceSeconds int, force bool, ackSole []string) (*DrainResult, error) {
	body := map[string]any{}
	if reason != "" {
		body["reason"] = reason
	}
	if graceSeconds >= 0 {
		body["grace_period_seconds"] = graceSeconds
	}
	if len(body) == 0 {
		body = nil
	}
	query, err := soleActionQuery(false, force, ackSole)
	if err != nil {
		return nil, err
	}
	path := "/admin/nodes/" + urlPathEscape(node) + "/drain" + query
	resp, err := c.doRequestBody(http.MethodPost, path, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var out DrainResult
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse drain response: %v", err)
	}
	return &out, nil
}

// UndrainNode calls DELETE /admin/nodes/{name}/drain - reverses DrainNode,
// mirroring the UI's GPUNodes.tsx "Undrain" action.
func (c *Client) UndrainNode(node string) (*DrainResult, error) {
	resp, err := c.doRequestBody(http.MethodDelete, "/admin/nodes/"+urlPathEscape(node)+"/drain", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var out DrainResult
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse undrain response: %v", err)
	}
	return &out, nil
}

// HealthCheckResult mirrors admin.go's nodeHealthCheckResult - an on-demand
// active liveness probe result, capability "runtime.health_check".
type HealthCheckResult struct {
	OK        bool   `json:"ok"`
	Error     string `json:"error,omitempty"`
	LatencyMs int64  `json:"latencyMs"`
}

// HealthCheck calls GET /admin/nodes/{name}/health-check - mirroring the
// UI's GPUNodes.tsx checkNodeHealth action. A populated result with OK=false
// is a successful probe reporting a down runtime, not a request failure -
// only a transport/dispatch error returns a non-nil error.
func (c *Client) HealthCheck(node string) (*HealthCheckResult, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/nodes/"+urlPathEscape(node)+"/health-check", true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var out HealthCheckResult
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse health check response: %v", err)
	}
	return &out, nil
}

// HealthResp mirrors GET /health's response shape (admin.go handleHealth).
type HealthResp struct {
	Status        string `json:"status"`
	Version       string `json:"version"`
	ProxyPort     int    `json:"proxy_port"`
	UptimeSeconds int    `json:"uptime_seconds"`
	// StartedAt identifies this run of the process; it changes on every restart.
	StartedAt string `json:"started_at,omitempty"`
	Nodes     struct {
		Total   int `json:"total"`
		Healthy int `json:"healthy"`
		// Workers counts replica workers whose probe is failing. They are
		// left out of Total and Healthy. Absent (0) from older servers.
		Workers int `json:"workers"`
	} `json:"nodes"`
}

// Health calls GET /health (unauthenticated).
func (c *Client) Health() (*HealthResp, error) {
	resp, err := c.doRequest(http.MethodGet, "/health", false)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var out HealthResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse /health response: %v", err)
	}
	return &out, nil
}

// NodeResp mirrors admin.go's nodeResp - the fields a CLI table/JSON
// consumer cares about (a strict subset; unknown fields are ignored so this
// stays forward-compatible with new fields the server adds later).
type NodeResp struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Host        string `json:"host"`
	Port        int    `json:"port"`
	GPUModel    string `json:"gpuModel"`
	VRAMTotalMB int64  `json:"vramTotalMB"`
	VRAMUsedMB  int64  `json:"vramUsedMB"`
	// VRAMSource says where the VRAM figures came from ("nvidia", "agent",
	// "api", "declared", "none"). Used VRAM is only a reading for the first
	// three; for "declared" and "none" it is unknown, not zero.
	VRAMSource string `json:"vramSource"`
	Runtime    string `json:"runtime"`
	Health     string `json:"health"`
	Draining   bool   `json:"draining"`
	// HeadlessWorker is true for a replica worker whose probe is failing.
	// Health stays the raw probe state; the table shows "worker" instead.
	HeadlessWorker bool `json:"headlessWorker"`
	// Signals are the placement signals the server says this node matches
	// (healthy, degraded, draining, down, agent, warm, pressure). Absent
	// from servers that predate filtering, which is how the CLI tells. An
	// unfiltered --json against such a server therefore prints null.
	Signals       []string          `json:"signals"`
	LoadedModels  []json.RawMessage `json:"loadedModels"`
	ActiveConns   int32             `json:"activeConns"`
	RequestsTotal int64             `json:"requestsTotal"`
	// SchedulingRole is "standalone"|"head"|"worker"|"unresolved" - a
	// worker/unresolved node is never a placement target but still appears
	// in this list (visibility field, not a filter). ReplicaHead is the
	// resolved head node's name, present only for "head"/"worker".
	SchedulingRole string `json:"schedulingRole,omitempty"`
	ReplicaHead    string `json:"replicaHead,omitempty"`
	// ReplicaBlockedBy names the replica member whose host agent is not
	// answering, on a replica head only; absent otherwise. Routing uses such a
	// head only as a last resort.
	ReplicaBlockedBy string            `json:"replicaBlockedBy,omitempty"`
	ReplicaPeers     *NodeReplicaPeers `json:"replicaPeers,omitempty"`
	// WarmupSupported reports whether keep-warm and scheduled warmup can act
	// on this node's runtime (Ollama only today). A pointer so an older
	// server that doesn't send the field prints "-" rather than a false "no".
	WarmupSupported *bool `json:"warmupSupported,omitempty"`
	// WarmupWarnings is the current per-model keep-warm notice that is not
	// a ping failure (digest drift, or a pair skipped on a replica worker or
	// an unresolved node).
	WarmupWarnings map[string]string `json:"warmupWarnings,omitempty"`

	// Detected* is what the agent saw for this runtime. DetectedGPUScope says
	// which GPUs and whether an independent per-process check confirmed it
	// (CrossChecked); absent means unknown.
	DetectedGPUGroup        []int                 `json:"detectedGPUGroup,omitempty"`
	DetectedGPUScope        *NodeDetectedGPUScope `json:"detectedGPUScope,omitempty"`
	DetectedDrivesPlacement bool                  `json:"detectedDrivesPlacement,omitempty"`
}

// NodeDetectedGPUScope mirrors the node API's detectedGPUScope object.
type NodeDetectedGPUScope struct {
	Indices      []int    `json:"indices,omitempty"`
	UUIDs        []string `json:"uuids,omitempty"`
	Raw          string   `json:"raw,omitempty"`
	Source       string   `json:"source,omitempty"`
	CrossChecked bool     `json:"crossChecked"`
	Note         string   `json:"note,omitempty"`
}

// NodeReplicaPeers mirrors store.ReplicaPeers' JSON shape as a local DTO
// (this package's existing convention - see NodeResp/NodeAddRequest rather
// than importing internal/store).
type NodeReplicaPeers struct {
	Members []string `json:"members"`
	Head    string   `json:"head"`
}

// PatchNodeTLSFingerprint calls PATCH /admin/v1/nodes/{name} with
// tls_fingerprint (headless enrollment confirmation) - matches
// router.NodePatch's snake_case JSON tag. fingerprint must be
// supplied by the caller (ultimately the operator, via the CLI's
// --fingerprint flag) - this method never probes or infers a value itself.
func (c *Client) PatchNodeTLSFingerprint(name, fingerprint string) error {
	resp, err := c.doRequestBody(http.MethodPatch, "/admin/v1/nodes/"+urlPathEscape(name),
		map[string]string{"tls_fingerprint": fingerprint})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// NodePatchFields collects every visited-aware `marbor nodes patch` field in
// one place - see PatchNodeFields. nil means "flag not visited, no change";
// a non-nil pointer to a zero-value ("" / 0 / an empty slice or map)
// explicitly clears that field, matching router.NodePatch's own convention.
// ClearTLS is a bool rather than a pointer because it is the only supported
// TLS operation from "nodes patch": clearing a pin, never setting one - a
// new fingerprint can only be pinned via "nodes confirm-tls", which requires
// the operator to have independently confirmed the value out of band.
type NodePatchFields struct {
	ParallelismType  *string
	ParallelismWidth *int
	VRAMOverrides    *map[string]int64
	URL              *string
	Runtime          *string
	GPUModel         *string
	VRAMTotalMB      *int64
	GPUIndices       *[]int
	MaxInFlight      *int
	ClearTLS         bool
	// ReplicaPeers declares multi-host replica membership - nil means "flag
	// not visited, no change"; a non-nil pointer to a zero-value
	// NodeReplicaPeers{} explicitly clears a prior declaration, matching
	// every other field's convention here.
	ReplicaPeers *NodeReplicaPeers
}

// PatchNodeFields is the visited-aware variant for `marbor nodes patch` -
// sends every visited field in ONE PATCH request/body, matching how
// handlePatchNode already applies them together atomically server-side.
// Splitting these into separate sequential requests would reopen a
// partial-failure window the single-PATCH admin handler doesn't have (code
// review finding).
func (c *Client) PatchNodeFields(name string, f NodePatchFields) error {
	body := map[string]interface{}{}
	if f.ParallelismType != nil {
		if *f.ParallelismType == "" {
			body["parallelism_type"] = nil
		} else {
			body["parallelism_type"] = *f.ParallelismType
		}
	}
	if f.ParallelismWidth != nil {
		if *f.ParallelismWidth == 0 {
			body["parallelism_width"] = nil
		} else {
			body["parallelism_width"] = *f.ParallelismWidth
		}
	}
	if f.VRAMOverrides != nil {
		body["vram_overrides"] = *f.VRAMOverrides
	}
	if f.URL != nil {
		body["url"] = *f.URL
	}
	if f.Runtime != nil {
		body["runtime"] = *f.Runtime
	}
	if f.GPUModel != nil {
		body["gpu_model"] = *f.GPUModel
	}
	if f.VRAMTotalMB != nil {
		body["vram_total_mb"] = *f.VRAMTotalMB
	}
	if f.GPUIndices != nil {
		body["gpu_indices"] = *f.GPUIndices
	}
	if f.MaxInFlight != nil {
		body["max_in_flight"] = *f.MaxInFlight
	}
	if f.ClearTLS {
		body["tls_fingerprint"] = ""
	}
	if f.ReplicaPeers != nil {
		body["replica_peers"] = map[string]interface{}{
			"members": f.ReplicaPeers.Members,
			"head":    f.ReplicaPeers.Head,
		}
	}
	resp, err := c.doRequestBody(http.MethodPatch, "/admin/v1/nodes/"+urlPathEscape(name), body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// NodeTLSProbe calls POST /admin/nodes/{name}/tls-probe - reads the node's
// Marbor Agent TLS certificate fingerprint WITHOUT pinning it (see
// handleNodeTLSProbe's doc comment: TOFU read only, no trust decision made).
// Pinning only happens via a subsequent "nodes patch" (clear) or "nodes
// confirm-tls" (set) call with the fingerprint the operator confirms out of
// band against this result.
func (c *Client) NodeTLSProbe(name string) (string, error) {
	resp, err := c.doRequestBody(http.MethodPost, "/admin/nodes/"+urlPathEscape(name)+"/tls-probe", nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out struct {
		Fingerprint string `json:"fingerprint"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", serverErrorf("could not parse tls-probe response: %v", err)
	}
	return out.Fingerprint, nil
}

// Nodes calls GET /admin/v1/nodes (session-authed).
func (c *Client) Nodes() ([]NodeResp, error) {
	return c.NodesFiltered("", "")
}

// NodesFiltered calls GET /admin/v1/nodes with the server-side filter
// parameters: signals is a comma list (any match keeps a node) and search is
// a case-insensitive substring of the node name or GPU model. Empty values
// are not sent, so an unfiltered call is the plain list request.
func (c *Client) NodesFiltered(signals, search string) ([]NodeResp, error) {
	nodes, _, err := c.NodesFilteredRaw(signals, search)
	return nodes, err
}

// NodesFilteredRaw is NodesFiltered that also returns the response body as
// received. The typed slice drives the human table; the raw body is what
// --json prints, so every field the server sends reaches scripts, including
// ones this package's NodeResp does not mirror.
func (c *Client) NodesFilteredRaw(signals, search string) ([]NodeResp, json.RawMessage, error) {
	path := "/admin/v1/nodes"
	q := url.Values{}
	if signals != "" {
		q.Set("signal", signals)
	}
	if search != "" {
		q.Set("q", search)
	}
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	resp, err := c.doRequest(http.MethodGet, path, true)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, serverErrorf("could not read /admin/v1/nodes response: %v", err)
	}
	var out []NodeResp
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, nil, serverErrorf("could not parse /admin/v1/nodes response: %v", err)
	}
	return out, body, nil
}

// NodeAddRequest mirrors config.NodeConfig's JSON shape for POST
// /admin/nodes - kept as a local DTO (this package's existing convention,
// see NodeResp) rather than importing internal/config.
type NodeAddRequest struct {
	Name        string `json:"name"`
	URL         string `json:"url"`
	GPUModel    string `json:"gpu_model,omitempty"`
	VRAMTotalMB int64  `json:"vram_total_mb,omitempty"`
	Runtime     string `json:"runtime,omitempty"`
}

// AddNode calls POST /admin/nodes - fleet membership add, mirroring the UI's
// GPUNodes.tsx "Add Node" action. handleAddNode upserts by name in place, so
// this can also update an existing node's declared fields; the returned bool
// reports which happened (201 Created vs 200 OK), matching the server's own
// isUpdate distinction.
func (c *Client) AddNode(req NodeAddRequest) (created bool, err error) {
	resp, err := c.doRequestBody(http.MethodPost, "/admin/nodes", req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusCreated, nil
}

// DeleteNode calls DELETE /admin/nodes/{name} - fleet membership remove
// (cascades marbor_agent + warmup settings server-side, see
// handleRemoveNode), mirroring the UI's GPUNodes.tsx "Remove" action.
func (c *Client) DeleteNode(name string) error {
	resp, err := c.doRequestBody(http.MethodDelete, "/admin/nodes/"+urlPathEscape(name), nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// ScoreComponent mirrors one term of router.RoutingDecision.Components - a
// weighted factor contributing to a node's placement score.
type ScoreComponent struct {
	Name   string  `json:"name"`
	Raw    float64 `json:"raw"`
	Weight float64 `json:"weight"`
	Value  float64 `json:"value"`
	Phase  string  `json:"phase,omitempty"`
}

// RoutingDecision mirrors router.RoutingDecision for per-request routing
// explainability. Kept as a local DTO (not an import of internal/router)
// following this package's existing convention of decoding Admin API JSON
// into its own response types (see NodeResp) rather than depending on
// internal packages.
type RoutingDecision struct {
	Node          string              `json:"node"`
	Reason        string              `json:"reason"`
	Detail        string              `json:"detail,omitempty"`
	AffinityLost  bool                `json:"affinityLost,omitempty"`
	Score         float64             `json:"score,omitempty"`
	Components    []ScoreComponent    `json:"components,omitempty"`
	Excluded      []ExcludedCandidate `json:"excluded,omitempty"`
	ExcludedTotal int                 `json:"excludedTotal,omitempty"`
	// NoRoute classifies why no local node was chosen (no_node_serves_model,
	// all_nodes_unavailable, at_capacity_healthy, unknown_state); empty otherwise.
	NoRoute string `json:"noRoute,omitempty"`
}

// ExcludedCandidate mirrors router.ExcludedCandidate. Reason is the
// machine-readable identifier from the Admin API (unhealthy, draining,
// runtime_mismatch, ineligible_model, over_capacity, insufficient_gpu_group,
// replica_worker, replica_unresolved, replica_member_unreachable)
// - excludedReasonText (requests.go) translates it for display.
type ExcludedCandidate struct {
	Node   string `json:"node"`
	Reason string `json:"reason"`
}

// ExplainRequest calls GET /admin/v1/requests/{id}/explain, returning the
// full routing explanation for one request id.
func (c *Client) ExplainRequest(id string) (*RoutingDecision, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/v1/requests/"+urlPathEscape(id)+"/explain", true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var out RoutingDecision
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse explain response: %v", err)
	}
	return &out, nil
}

// SpillCounterRow mirrors one row of GET /admin/v1/spill - a per-key,
// per-served_by request count. served_by is "local", a cloud provider's
// name, or "blocked" (a local_only policy rejection).
type SpillCounterRow struct {
	KeyName  string `json:"key_name"`
	ServedBy string `json:"served_by"`
	Requests int64  `json:"requests"`
}

// SpillCounters calls GET /admin/v1/spill, returning every (key_name,
// served_by) row fleet-wide.
func (c *Client) SpillCounters() ([]SpillCounterRow, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/v1/spill", true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var out []SpillCounterRow
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse spill counters response: %v", err)
	}
	return out, nil
}

// PatchKeyLocalOnly calls PATCH /admin/v1/keys/{name} with local_only (the
// fail-closed policy toggle) - matches auth.KeyPatch's snake_case JSON
// tag (handlePatchKey decodes into that struct, unlike handleAddKey which
// decodes into config.KeyConfig's camelCase tags).
func (c *Client) PatchKeyLocalOnly(name string, localOnly bool) error {
	resp, err := c.doRequestBody(http.MethodPatch, "/admin/v1/keys/"+urlPathEscape(name),
		map[string]bool{"local_only": localOnly})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// PatchKeyAllowLocalDegradation calls PATCH /admin/v1/keys/{name} with
// allow_local_degradation, the per-key policy gate on whether this key
// may be substituted with an operator-declared local alternate model -
// matches auth.KeyPatch's snake_case JSON tag, same as PatchKeyLocalOnly.
func (c *Client) PatchKeyAllowLocalDegradation(name string, allow bool) error {
	resp, err := c.doRequestBody(http.MethodPatch, "/admin/v1/keys/"+urlPathEscape(name),
		map[string]bool{"allow_local_degradation": allow})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// --- Keys: list/create/revoke/patch ---

// KeyResp mirrors admin.go's keyResp for LIST and mirrors config.KeyConfig for CREATE.
type KeyResp struct {
	ID                    string   `json:"id"`
	Name                  string   `json:"name"`
	Key                   string   `json:"key"`
	Created               string   `json:"created"`
	RequestsToday         int      `json:"requestsToday"`
	RequestsThisMonth     int      `json:"requestsThisMonth"`
	TokensThisMonth       int64    `json:"tokensThisMonth"`
	EstimatedCostUsd      float64  `json:"estimatedCostUsd"`
	RateLimit             int      `json:"rateLimit"`
	DailyLimit            int      `json:"dailyLimit"`
	MonthlyLimit          int      `json:"monthlyLimit"`
	DailyUsdCap           float64  `json:"dailyUsdCap,omitempty"`
	MonthlyUsdCap         float64  `json:"monthlyUsdCap,omitempty"`
	Status                string   `json:"status"`
	AllowedModels         []string `json:"allowedModels"`
	ExpiresAt             string   `json:"expiresAt,omitempty"`
	LocalOnly             bool     `json:"localOnly,omitempty"`
	AllowLocalDegradation bool     `json:"allowLocalDegradation,omitempty"`
}

// ListKeys calls GET /admin/v1/keys (session-authed). It returns the typed
// list for the human table and the response body as received, which is what
// --json prints.
func (c *Client) ListKeys() ([]KeyResp, json.RawMessage, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/v1/keys", true)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, serverErrorf("could not read keys response: %v", err)
	}
	var out []KeyResp
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, nil, serverErrorf("could not parse keys response: %v", err)
	}
	if out == nil {
		out = []KeyResp{}
	}
	return out, body, nil
}

// KeyCreateRequest mirrors config.KeyConfig JSON shape for POST /admin/v1/keys.
type KeyCreateRequest struct {
	Name                  string   `json:"name"`
	Key                   string   `json:"key,omitempty"`
	RateLimit             int      `json:"rateLimit,omitempty"`
	DailyLimit            int      `json:"dailyLimit,omitempty"`
	MonthlyLimit          int      `json:"monthlyLimit,omitempty"`
	DailyUsdCap           float64  `json:"dailyUsdCap,omitempty"`
	MonthlyUsdCap         float64  `json:"monthlyUsdCap,omitempty"`
	Models                []string `json:"models,omitempty"`
	ExpiresAt             string   `json:"expiresAt,omitempty"`
	LocalOnly             bool     `json:"localOnly,omitempty"`
	AllowLocalDegradation bool     `json:"allowLocalDegradation,omitempty"`
}

// CreateKey calls POST /admin/v1/keys (session-authed).
func (c *Client) CreateKey(req KeyCreateRequest) (*KeyResp, error) {
	resp, err := c.doRequestBody(http.MethodPost, "/admin/v1/keys", req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out KeyResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse create key response: %v", err)
	}
	return &out, nil
}

// RevokeKey calls DELETE /admin/v1/keys/{name} (session-authed).
func (c *Client) RevokeKey(name string) error {
	resp, err := c.doRequestBody(http.MethodDelete, "/admin/v1/keys/"+urlPathEscape(name), nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// KeyPatch mirrors auth.KeyPatch for PATCH /admin/v1/keys/{name}.
type KeyPatch struct {
	RateLimit             *int      `json:"rate_limit,omitempty"`
	DailyLimit            *int      `json:"daily_limit,omitempty"`
	MonthlyLimit          *int      `json:"monthly_limit,omitempty"`
	DailyUsdCap           *float64  `json:"daily_usd_cap,omitempty"`
	MonthlyUsdCap         *float64  `json:"monthly_usd_cap,omitempty"`
	Models                *[]string `json:"models,omitempty"`
	ExpiresAt             *string   `json:"expires_at,omitempty"`
	LocalOnly             *bool     `json:"local_only,omitempty"`
	AllowLocalDegradation *bool     `json:"allow_local_degradation,omitempty"`
}

// PatchKey calls PATCH /admin/v1/keys/{name} (session-authed) with a full patch.
func (c *Client) PatchKey(name string, patch KeyPatch) error {
	resp, err := c.doRequestBody(http.MethodPatch, "/admin/v1/keys/"+urlPathEscape(name), patch)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// --- Users ---

// UserResp mirrors store.User JSON for GET/POST/PATCH users.
type UserResp struct {
	ID                 int64   `json:"id"`
	Username           string  `json:"username"`
	Email              string  `json:"email"`
	Role               string  `json:"role"`
	Status             string  `json:"status"`
	APIKeyName         string  `json:"api_key_name"`
	MustChangePassword bool    `json:"must_change_password"`
	CreatedAt          string  `json:"created_at"`
	ApprovedAt         *string `json:"approved_at,omitempty"`
	ApprovedBy         string  `json:"approved_by,omitempty"`
}

// ListUsers calls GET /admin/v1/users (session-authed).
func (c *Client) ListUsers() ([]UserResp, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/v1/users", true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out []UserResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse users response: %v", err)
	}
	if out == nil {
		out = []UserResp{}
	}
	return out, nil
}

// CreateUserRequest mirrors handleCreateUser JSON.
type CreateUserRequest struct {
	Username string `json:"username"`
	Email    string `json:"email,omitempty"`
	Role     string `json:"role,omitempty"`
}

// CreateUserResp mirrors handleCreateUser 201 response: flat User plus initial_password.
type CreateUserResp struct {
	UserResp
	InitialPassword string `json:"initial_password"`
}

// CreateUser calls POST /admin/v1/users (session-authed).
func (c *Client) CreateUser(req CreateUserRequest) (*CreateUserResp, error) {
	resp, err := c.doRequestBody(http.MethodPost, "/admin/v1/users", req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out CreateUserResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse create user response: %v", err)
	}
	return &out, nil
}

// ApproveUserRequest mirrors handleApproveUser JSON.
type ApproveUserRequest struct {
	APIKeyName string `json:"api_key_name,omitempty"`
	CreateKey  *struct {
		Name         string   `json:"name,omitempty"`
		RateLimit    int      `json:"rate_limit_per_hour,omitempty"`
		DailyLimit   int      `json:"daily_limit,omitempty"`
		MonthlyLimit int      `json:"monthly_limit,omitempty"`
		Models       []string `json:"models,omitempty"`
	} `json:"create_key,omitempty"`
}

// ApproveUserResp mirrors handleApproveUser response.
type ApproveUserResp struct {
	User        UserResp `json:"user"`
	APIKeyValue string   `json:"api_key_value,omitempty"`
}

// ApproveUser calls POST /admin/v1/users/{id}/approve (session-authed).
func (c *Client) ApproveUser(id int64, req ApproveUserRequest) (*ApproveUserResp, error) {
	path := fmt.Sprintf("/admin/v1/users/%d/approve", id)
	resp, err := c.doRequestBody(http.MethodPost, path, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out ApproveUserResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse approve user response: %v", err)
	}
	return &out, nil
}

// SuspendUser calls POST /admin/v1/users/{id}/suspend (session-authed).
func (c *Client) SuspendUser(id int64) error {
	path := fmt.Sprintf("/admin/v1/users/%d/suspend", id)
	resp, err := c.doRequestBody(http.MethodPost, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// ResetUserPassword calls POST /admin/v1/users/{id}/reset-password (session-authed).
func (c *Client) ResetUserPassword(id int64) (string, error) {
	path := fmt.Sprintf("/admin/v1/users/%d/reset-password", id)
	resp, err := c.doRequestBody(http.MethodPost, path, nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out struct {
		InitialPassword string `json:"initial_password"`
		Password        string `json:"password"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", serverErrorf("could not parse reset password response: %v", err)
	}
	if out.InitialPassword != "" {
		return out.InitialPassword, nil
	}
	return out.Password, nil
}

// PatchUserRequest mirrors handlePatchUser JSON.
type PatchUserRequest struct {
	Email *string `json:"email,omitempty"`
	Role  *string `json:"role,omitempty"`
}

// PatchUser calls PATCH /admin/v1/users/{id} (session-authed).
func (c *Client) PatchUser(id int64, req PatchUserRequest) (*UserResp, error) {
	path := fmt.Sprintf("/admin/v1/users/%d", id)
	resp, err := c.doRequestBody(http.MethodPatch, path, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out UserResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse patch user response: %v", err)
	}
	return &out, nil
}

// DeleteUser calls DELETE /admin/v1/users/{id} (session-authed).
func (c *Client) DeleteUser(id int64) error {
	path := fmt.Sprintf("/admin/v1/users/%d", id)
	resp, err := c.doRequestBody(http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// ModelNodeInfo mirrors handleModels' nested nodeInfo struct.
type ModelNodeInfo struct {
	Name      string `json:"name"`
	Healthy   bool   `json:"healthy"`
	Digest    string `json:"digest,omitempty"`
	Warm      bool   `json:"warm"`
	VRAMBytes int64  `json:"vram_bytes,omitempty"`
	Runtime   string `json:"runtime,omitempty"`
}

// ModelEntry mirrors handleModels' modelEntry struct.
type ModelEntry struct {
	Name           string          `json:"name"`
	SizeVRAM       int64           `json:"size_vram"`
	SizeDisk       int64           `json:"size_disk,omitempty"`
	Nodes          []ModelNodeInfo `json:"nodes"`
	WarmCount      int             `json:"warm_count"`
	TotalNodes     int             `json:"total_nodes"`
	Family         string          `json:"family,omitempty"`
	DigestMismatch bool            `json:"digest_mismatch,omitempty"`
	TotalVRAMBytes int64           `json:"total_vram_bytes,omitempty"`
	DriftDetails   string          `json:"drift_details,omitempty"`
}

// ModelsResp mirrors GET /admin/v1/models' wrapped response shape.
type ModelsResp struct {
	Models       []ModelEntry `json:"models"`
	TotalModels  int          `json:"total_models"`
	TotalNodes   int          `json:"total_nodes"`
	HealthyNodes int          `json:"healthy_nodes"`
}

// Models calls GET /admin/v1/models (session-authed).
func (c *Client) Models() (*ModelsResp, error) {
	models, _, err := c.ModelsRaw()
	return models, err
}

// ModelsRaw is Models that also returns the response body as received, which
// is what --json prints so fields this package does not mirror still reach
// scripts.
func (c *Client) ModelsRaw() (*ModelsResp, json.RawMessage, error) {
	body, err := c.getRaw("/admin/v1/models", "/admin/v1/models")
	if err != nil {
		return nil, nil, err
	}
	var out ModelsResp
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, nil, serverErrorf("could not parse /admin/v1/models response: %v", err)
	}
	return &out, body, nil
}

// SystemAuditEntry mirrors the JSON returned by GET /admin/system-audit.
type SystemAuditEntry struct {
	Time     string `json:"time"`
	Username string `json:"username"`
	Action   string `json:"action"`
	Target   string `json:"target"`
	Details  string `json:"details"`
	SourceIP string `json:"source_ip"`
}

// queryParams builds a url.Values from alternating name/value pairs,
// skipping any pair whose value is empty. Shared by every filtered-list
// Client method (SystemAuditFiltered, AuditQuery, ...) so the "only send
// non-empty optional filters" pattern lives in one place instead of being
// hand-copied per method (code review finding).
func queryParams(pairs ...string) url.Values {
	v := url.Values{}
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] != "" {
			v.Set(pairs[i], pairs[i+1])
		}
	}
	return v
}

// SystemAuditFilter mirrors the query params for GET /admin/system-audit.
type SystemAuditFilter struct {
	From     string
	To       string
	Before   string
	Limit    int
	Kind     string
	Action   string
	User     string
	Target   string
	SourceIP string
}

// SystemAudit calls GET /admin/system-audit?limit=N. N <=0 uses server default.
func (c *Client) SystemAudit(limit int) ([]SystemAuditEntry, error) {
	return c.SystemAuditFiltered(SystemAuditFilter{Limit: limit})
}

// SystemAuditFiltered calls GET /admin/system-audit with enterprise filters.
func (c *Client) SystemAuditFiltered(f SystemAuditFilter) ([]SystemAuditEntry, error) {
	limit := ""
	if f.Limit > 0 {
		limit = fmt.Sprintf("%d", f.Limit)
	}
	params := queryParams(
		"from", f.From,
		"to", f.To,
		"before", f.Before,
		"limit", limit,
		"kind", f.Kind,
		"action", f.Action,
		"user", f.User,
		"target", f.Target,
		"source_ip", f.SourceIP,
	)
	path := "/admin/system-audit"
	if len(params) > 0 {
		path += "?" + params.Encode()
	}
	resp, err := c.doRequest(http.MethodGet, path, true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out []SystemAuditEntry
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse system audit response: %v", err)
	}
	return out, nil
}

// PredictiveDecision mirrors the shape returned by GET /admin/predictive/decisions.
type PredictiveDecision struct {
	Timestamp       string `json:"timestamp"`
	PredictedModel  string `json:"predicted_model"`
	TriggerModel    string `json:"trigger_model"`
	Node            string `json:"node"`
	WasAlreadyWarm  bool   `json:"was_already_warm"`
	WarmupTriggered bool   `json:"warmup_triggered"`
	TransitionCount int    `json:"transition_count"`
	Hour            int    `json:"hour"`
}

// PredictiveDecisions calls GET /admin/predictive/decisions.
func (c *Client) PredictiveDecisions() ([]PredictiveDecision, error) {
	decisions, _, err := c.PredictiveDecisionsRaw()
	return decisions, err
}

// PredictiveDecisionsRaw is PredictiveDecisions that also returns the
// response body as received, which is what --json prints.
func (c *Client) PredictiveDecisionsRaw() ([]PredictiveDecision, json.RawMessage, error) {
	body, err := c.getRaw("/admin/predictive/decisions", "predictive decisions")
	if err != nil {
		return nil, nil, err
	}
	var wrapper struct {
		Decisions []PredictiveDecision `json:"decisions"`
	}
	if err := json.Unmarshal(body, &wrapper); err != nil {
		return nil, nil, serverErrorf("could not parse predictive decisions response: %v", err)
	}
	if wrapper.Decisions == nil {
		return []PredictiveDecision{}, body, nil
	}
	return wrapper.Decisions, body, nil
}

// PrefixLocalityStats mirrors the shape returned by GET /admin/prefix-locality/stats.
// HitRate is the server's own hit/(hit+miss) fraction, 0 when nothing was counted.
type PrefixLocalityStats struct {
	Enabled bool    `json:"enabled"`
	Hits    uint64  `json:"hits"`
	Misses  uint64  `json:"misses"`
	HitRate float64 `json:"hit_rate"`
}

// PrefixLocalityStats calls GET /admin/prefix-locality/stats.
func (c *Client) PrefixLocalityStats() (*PrefixLocalityStats, error) {
	stats, _, err := c.PrefixLocalityStatsRaw()
	return stats, err
}

// PrefixLocalityStatsRaw is PrefixLocalityStats that also returns the
// response body as received, which is what --json prints.
func (c *Client) PrefixLocalityStatsRaw() (*PrefixLocalityStats, json.RawMessage, error) {
	body, err := c.getRaw("/admin/prefix-locality/stats", "prefix-locality stats")
	if err != nil {
		return nil, nil, err
	}
	// Pointer fields so a body missing the counters is an error, not a
	// fabricated all-zero reading.
	var wire struct {
		Enabled *bool    `json:"enabled"`
		Hits    *uint64  `json:"hits"`
		Misses  *uint64  `json:"misses"`
		HitRate *float64 `json:"hit_rate"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		return nil, nil, serverErrorf("could not parse prefix-locality stats response: %v", err)
	}
	if wire.Enabled == nil || wire.Hits == nil || wire.Misses == nil {
		return nil, nil, serverErrorf("prefix-locality stats response is missing enabled, hits or misses")
	}
	stats := PrefixLocalityStats{Enabled: *wire.Enabled, Hits: *wire.Hits, Misses: *wire.Misses}
	if wire.HitRate != nil {
		stats.HitRate = *wire.HitRate
	} else if total := stats.Hits + stats.Misses; total > 0 {
		// A server that omits hit_rate still sent real counters; derive the
		// rate from them rather than showing a made-up 0%.
		stats.HitRate = float64(stats.Hits) / float64(total)
	}
	return &stats, body, nil
}

// RequestEntry mirrors handleRequests' response entry shape (GET
// /admin/requests) - the dashboard's request log, newest first.
type RequestEntry struct {
	ID            string    `json:"id"`
	Time          time.Time `json:"time"`
	KeyName       string    `json:"key_name"`
	SourceIP      string    `json:"source_ip"`
	Model         string    `json:"model"`
	Node          string    `json:"node"`
	Status        int       `json:"status"`
	LatencyMs     int       `json:"latency_ms"`
	Cloud         bool      `json:"cloud"`
	RoutingReason string    `json:"routingReason,omitempty"`
	PrefillMs     int64     `json:"prefillMs,omitempty"`
	// QueueWaitMs / CloudMs split a cloud-routed request's latency; nil when
	// not cloud-routed or not measured.
	QueueWaitMs *int64 `json:"queueWaitMs,omitempty"`
	CloudMs     *int64 `json:"cloudMs,omitempty"`
}

// Requests calls GET /admin/requests - the full in-memory request log ring,
// newest first, mirroring the UI's Dashboard.tsx/Requests.tsx table.
func (c *Client) Requests() ([]RequestEntry, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/requests", true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out []RequestEntry
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse /admin/requests response: %v", err)
	}
	return out, nil
}

// LiveRequestEntry mirrors admin.go's RequestLog shape (GET
// /admin/requests/live) - a raw in-flight/recent request row, distinct from
// RequestEntry's dashboard-formatted shape (different status semantics:
// Status here is the "warm/loading/error/aborted/cloud" label, not an HTTP
// code).
type LiveRequestEntry struct {
	ID            string    `json:"id"`
	ApiKey        string    `json:"apiKey"`
	SourceIP      string    `json:"sourceIP"`
	Model         string    `json:"model"`
	Node          string    `json:"routedTo"`
	Status        string    `json:"status"`
	HTTPStatus    int       `json:"httpStatus"`
	Latency       int       `json:"latency"`
	Tokens        int64     `json:"tokens"`
	TokensPerSec  float64   `json:"tokensPerSec"`
	Time          time.Time `json:"time"`
	RoutingReason string    `json:"routingReason,omitempty"`
	QueueWaitMs   *int64    `json:"queueWaitMs,omitempty"`
	CloudMs       *int64    `json:"cloudMs,omitempty"`
}

// LiveRequests calls GET /admin/requests/live - the same bounded in-memory
// ring as Requests, in its raw (non-dashboard-formatted) shape, mirroring
// the UI's live-updating request widget.
func (c *Client) LiveRequests() ([]LiveRequestEntry, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/requests/live", true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out []LiveRequestEntry
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse /admin/requests/live response: %v", err)
	}
	return out, nil
}

// AuditEntry mirrors internal/audit.Entry - a persisted, filterable request
// audit row (distinct from SystemAuditEntry, which covers operator actions
// like drain/agent/runtime, not individual proxied requests).
type AuditEntry struct {
	// ID is the row id, usable as a --before-id / --after-id cursor. Zero when
	// talking to a server that predates cursor paging.
	ID            int64     `json:"id,omitempty"`
	Time          time.Time `json:"time"`
	RequestID     string    `json:"request_id"`
	KeyName       string    `json:"key_name"`
	Model         string    `json:"model"`
	Node          string    `json:"node"`
	Status        string    `json:"status"`
	LatencyMs     int       `json:"latency_ms"`
	Cloud         bool      `json:"cloud"`
	CloudModel    string    `json:"cloud_model,omitempty"`
	RoutingReason string    `json:"routing_reason,omitempty"`
	QueueWaitMs   *int64    `json:"queue_wait_ms,omitempty"`
	CloudMs       *int64    `json:"cloud_ms,omitempty"`
}

// AuditFilter mirrors the query params for GET /admin/audit.
type AuditFilter struct {
	Limit  int
	Model  string
	Key    string
	Node   string
	Status string // success | client_error | server_error
	Cloud  *bool
	Since  string // RFC3339
	Until  string // RFC3339
	// BeforeID (older rows) and AfterID (newer rows) are optional, mutually
	// exclusive row-id cursors. Values <= 0 are not sent.
	BeforeID int64
	AfterID  int64
}

// AuditResult mirrors GET /admin/audit's wrapped response shape. NextBeforeID
// and PrevAfterID are the cursors for the older and newer page; zero means
// there is none.
type AuditResult struct {
	Entries      []AuditEntry `json:"entries"`
	Total        int          `json:"total"`
	Truncated    bool         `json:"truncated"`
	NextBeforeID int64        `json:"next_before_id,omitempty"`
	PrevAfterID  int64        `json:"prev_after_id,omitempty"`
}

// AuditQuery calls GET /admin/audit with the request audit log's own filter
// set (distinct from SystemAuditFiltered's operator-action filters), mirroring
// the UI's Requests.tsx audit view.
func (c *Client) AuditQuery(f AuditFilter) (*AuditResult, error) {
	limit := ""
	if f.Limit > 0 {
		limit = fmt.Sprintf("%d", f.Limit)
	}
	cloud := ""
	if f.Cloud != nil {
		cloud = fmt.Sprintf("%t", *f.Cloud)
	}
	params := queryParams(
		"limit", limit,
		"model", f.Model,
		"key", f.Key,
		"node", f.Node,
		"status", f.Status,
		"cloud", cloud,
		"since", f.Since,
		"until", f.Until,
	)
	if f.BeforeID > 0 {
		params.Set("before_id", strconv.FormatInt(f.BeforeID, 10))
	}
	if f.AfterID > 0 {
		params.Set("after_id", strconv.FormatInt(f.AfterID, 10))
	}
	path := "/admin/audit"
	if len(params) > 0 {
		path += "?" + params.Encode()
	}
	resp, err := c.doRequest(http.MethodGet, path, true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out AuditResult
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse /admin/audit response: %v", err)
	}
	// A server that predates cursor paging ignores the cursor and returns the
	// newest page without row ids; surface that instead of silently looping.
	if f.BeforeID > 0 || f.AfterID > 0 {
		for _, e := range out.Entries {
			if e.ID == 0 {
				return nil, serverErrorf("this server does not support --before-id / --after-id (upgrade marbor on the server)")
			}
		}
	}
	return &out, nil
}

// NodeWarmupInfo mirrors handleGetNodeWarmup/handleSetNodeWarmup's response
// shape (GET/PUT /admin/nodes/{name}/warmup).
type NodeWarmupInfo struct {
	Enabled bool     `json:"enabled"`
	Models  []string `json:"models"`
}

// GetNodeWarmup calls GET /admin/nodes/{name}/warmup.
func (c *Client) GetNodeWarmup(node string) (*NodeWarmupInfo, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/nodes/"+urlPathEscape(node)+"/warmup", true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out NodeWarmupInfo
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse node warmup response: %v", err)
	}
	return &out, nil
}

// SetNodeWarmup calls PUT /admin/nodes/{name}/warmup.
func (c *Client) SetNodeWarmup(node string, enabled bool, models []string) (*NodeWarmupInfo, error) {
	resp, err := c.doRequestBody(http.MethodPut, "/admin/nodes/"+urlPathEscape(node)+"/warmup",
		map[string]interface{}{"enabled": enabled, "models": models})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out NodeWarmupInfo
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse node warmup response: %v", err)
	}
	return &out, nil
}

// pinnedModelsResp is the shared response shape for both GET and PUT
// /admin/nodes/{name}/pinned (handleGetPinned/handleSetPinned echo the same
// {"models":[...]} envelope) - named once so a future field addition needs
// updating in exactly one place, not the two inline copies this used to be
// (code review finding).
type pinnedModelsResp struct {
	Models []string `json:"models"`
}

// GetPinned calls GET /admin/nodes/{name}/pinned - the node's never-evict
// model list.
func (c *Client) GetPinned(node string) ([]string, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/nodes/"+urlPathEscape(node)+"/pinned", true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out pinnedModelsResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse pinned response: %v", err)
	}
	return out.Models, nil
}

// SetPinned calls PUT /admin/nodes/{name}/pinned (whole-list replace).
func (c *Client) SetPinned(node string, models []string) ([]string, error) {
	resp, err := c.doRequestBody(http.MethodPut, "/admin/nodes/"+urlPathEscape(node)+"/pinned",
		map[string]interface{}{"models": models})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out pinnedModelsResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse pinned response: %v", err)
	}
	return out.Models, nil
}

// SetNodePrewarm calls POST /admin/nodes/{name}/prewarm - disables/re-enables
// predictive prewarm for one node.
func (c *Client) SetNodePrewarm(node string, disabled bool) error {
	resp, err := c.doRequestBody(http.MethodPost, "/admin/nodes/"+urlPathEscape(node)+"/prewarm",
		map[string]interface{}{"disabled": disabled})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// Schedule mirrors router.Schedule - a time-of-day warmup/unload/drain/
// undrain automation entry.
type Schedule struct {
	ID         string   `json:"id"`
	Action     string   `json:"action"`
	Node       string   `json:"node"`
	Models     []string `json:"models,omitempty"`
	At         string   `json:"at"`
	Days       []int    `json:"days,omitempty"`
	Enabled    bool     `json:"enabled"`
	LastRunAt  string   `json:"last_run_at,omitempty"`
	LastStatus string   `json:"last_status,omitempty"`
	LastError  string   `json:"last_error,omitempty"`
}

// ScheduleCreateRequest is the body for POST /admin/schedules.
type ScheduleCreateRequest struct {
	Action  string   `json:"action"`
	Node    string   `json:"node"`
	Models  []string `json:"models,omitempty"`
	At      string   `json:"at"`
	Days    []int    `json:"days,omitempty"`
	Enabled bool     `json:"enabled"`
}

// SchedulePatch is the body for PATCH /admin/schedules/{id} - nil fields are
// left unchanged server-side.
type SchedulePatch struct {
	Enabled *bool     `json:"enabled,omitempty"`
	Action  *string   `json:"action,omitempty"`
	Node    *string   `json:"node,omitempty"`
	Models  *[]string `json:"models,omitempty"`
	At      *string   `json:"at,omitempty"`
	Days    *[]int    `json:"days,omitempty"`
}

// ListSchedules calls GET /admin/schedules.
func (c *Client) ListSchedules() ([]Schedule, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/schedules", true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out []Schedule
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse schedules response: %v", err)
	}
	return out, nil
}

// CreateSchedule calls POST /admin/schedules.
func (c *Client) CreateSchedule(req ScheduleCreateRequest) (*Schedule, error) {
	resp, err := c.doRequestBody(http.MethodPost, "/admin/schedules", req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out Schedule
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse schedule response: %v", err)
	}
	return &out, nil
}

// PatchSchedule calls PATCH /admin/schedules/{id}.
func (c *Client) PatchSchedule(id string, patch SchedulePatch) (*Schedule, error) {
	resp, err := c.doRequestBody(http.MethodPatch, "/admin/schedules/"+urlPathEscape(id), patch)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out Schedule
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse schedule response: %v", err)
	}
	return &out, nil
}

// DeleteSchedule calls DELETE /admin/schedules/{id}.
func (c *Client) DeleteSchedule(id string) error {
	resp, err := c.doRequestBody(http.MethodDelete, "/admin/schedules/"+urlPathEscape(id), nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// RoutingRule mirrors config.RoutingRule.
type RoutingRule struct {
	ID         string `json:"id"`
	Priority   int    `json:"priority"`
	Condition  string `json:"condition"`
	TargetNode string `json:"targetNode"`
	Strategy   string `json:"strategy,omitempty"`
	Enabled    bool   `json:"enabled"`
}

// RoutingRules calls GET /admin/routing/rules.
func (c *Client) RoutingRules() ([]RoutingRule, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/routing/rules", true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out []RoutingRule
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse routing rules response: %v", err)
	}
	return out, nil
}

// AddRoutingRule calls POST /admin/routing/rules.
func (c *Client) AddRoutingRule(rule RoutingRule) error {
	resp, err := c.doRequestBody(http.MethodPost, "/admin/routing/rules", rule)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// RemoveRoutingRule calls DELETE /admin/routing/rules/{id}.
func (c *Client) RemoveRoutingRule(id string) error {
	resp, err := c.doRequestBody(http.MethodDelete, "/admin/routing/rules/"+urlPathEscape(id), nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// ToggleRoutingRule calls PUT /admin/routing/rules/{id}/toggle.
func (c *Client) ToggleRoutingRule(id string) error {
	resp, err := c.doRequestBody(http.MethodPut, "/admin/routing/rules/"+urlPathEscape(id)+"/toggle", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// RoutingStrategy calls GET /admin/routing/strategy.
func (c *Client) RoutingStrategy() (string, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/routing/strategy", true)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out struct {
		Strategy string `json:"strategy"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", serverErrorf("could not parse routing strategy response: %v", err)
	}
	return out.Strategy, nil
}

// SetRoutingStrategy calls PUT /admin/routing/strategy.
func (c *Client) SetRoutingStrategy(strategy string) error {
	resp, err := c.doRequestBody(http.MethodPut, "/admin/routing/strategy", map[string]string{"strategy": strategy})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// CloudProvider mirrors handleCloudProviders' response shape (GET
// /admin/cloud/providers) - the API key itself is NEVER returned by the
// server, so this type deliberately has no APIKey field.
type CloudProvider struct {
	Name            string  `json:"name"`
	Provider        string  `json:"provider"`
	BaseURL         string  `json:"base_url"`
	DefaultModel    string  `json:"default_model"`
	CostPer1KTokens float64 `json:"cost_per_1k_tokens"`
	Enabled         bool    `json:"enabled"`
	Priority        int     `json:"priority"`
}

// CloudProviderRequest is the body for POST /admin/cloud/providers and PUT
// /admin/cloud/providers/{name}. APIKey is write-only: pass "" on an update
// to leave the currently stored key unchanged (handleUpdateCloudProvider
// preserves the existing value for both "" and the UI's "***" placeholder -
// never round-trip the real secret through a read).
type CloudProviderRequest struct {
	Name            string  `json:"name"`
	Provider        string  `json:"provider"`
	BaseURL         string  `json:"base_url"`
	APIKey          string  `json:"api_key,omitempty"`
	DefaultModel    string  `json:"default_model,omitempty"`
	CostPer1KTokens float64 `json:"cost_per_1k_tokens,omitempty"`
	Enabled         bool    `json:"enabled"`
	Priority        int     `json:"priority,omitempty"`
}

// CloudProviders calls GET /admin/cloud/providers.
func (c *Client) CloudProviders() ([]CloudProvider, error) {
	providers, _, err := c.CloudProvidersRaw()
	return providers, err
}

// CloudProvidersRaw is CloudProviders that also returns the response body as
// received, which is what --json prints.
func (c *Client) CloudProvidersRaw() ([]CloudProvider, json.RawMessage, error) {
	body, err := c.getRaw("/admin/cloud/providers", "cloud providers")
	if err != nil {
		return nil, nil, err
	}
	var out []CloudProvider
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, nil, serverErrorf("could not parse cloud providers response: %v", err)
	}
	return out, body, nil
}

// AddCloudProvider calls POST /admin/cloud/providers.
func (c *Client) AddCloudProvider(req CloudProviderRequest) error {
	resp, err := c.doRequestBody(http.MethodPost, "/admin/cloud/providers", req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// UpdateCloudProvider calls PUT /admin/cloud/providers/{name}.
func (c *Client) UpdateCloudProvider(name string, req CloudProviderRequest) error {
	resp, err := c.doRequestBody(http.MethodPut, "/admin/cloud/providers/"+urlPathEscape(name), req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// DeleteCloudProvider calls DELETE /admin/cloud/providers/{name}.
func (c *Client) DeleteCloudProvider(name string) error {
	resp, err := c.doRequestBody(http.MethodDelete, "/admin/cloud/providers/"+urlPathEscape(name), nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// ReorderCloudProviders calls PUT /admin/cloud/providers/reorder.
func (c *Client) ReorderCloudProviders(order []string) error {
	resp, err := c.doRequestBody(http.MethodPut, "/admin/cloud/providers/reorder", map[string]interface{}{"order": order})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// TestCloudProvider calls POST /admin/cloud/providers/test - verifies a
// base_url+api_key pair authenticates against the provider before saving.
// The api_key is sent once, on the wire, for this one-shot probe only - it
// is never persisted or echoed back by this call.
func (c *Client) TestCloudProvider(provider, baseURL, apiKey string) error {
	resp, err := c.doRequestBody(http.MethodPost, "/admin/cloud/providers/test", map[string]string{
		"provider": provider, "base_url": baseURL, "api_key": apiKey,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// CloudBudgetEntry mirrors admin.go's BudgetEntry.
type CloudBudgetEntry struct {
	Name         string  `json:"name,omitempty"`
	DailySpent   float64 `json:"dailySpent"`
	DailyCap     float64 `json:"dailyCap"`
	DailyPct     float64 `json:"dailyPct"`
	MonthlySpent float64 `json:"monthlySpent"`
	MonthlyCap   float64 `json:"monthlyCap"`
	MonthlyPct   float64 `json:"monthlyPct"`
}

// CloudBudgetStatus mirrors admin.go's CloudBudgetStatusResp.
type CloudBudgetStatus struct {
	SoftBudgetPct float64            `json:"softBudgetPct"`
	Global        CloudBudgetEntry   `json:"global"`
	PerKey        []CloudBudgetEntry `json:"perKey"`
}

// CloudBudgetStatus calls GET /admin/cloud-budget-status.
func (c *Client) CloudBudgetStatus() (*CloudBudgetStatus, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/cloud-budget-status", true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out CloudBudgetStatus
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse cloud budget status response: %v", err)
	}
	return &out, nil
}

// Favorites calls GET /admin/favorites - the calling user's starred model
// ids.
func (c *Client) Favorites() ([]string, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/favorites", true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out struct {
		ModelIDs []string `json:"model_ids"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse favorites response: %v", err)
	}
	return out.ModelIDs, nil
}

// AddFavorite calls POST /admin/favorites - stars a model for the calling user.
func (c *Client) AddFavorite(modelID string) error {
	resp, err := c.doRequestBody(http.MethodPost, "/admin/favorites", map[string]string{"model_id": modelID})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// RemoveFavorite calls DELETE /admin/favorites/{modelId} - unstars a model.
func (c *Client) RemoveFavorite(modelID string) error {
	resp, err := c.doRequestBody(http.MethodDelete, "/admin/favorites/"+escapeModelPathSegments(modelID), nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// GetModelConfig calls GET /admin/model-config?model=X&node=Y, returning the
// raw JSON body (store.ModelConfig has ~40 optional per-runtime sampling/
// load-time fields - see internal/store/store.go - kept as raw JSON here
// rather than mirrored field-by-field into a CLI-local type, matching this
// method's read-only "pass through what the server sent" role; SetModelConfig
// takes the same raw-JSON shape for writes, deliberately not exposing 40
// individual flags).
func (c *Client) GetModelConfig(model, node string) (json.RawMessage, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/model-config?model="+url.QueryEscape(model)+"&node="+url.QueryEscape(node), true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, serverErrorf("could not read model config response: %v", err)
	}
	return body, nil
}

// SetModelConfig calls PUT /admin/model-config with a raw JSON body (the
// full store.ModelConfig shape - model+node required, every other field is
// forwarded as-is; see GetModelConfig's doc comment for why this stays raw
// JSON instead of ~40 individual flags).
func (c *Client) SetModelConfig(rawBody json.RawMessage) (json.RawMessage, error) {
	req, err := http.NewRequest(http.MethodPut, c.BaseURL+"/admin/model-config", bytes.NewReader(rawBody))
	if err != nil {
		return nil, userErrorf("building request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.Token)
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, serverErrorf("could not reach %s: %v", c.BaseURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, userErrorf("%s", readErrorMessage(resp.Body))
	}
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, serverErrorf("could not read model config response: %v", err)
	}
	return out, nil
}

// DeleteModelConfig calls DELETE /admin/model-config?model=X&node=Y.
func (c *Client) DeleteModelConfig(model, node string) error {
	resp, err := c.doRequestBody(http.MethodDelete, "/admin/model-config?model="+url.QueryEscape(model)+"&node="+url.QueryEscape(node), nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// ListModelConfigs calls GET /admin/model-configs, returning the raw
// {"configs":[...]} JSON body (see GetModelConfig's doc comment for why
// this package keeps ModelConfig as raw JSON rather than a mirrored type).
func (c *Client) ListModelConfigs() (json.RawMessage, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/model-configs", true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, serverErrorf("could not read model configs response: %v", err)
	}
	return body, nil
}

// ModelConfigCapabilities calls GET /admin/model-config/capabilities -
// per-runtime list of which ModelConfig fields actually take effect.
func (c *Client) ModelConfigCapabilities() (map[string][]string, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/model-config/capabilities", true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out map[string][]string
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse model config capabilities response: %v", err)
	}
	return out, nil
}

// ModelFitEntry mirrors handleModelFit's modelFitEntry.
type ModelFitEntry struct {
	Name              string `json:"name"`
	SizeBytes         int64  `json:"size_bytes"`
	VRAMEstimateBytes int64  `json:"vram_estimate_bytes"`
	Fit               string `json:"fit"`
	Loaded            bool   `json:"loaded"`
}

// NodeFitEntry mirrors handleModelFit's nodeFitEntry.
type NodeFitEntry struct {
	Name           string          `json:"name"`
	URL            string          `json:"url"`
	VRAMFreeBytes  int64           `json:"vram_free_bytes"`
	VRAMTotalBytes int64           `json:"vram_total_bytes"`
	VRAMSource     string          `json:"vram_source"`
	Models         []ModelFitEntry `json:"models"`
}

// ModelFit calls GET /admin/nodes/model-fit - per-node VRAM fit analysis
// for models. It returns the typed list for the human table and the
// response body as received (the {"nodes":[...]} object), which is what
// --json prints.
func (c *Client) ModelFit() ([]NodeFitEntry, json.RawMessage, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/nodes/model-fit", true)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, serverErrorf("could not read model fit response from /admin/nodes/model-fit: %v", err)
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, nil, serverErrorf("could not parse model fit response from /admin/nodes/model-fit: %v", err)
	}
	rawNodes, ok := envelope["nodes"]
	if !ok {
		return nil, nil, serverErrorf("could not parse model fit response from /admin/nodes/model-fit: missing nodes")
	}
	var nodes []NodeFitEntry
	if err := json.Unmarshal(rawNodes, &nodes); err != nil {
		return nil, nil, serverErrorf("could not parse model fit response from /admin/nodes/model-fit: %v", err)
	}
	return nodes, body, nil
}

// ModelCatalog calls GET /admin/models/catalog, returning the raw JSON body
// - a nested {"catalog":[...],"nodes":[...]} shape (fleet-aware HF/local
// model catalog with per-node fit and downloaded-status data). Kept as raw
// JSON rather than mirrored field-by-field, same rationale as
// GetModelConfig: a large, purely-informational discovery response where a
// hand-mirrored type would only need updating every time the browsing UI
// gains a field.
func (c *Client) ModelCatalog() (json.RawMessage, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/models/catalog", true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

// ModelSearchOpts mirrors the query params for GET /admin/models/search.
type ModelSearchOpts struct {
	Query   string
	Runtime string
	Sort    string // downloads (default) | likes | newest | oldest
}

// ModelSearch calls GET /admin/models/search, returning the raw JSON array
// of Hugging Face search results (see ModelCatalog's doc comment for why
// this stays raw JSON).
func (c *Client) ModelSearch(opts ModelSearchOpts) (json.RawMessage, error) {
	params := queryParams("q", opts.Query, "runtime", opts.Runtime, "sort", opts.Sort)
	path := "/admin/models/search"
	if len(params) > 0 {
		path += "?" + params.Encode()
	}
	resp, err := c.doRequest(http.MethodGet, path, true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

// ModelRepoOpts mirrors the query params for GET /admin/models/repo.
type ModelRepoOpts struct {
	ID      string // required: owner/name
	Node    string
	Runtime string
	CtxLen  int
}

// ModelRepo calls GET /admin/models/repo, returning the raw JSON repo detail
// (see ModelCatalog's doc comment for why this stays raw JSON).
func (c *Client) ModelRepo(opts ModelRepoOpts) (json.RawMessage, error) {
	ctxLen := ""
	if opts.CtxLen > 0 {
		ctxLen = fmt.Sprintf("%d", opts.CtxLen)
	}
	params := queryParams("id", opts.ID, "node", opts.Node, "runtime", opts.Runtime, "ctx", ctxLen)
	path := "/admin/models/repo"
	if len(params) > 0 {
		path += "?" + params.Encode()
	}
	resp, err := c.doRequest(http.MethodGet, path, true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

// AnalyticsSummary calls GET /admin/analytics, returning the raw JSON body
// (hourly analytics + per-model stats - a large, purely-informational
// dashboard aggregate; see ModelCatalog's doc comment for why this stays
// raw JSON).
func (c *Client) AnalyticsSummary() (json.RawMessage, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/analytics", true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

// AnalyticsExport downloads GET /admin/analytics/export?type=X, returning
// the raw CSV bytes and the server-suggested filename.
func (c *Client) AnalyticsExport(exportType, format string) (filename string, data []byte, err error) {
	params := queryParams("type", exportType, "format", format)
	path := "/admin/analytics/export"
	if len(params) > 0 {
		path += "?" + params.Encode()
	}
	resp, err := c.doRequest(http.MethodGet, path, true)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()
	data, err = io.ReadAll(resp.Body)
	if err != nil {
		return "", nil, serverErrorf("could not read analytics export response: %v", err)
	}
	filename = "analytics-export.json"
	if format == "csv" {
		filename = "analytics-export.csv"
	}
	if m := contentDispositionNameRE.FindStringSubmatch(resp.Header.Get("Content-Disposition")); len(m) == 2 {
		filename = filepath.Base(m[1])
	}
	return filename, data, nil
}

// contentDispositionNameRE extracts the filename from a
// `Content-Disposition: attachment; filename="..."` response header.
var contentDispositionNameRE = regexp.MustCompile(`filename="([^"]+)"`)

// CloudSavings mirrors GET /admin/metrics/savings' response shape.
// CloudSpentUSD and SavedUSD are nullable pointers because the server sends
// JSON null (not 0.0) when requests exist but no token data was ever parsed -
// a non-pointer float64 would silently decode that null as a fabricated $0.00.
type CloudSavings struct {
	LocalRequests int64    `json:"local_requests"`
	CloudRequests int64    `json:"cloud_requests"`
	TotalRequests int64    `json:"total_requests"`
	CloudSpentUSD *float64 `json:"cloud_spent_usd"`
	SavedUSD      *float64 `json:"saved_usd"`
	Since         string   `json:"since"` // process start time, not a counting window; the totals are all time
}

// Savings calls GET /admin/metrics/savings.
func (c *Client) Savings() (*CloudSavings, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/metrics/savings", true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out CloudSavings
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse savings response: %v", err)
	}
	return &out, nil
}

// MetricsSummary mirrors GET /admin/metrics/summary's response shape.
type MetricsSummary struct {
	ActiveRequests int32   `json:"active_requests"`
	NodesOnline    int     `json:"nodes_online"`
	NodesDraining  int     `json:"nodes_draining"`
	TotalNodes     int     `json:"total_nodes"`
	QueueDepth     int     `json:"queue_depth"`
	AvgLatency     float64 `json:"avg_latency"`
	TokensPerMin   int64   `json:"tokens_per_min"`
	ColdStarts     int64   `json:"cold_starts"`
	WarmHitRatio   float64 `json:"warm_hit_ratio"`
}

// MetricsSummary calls GET /admin/metrics/summary - the dashboard's top
// summary strip (nodes online, active requests, latency, tokens/min).
func (c *Client) MetricsSummary() (*MetricsSummary, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/metrics/summary", true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out MetricsSummary
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse metrics summary response: %v", err)
	}
	return &out, nil
}

// WarmupStatus mirrors GET /admin/warmup's response shape.
type WarmupStatus struct {
	Enabled                 bool     `json:"enabled"`
	IntervalMs              int      `json:"interval_ms"`
	KeepAlive               string   `json:"keep_alive"`
	Models                  []string `json:"models"`
	PredictiveEngineEnabled bool     `json:"predictive_engine_enabled"`
}

// GetWarmupStatus calls GET /admin/warmup - global warmup engine status.
func (c *Client) GetWarmupStatus() (*WarmupStatus, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/warmup", true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out WarmupStatus
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse warmup status response: %v", err)
	}
	return &out, nil
}

// SetPredictiveEngine calls PUT /admin/warmup/predictive.
func (c *Client) SetPredictiveEngine(enabled bool) error {
	resp, err := c.doRequestBody(http.MethodPut, "/admin/warmup/predictive", map[string]bool{"enabled": enabled})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// WarmupPing calls POST /admin/warmup/ping - manually triggers a warmup cycle.
func (c *Client) WarmupPing() error {
	resp, err := c.doRequestBody(http.MethodPost, "/admin/warmup/ping", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// SystemInfo calls GET /admin/system-info, returning the raw JSON body -
// control-plane host system info plus per-node GPU summary (see
// ModelCatalog's doc comment for why this stays raw JSON).
func (c *Client) SystemInfo() (json.RawMessage, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/system-info", true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

// ConfigReloadResult mirrors POST /admin/config/reload's response shape.
type ConfigReloadResult struct {
	Reloaded       bool `json:"reloaded"`
	AuthKeys       int  `json:"auth_keys"`
	NodesAdded     int  `json:"nodes_added"`
	NodesRemoved   int  `json:"nodes_removed"`
	CloudProviders int  `json:"cloud_providers"`
}

// ConfigReload calls POST /admin/config/reload - re-syncs live
// router/auth state from SQLite.
func (c *Client) ConfigReload() (*ConfigReloadResult, error) {
	resp, err := c.doRequestBody(http.MethodPost, "/admin/config/reload", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out ConfigReloadResult
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse config reload response: %v", err)
	}
	return &out, nil
}

// Settings calls GET /admin/settings, returning the raw JSON body - the
// full control-plane config.Config struct with secret fields masked as
// "***" (see handleSettings). Stays raw JSON rather than a mirrored
// client-side struct: config.Config is large and changes shape often, and
// the CLI has no independent business logic over its fields (same
// rationale as SystemInfo/ModelCatalog).
func (c *Client) Settings() (json.RawMessage, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/settings", true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

// UpdateSettings calls PUT /admin/settings with a raw JSON body - a
// (typically partial) config.Config payload, merged server-side onto the
// current config (handleUpdateSettings). Passing back a "***" mask value
// for a secret field the caller didn't intend to change preserves the
// real stored secret (server-side mask-preserve behavior).
func (c *Client) UpdateSettings(body json.RawMessage) error {
	resp, err := c.doRequestBody(http.MethodPut, "/admin/settings", body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// PendingUserCount calls GET /admin/v1/users/pending-count.
func (c *Client) PendingUserCount() (int, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/v1/users/pending-count", true)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	var out struct {
		Count int `json:"count"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, serverErrorf("could not parse pending user count response: %v", err)
	}
	return out.Count, nil
}

// PullJobSnapshot mirrors admin.go's pullJobSnapshot - one active/recent
// model pull job.
type PullJobSnapshot struct {
	Node           string    `json:"node"`
	Model          string    `json:"model"`
	Method         string    `json:"method"`
	Status         string    `json:"status"`
	StartedAt      time.Time `json:"started_at"`
	FinishedAt     time.Time `json:"finished_at,omitempty"`
	BytesTotal     int64     `json:"bytes_total,omitempty"`
	BytesCompleted int64     `json:"bytes_completed,omitempty"`
	Error          string    `json:"error,omitempty"`
	VerifyLoad     bool      `json:"verify_load"`
}

// ActivePulls calls GET /admin/pulls - every currently-active pull job
// across the fleet, mirroring the UI's pullProgress.ts tracking.
// "models pull-progress" (a single node+model) filters this same list
// client-side rather than following the separate SSE progress stream, per
// the "one CLI command is exactly one Admin API request" contract.
func (c *Client) ActivePulls() ([]PullJobSnapshot, error) {
	pulls, _, err := c.ActivePullsRaw()
	return pulls, err
}

// ActivePullsRaw is ActivePulls that also returns the response body as
// received, which is what --json prints.
func (c *Client) ActivePullsRaw() ([]PullJobSnapshot, json.RawMessage, error) {
	body, err := c.getRaw("/admin/pulls", "active pulls")
	if err != nil {
		return nil, nil, err
	}
	var out []PullJobSnapshot
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, nil, serverErrorf("could not parse active pulls response: %v", err)
	}
	return out, body, nil
}

// CancelPull calls DELETE /admin/nodes/{name}/pull?model=X - cancels an
// in-flight pull.
func (c *Client) CancelPull(node, model string) (cancelled bool, err error) {
	resp, err := c.doRequestBody(http.MethodDelete, "/admin/nodes/"+urlPathEscape(node)+"/pull?model="+url.QueryEscape(model), nil)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	var out struct {
		OK        bool `json:"ok"`
		Cancelled bool `json:"cancelled"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return false, serverErrorf("could not parse cancel pull response: %v", err)
	}
	return out.Cancelled, nil
}

// RunBenchmark calls POST /admin/benchmark/run - starts a hardware
// benchmark job, returning its job id.
func (c *Client) RunBenchmark(node, model string, n int) (jobID string, err error) {
	resp, err := c.doRequestBody(http.MethodPost, "/admin/benchmark/run", map[string]interface{}{
		"node": node, "model": model, "n": n,
	})
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out struct {
		JobID string `json:"job_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", serverErrorf("could not parse benchmark run response: %v", err)
	}
	return out.JobID, nil
}

// CancelBenchmark calls DELETE /admin/benchmark/{id}.
func (c *Client) CancelBenchmark(jobID string) (cancelled bool, err error) {
	resp, err := c.doRequestBody(http.MethodDelete, "/admin/benchmark/"+urlPathEscape(jobID), nil)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	var out struct {
		Cancelled bool `json:"cancelled"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return false, serverErrorf("could not parse cancel benchmark response: %v", err)
	}
	return out.Cancelled, nil
}

// BenchmarkProgress calls GET /admin/benchmark/{id}/progress - a
// point-in-time snapshot from the SSE progress stream's underlying data,
// not a live follow (see ActivePulls' doc comment for the same one-request
// rationale). The endpoint itself is SSE-only, so this reads the first
// event off the stream and returns its raw JSON payload.
func (c *Client) BenchmarkProgress(jobID string) (json.RawMessage, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/benchmark/"+urlPathEscape(jobID)+"/progress", true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if data, ok := strings.CutPrefix(line, "data: "); ok {
			return json.RawMessage(data), nil
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, serverErrorf("could not read benchmark progress stream: %v", err)
	}
	return nil, serverErrorf("benchmark progress stream closed with no data")
}

// BenchmarkRuns calls GET /admin/benchmark/runs, returning the raw JSON
// {"runs":[...]} body - store.BenchmarkRun has many percentile/TPOT fields,
// kept as raw JSON rather than mirrored (see ModelCatalog's doc comment).
func (c *Client) BenchmarkRuns() (json.RawMessage, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/benchmark/runs", true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

// MarborAgentInfo mirrors handleGetMarborAgent's response shape - never
// carries the token (only enable/regenerate return that, once).
type MarborAgentInfo struct {
	Node    string `json:"node"`
	Enabled bool   `json:"enabled"`
	Port    int    `json:"port"`
	Scope   string `json:"scope,omitempty"`
	Scheme  string `json:"scheme,omitempty"`
}

// GetMarborAgent calls GET /admin/nodes/{name}/agent.
func (c *Client) GetMarborAgent(node string) (*MarborAgentInfo, error) {
	resp, err := c.doRequest(http.MethodGet, "/admin/nodes/"+urlPathEscape(node)+"/agent", true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out MarborAgentInfo
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse marbor agent response: %v", err)
	}
	return &out, nil
}

// MarborAgentEnableResult mirrors handleEnableMarborAgent/
// handleRegenerateMarborAgentToken's response shape - the ONLY response
// that ever carries the plaintext enrollment install command - never
// persisted or echoed back by GetMarborAgent. The response also carries the
// permanent agent token; it is deliberately not decoded so the CLI can never
// print it (operators use the install command's enrollment code).
type MarborAgentEnableResult struct {
	Node                  string `json:"node"`
	Enabled               bool   `json:"enabled"`
	Port                  int    `json:"port"`
	Scheme                string `json:"scheme"`
	InstallCommand        string `json:"install_command"`
	InstallCommandWindows string `json:"install_command_windows"`
}

// EnableMarborAgent calls POST /admin/nodes/{name}/agent - enables or
// reconfigures the marbor agent for a node. scheme empty means "keep the
// host's existing scheme, or http on first enable" (see handler doc).
func (c *Client) EnableMarborAgent(node string, port int, scheme string) (*MarborAgentEnableResult, error) {
	body := map[string]interface{}{"port": port}
	if scheme != "" {
		body["scheme"] = scheme
	}
	resp, err := c.doRequestBody(http.MethodPost, "/admin/nodes/"+urlPathEscape(node)+"/agent", body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out MarborAgentEnableResult
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse enable marbor agent response: %v", err)
	}
	return &out, nil
}

// DisableMarborAgent calls DELETE /admin/nodes/{name}/agent.
func (c *Client) DisableMarborAgent(node string) error {
	resp, err := c.doRequestBody(http.MethodDelete, "/admin/nodes/"+urlPathEscape(node)+"/agent", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// RegenerateMarborAgentToken calls POST /admin/nodes/{name}/agent/regenerate.
func (c *Client) RegenerateMarborAgentToken(node string) (*MarborAgentEnableResult, error) {
	resp, err := c.doRequestBody(http.MethodPost, "/admin/nodes/"+urlPathEscape(node)+"/agent/regenerate", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out MarborAgentEnableResult
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, serverErrorf("could not parse regenerate marbor agent token response: %v", err)
	}
	// handleRegenerateMarborAgentToken's response body has no "enabled" key
	// (unlike handleEnableMarborAgent's), so out.Enabled would otherwise
	// decode to Go's zero-value false here - not a real "now disabled"
	// signal (the endpoint 404s before this point unless the agent is
	// already enabled), just an absent field. Set explicitly rather than
	// let a --json caller read a fabricated false (code review finding).
	out.Enabled = true
	return &out, nil
}

// ClearNodeControl calls DELETE /admin/nodes/{name}/control - clears the
// accepted control driver config.
func (c *Client) ClearNodeControl(node string) error {
	resp, err := c.doRequestBody(http.MethodDelete, "/admin/nodes/"+urlPathEscape(node)+"/control", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// ChangePassword calls POST /change-password (session-role-agnostic, same
// route choice as Logout's doc comment explains). currentPassword may be
// empty only on a forced first-login change (MustChangePassword=true) - the
// server itself enforces that, not this client. The endpoint invalidates
// every existing session for the user and issues a fresh one, so this
// updates c.Token in place from the response's Set-Cookie, mirroring Login.
func (c *Client) ChangePassword(currentPassword, newPassword string) error {
	payload, err := json.Marshal(struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}{currentPassword, newPassword})
	if err != nil {
		return userErrorf("building request body: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, c.BaseURL+"/change-password", bytes.NewReader(payload))
	if err != nil {
		return userErrorf("building request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.Token)
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return serverErrorf("could not reach %s: %v", c.BaseURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return userErrorf("%s", readErrorMessage(resp.Body))
	}
	for _, cookie := range resp.Cookies() {
		if cookie.Name == "marbor_session" {
			c.Token = cookie.Value
			break
		}
	}
	return nil
}

// SkipPasswordChange calls POST /skip-password-change - dismisses the
// forced-password-change prompt for this session only, up to
// maxSkipPasswordChanges times server-side. Also rotates the session token.
func (c *Client) SkipPasswordChange() error {
	req, err := http.NewRequest(http.MethodPost, c.BaseURL+"/skip-password-change", nil)
	if err != nil {
		return userErrorf("building request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return serverErrorf("could not reach %s: %v", c.BaseURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return userErrorf("%s", readErrorMessage(resp.Body))
	}
	for _, cookie := range resp.Cookies() {
		if cookie.Name == "marbor_session" {
			c.Token = cookie.Value
			break
		}
	}
	return nil
}

// savedSessionHint returns a suffix clarifying that a 401/403 came from a
// saved-session token specifically (as opposed to an explicit --token the
// operator just typed), which is the case where "run it again" is the right
// next step. Empty for every other token source.
func (c *Client) savedSessionHint() string {
	if c.usingSavedSession {
		return " - run marbor login again"
	}
	return ""
}

// maxConflictMsgBytes caps the text of a 409 message printed to the operator.
const maxConflictMsgBytes = 400

// conflictMessage strips control characters from a 409 message and cuts it to
// maxConflictMsgBytes (on a rune boundary), saying so when it was cut.
func conflictMessage(msg string) string {
	msg = stripControl(msg)
	if len(msg) <= maxConflictMsgBytes {
		return msg
	}
	cut := maxConflictMsgBytes
	for cut > 0 && !utf8.RuneStart(msg[cut]) {
		cut--
	}
	return msg[:cut] + "... (message cut)"
}

// readErrorMessage best-effort extracts the "error" field the Admin API's
// JSON error responses use ({"error":"..."}), falling back to raw body text.
func readErrorMessage(r io.Reader) string {
	body, err := io.ReadAll(r)
	if err != nil {
		return "(could not read response body)"
	}
	var parsed struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &parsed) == nil && parsed.Error != "" {
		return parsed.Error
	}
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return "(empty response body)"
	}
	return trimmed
}

// ModelAlias mirrors one row of GET /admin/model-aliases.
type ModelAlias struct {
	Alias            string `json:"alias"`
	Target           string `json:"target"`
	TargetAvailable  bool   `json:"target_available"`
	TargetStatus     string `json:"target_status,omitempty"`
	ShadowsModel     bool   `json:"shadows_model"`
	InventoryChecked bool   `json:"inventory_checked"`
}

// ListModelAliasesRaw calls GET /admin/model-aliases. It also returns the response body
// as received, which is what --json prints.
func (c *Client) ListModelAliasesRaw() ([]ModelAlias, json.RawMessage, error) {
	body, err := c.getRaw("/admin/model-aliases", "model aliases")
	if err != nil {
		return nil, nil, err
	}
	var out []ModelAlias
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, nil, serverErrorf("could not decode model aliases response: %v", err)
	}
	return out, body, nil
}

// SetModelAlias calls PUT /admin/model-aliases with {alias, target}. A 400
// (invalid or chained alias) is reported as a user error with the server's
// own message.
func (c *Client) SetModelAlias(alias, target string) (ModelAlias, error) {
	if c.Token == "" {
		return ModelAlias{}, userErrorf("authentication required: run 'marbor login', or pass --username/--password (or set MARBOR_USERNAME+MARBOR_PASSWORD)")
	}
	payload, err := json.Marshal(map[string]string{"alias": alias, "target": target})
	if err != nil {
		return ModelAlias{}, userErrorf("building request body: %v", err)
	}
	req, err := http.NewRequest(http.MethodPut, c.BaseURL+"/admin/model-aliases", bytes.NewReader(payload))
	if err != nil {
		return ModelAlias{}, userErrorf("building request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.Token)
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return ModelAlias{}, serverErrorf("could not reach %s: %v", c.BaseURL, err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return ModelAlias{}, authErrorf("%s%s", readErrorMessage(resp.Body), c.savedSessionHint())
	case resp.StatusCode >= 500:
		return ModelAlias{}, serverErrorf("unexpected response (%d): %s", resp.StatusCode, readErrorMessage(resp.Body))
	case resp.StatusCode >= 400:
		return ModelAlias{}, userErrorf("%s", readErrorMessage(resp.Body))
	}
	var out ModelAlias
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return ModelAlias{}, serverErrorf("could not decode model alias response: %v", err)
	}
	return out, nil
}

// DeleteModelAlias calls DELETE /admin/model-aliases?alias=X.
func (c *Client) DeleteModelAlias(alias string) error {
	resp, err := c.doRequestBody(http.MethodDelete, "/admin/model-aliases?alias="+url.QueryEscape(alias), nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}
