package acp

import (
	"encoding/base64"
	"strings"
	"testing"
)

// TestTranslatePromptRejectsTruncatedImage pins the new wire validation on the
// ACP input path: an image block with a valid header but truncated body must be
// InvalidParams rather than reaching the provider and poisoning the session.
func TestTranslatePromptRejectsTruncatedImage(t *testing.T) {
	raw := []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4,
		0x89,
	}
	_, _, err := translatePrompt([]ContentBlock{{
		Type:     ContentTypeImage,
		Data:     base64.StdEncoding.EncodeToString(raw),
		MIMEType: "image/png",
	}})
	if err == nil {
		t.Fatal("translatePrompt accepted a truncated PNG")
	}
	if !strings.Contains(err.Error(), "PNG") {
		t.Errorf("error = %v, want the malformed PNG named", err)
	}
}

// TestResourceImageValidation covers the embedded-resource blob path, which
// builds an image block without going through imageContentFromBlock.
func TestResourceImageValidation(t *testing.T) {
	truncated := []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4,
		0x89,
	}
	_, _, err := resourceContent(ContentBlock{}, EmbeddedResource{
		URI:      "file:///bad.png",
		MIMEType: "image/png",
		Blob:     base64.StdEncoding.EncodeToString(truncated),
	})
	if err == nil {
		t.Fatal("resourceContent accepted a truncated PNG blob")
	}
}
