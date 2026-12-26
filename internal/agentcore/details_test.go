package agentcore

import (
	"encoding/json"
	"math"
	"testing"
)

type detailsTagged struct {
	Diff  string `json:"diff"`
	JobID string `json:"jobId"`
}

func TestProjectToolResultTextPreservesContentOrder(t *testing.T) {
	got := ProjectToolResultText(ContentList{
		NewTextContent("A"),
		NewImageContent("YQ==", "image/png"),
		NewThinkingContent("not projected"),
		NewTextContent("B"),
	})
	want := "A[image image/png · 1 bytes]\nB"
	if got != want {
		t.Fatalf("ProjectToolResultText = %q, want %q", got, want)
	}
}

func TestDecodedBase64Len(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want int
	}{
		{"empty", "", 0},
		{"valid unpadded length", "YWJj", 3},
		{"one padding", "YWI=", 2},
		{"two padding and whitespace", " Y Q = = \n", 1},
		{"illegal character fallback", "YQ!A", 3},
		{"three padding fallback", "Y===", 3},
		{"not a quartet", "abcde", 3},
		{"padding in body", "Y=Q=", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := DecodedBase64Len(tc.in); got != tc.want {
				t.Fatalf("DecodedBase64Len(%q) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}

func TestDetailsDiffShapes(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   any
		want string
		ok   bool
	}{
		{"nil", nil, "", false},
		{"map any", map[string]any{"diff": "patch"}, "patch", true},
		{"map any empty", map[string]any{"diff": ""}, "", true},
		{"map string", map[string]string{"diff": "patch"}, "patch", true},
		{"raw", json.RawMessage(`{"diff":"raw patch"}`), "raw patch", true},
		{"bytes", []byte(`{"diff":"byte patch"}`), "byte patch", true},
		{"typed", detailsTagged{Diff: "typed patch"}, "typed patch", true},
		{"typed pointer", &detailsTagged{Diff: "pointer patch"}, "pointer patch", true},
		{"missing", map[string]any{"other": "x"}, "", false},
		{"non string", map[string]any{"diff": 42}, "", false},
		{"malformed raw", json.RawMessage(`{"diff":`), "", false},
		{"malformed bytes", []byte(`no`), "", false},
		{"unsupported marshal", math.Inf(1), "", false},
		{"scalar", "diff", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := DetailsDiff(tc.in)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("DetailsDiff = (%q, %v), want (%q, %v)", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestJobIDFromDetailsShapes(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   any
		want string
	}{
		{"nil", nil, ""},
		{"map any", map[string]any{"jobId": "job-1"}, "job-1"},
		{"map string", map[string]string{"jobId": "job-2"}, "job-2"},
		{"raw", json.RawMessage(`{"jobId":"job-3"}`), "job-3"},
		{"bytes", []byte(`{"jobId":"job-4"}`), "job-4"},
		{"typed", detailsTagged{JobID: "job-5"}, "job-5"},
		{"empty rejected", map[string]any{"jobId": ""}, ""},
		{"missing", map[string]any{"job_id": "wrong"}, ""},
		{"non string", map[string]any{"jobId": 1}, ""},
		{"malformed", json.RawMessage(`{`), ""},
		{"unsupported marshal", func() {}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := JobIDFromDetails(tc.in); got != tc.want {
				t.Fatalf("JobIDFromDetails = %q, want %q", got, tc.want)
			}
		})
	}
}
