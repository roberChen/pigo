// Tests for the websearch tool: backend auto-selection by credential, per-backend
// response parsing (Tavily JSON, Brave JSON with HTML highlights, DeepSeek JSON
// with summary/snippet mapping, DuckDuckGo HTML with redirect-wrapped URLs),
// domain filtering, count normalization, and structured errors. A fake
// RoundTripper serves canned responses so no network is touched.
package agenttool

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

// execWebSearch runs the tool with a fake transport and a fixed environment.
func execWebSearch(t *testing.T, env map[string]string, fn roundTripFunc, args string) agentcore.AgentToolResult {
	t.Helper()
	tool := &WebSearchTool{
		Client: &http.Client{Transport: fn},
		getenv: func(k string) string { return env[k] },
	}
	res, err := tool.Execute(context.Background(), "c1", json.RawMessage(args), nil)
	if err != nil {
		t.Fatalf("Execute returned Go error: %v", err)
	}
	return res
}

// resultText is defined in read_tool_test.go (same package).

func TestSelectSearchBackend(t *testing.T) {
	cases := []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"TAVILY_API_KEY": "t"}, "tavily"},
		{map[string]string{"BRAVE_API_KEY": "b"}, "brave"},
		{map[string]string{"DEEPSEEK_API_KEY": "d"}, "deepseek"},
		{map[string]string{"DEEPSEEK_API_KEY": "   "}, "duckduckgo"},
		{map[string]string{"TAVILY_API_KEY": "t", "BRAVE_API_KEY": "b"}, "tavily"},
		{map[string]string{"TAVILY_API_KEY": "t", "DEEPSEEK_API_KEY": "d"}, "tavily"},
		{map[string]string{"BRAVE_API_KEY": "b", "DEEPSEEK_API_KEY": "d"}, "brave"},
		{map[string]string{"TAVILY_API_KEY": "t", "BRAVE_API_KEY": "b", "DEEPSEEK_API_KEY": "d"}, "tavily"},
		{map[string]string{}, "duckduckgo"},
	}
	for _, c := range cases {
		got := selectSearchBackend(func(k string) string { return c.env[k] }).name()
		if got != c.want {
			t.Errorf("env %v: backend = %q, want %q", c.env, got, c.want)
		}
	}
}

func TestWebSearchTavily(t *testing.T) {
	body := `{"results":[{"title":"Go","url":"https://go.dev","content":"The Go language"},{"title":"Docs","url":"https://pkg.go.dev","content":"packages"}]}`
	var gotAuth string
	res := execWebSearch(t, map[string]string{"TAVILY_API_KEY": "secret"},
		func(r *http.Request) (*http.Response, error) {
			if r.URL.Host != "api.tavily.com" {
				t.Errorf("unexpected host %q", r.URL.Host)
			}
			gotAuth = r.Header.Get("Authorization")
			return makeResp(200, "application/json", body), nil
		}, `{"query":"go language"}`)

	txt := resultText(res)
	if gotAuth != "Bearer secret" {
		t.Errorf("Authorization = %q, want Bearer secret", gotAuth)
	}
	if !strings.Contains(txt, "via tavily") || !strings.Contains(txt, "https://go.dev") || !strings.Contains(txt, "The Go language") {
		t.Errorf("unexpected result:\n%s", txt)
	}
	if bk, _ := res.Details.(map[string]any)["backend"].(string); bk != "tavily" {
		t.Errorf("Details.backend = %q, want tavily", bk)
	}
}

