// This file implements the redaction test matrix: every credential shape is
// masked, ordinary text is untouched, and the function is idempotent and
// UTF-8 safe.
package redact

import (
	"strings"
	"testing"
)

func TestRedactMasksCredentialShapes(t *testing.T) {
	cases := []struct {
		name   string
		in     string
		secret string // must not survive
	}{
		{
			name:   "authorization bearer header",
			in:     "Authorization: Bearer abc123.def456.ghi789",
			secret: "abc123.def456.ghi789",
		},
		{
			name:   "authorization lowercase with equals",
			in:     "authorization=Bearer sk-live-0123456789abcdef",
			secret: "sk-live-0123456789abcdef",
		},
		{
			name:   "authorization bare token",
			in:     "X-Trace: 1\nauthorization: 9f8e7d6c5b4a3210",
			secret: "9f8e7d6c5b4a3210",
		},
		{
			name:   "standalone bearer token",
			in:     "retrying request with Bearer qwertyuiopasdfgh123456",
			secret: "qwertyuiopasdfgh123456",
		},
		{
			name:   "sk key",
			in:     "provider error: invalid key sk-proj-AbCdEf1234567890",
			secret: "sk-proj-AbCdEf1234567890",
		},
		{
			name:   "github classic token",
			in:     "clone failed using ghp_abcdefghijklmnopqrstuvwxyz0123456789",
			secret: "ghp_abcdefghijklmnopqrstuvwxyz0123456789",
		},
		{
			name:   "github fine grained token",
			in:     "token github_pat_11ABCDEFG0123456789_abcdefghijklmnopqrstuvwxyz",
			secret: "github_pat_11ABCDEFG0123456789_abcdefghijklmnopqrstuvwxyz",
		},
		{
			name:   "aws access key id",
			in:     "aws creds AKIAIOSFODNN7EXAMPLE leaked",
			secret: "AKIAIOSFODNN7EXAMPLE",
		},
		{
			name:   "google api key",
			in:     "url with AIzaSyA1B2C3D4E5F6G7H8I9J0K1L2M3N4O5P6Q7",
			secret: "AIzaSyA1B2C3D4E5F6G7H8I9J0K1L2M3N4O5P6Q7",
		},
		{
			name:   "slack token",
			in:     "slack said xoxb-1234567890-abcdefghij",
			secret: "xoxb-1234567890-abcdefghij",
		},
		{
			name:   "jwt",
			in:     "session jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dBjftJeZ4CVPmB92K27uhbUJU1p1r_wW1gFWFOEjXk",
			secret: "eyJhbGciOiJIUzI1NiJ9",
		},
		{
			name:   "x-api-key header",
			in:     "x-api-key: live_9f8e7d6c5b4a",
			secret: "live_9f8e7d6c5b4a",
		},
		{
			name:   "quoted x-api-key header",
			in:     `x-api-key: "live_abc123xyz"`,
			secret: "live_abc123xyz",
		},
		{
			name:   "url token query parameter",
			in:     "GET https://api.example.com/v1/models?token=abc123def456&page=2",
			secret: "abc123def456",
		},
		{
			name:   "url signature query parameter",
			in:     "https://storage.example.com/obj?signature=Zm9vYmFyYmF6cXV4",
			secret: "Zm9vYmFyYmF6cXV4",
		},
		{
			name:   "uppercase env assignment",
			in:     "spawn env OPENAI_API_KEY=sk-abcdefgh12345678",
			secret: "sk-abcdefgh12345678",
		},
		{
			name:   "pigo env secret",
			in:     "PIGO_HOST_TOKEN=deadbeefcafebabe0123",
			secret: "deadbeefcafebabe0123",
		},
		{
			name:   "bare uppercase token assignment",
			in:     "TOKEN=abc123def456",
			secret: "abc123def456",
		},
		{
			name:   "lowercase credential assignment",
			in:     "config password=hunter2hunter2",
			secret: "hunter2hunter2",
		},
		{
			name:   "dashed assignment",
			in:     "header client-secret=topsecretvalue",
			secret: "topsecretvalue",
		},
		{
			name:   "json pair",
			in:     `{"api_key": "abc123xyz789", "model": "gpt"}`,
			secret: "abc123xyz789",
		},
		{
			name:   "json authorization pair",
			in:     `{"authorization": "Bearer abcdefghijkl"}`,
			secret: "abcdefghijkl",
		},
		{
			name:   "pem private key block",
			in:     "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA\n-----END RSA PRIVATE KEY-----\nnext line",
			secret: "MIIEowIBAAKCAQEA",
		},
		{
			name:   "truncated pem private key",
			in:     "captured: -----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAAA",
			secret: "b3BlbnNzaC1rZXktdjEAAAAA",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := Redact(tc.in)
			if strings.Contains(out, tc.secret) {
				t.Fatalf("secret survived redaction:\n in: %q\nout: %q", tc.in, out)
			}
			if !strings.Contains(out, "[REDACTED") {
				t.Fatalf("expected a redaction placeholder, got %q", out)
			}
			if again := Redact(out); again != out {
				t.Fatalf("Redact is not idempotent:\n first: %q\nsecond: %q", out, again)
			}
		})
	}
}

func TestRedactPreservesOrdinaryText(t *testing.T) {
	ordinary := []string{
		"",
		"subagent finished in 42ms",
		"the monkey ate a banana",
		"connection refused to 127.0.0.1:8080",
		"task/tool_call_id=call_abc not a secret",
		`{"model":"gpt-5","tokens":1234,"token_count":99}`,
		"duration_ms=120 attempt=2 retryable=true",
		"goroutine 1 [running]:\nmain.main()\n\t/src/main.go:12 +0x1d",
		"日本語のメッセージ: 完了しました 🎉",
		"Authorization is required for this endpoint", // no separator, not a credential
		"this is a key point: it works",               // "key" without "=" or ":"
	}
	for _, s := range ordinary {
		if got := Redact(s); got != s {
			t.Errorf("ordinary text altered:\n in: %q\nout: %q", s, got)
		}
	}
}

func TestRedactUTF8AndMergeSafety(t *testing.T) {
	in := "エラー: Authorization: Bearer abcdefghijklmnop 日本語 token=秘密の値123 終わり"
	out := Redact(in)
	if strings.Contains(out, "abcdefghijklmnop") || strings.Contains(out, "秘密の値123") {
		t.Fatalf("secrets survived: %q", out)
	}
	if !strings.Contains(out, "エラー:") || !strings.Contains(out, "終わり") {
		t.Fatalf("ordinary text was lost: %q", out)
	}
}

func TestChanged(t *testing.T) {
	if Changed("hello world") {
		t.Fatal("Changed reported a change for ordinary text")
	}
	if !Changed("Authorization: Bearer abcdefghijkl") {
		t.Fatal("Changed missed a credential")
	}
}
