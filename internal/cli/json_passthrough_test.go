package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// passthroughRun serves body with the given status for every request, saves a
// session pointing at it and runs the command, adding --json when asJSON is
// set.
func passthroughRun(t *testing.T, status int, body string, asJSON bool, args ...string) (int, string, string) {
	t.Helper()
	code, out, errOut, _ := passthroughRunReq(t, status, body, asJSON, args...)
	return code, out, errOut
}

// recordedReq is the last request the fake server saw.
type recordedReq struct {
	method, path string
}

// passthroughRunReq is passthroughRun that also returns the request the
// server received (escaped path, so an encoded node name is visible).
func passthroughRunReq(t *testing.T, status int, body string, asJSON bool, args ...string) (int, string, string, recordedReq) {
	t.Helper()
	var got recordedReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = recordedReq{method: r.Method, path: r.URL.EscapedPath()}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	withTempConfigDir(t)
	mustSaveSession(t, srv.URL, "tok")
	full := append(append([]string{}, args...), "--server", srv.URL)
	if asJSON {
		full = append(full, "--json")
	}
	var stdout, stderr bytes.Buffer
	code := Run(full, &stdout, &stderr)
	return code, stdout.String(), stderr.String(), got
}

// sameJSON reports whether a and b decode to equal values, ignoring key order
// and whitespace.
func sameJSON(t *testing.T, a, b string) bool {
	t.Helper()
	decode := func(in string) interface{} {
		dec := json.NewDecoder(strings.NewReader(in))
		dec.UseNumber()
		var v interface{}
		if err := dec.Decode(&v); err != nil {
			t.Fatalf("not JSON: %v (%q)", err, in)
		}
		var extra interface{}
		if err := dec.Decode(&extra); err != io.EOF {
			t.Fatalf("trailing data after the first JSON value (%v): %q", err, in)
		}
		return v
	}
	am, err := json.Marshal(decode(a))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	bm, err := json.Marshal(decode(b))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(am) == string(bm)
}

type passthroughCase struct {
	name string
	args []string
	body string
}

var passthroughCases = []passthroughCase{
	{"models", []string{"models"},
		`{"models":[{"name":"m1","warm_count":1,"future_field":{"a":1},"family":null}],"total_models":1,"total_nodes":2,"healthy_nodes":2,"extra_envelope":"x"}`},
	{"models fleet", []string{"models", "fleet"},
		`{"models":[{"name":"m1","future_field":[1,2],"digest_mismatch":null}],"total_models":1,"total_nodes":2,"healthy_nodes":2,"extra_envelope":"x"}`},
	{"models list", []string{"models", "list", "node1"},
		`{"models":[{"name":"m1","size_bytes":5,"future_field":"y","family":null}],"extra_envelope":true}`},
	{"cloud providers", []string{"cloud", "providers", "list"},
		`[{"name":"c1","provider":"openai","future_field":{"k":"v"},"default_model":null}]`},
	{"model aliases", []string{"models", "alias", "list"},
		`[{"alias":"a","target":"t","future_field":3,"note":null}]`},
	{"pulls", []string{"pulls"},
		`[{"node":"n","model":"m","future_field":"z","status":null}]`},
	{"predictive decisions", []string{"predictive", "decisions"},
		`{"decisions":[{"predicted_model":"m","future_field":9,"node":null}],"extra_envelope":1}`},
	{"prefix-locality stats", []string{"prefix-locality", "stats"},
		`{"enabled":true,"hits":3,"misses":1,"hit_rate":0.75,"future_field":"q","note":null}`},
}

func TestRun_JSONPassthrough_ServerBodyPrintedAsSent(t *testing.T) {
	for _, tc := range passthroughCases {
		t.Run(tc.name, func(t *testing.T) {
			code, out, errOut := passthroughRun(t, 200, tc.body, true, tc.args...)
			if code != ExitOK {
				t.Fatalf("exit %d (stderr: %s)", code, errOut)
			}
			if !sameJSON(t, out, tc.body) {
				t.Errorf("output differs from server body\n got: %s\nwant: %s", out, tc.body)
			}
		})
	}
}

