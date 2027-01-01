package imageload

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

// bigPNG builds a real PNG large enough that its base64 exceeds the old
// 512-byte prefix check, so full-payload validation is actually exercised.
func bigPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	var seed uint32 = 1
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			seed = seed*1664525 + 1013904223
			img.Set(x, y, color.RGBA{R: uint8(seed >> 24), G: uint8(seed >> 16), B: uint8(seed >> 8), A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func gifBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewPaletted(image.Rect(0, 0, 2, 2), color.Palette{color.Black, color.White})
	var buf bytes.Buffer
	if err := gif.Encode(&buf, img, nil); err != nil {
		t.Fatalf("encode gif: %v", err)
	}
	return buf.Bytes()
}

func TestCheckWireValidatesWholeBase64Payload(t *testing.T) {
	raw := base64.StdEncoding.EncodeToString(bigPNG(t))
	if len(raw) <= 512 {
		t.Fatalf("fixture base64 too short: %d", len(raw))
	}
	// Corrupt a character after the first 512 bytes: the old prefix-only check
	// passed this payload and the provider rejected the whole request.
	corrupt := raw[:len(raw)-20] + "!" + raw[len(raw)-19:]
	img := agentcore.NewImageContent(corrupt, "image/png")
	if err := CheckWire(img); err == nil {
		t.Fatal("CheckWire accepted base64 corrupted after its 512-byte prefix")
	} else if !strings.Contains(err.Error(), "base64") {
		t.Errorf("error = %v, want it to name base64", err)
	}
}

func TestCheckWireRejectsTruncatedImages(t *testing.T) {
	pngRaw := bigPNG(t)
	jpegRaw := jpegBytes(t)
	webpRaw := webpBytes()
	gifRaw := gifBytes(t)
	cases := []struct {
		name string
		img  agentcore.ImageContent
	}{
		{"truncated PNG", agentcore.NewImageContent(base64.StdEncoding.EncodeToString(pngRaw[:len(pngRaw)-12]), "image/png")},
		{"truncated JPEG", agentcore.NewImageContent(base64.StdEncoding.EncodeToString(jpegRaw[:len(jpegRaw)-2]), "image/jpeg")},
		{"truncated WebP", agentcore.NewImageContent(base64.StdEncoding.EncodeToString(webpRaw[:len(webpRaw)-4]), "image/webp")},
		{"truncated GIF", agentcore.NewImageContent(base64.StdEncoding.EncodeToString(gifRaw[:len(gifRaw)-1]), "image/gif")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := CheckWire(tc.img); err == nil {
				t.Errorf("CheckWire accepted %s", tc.name)
			}
		})
	}
}

func TestCheckWireAcceptsValidImages(t *testing.T) {
	for _, tc := range []struct {
		name string
		data []byte
		mime string
	}{
		{"png", bigPNG(t), "image/png"},
		{"jpeg", jpegBytes(t), "image/jpeg"},
		{"gif", gifBytes(t), "image/gif"},
		{"webp", webpBytes(), "image/webp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			img := agentcore.NewImageContent(base64.StdEncoding.EncodeToString(tc.data), tc.mime)
			if err := CheckWire(img); err != nil {
				t.Errorf("CheckWire rejected valid %s: %v", tc.name, err)
			}
		})
	}
}

func TestCheckContentRejectsTruncatedImages(t *testing.T) {
	pngRaw := bigPNG(t)
	jpegRaw := jpegBytes(t)
	webpRaw := webpBytes()
	cases := []struct {
		name string
		mime string
		data []byte
	}{
		{"truncated PNG", "image/png", pngRaw[:len(pngRaw)-12]},
		{"truncated JPEG", "image/jpeg", jpegRaw[:len(jpegRaw)-2]},
		{"truncated WebP", "image/webp", webpRaw[:len(webpRaw)-4]},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := CheckContent(tc.mime, tc.data); err == nil {
				t.Errorf("CheckContent accepted %s", tc.name)
			}
		})
	}
}

