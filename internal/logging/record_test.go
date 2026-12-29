// This file implements the record-shaping test matrix: attribute conversion
// (errors, slog.Any, groups, durations, times, non-finite floats), redaction of
// messages and attributes, and the 64 KiB cap with UTF-8-safe head/tail
// truncation that always yields a valid JSON line.
package logging

import (
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestAttributeShapes(t *testing.T) {
	dir := t.TempDir()
	if err := ConfigureForTest(t, Options{Dir: dir}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	pdir := ProcessDir()
	logger := Logger("attrs").With(
		"session_id", "s-1",
		"subagent", slog.StringValue("worker"),
	).WithGroup("req").With(
		"job_id", "job-1",
	)
	logger.Info("shapes",
		"error", errors.New("provider failed"),
		"duration", 1500*time.Millisecond,
		"when", time.Date(2026, 1, 2, 3, 4, 5, 600, time.UTC),
		"big", int64(-7),
		"unsigned", uint64(9),
		"flag", false,
		"nan", math.NaN(),
		"inf", math.Inf(1),
		slog.Any("raw", map[string]string{"model": "gpt-5"}),
		slog.Group("nested", slog.Int("attempt", 2), slog.String("status", "retrying")),
		slog.Group("empty", slog.String("", "ignored")),
		slog.Attr{},
	)
	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	records := readRecords(t, pdir)
	if len(records) != 1 {
		t.Fatalf("got %d records, want 1", len(records))
	}
	r := records[0]
	wantString(t, r, "msg", "shapes")
	wantString(t, r, "session_id", "s-1")
	wantString(t, r, "subagent", "worker")
	// Attributes added before WithGroup stay ungrouped; those added after it
	// are nested under the group, matching slog.JSONHandler.
	req := subField(t, r, "req")
	if _, flat := r["job_id"]; flat {
		t.Fatalf("grouped attribute leaked to the top level: %v", r)
	}
	wantString(t, req, "job_id", "job-1")
	wantString(t, req, "error", "provider failed")
	wantString(t, req, "duration", "1.5s")
	wantString(t, req, "when", "2026-01-02T03:04:05.0000006Z")
	wantNumber(t, req, "big", -7)
	wantNumber(t, req, "unsigned", 9)
	if b, ok := req["flag"].(bool); !ok || b {
		t.Fatalf("req.flag = %v, want false", req["flag"])
	}
	wantString(t, req, "nan", "NaN")
	wantString(t, req, "inf", "+Inf")
	nested := subField(t, req, "nested")
	wantNumber(t, nested, "attempt", 2)
	wantString(t, nested, "status", "retrying")
	raw, ok := req["raw"].(map[string]any)
	if !ok || raw["model"] != "gpt-5" {
		t.Fatalf("req.raw = %v, want the marshaled object", req["raw"])
	}
	if _, present := req["empty"]; present {
		t.Fatalf("empty group leaked into the record: %v", r)
	}
}

// subField returns the nested JSON object stored under key.
func subField(t *testing.T, m map[string]any, key string) map[string]any {
	t.Helper()
	sub, ok := m[key].(map[string]any)
	if !ok {
		t.Fatalf("field %q is %T, want an object (%v)", key, m[key], m)
	}
	return sub
}

func TestNilAttrValuesAndEmptyMessage(t *testing.T) {
	dir := t.TempDir()
	if err := ConfigureForTest(t, Options{Dir: dir}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	pdir := ProcessDir()
	Logger("nil").Info("", "nothing", nil)
	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	records := readRecords(t, pdir)
	if len(records) != 1 {
		t.Fatalf("got %d records, want 1", len(records))
	}
	wantString(t, records[0], "msg", "")
	if v, ok := records[0]["nothing"]; !ok || v != nil {
		t.Fatalf("nothing = %v (present=%v), want JSON null", v, ok)
	}
}

func TestRedactionAppliesToMessageAndAttributes(t *testing.T) {
	dir := t.TempDir()
	if err := ConfigureForTest(t, Options{Dir: dir}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	pdir := ProcessDir()
	logger := Logger("redact")
	logger.Info("calling provider with Authorization: Bearer superSecretToken123456",
		"api_key", "sk-abcdefgh12345678",
		"error", errors.New("PIGO_HOST_TOKEN=deadbeefcafebabe0123"),
		"url", "https://api.example.com/v1?token=abc123def456",
		"headers", map[string]string{"x-api-key": "live_9f8e7d6c5b4a"},
	)
	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(pdir, PartFileName(1)))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	text := string(data)
	for _, secret := range []string{
		"superSecretToken123456",
		"sk-abcdefgh12345678",
		"deadbeefcafebabe0123",
		"abc123def456",
		"live_9f8e7d6c5b4a",
	} {
		if strings.Contains(text, secret) {
			t.Fatalf("secret %q leaked into the log:\n%s", secret, text)
		}
	}
	if !strings.Contains(text, "[REDACTED") {
		t.Fatalf("no redaction placeholder in the log:\n%s", text)
	}
	// The record is still valid JSON after redaction.
	records := readRecords(t, pdir)
	if len(records) != 1 {
		t.Fatalf("got %d records, want 1", len(records))
	}
	wantString(t, records[0], "component", "redact")
}

func TestOversizedRecordIsTruncated(t *testing.T) {
	dir := t.TempDir()
	if err := ConfigureForTest(t, Options{Dir: dir, MaxBytes: 1 << 30}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	pdir := ProcessDir()
	logger := Logger("truncate")

	hugeASCII := strings.Repeat("a", 66<<10)
	hugeError := "start-" + strings.Repeat("e", 66<<10) + "-end"
	hugeUTF8 := "頭" + strings.Repeat("日本語", 30<<10) + "尾" // ~270 KiB of 3-byte runes
	logger.Error(hugeASCII)
	logger.Error("boom", "error", hugeError)
	logger.Error("utf8", "error", hugeUTF8)

	// A record with thousands of tiny attributes has no single value to shrink
	// and must still land under the cap as valid JSON.
	many := make([]any, 0, 2*6000)
	for i := 0; i < 6000; i++ {
		many = append(many, "k"+strings.Repeat("x", 4)+string(rune('a'+i%26))+string(rune('0'+i%10)), "value123")
	}
	logger.Error("many attrs", many...)

	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	lines := readLines(t, pdir)
	if len(lines) != 4 {
		t.Fatalf("got %d records, want 4", len(lines))
	}
	for i, line := range lines {
		if len(line) > MaxRecordBytes {
			t.Fatalf("record %d is %d bytes, over the %d cap", i, len(line), MaxRecordBytes)
		}
		if !json.Valid([]byte(line)) {
			t.Fatalf("record %d is not valid JSON:\n%s", i, line)
		}
		if !utf8.ValidString(line) {
			t.Fatalf("record %d is not valid UTF-8", i)
		}
	}

	// The truncated message keeps a head and a tail with an omission marker.
	msg := decodeLine(t, lines[0])
	wantString(t, msg, "level", "error")
	if msg["truncated"] != true {
		t.Fatalf("truncated flag missing: %v", msg["truncated"])
	}
	text, _ := msg["msg"].(string)
	if !strings.HasPrefix(text, "aaa") || !strings.HasSuffix(text, "aaa") {
		t.Fatalf("message head/tail not preserved: %q…%q", text[:32], text[len(text)-32:])
	}
	if !strings.Contains(text, "bytes omitted]") {
		t.Fatalf("message lacks an omission marker: %q", text[:80])
	}
	if !fieldListContains(msg["field_truncated"], "msg") {
		t.Fatalf("field_truncated = %v, want msg", msg["field_truncated"])
	}
	wantNumber(t, msg, "seq", 1)

	// A 66 KiB error attribute keeps its identifying head and tail.
	errRec := decodeLine(t, lines[1])
	wantString(t, errRec, "msg", "boom")
	if errRec["truncated"] != true {
		t.Fatal("error record not marked truncated")
	}
	errText, _ := errRec["error"].(string)
	if !strings.HasPrefix(errText, "start-") || !strings.HasSuffix(errText, "-end") {
		t.Fatalf("error head/tail not preserved: %q…%q", errText[:16], errText[len(errText)-16:])
	}
	if !fieldListContains(errRec["field_truncated"], "error") {
		t.Fatalf("field_truncated = %v, want error", errRec["field_truncated"])
	}

	// Multi-byte text is cut on rune boundaries, never mid-rune.
	utf8Rec := decodeLine(t, lines[2])
	utf8Text, _ := utf8Rec["error"].(string)
	if !strings.HasPrefix(utf8Text, "頭") || !strings.HasSuffix(utf8Text, "尾") {
		t.Fatalf("utf8 head/tail not preserved")
	}
	if !utf8.ValidString(utf8Text) {
		t.Fatal("utf8 truncation produced invalid UTF-8")
	}

	// The many-attribute record degraded to a valid, capped record.
	manyRec := decodeLine(t, lines[3])
	wantString(t, manyRec, "msg", "many attrs")
	if manyRec["truncated"] != true {
		t.Fatal("many-attribute record not marked truncated")
	}
	if _, ok := manyRec["record_bytes"].(float64); !ok {
		t.Fatalf("minimal record missing record_bytes: %v", manyRec)
	}
	wantNumber(t, manyRec, "seq", 4)
}

// fieldListContains reports whether the decoded field_truncated array names key.
func fieldListContains(v any, key string) bool {
	list, ok := v.([]any)
	if !ok {
		return false
	}
	for _, item := range list {
		if s, ok := item.(string); ok && s == key {
			return true
		}
	}
	return false
}

func TestTruncateMidRuneSafe(t *testing.T) {
	cases := []struct {
		s     string
		limit int
	}{
		{"hello world", 5},
		{strings.Repeat("a", 100), 40},
		{strings.Repeat("日", 50), 40},
		{strings.Repeat("日", 50), 41},
		{strings.Repeat("🎉", 50), 33},
		{"short", 100},
		{"abc", 0},
	}
	for _, tc := range cases {
		got := truncateMid(tc.s, tc.limit)
		if len(got) > tc.limit && tc.limit >= 0 {
			t.Errorf("truncateMid(len=%d, limit=%d) returned %d bytes", len(tc.s), tc.limit, len(got))
		}
		if !utf8.ValidString(got) {
			t.Errorf("truncateMid(len=%d, limit=%d) broke UTF-8", len(tc.s), tc.limit)
		}
		if tc.limit > 0 && len(tc.s) <= tc.limit && got != tc.s {
			t.Errorf("truncateMid altered a string that fits")
		}
	}
}

func TestEncodeCappedLeavesFittingRecordUntouched(t *testing.T) {
	fields := []field{
		{key: "msg", kind: kindString, str: "hello"},
		{key: "n", kind: kindLiteral, str: "3"},
	}
	line := encodeCapped(fields, MaxRecordBytes)
	if want := `{"msg":"hello","n":3}`; string(line) != want {
		t.Fatalf("encodeCapped = %s, want %s", line, want)
	}
	if strings.Contains(string(line), "truncated") {
		t.Fatalf("fitting record marked truncated: %s", line)
	}
}

func TestOversizedRawJSONIsSummarised(t *testing.T) {
	dir := t.TempDir()
	if err := ConfigureForTest(t, Options{Dir: dir}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	pdir := ProcessDir()
	big := map[string]string{"blob": strings.Repeat("z", 80<<10)}
	Logger("raw").Info("raw", "payload", big)
	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	lines := readLines(t, pdir)
	if len(lines) != 1 {
		t.Fatalf("got %d records, want 1", len(lines))
	}
	if len(lines[0]) > MaxRecordBytes {
		t.Fatalf("record is %d bytes, over the cap", len(lines[0]))
	}
	r := decodeLine(t, lines[0])
	if r["truncated"] != true {
		t.Fatal("raw record not marked truncated")
	}
	summary, ok := r["payload"].(string)
	if !ok || !strings.Contains(summary, "omitted") {
		t.Fatalf("payload = %v, want an omission summary", r["payload"])
	}
	if !fieldListContains(r["field_truncated"], "payload") {
		t.Fatalf("field_truncated = %v, want payload", r["field_truncated"])
	}
}

func TestInvalidUTF8InRecordStaysValidJSON(t *testing.T) {
	dir := t.TempDir()
	if err := ConfigureForTest(t, Options{Dir: dir}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	pdir := ProcessDir()
	bad := string([]byte{'a', 0xff, 0xfe, 'b'})
	Logger("utf8").Info("msg"+bad, "attr", bad)
	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	lines := readLines(t, pdir)
	if len(lines) != 1 {
		t.Fatalf("got %d records, want 1", len(lines))
	}
	if !json.Valid([]byte(lines[0])) {
		t.Fatalf("record with invalid UTF-8 is not valid JSON: %q", lines[0])
	}
	if !utf8.ValidString(lines[0]) {
		t.Fatalf("record is not valid UTF-8: %q", lines[0])
	}
}

func TestWithAttrsDoesNotMutateParent(t *testing.T) {
	dir := t.TempDir()
	if err := ConfigureForTest(t, Options{Dir: dir}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	pdir := ProcessDir()
	base := Logger("attrs").With("shared", "yes")
	child := base.With("child", "only")
	base.Info("from base")
	child.Info("from child")
	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	records := readRecords(t, pdir)
	if len(records) != 2 {
		t.Fatalf("got %d records, want 2", len(records))
	}
	wantString(t, records[0], "shared", "yes")
	if _, leaked := records[0]["child"]; leaked {
		t.Fatalf("WithAttrs mutated the parent logger: %v", records[0])
	}
	wantString(t, records[1], "shared", "yes")
	wantString(t, records[1], "child", "only")
}

func TestWriterDropsRecordsAfterClose(t *testing.T) {
	dir := t.TempDir()
	w := newWriter(dir, DefaultMaxBytes, DefaultMaxFiles)
	logger := slog.New(newJSONLHandler(w, slog.LevelInfo, "closed"))
	logger.Info("before close")
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	logger.Info("after close")
	lines := readLines(t, dir)
	if len(lines) != 1 {
		t.Fatalf("got %d records, want 1", len(lines))
	}
	wantString(t, decodeLine(t, lines[0]), "msg", "before close")
}

func TestGroupShapeMatchesStdlib(t *testing.T) {
	dir := t.TempDir()
	if err := ConfigureForTest(t, Options{Dir: dir}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	pdir := ProcessDir()
	base := Logger("groups").With("a", 1).WithGroup("g").With("b", 2)
	// With attributes and record attributes share the open group object.
	base.Info("merged", "c", 3)
	// Empty groups are omitted at every depth.
	base.WithGroup("empty").Info("no empty group")
	Logger("groups").WithGroup("g").WithGroup("empty").Info("only groups")
	// A skipped middle group still keeps the deeper nesting.
	base.WithGroup("empty").WithGroup("deep").With("d", 4).Info("nested")
	// An empty group name is ignored entirely.
	Logger("groups").WithGroup("").Info("empty group name", "x", 1)
	// A top-level key that collides with a group name stays visible before the
	// group, exactly as slog's own JSON handler emits it.
	Logger("groups").With("g", "shadow").WithGroup("g").With("x", 1).Info("shadowed")
	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	lines := readLines(t, pdir)
	if len(lines) != 6 {
		t.Fatalf("got %d records, want 6", len(lines))
	}

	merged := decodeLine(t, lines[0])
	wantNumber(t, merged, "a", 1)
	g := subField(t, merged, "g")
	wantNumber(t, g, "b", 2)
	wantNumber(t, g, "c", 3)

	noEmpty := decodeLine(t, lines[1])
	if _, present := noEmpty["empty"]; present {
		t.Fatalf("empty inner group leaked: %v", noEmpty)
	}
	wantNumber(t, subField(t, noEmpty, "g"), "b", 2)

	onlyGroups := decodeLine(t, lines[2])
	if _, present := onlyGroups["g"]; present {
		t.Fatalf("empty group leaked: %v", onlyGroups)
	}
	if _, present := onlyGroups["empty"]; present {
		t.Fatalf("empty nested group leaked: %v", onlyGroups)
	}

	nested := decodeLine(t, lines[3])
	deep := subField(t, subField(t, subField(t, nested, "g"), "empty"), "deep")
	wantNumber(t, deep, "d", 4)

	emptyName := decodeLine(t, lines[4])
	wantNumber(t, emptyName, "x", 1)

	if !strings.Contains(lines[5], `"g":"shadow"`) || !strings.Contains(lines[5], `"g":{"x":1}`) {
		t.Fatalf("shadowed key/group order changed: %s", lines[5])
	}
}

func TestGroupedWithAttrsSurviveTruncation(t *testing.T) {
	dir := t.TempDir()
	if err := ConfigureForTest(t, Options{Dir: dir}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	pdir := ProcessDir()
	groupValue := strings.Repeat("g", 40<<10)
	base := Logger("shared").With(slog.Group("grp", "big", groupValue))

	// The first record overflows (group + attribute ≈ 80 KiB) and must be cut.
	base.Info("overflow", "detail", strings.Repeat("d", 40<<10))
	// The second record is only the preformatted group attribute (≈ 40 KiB) and
	// must still be written whole: truncating the first record must not have
	// shortened the handler's stored attribute.
	base.Info("fits")
	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	lines := readLines(t, pdir)
	if len(lines) != 2 {
		t.Fatalf("got %d records, want 2", len(lines))
	}
	if len(lines[0]) > MaxRecordBytes {
		t.Fatalf("overflowing record is %d bytes, over the cap", len(lines[0]))
	}
	first := decodeLine(t, lines[0])
	if first["truncated"] != true {
		t.Fatal("overflowing record not marked truncated")
	}

	second := decodeLine(t, lines[1])
	wantString(t, second, "msg", "fits")
	if _, marked := second["truncated"]; marked {
		t.Fatalf("record that fits was marked truncated: %v", second["truncated"])
	}
	grp := subField(t, second, "grp")
	big, ok := grp["big"].(string)
	if !ok {
		t.Fatalf("grp.big is %T, want string", grp["big"])
	}
	if big != groupValue {
		t.Fatalf("preformatted group attribute was mutated by truncation: %d bytes, want %d", len(big), len(groupValue))
	}
	if strings.Contains(big, "bytes omitted") {
		t.Fatal("preformatted group attribute kept a truncation marker")
	}
}