func TestRun_JSONPassthrough_EmptyListsPrintEmptyArray(t *testing.T) {
	lists := [][]string{{"cloud", "providers", "list"}, {"models", "alias", "list"}, {"pulls"}}
	for _, args := range lists {
		for _, body := range []string{`[]`, `null`} {
			t.Run(strings.Join(args, " ")+" "+body, func(t *testing.T) {
				code, out, errOut := passthroughRun(t, 200, body, true, args...)
				if code != ExitOK {
					t.Fatalf("exit %d (stderr: %s)", code, errOut)
				}
				if strings.TrimSpace(out) != "[]" {
					t.Errorf("expected [], got %q", out)
				}
			})
		}
	}
}

func TestRun_JSONPassthrough_NullEnvelopeRejectedOnlyForJSON(t *testing.T) {
	cases := [][]string{{"models"}, {"models", "fleet"}, {"models", "fleet", "--drifted-only"}, {"models", "list", "node1"}, {"predictive", "decisions"}}
	for _, args := range cases {
		for _, body := range []string{`null`, "null\n"} {
			t.Run(fmt.Sprintf("%s %q", strings.Join(args, " "), body), func(t *testing.T) {
				code, out, errOut := passthroughRun(t, 200, body, true, args...)
				if code == ExitOK {
					t.Errorf("expected non-zero exit for null body with --json")
				}
				if out != "" {
					t.Errorf("expected empty stdout, got %q", out)
				}
				if !strings.HasPrefix(errOut, "error: ") {
					t.Errorf("expected a prefixed error message on stderr, got %q", errOut)
				}
			})
		}
	}
}

func TestRun_JSONPassthrough_NullEnvelopeHumanPathUnchanged(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"models"}, "NAME"},
		{[]string{"models", "fleet"}, "NAME"},
		{[]string{"models", "list", "node1"}, "SIZE"},
		{[]string{"predictive", "decisions"}, "PREDICTED"},
	}
	for _, tc := range cases {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			code, out, errOut := passthroughRun(t, 200, `null`, false, tc.args...)
			if code != ExitOK {
				t.Fatalf("human path must be unchanged for null body, got exit %d (stderr: %s)", code, errOut)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("expected header %q in %q", tc.want, out)
			}
			if n := len(strings.Split(strings.TrimSpace(out), "\n")); n > 1 {
				t.Errorf("expected a header-only table, got %d lines: %q", n, out)
			}
		})
	}
}

func TestRun_JSONPassthrough_MalformedAndWrongShapeRejected(t *testing.T) {
	envelopes := [][]string{{"models"}, {"models", "fleet"}, {"models", "fleet", "--drifted-only"}, {"models", "list", "node1"}, {"predictive", "decisions"}, {"prefix-locality", "stats"}}
	lists := [][]string{{"cloud", "providers", "list"}, {"models", "alias", "list"}, {"pulls"}}
	check := func(t *testing.T, body string, args []string) {
		code, out, errOut := passthroughRun(t, 200, body, true, args...)
		if code == ExitOK {
			t.Errorf("expected non-zero exit for body %q", body)
		}
		if out != "" {
			t.Errorf("expected empty stdout, got %q", out)
		}
		if errOut == "" {
			t.Errorf("expected an error message on stderr")
		}
	}
	for _, args := range envelopes {
		for _, body := range []string{`{"models":[`, `[]`} {
			t.Run(fmt.Sprintf("%s %q", strings.Join(args, " "), body), func(t *testing.T) { check(t, body, args) })
		}
	}
	for _, args := range lists {
		for _, body := range []string{`[{"name":`, `{}`} {
			t.Run(fmt.Sprintf("%s %q", strings.Join(args, " "), body), func(t *testing.T) { check(t, body, args) })
		}
	}
}

