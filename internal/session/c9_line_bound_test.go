package session

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
)

func encodedLen(t *testing.T, v any) int {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return len(b) + 1 // physical line includes the trailing newline
}

func TestC9MaxSessionLineBoundary(t *testing.T) {
	now := time.Now().UTC()
	h := SessionHeader{Version: SchemaVersion, ID: "boundary", CreatedAt: now, UpdatedAt: now}
	base := encodedLen(t, h)
	// Adding the systemPrompt field adds its JSON key/punctuation plus the value.
	h.SystemPrompt = "x"
	withOne := encodedLen(t, h)
	fieldOverhead := withOne - base - len("x")
	h.SystemPrompt = strings.Repeat("x", maxSessionLineBytes-base-fieldOverhead)
	if got := encodedLen(t, h); got != maxSessionLineBytes {
		t.Fatalf("header line length = %d, want %d (base=%d overhead=%d)", got, maxSessionLineBytes, base, fieldOverhead)
	}
	if _, err := encodeSessionLines(h, nil); err != nil {
		t.Fatalf("line at cap rejected: %v", err)
	}
	h.SystemPrompt += "x"
	if _, err := encodeSessionLines(h, nil); !errors.Is(err, ErrSessionEntryTooLarge) {
		t.Fatalf("line over cap error = %v, want ErrSessionEntryTooLarge", err)
	}
}

func TestC9OversizedWriteLeavesOldFileUnchanged(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	header := SessionHeader{ID: "old", CreatedAt: now, UpdatedAt: now}
	msgs := agentcore.MessageList{agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent("small")}}}
	if err := store.Save(header, msgs); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(store.path(header.ID))
	if err != nil {
		t.Fatal(err)
	}

	hugeHeader := header
	hugeHeader.SystemPrompt = strings.Repeat("p", maxSessionLineBytes)
	if err := store.Save(hugeHeader, msgs); !errors.Is(err, ErrSessionEntryTooLarge) {
		t.Fatalf("oversized header error = %v, want ErrSessionEntryTooLarge", err)
	}
	afterHeader, _ := os.ReadFile(store.path(header.ID))
	if string(afterHeader) != string(before) {
		t.Fatal("oversized header write changed the old file")
	}

	hugeMsgs := append(agentcore.MessageList{}, msgs...)
	hugeMsgs = append(hugeMsgs, agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent(strings.Repeat("m", maxSessionLineBytes))}})
	if err := store.Save(header, hugeMsgs); !errors.Is(err, ErrSessionEntryTooLarge) {
		t.Fatalf("oversized entry error = %v, want ErrSessionEntryTooLarge", err)
	}
	afterEntry, _ := os.ReadFile(store.path(header.ID))
	if string(afterEntry) != string(before) {
		t.Fatal("oversized entry write changed the old file")
	}
}

func TestC9ReadLineLimit(t *testing.T) {
	over := strings.Repeat("x", maxSessionLineBytes) + "\n"
	if _, _, err := readJSONLine(bufio.NewReader(strings.NewReader(over))); !errors.Is(err, ErrSessionLineTooLarge) {
		t.Fatalf("readJSONLine over cap error = %v, want ErrSessionLineTooLarge", err)
	}
	exact := strings.Repeat("x", maxSessionLineBytes-1) + "\n"
	line, ok, err := readJSONLine(bufio.NewReader(strings.NewReader(exact)))
	if err != nil || !ok || len(line) != maxSessionLineBytes-1 {
		t.Fatalf("readJSONLine at cap = (len=%d, ok=%v, err=%v), want success without newline", len(line), ok, err)
	}
}

func TestC9LargeLineRoundTrip(t *testing.T) {
	if testing.Short() {
		t.Skip("17 MiB round-trip skipped in -short")
	}
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	header := SessionHeader{ID: "large-line", CreatedAt: now, UpdatedAt: now}
	big := strings.Repeat("a", (16<<20)+1024)
	msgs := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Timestamp: now.UnixMilli(), Content: agentcore.ContentList{agentcore.NewTextContent(big)}},
	}
	if err := store.Save(header, msgs); err != nil {
		t.Fatalf("Save large line: %v", err)
	}
	_, loaded, err := store.Load(header.ID)
	if err != nil || len(loaded) != 1 || agentcore.ContentToText(loaded[0].(agentcore.UserMessage).Content) != big {
		t.Fatalf("Load large line = (%d msgs, %v), want exact 17 MiB message", len(loaded), err)
	}
	if got := store.Preview(header.ID); got != big {
		t.Fatalf("Preview length = %d, want %d", len(got), len(big))
	}
}