func TestSanitizeWireDropsTruncatedImageWithNotice(t *testing.T) {
	pngRaw := bigPNG(t)
	bad := agentcore.NewImageContent(base64.StdEncoding.EncodeToString(pngRaw[:len(pngRaw)-12]), "image/png")
	history := agentcore.MessageList{
		agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{
			agentcore.NewTextContent("look"),
			bad,
		}},
	}
	out, dropped := SanitizeWire(history)
	if dropped != 1 {
		t.Fatalf("dropped = %d, want 1", dropped)
	}
	text := agentcore.ContentToText(out[0].(agentcore.UserMessage).Content)
	if !strings.Contains(text, "image omitted") {
		t.Errorf("degraded message = %q, want an omission notice", text)
	}
	if agentcore.MessagesHaveImage(out) {
		t.Error("request still carries the truncated image")
	}
}

func TestCheckWireRejectsPNGCRCMismatch(t *testing.T) {
	raw := bigPNG(t)
	// Flip one byte inside the first IDAT chunk's data without fixing its CRC.
	idx := bytes.Index(raw, []byte("IDAT"))
	if idx < 0 {
		t.Fatal("fixture has no IDAT")
	}
	corrupt := append([]byte(nil), raw...)
	corrupt[idx+4] ^= 0xFF
	img := agentcore.NewImageContent(base64.StdEncoding.EncodeToString(corrupt), "image/png")
	if err := CheckWire(img); err == nil || !strings.Contains(err.Error(), "CRC") {
		t.Fatalf("CheckWire error = %v, want a PNG CRC mismatch", err)
	}
}

func TestCheckContentGIFTrailerAndTrailingBytes(t *testing.T) {
	raw := gifBytes(t)
	withTrailing := append(append([]byte(nil), raw...), '\n')
	if _, err := CheckContent("image/gif", withTrailing); err != nil {
		t.Errorf("CheckContent rejected a valid GIF with trailing bytes: %v", err)
	}
	truncated := append(append([]byte(nil), raw[:len(raw)-5]...), 0x3B)
	if _, err := CheckContent("image/gif", truncated); err == nil {
		t.Error("CheckContent accepted a truncated GIF that merely ends in a trailer byte")
	}
}

func TestCheckWireAcceptsWebPOddChunkAndRejectsJunk(t *testing.T) {
	payload := make([]byte, 15) // odd: requires a pad byte
	chunk := make([]byte, 8+len(payload)+1)
	copy(chunk, "VP8L")
	chunk[4] = byte(len(payload))
	raw := make([]byte, 12)
	copy(raw, "RIFF")
	// RIFF size includes the pad byte: 4 ("WEBP") + chunk (header+payload+pad).
	raw[4] = byte(4 + len(chunk))
	copy(raw[8:], "WEBP")
	raw = append(raw, chunk...)
	if err := CheckWire(agentcore.NewImageContent(base64.StdEncoding.EncodeToString(raw), "image/webp")); err != nil {
		t.Errorf("CheckWire rejected odd-size WebP chunk with pad: %v", err)
	}
	junk := append([]byte("RIFF\x10\x00\x00\x00WEBPJUNK\x04\x00\x00\x00abcd"), 0, 0)
	if err := CheckWire(agentcore.NewImageContent(base64.StdEncoding.EncodeToString(junk), "image/webp")); err == nil {
		t.Error("CheckWire accepted RIFF/WEBP with no image chunk")
	}
}

func TestCheckWireRejectsOversizeAndEmpty(t *testing.T) {
	if err := CheckWire(agentcore.NewImageContent("", "image/png")); err == nil {
		t.Error("CheckWire accepted an empty payload")
	}
	huge := strings.Repeat("A", base64.StdEncoding.EncodedLen(MaxImageBytes)+4)
	if err := CheckWire(agentcore.NewImageContent(huge, "image/png")); err == nil {
		t.Error("CheckWire accepted an over-limit payload")
	}
}