func TestRun_JSONPassthrough_RequestPathsAndMethods(t *testing.T) {
	cases := []struct {
		args []string
		body string
		path string
	}{
		{[]string{"models"}, `{"models":[]}`, "/admin/v1/models"},
		{[]string{"models", "fleet"}, `{"models":[]}`, "/admin/v1/models"},
		{[]string{"models", "fleet", "--drifted-only"}, `{"models":[]}`, "/admin/v1/models"},
		{[]string{"models", "list", "node1"}, `{"models":[]}`, "/admin/nodes/node1/models"},
		{[]string{"models", "list", "gpu box/1"}, `{"models":[]}`, "/admin/nodes/gpu%20box%2F1/models"},
		{[]string{"cloud", "providers", "list"}, `[]`, "/admin/cloud/providers"},
		{[]string{"models", "alias", "list"}, `[]`, "/admin/model-aliases"},
		{[]string{"pulls"}, `[]`, "/admin/pulls"},
		{[]string{"predictive", "decisions"}, `{"decisions":[]}`, "/admin/predictive/decisions"},
		{[]string{"prefix-locality", "stats"}, `{"enabled":true,"hits":1,"misses":1}`, "/admin/prefix-locality/stats"},
	}
	for _, tc := range cases {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			code, _, errOut, req := passthroughRunReq(t, 200, tc.body, true, tc.args...)
			if code != ExitOK {
				t.Fatalf("exit %d (stderr: %s)", code, errOut)
			}
			if req.method != http.MethodGet || req.path != tc.path {
				t.Errorf("request = %s %s, want GET %s", req.method, req.path, tc.path)
			}
		})
	}
}