func TestWebSearchBraveStripsHTML(t *testing.T) {
	body := `{"web":{"results":[{"title":"Rust <strong>lang</strong>","url":"https://rust-lang.org","description":"A <strong>systems</strong> language"}]}}`
	var gotToken string
	res := execWebSearch(t, map[string]string{"BRAVE_API_KEY": "tok"},
		func(r *http.Request) (*http.Response, error) {
			if r.URL.Host != "api.search.brave.com" {
				t.Errorf("unexpected host %q", r.URL.Host)
			}
			gotToken = r.Header.Get("X-Subscription-Token")
			return makeResp(200, "application/json", body), nil
		}, `{"query":"rust"}`)

	txt := resultText(res)
	if gotToken != "tok" {
		t.Errorf("X-Subscription-Token = %q, want tok", gotToken)
	}
	if strings.Contains(txt, "<strong>") {
		t.Errorf("HTML tags not stripped:\n%s", txt)
	}
	if !strings.Contains(txt, "Rust lang") || !strings.Contains(txt, "A systems language") {
		t.Errorf("unexpected result:\n%s", txt)
	}
}

func TestWebSearchDuckDuckGo(t *testing.T) {
	html := `<div class="result">
      <a class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fexample.com%2Fa&rut=x">First Title</a>
      <a class="result__snippet">First snippet</a>
    </div>
    <div class="result">
      <a class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fexample.org%2Fb">Second Title</a>
      <a class="result__snippet">Second snippet</a>
    </div>`
	res := execWebSearch(t, map[string]string{},
		func(r *http.Request) (*http.Response, error) {
			if r.URL.Host != "html.duckduckgo.com" {
				t.Errorf("unexpected host %q", r.URL.Host)
			}
			return makeResp(200, "text/html", html), nil
		}, `{"query":"anything"}`)

	txt := resultText(res)
	if !strings.Contains(txt, "https://example.com/a") || !strings.Contains(txt, "https://example.org/b") {
		t.Errorf("redirect URLs not decoded:\n%s", txt)
	}
	if !strings.Contains(txt, "First Title") || !strings.Contains(txt, "Second snippet") {
		t.Errorf("titles/snippets missing:\n%s", txt)
	}
}

func TestWebSearchDomainFilter(t *testing.T) {
	body := `{"results":[{"title":"A","url":"https://keep.com/x","content":"a"},{"title":"B","url":"https://drop.com/y","content":"b"}]}`
	res := execWebSearch(t, map[string]string{"TAVILY_API_KEY": "k"},
		func(r *http.Request) (*http.Response, error) {
			return makeResp(200, "application/json", body), nil
		}, `{"query":"q","allowed_domains":["keep.com"]}`)

	txt := resultText(res)
	if strings.Contains(txt, "drop.com") {
		t.Errorf("blocked domain leaked:\n%s", txt)
	}
	if !strings.Contains(txt, "keep.com") {
		t.Errorf("allowed domain dropped:\n%s", txt)
	}
}

func TestWebSearchEmptyQuery(t *testing.T) {
	res := execWebSearch(t, map[string]string{},
		func(r *http.Request) (*http.Response, error) {
			t.Error("transport should not be called for empty query")
			return makeResp(200, "text/html", ""), nil
		}, `{"query":"   "}`)
	if !strings.Contains(resultText(res), "query is required") {
		t.Errorf("want query-required error, got:\n%s", resultText(res))
	}
}

func TestWebSearchBackendError(t *testing.T) {
	res := execWebSearch(t, map[string]string{"TAVILY_API_KEY": "k"},
		func(r *http.Request) (*http.Response, error) {
			return makeResp(500, "application/json", "boom"), nil
		}, `{"query":"q"}`)
	if !strings.Contains(resultText(res), "tavily backend failed") {
		t.Errorf("want backend-failed error, got:\n%s", resultText(res))
	}
}

