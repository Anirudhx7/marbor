package cli

import (
	"bytes"
	"encoding/json"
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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	return code, stdout.String(), stderr.String()
}

// sameJSON reports whether a and b decode to equal values, ignoring key order
// and whitespace.
func sameJSON(t *testing.T, a, b string) bool {
	t.Helper()
	var av, bv interface{}
	if err := json.Unmarshal([]byte(a), &av); err != nil {
		t.Fatalf("not JSON: %v (%q)", err, a)
	}
	if err := json.Unmarshal([]byte(b), &bv); err != nil {
		t.Fatalf("not JSON: %v (%q)", err, b)
	}
	am, _ := json.Marshal(av)
	bm, _ := json.Marshal(bv)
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
	cases := [][]string{{"models"}, {"models", "list", "node1"}, {"predictive", "decisions"}}
	for _, args := range cases {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			code, out, errOut := passthroughRun(t, 200, `null`, true, args...)
			if code == ExitOK {
				t.Errorf("expected non-zero exit for null body with --json")
			}
			if out != "" {
				t.Errorf("expected empty stdout, got %q", out)
			}
			if errOut == "" {
				t.Errorf("expected an error message on stderr")
			}
			code, _, errOut = passthroughRun(t, 200, `null`, false, args...)
			if code != ExitOK {
				t.Errorf("human path must be unchanged for null body, got exit %d (stderr: %s)", code, errOut)
			}
		})
	}
}

func TestRun_JSONPassthrough_NullStatsRejected(t *testing.T) {
	code, out, _ := passthroughRun(t, 200, `null`, true, "prefix-locality", "stats")
	if code == ExitOK || out != "" {
		t.Errorf("expected non-zero exit and empty stdout, got %d %q", code, out)
	}
	code, _, _ = passthroughRun(t, 200, `null`, false, "prefix-locality", "stats")
	if code == ExitOK {
		t.Errorf("stats without counters was already an error on the human path")
	}
}

func TestRun_JSONPassthrough_ErrorPathsUnchanged(t *testing.T) {
	for _, tc := range passthroughCases {
		for _, status := range []int{401, 500} {
			t.Run(tc.name, func(t *testing.T) {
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
		{"models", "NAME", passthroughCases[0].body, []string{"models"}},
		{"models fleet", "NAME", passthroughCases[1].body, []string{"models", "fleet"}},
		{"models list", "SIZE", passthroughCases[2].body, []string{"models", "list", "node1"}},
		{"cloud", "PROVIDER", passthroughCases[3].body, []string{"cloud", "providers", "list"}},
		{"aliases", "m1", `[{"alias":"m1","target":"t"}]`, []string{"models", "alias", "list"}},
		{"pulls", "NODE", passthroughCases[5].body, []string{"pulls"}},
		{"decisions", "PREDICTED", passthroughCases[6].body, []string{"predictive", "decisions"}},
		{"stats", "hits=3 misses=1 hit_rate=75.0%", passthroughCases[7].body, []string{"prefix-locality", "stats"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, out, errOut := passthroughRun(t, 200, tc.body, false, tc.args...)
			if code != ExitOK {
				t.Fatalf("exit %d (stderr: %s)", code, errOut)
			}
			if !strings.Contains(out, tc.want) {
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