func TestRun_JSONPassthrough_NullListFieldsStayAsSent(t *testing.T) {
	cases := []struct {
		name string
		args []string
		body string
	}{
		{"decisions null", []string{"predictive", "decisions"}, `{"decisions":null}`},
		{"models null", []string{"models", "list", "node1"}, `{"models":null}`},
		{"fleet models null", []string{"models", "fleet"}, `{"models":null,"total_models":0}`},
		{"stats zero hit rate", []string{"prefix-locality", "stats"}, `{"enabled":true,"hits":0,"misses":0,"hit_rate":0}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, out, errOut := passthroughRun(t, 200, tc.body, true, tc.args...)
			if code != ExitOK {
				t.Fatalf("exit %d (stderr: %s)", code, errOut)
			}
			if !sameJSON(t, out, tc.body) {
				t.Errorf("output differs from server body\n got: %s\nwant: %s", out, tc.body)
			}
		})
	}
}

func TestRun_JSONPassthrough_NullStatsRejected(t *testing.T) {
	for _, body := range []string{`null`, "null\n"} {
		code, out, errOut := passthroughRun(t, 200, body, true, "prefix-locality", "stats")
		if code == ExitOK || out != "" || !strings.HasPrefix(errOut, "error: ") {
			t.Errorf("expected non-zero exit, empty stdout and a prefixed stderr message, got %d %q %q", code, out, errOut)
		}
	}
	code, _, _ := passthroughRun(t, 200, `null`, false, "prefix-locality", "stats")
	if code == ExitOK {
		t.Errorf("stats without counters was already an error on the human path")
	}
}

func TestRun_JSONPassthrough_ErrorPathsUnchanged(t *testing.T) {
	for _, tc := range passthroughCases {
		for _, status := range []int{401, 500} {
			t.Run(fmt.Sprintf("%s %d", tc.name, status), func(t *testing.T) {
				code, out, _ := passthroughRun(t, status, `{"error":"nope"}`, true, tc.args...)
				if code == ExitOK {
					t.Errorf("expected non-zero exit for status %d", status)
				}
				if out != "" {
					t.Errorf("expected empty stdout, got %q", out)
				}
			})
		}
	}
}

func TestRun_JSONPassthrough_HumanTablesUnchanged(t *testing.T) {
	cases := []struct {
		name, want, body string
		args             []string
	}{
		{"models", "m1", passthroughCases[0].body, []string{"models"}},
		{"models fleet", "m1", passthroughCases[1].body, []string{"models", "fleet"}},
		{"models list", "m1", passthroughCases[2].body, []string{"models", "list", "node1"}},
		{"cloud", "c1", passthroughCases[3].body, []string{"cloud", "providers", "list"}},
		{"aliases", "m1", `[{"alias":"m1","target":"t"}]`, []string{"models", "alias", "list"}},
		{"pulls", "n m", passthroughCases[5].body, []string{"pulls"}},
		{"decisions", "m false false", passthroughCases[6].body, []string{"predictive", "decisions"}},
		{"stats", "hits=3 misses=1 hit_rate=75.0%", passthroughCases[7].body, []string{"prefix-locality", "stats"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, out, errOut := passthroughRun(t, 200, tc.body, false, tc.args...)
			if code != ExitOK {
				t.Fatalf("exit %d (stderr: %s)", code, errOut)
			}
			if !strings.Contains(strings.Join(strings.Fields(out), " "), tc.want) {
				t.Errorf("expected %q in %q", tc.want, out)
			}
		})
	}
}

func TestRun_JSONPassthrough_StatsOmittedHitRateStaysOmitted(t *testing.T) {
	body := `{"enabled":true,"hits":3,"misses":1}`
	code, out, errOut := passthroughRun(t, 200, body, true, "prefix-locality", "stats")
	if code != ExitOK {
		t.Fatalf("exit %d (stderr: %s)", code, errOut)
	}
	if !sameJSON(t, out, body) || strings.Contains(out, "hit_rate") {
		t.Errorf("json must print the body as sent, got %s", out)
	}
	_, human, _ := passthroughRun(t, 200, body, false, "prefix-locality", "stats")
	if !strings.Contains(human, "hit_rate=75.0%") {
		t.Errorf("human line must still derive the rate, got %q", human)
	}
}

const driftedBody = `{"models":[
 {"name":"a","digest_mismatch":true,"future_a":1},
 {"name":"b","future_b":2},
 {"name":"c","digest_mismatch":false},
 {"name":"d","digest_mismatch":true,"future_d":{"x":null}}
],"total_models":4,"total_nodes":3,"healthy_nodes":2,"extra_envelope":"keep"}`

func driftedOut(t *testing.T, body string) map[string]json.RawMessage {
	t.Helper()
	code, out, errOut := passthroughRun(t, 200, body, true, "models", "fleet", "--drifted-only")
	if code != ExitOK {
		t.Fatalf("exit %d (stderr: %s)", code, errOut)
	}
	var env map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("not JSON: %v (%q)", err, out)
	}
	return env
}

func TestRun_ModelsFleetDriftedOnly_FiltersRawEnvelope(t *testing.T) {
	env := driftedOut(t, driftedBody)
	want := `[{"name":"a","digest_mismatch":true,"future_a":1},{"name":"d","digest_mismatch":true,"future_d":{"x":null}}]`
	if !sameJSON(t, string(env["models"]), want) {
		t.Errorf("models = %s, want %s", env["models"], want)
	}
	if string(env["total_models"]) != "2" {
		t.Errorf("total_models = %s, want 2", env["total_models"])
	}
	if string(env["total_nodes"]) != "3" || string(env["healthy_nodes"]) != "2" || string(env["extra_envelope"]) != `"keep"` {
		t.Errorf("other envelope fields changed: %v", env)
	}
}

func TestRun_ModelsFleetDriftedOnly_AllDrifted(t *testing.T) {
	body := `{"models":[{"name":"a","digest_mismatch":true},{"name":"b","digest_mismatch":true}],"total_models":2}`
	env := driftedOut(t, body)
	if !sameJSON(t, string(env["models"]), `[{"name":"a","digest_mismatch":true},{"name":"b","digest_mismatch":true}]`) || string(env["total_models"]) != "2" {
		t.Errorf("unexpected envelope %v", env)
	}
}

func TestRun_ModelsFleetDriftedOnly_NoneDriftedOrMissingList(t *testing.T) {
	cases := map[string]string{
		"none drifted":      `{"models":[{"name":"a"},{"name":"b","digest_mismatch":false}],"total_models":2,"healthy_nodes":1}`,
		"models absent":     `{"total_models":5,"healthy_nodes":1}`,
		"models null":       `{"models":null,"total_models":5,"healthy_nodes":1}`,
		"missing flag only": `{"models":[{"name":"a"}],"total_models":1,"healthy_nodes":1}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			env := driftedOut(t, body)
			if string(env["models"]) != "[]" {
				t.Errorf("models = %s, want []", env["models"])
			}
			if string(env["total_models"]) != "0" {
				t.Errorf("total_models = %s, want 0", env["total_models"])
			}
			if string(env["healthy_nodes"]) != "1" {
				t.Errorf("healthy_nodes changed: %s", env["healthy_nodes"])
			}
		})
	}
}

