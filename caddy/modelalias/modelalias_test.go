package modelalias

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

func newMiddleware() *Middleware {
	return &Middleware{Alias: "club3090", Target: "real", EffortMap: map[string]string{"high": "xhigh"}}
}

func field(t *testing.T, body []byte, path ...string) string {
	t.Helper()
	var cur any
	if err := json.Unmarshal(body, &cur); err != nil {
		t.Fatal(err)
	}
	for _, p := range path {
		cur = cur.(map[string]any)[p]
	}
	s, _ := cur.(string)
	return s
}

func TestEffortRemappedInEveryDialect(t *testing.T) {
	cases := []struct {
		name, body string
		path       []string
	}{
		{"chat", `{"model":"x","reasoning_effort":"high"}`, []string{"reasoning_effort"}},
		{"responses", `{"model":"x","reasoning":{"effort":"high","summary":"auto"}}`, []string{"reasoning", "effort"}},
		{"anthropic", `{"model":"x","output_config":{"effort":"high"}}`, []string{"output_config", "effort"}},
		{"kwargs", `{"model":"x","chat_template_kwargs":{"reasoning_effort":"high"}}`, []string{"chat_template_kwargs", "reasoning_effort"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, changed := newMiddleware().swap([]byte(c.body), false)
			if !changed {
				t.Fatal("not changed")
			}
			if got := field(t, out, c.path...); got != "xhigh" {
				t.Fatalf("effort = %q", got)
			}
			if got := field(t, out, "model"); got != "x" {
				t.Fatalf("model = %q", got)
			}
		})
	}
}

func TestSiblingFieldsSurvive(t *testing.T) {
	out, _ := newMiddleware().swap([]byte(`{"reasoning":{"effort":"high","summary":"auto"}}`), false)
	if got := field(t, out, "reasoning", "summary"); got != "auto" {
		t.Fatalf("summary = %q", got)
	}
}

func TestAliasAndEffortTogether(t *testing.T) {
	out, changed := newMiddleware().swap([]byte(`{"model":"club3090","reasoning_effort":"high"}`), false)
	if !changed || field(t, out, "model") != "real" || field(t, out, "reasoning_effort") != "xhigh" {
		t.Fatalf("changed=%v body=%s", changed, out)
	}
}

func TestLeftAlone(t *testing.T) {
	for _, body := range []string{
		`{"model":"x"}`,
		`{"model":"x","reasoning_effort":"low"}`,
		`{"model":"x","reasoning_effort":"xhigh"}`,
		`{"model":"x","reasoning_effort":"max"}`,
		`{"model":"x","reasoning_effort":50}`,
		`{"model":"x","reasoning_effort":null}`,
		`{"model":"x","reasoning":null}`,
		`{"model":"x","output_config":"high"}`,
		`{"model":"x","messages":[{"role":"user","content":"high"}],"effort":"high"}`,
		`[1,2]`,
		`not json`,
	} {
		if out, changed := newMiddleware().swap([]byte(body), false); changed {
			t.Errorf("%s changed to %s", body, out)
		}
	}
}

func TestNoMapKeepsOldBehaviour(t *testing.T) {
	m := &Middleware{Alias: "club3090", Target: "real"}
	if _, changed := m.swap([]byte(`{"model":"x","reasoning_effort":"high"}`), false); changed {
		t.Fatal("changed without effort_map")
	}
}

func TestSteeringAddedOnlyWhenClientIsSilent(t *testing.T) {
	const absent = "<absent>"
	for _, c := range []struct{ method, path, body, want string }{
		{"POST", "/v1/chat/completions", `{"model":"x"}`, `"vec"`},
		{"POST", "/v1/messages", `{"model":"x"}`, `"vec"`},
		{"POST", "/v1/responses", `{"model":"x"}`, `"vec"`},
		{"POST", "/v1/chat/completions", `{"steering":false}`, `false`},
		{"POST", "/v1/chat/completions", `{"steering":null}`, `null`},
		{"POST", "/v1/chat/completions", `{"steering":"other"}`, `"other"`},
		{"POST", "/v1/chat/completions", `{"ablate":false}`, absent},
		{"POST", "/v1/messages/count_tokens", `{"model":"x"}`, absent},
		{"POST", "/v1/embeddings", `{"model":"x"}`, absent},
	} {
		r := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
		r.Header.Set("Content-Type", "application/json")
		(&Middleware{Steering: "vec"}).rewriteRequest(r)
		body, _ := io.ReadAll(r.Body)
		if int64(len(body)) != r.ContentLength {
			t.Errorf("%s %s: length %d, header %d", c.path, c.body, len(body), r.ContentLength)
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(body, &obj); err != nil {
			t.Fatal(err)
		}
		got := absent
		if raw, ok := obj["steering"]; ok {
			got = string(raw)
		}
		if got != c.want {
			t.Errorf("%s %s: steering = %s, want %s", c.path, c.body, got, c.want)
		}
	}
}

func TestSteeringOffByDefault(t *testing.T) {
	const in = `{"model":"x"}`
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(in))
	newMiddleware().rewriteRequest(r)
	if body, _ := io.ReadAll(r.Body); string(body) != in {
		t.Fatalf("body = %s", body)
	}
}