func TestWebSearchDeepSeek(t *testing.T) {
	body := `{"type":"text","results":[
		{"title":"DeepSeek V4","url":"https://example.com/v4","snippet":"short ui snippet","summary":"long model summary"},
		{"title":"Second","url":"https://example.org/second","snippet":"fallback snippet","summary":""},
		{"title":"Third","url":"https://example.net/third","snippet":"","summary":""}
	]}`
	var calls int
	res := execWebSearch(t, map[string]string{"DEEPSEEK_API_KEY": "ds-key"},
		func(r *http.Request) (*http.Response, error) {
			calls++
			if r.Method != http.MethodPost {
				t.Errorf("method = %q, want POST", r.Method)
			}
			if r.URL.Scheme != "https" || r.URL.Host != "api.deepseek.com" || r.URL.Path != "/v1/tools/search" {
				t.Errorf("request URL = %s, want https://api.deepseek.com/v1/tools/search", r.URL)
			}
			if got := r.Header.Get("Authorization"); got != "Bearer ds-key" {
				t.Errorf("Authorization = %q, want Bearer ds-key", got)
			}
			if got := r.Header.Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", got)
			}
			var req map[string]any
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("decode request body: %v", err)
			}
			if req["query"] != "deepseek v4" {
				t.Errorf("request query = %v, want deepseek v4", req["query"])
			}
			if req["count"] != float64(3) {
				t.Errorf("request count = %v, want 3", req["count"])
			}
			if _, ok := req["need_content"]; ok {
				t.Errorf("request must omit need_content, got %v", req["need_content"])
			}
			return makeResp(200, "application/json", body), nil
		}, `{"query":"deepseek v4","count":3}`)

	txt := resultText(res)
	if calls != 1 {
		t.Fatalf("backend calls = %d, want 1", calls)
	}
	for _, want := range []string{
		"via deepseek",
		"https://example.com/v4",
		"long model summary",
		"https://example.org/second",
		"fallback snippet",
		"https://example.net/third",
	} {
		if !strings.Contains(txt, want) {
			t.Errorf("result missing %q:\n%s", want, txt)
		}
	}
	if strings.Contains(txt, "short ui snippet") {
		t.Errorf("summary was not preferred over snippet:\n%s", txt)
	}
	details, _ := res.Details.(map[string]any)
	if details["backend"] != "deepseek" || details["count"] != 3 {
		t.Errorf("details = %#v, want backend deepseek count 3", res.Details)
	}
}

func TestWebSearchDeepSeekEmptyAndErrors(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		wantSubstr []string
	}{
		{
			name:       "empty results",
			status:     200,
			body:       `{"type":"text","results":[]}`,
			wantSubstr: []string{"via deepseek", "(no results)"},
		},
		{
			name:       "invalid json",
			status:     200,
			body:       `{not-json`,
			wantSubstr: []string{"deepseek backend failed", "decoding response"},
		},
		{
			name:       "payment required",
			status:     402,
			body:       `{"error":{"message":"Insufficient Balance","type":"invalid_request_error","param":null,"code":"invalid_request_error"}}`,
			wantSubstr: []string{"deepseek backend failed", "HTTP 402", "Insufficient Balance"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := execWebSearch(t, map[string]string{"DEEPSEEK_API_KEY": "ds-key"},
				func(r *http.Request) (*http.Response, error) {
					return makeResp(tc.status, "application/json", tc.body), nil
				}, `{"query":"q"}`)
			txt := resultText(res)
			for _, want := range tc.wantSubstr {
				if !strings.Contains(txt, want) {
					t.Errorf("result missing %q:\n%s", want, txt)
				}
			}
		})
	}
}

func TestWebSearchCountNormalization(t *testing.T) {
	tests := []struct {
		name      string
		args      string
		wantCount int
	}{
		{"default", `{"query":"q"}`, 5},
		{"clamped", `{"query":"q","count":11}`, 10},
		{"domain over-fetch", `{"query":"q","count":2,"allowed_domains":["example.com"]}`, 6},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotCount int
			res := execWebSearch(t, map[string]string{"DEEPSEEK_API_KEY": "ds-key"},
				func(r *http.Request) (*http.Response, error) {
					var req struct {
						Count int `json:"count"`
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Fatalf("decode request body: %v", err)
					}
					gotCount = req.Count
					return makeResp(200, "application/json", `{"type":"text","results":[]}`), nil
				}, tc.args)
			if gotCount != tc.wantCount {
				t.Errorf("requested count = %d, want %d (result: %s)", gotCount, tc.wantCount, resultText(res))
			}
		})
	}
}