func TestRun_ModelsFleetDriftedOnly_NullBodyRejected(t *testing.T) {
	code, out, _ := passthroughRun(t, 200, `null`, true, "models", "fleet", "--drifted-only")
	if code == ExitOK || out != "" {
		t.Errorf("expected non-zero exit and empty stdout, got %d %q", code, out)
	}
}

func TestRun_ModelsFleetDriftedOnly_DoesNotEscapeHTML(t *testing.T) {
	entry := `{"name":"a&b<c>","digest_mismatch":true}`
	body := `{"models":[` + entry + `,{"name":"ok"}],"total_models":2}`
	code, out, errOut := passthroughRun(t, 200, body, true, "models", "fleet", "--drifted-only")
	if code != ExitOK {
		t.Fatalf("exit %d (stderr: %s)", code, errOut)
	}
	if !sameJSON(t, out, `{"models":[`+entry+`],"total_models":1}`) || !strings.Contains(out, `"name": "a&b<c>"`) {
		t.Errorf("entry was altered: %q", out)
	}
}

func TestRun_ModelsFleetDriftedOnly_AddsTotalModelsWhenAbsent(t *testing.T) {
	env := driftedOut(t, `{"models":[{"name":"a","digest_mismatch":true},{"name":"b"}],"healthy_nodes":1}`)
	if string(env["total_models"]) != "1" {
		t.Errorf("total_models = %s, want 1", env["total_models"])
	}
}

func TestRun_ModelsFleetDriftedOnly_RejectsBadShapes(t *testing.T) {
	cases := map[string]string{
		"digest_mismatch string": `{"models":[{"name":"a","digest_mismatch":"yes"}]}`,
		"models not an array":    `{"models":{"name":"a"}}`,
		"models is a string":     `{"models":"x"}`,
		"models key wrong case":  `{"Models":[{"name":"a","digest_mismatch":true}]}`,
		"total key wrong case":   `{"models":[],"Total_Models":3}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			code, out, errOut := passthroughRun(t, 200, body, true, "models", "fleet", "--drifted-only")
			if code != ExitServerError {
				t.Errorf("exit = %d, want %d (stderr: %s)", code, ExitServerError, errOut)
			}
			if out != "" {
				t.Errorf("expected empty stdout, got %q", out)
			}
		})
	}
}

func TestRun_ModelsFleetDriftedOnly_HumanTableListsOnlyDrifted(t *testing.T) {
	body := `{"models":[{"name":"drift-a","digest_mismatch":true},{"name":"clean-b"}],"total_models":2}`
	code, out, errOut := passthroughRun(t, 200, body, false, "models", "fleet", "--drifted-only")
	if code != ExitOK {
		t.Fatalf("exit %d (stderr: %s)", code, errOut)
	}
	if !strings.Contains(out, "drift-a") || strings.Contains(out, "clean-b") {
		t.Errorf("expected only the drifted row, got %q", out)
	}
}

func TestRun_JSONPassthrough_OversizedBodyRejected(t *testing.T) {
	old := adminBodyLimit
	adminBodyLimit = 64
	t.Cleanup(func() { adminBodyLimit = old })
	pad := strings.Repeat("x", 100)
	code, out, errOut := passthroughRun(t, 200, `[{"name":"`+pad+`"}]`, true, "pulls")
	if code != ExitServerError || out != "" || !strings.Contains(errOut, "limit") {
		t.Errorf("expected server error, empty stdout and a limit message, got %d %q %q", code, out, errOut)
	}
	code, _, errOut = passthroughRun(t, 200, `[]`, true, "pulls")
	if code != ExitOK {
		t.Errorf("a body under the cap must pass, got %d (%s)", code, errOut)
	}
}

func TestRun_ModelsFleetDriftedOnly_CaseVariantKeyMessage(t *testing.T) {
	code, out, errOut := passthroughRun(t, 200, `{"Models":[]}`, true, "models", "fleet", "--drifted-only")
	want := `key "Models" differs only in case from "models"`
	if code != ExitServerError || out != "" || !strings.Contains(errOut, want) {
		t.Errorf("got %d %q %q, want a message containing %s", code, out, errOut, want)
	}
}

func TestRun_JSONPassthrough_BodyAtLimitPassesOnePastFails(t *testing.T) {
	old := adminBodyLimit
	adminBodyLimit = 64
	t.Cleanup(func() { adminBodyLimit = old })
	atLimit := "[]" + strings.Repeat(" ", 62)
	code, out, errOut := passthroughRun(t, 200, atLimit, true, "pulls")
	if code != ExitOK || strings.TrimSpace(out) != "[]" {
		t.Errorf("a body of exactly the limit must pass, got %d %q (%s)", code, out, errOut)
	}
	code, out, errOut = passthroughRun(t, 200, atLimit+" ", true, "pulls")
	if code != ExitServerError || out != "" || !strings.Contains(errOut, "limit") {
		t.Errorf("a body one byte over must fail, got %d %q %q", code, out, errOut)
	}
}

func TestRun_JSONPassthrough_EmptyObjectEnvelopePassesThrough(t *testing.T) {
	for _, args := range [][]string{{"models"}, {"models", "list", "node1"}, {"predictive", "decisions"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			code, out, errOut := passthroughRun(t, 200, `{}`, true, args...)
			if code != ExitOK || !sameJSON(t, out, `{}`) {
				t.Errorf("expected {} passed through, got %d %q (%s)", code, out, errOut)
			}
		})
	}
}

func TestRun_ModelsFleetDriftedOnly_BadEntriesAndNullFlag(t *testing.T) {
	for _, body := range []string{`{"models":[null,1]}`, `{"models":[1]}`, `{"models":["x"]}`} {
		code, out, errOut := passthroughRun(t, 200, body, true, "models", "fleet", "--drifted-only")
		if code != ExitServerError || out != "" || !strings.HasPrefix(errOut, "error: ") {
			t.Errorf("body %s: expected server error, got %d %q %q", body, code, out, errOut)
		}
	}
	env := driftedOut(t, `{"models":[{"name":"a","digest_mismatch":null}]}`)
	if string(env["models"]) != "[]" || string(env["total_models"]) != "0" {
		t.Errorf("a null digest_mismatch is not drifted, got %v", env)
	}
}

func TestRun_ModelsFleetDriftedOnly_LineSeparatorsStayLiteral(t *testing.T) {
	name := "a" + string(rune(0x2028)) + "b" + string(rune(0x2029)) + "c"
	entry := `{"name":"` + name + `","digest_mismatch":true}`
	code, out, errOut := passthroughRun(t, 200, `{"models":[`+entry+`]}`, true, "models", "fleet", "--drifted-only")
	if code != ExitOK {
		t.Fatalf("exit %d (stderr: %s)", code, errOut)
	}
	if !strings.Contains(out, name) || strings.Contains(out, `\u2028`) || strings.Contains(out, `\u2029`) {
		t.Errorf("U+2028/U+2029 must come out literally, got %q", out)
	}
}
