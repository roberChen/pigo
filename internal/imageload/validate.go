// This file implements the structural + payload validation behind CheckWire
// and CheckContent: full base64 decoding, format container checks (no pixel
// decompression), and a small process-local cache so repeated requests validate
// the same image once. The bug it closes: a stored image whose base64 was valid
// only in its first bytes, or whose header parsed but whose body was truncated,
// used to pass the wire sanitizer and make every later request fail with an
// upstream 400 ("image data is invalid"), leaving the session unusable.
package imageload

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"hash/fnv"
	"image"
	"sync"
)

type wireCacheKey struct {
	mime   string
	length int
	hash   uint64
}

// wireCheckCache maps a wire image's content fingerprint to the CheckWire error
// text ("" means valid). A long vision session re-checks the same history every
// turn; caching keeps the full-base64 + container validation off the hot path
// after the first request.
var wireCheckCache sync.Map

// checkWirePayload implements the full CheckWire payload check with caching.
func checkWirePayload(canonical, encoded string) error {
	key := wireCacheKey{mime: canonical, length: len(encoded), hash: fnvHash(encoded)}
	if v, ok := wireCheckCache.Load(key); ok {
		if msg := v.(string); msg != "" {
			return errors.New(msg)
		}
		return nil
	}
	err := validateWirePayload(canonical, encoded)
	if err != nil {
		wireCheckCache.Store(key, err.Error())
		return err
	}
	wireCheckCache.Store(key, "")
	return nil
}

func fnvHash(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}

// validateWirePayload validates the complete base64 payload (not just its first
// 512 bytes) and the image container of a stored ImageContent.
func validateWirePayload(canonical, encoded string) error {
	if len(encoded) > base64.StdEncoding.EncodedLen(MaxImageBytes) {
		return fmt.Errorf("the stored %s image is over the %d-byte limit", shortMIME(canonical), MaxImageBytes)
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return fmt.Errorf("the stored %s data is not valid base64 (%v)", shortMIME(canonical), err)
	}
	if len(raw) == 0 {
		return fmt.Errorf("the stored %s image is empty", shortMIME(canonical))
	}
	if len(raw) > MaxImageBytes {
		return fmt.Errorf("the stored %s image is %d bytes, over the %d-byte limit", shortMIME(canonical), len(raw), MaxImageBytes)
	}
	sniffed := SniffMIME(raw)
	if sniffed != "" && sniffed != canonical {
		return fmt.Errorf("the stored image claims %s but its bytes are %s", shortMIME(canonical), shortMIME(sniffed))
	}
	if sniffed == "" {
		// Opaque payload with no recognizable image magic (legacy/test
		// placeholders): full base64 validity above is all that can be asserted;
		// providers reject it at most once and the runtime image repair handles it.
		return nil
	}
	if canonical != "image/webp" {
		cfg, format, derr := image.DecodeConfig(bytes.NewReader(raw))
		if derr != nil {
			return fmt.Errorf("the stored %s image is not decodable (%v)", shortMIME(canonical), derr)
		}
		if format != goImageFormat(canonical) {
			return fmt.Errorf("the stored image claims %s but decodes as %s", shortMIME(canonical), format)
		}
		if cfg.Width <= 0 || cfg.Height <= 0 {
			return fmt.Errorf("the stored %s image has empty dimensions", shortMIME(canonical))
		}
	}
	if err := validateImageStructure(canonical, raw); err != nil {
		return fmt.Errorf("the stored %s image is invalid (%v)", shortMIME(canonical), err)
	}
	return nil
}

func goImageFormat(canonical string) string {
	switch canonical {
	case "image/png":
		return "png"
	case "image/jpeg":
		return "jpeg"
	case "image/gif":
		return "gif"
	}
	return ""
}

// validateImageStructure performs cheap container-level checks that catch
// truncated or structurally corrupt images without decompressing pixels:
// PNG chunk walk (CRC + IDAT/IEND), JPEG marker walk (to EOI), GIF trailer, and
// WebP RIFF chunk boundaries.
func validateImageStructure(canonical string, raw []byte) error {
	switch canonical {
	case "image/png":
		return validatePNGData(raw)
	case "image/jpeg":
		return validateJPEGData(raw)
	case "image/gif":
		return validateGIFData(raw)
	case "image/webp":
		return validateWebPData(raw)
	}
	return nil
}

// validatePNGData walks PNG chunks, verifies their CRC, requires IHDR/IDAT/IEND
// and rejects a truncated chunk stream (a valid header alone is not an image).
func validatePNGData(raw []byte) error {
	if len(raw) < 8 || !bytes.Equal(raw[:8], []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}) {
		return errors.New("missing PNG signature")
	}
	off := 8
	sawIHDR, sawIDAT, sawIEND := false, false, false
	for off < len(raw) {
		if len(raw)-off < 12 {
			return errors.New("truncated PNG chunk header")
		}
		length := int64(binary.BigEndian.Uint32(raw[off : off+4]))
		typ := string(raw[off+4 : off+8])
		if int64(off)+12+length > int64(len(raw)) {
			return fmt.Errorf("truncated PNG chunk %q", typ)
		}
		dataEnd := off + 8 + int(length)
		// Critical chunks (uppercase first letter: IHDR, PLTE, IDAT, IEND)
		// must have a valid CRC; ancillary metadata chunks sometimes carry a
		// stale CRC in real-world files that browsers and libpng tolerate.
		if len(typ) > 0 && typ[0] >= 'A' && typ[0] <= 'Z' {
			gotCRC := binary.BigEndian.Uint32(raw[dataEnd : dataEnd+4])
			wantCRC := crc32.ChecksumIEEE(raw[off+4 : dataEnd])
			if gotCRC != wantCRC {
				return fmt.Errorf("PNG chunk %q CRC mismatch", typ)
			}
		}
		switch typ {
		case "IHDR":
			if off != 8 || length != 13 {
				return errors.New("invalid PNG IHDR chunk")
			}
			sawIHDR = true
		case "IDAT":
			sawIDAT = true
		case "IEND":
			if length != 0 {
				return errors.New("invalid PNG IEND chunk")
			}
			sawIEND = true
		}
		off = dataEnd + 4
		if sawIEND {
			break
		}
	}
	if !sawIHDR || !sawIDAT || !sawIEND {
		return errors.New("PNG is missing IHDR, IDAT or IEND (truncated)")
	}
	return nil
}

// validateJPEGData walks JPEG marker segments to the first SOS, then scans the
// entropy-coded stream for the terminating EOI marker. A header-only or
// truncated JPEG has no EOI and is rejected.
func validateJPEGData(raw []byte) error {
	if len(raw) < 4 || raw[0] != 0xFF || raw[1] != 0xD8 {
		return errors.New("missing JPEG SOI marker")
	}
	i := 2
	sawSOS := false
	for i < len(raw) {
		for i < len(raw) && raw[i] == 0xFF {
			i++
		}
		if i >= len(raw) {
			return errors.New("truncated JPEG marker")
		}
		marker := raw[i]
		i++
		switch {
		case marker == 0xD9: // EOI
			if !sawSOS {
				return errors.New("JPEG EOI before SOS")
			}
			return nil
		case marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7):
			// TEM / RSTn have no payload.
		case marker == 0xDA: // SOS
			if i+2 > len(raw) {
				return errors.New("truncated JPEG SOS segment")
			}
			segLen := int(binary.BigEndian.Uint16(raw[i : i+2]))
			if segLen < 2 || i+segLen > len(raw) {
				return errors.New("truncated JPEG SOS segment")
			}
			i += segLen
			sawSOS = true
			// Entropy-coded data: FF00 is byte stuffing, FFD0..D7 are restart
			// markers, FFFF is fill; any other FFxx starts the next real marker.
			next := -1
			for j := i; j < len(raw); j++ {
				if raw[j] != 0xFF {
					continue
				}
				if j+1 >= len(raw) {
					return errors.New("truncated JPEG scan data")
				}
				b := raw[j+1]
				if b == 0x00 || (b >= 0xD0 && b <= 0xD7) {
					j++
					continue
				}
				if b == 0xFF {
					continue
				}
				next = j
				break
			}
			if next < 0 {
				return errors.New("JPEG is missing EOI (truncated)")
			}
			i = next
		default:
			if i+2 > len(raw) {
				return errors.New("truncated JPEG segment")
			}
			segLen := int(binary.BigEndian.Uint16(raw[i : i+2]))
			if segLen < 2 || i+segLen > len(raw) {
				return errors.New("truncated JPEG segment")
			}
			i += segLen
		}
	}
	return errors.New("JPEG is missing EOI (truncated)")
}

// validateGIFData walks the GIF block structure to the trailer, so a truncated
// file is rejected even when a stray 0x3B byte happens to end the prefix, while
// harmless trailing bytes after the trailer are tolerated.
func validateGIFData(raw []byte) error {
	if len(raw) < 14 {
		return errors.New("GIF is too short")
	}
	if !bytes.HasPrefix(raw, []byte("GIF87a")) && !bytes.HasPrefix(raw, []byte("GIF89a")) {
		return errors.New("missing GIF header")
	}
	// Logical Screen Descriptor (7 bytes) plus optional Global Color Table.
	off := 13
	packed := raw[10]
	if packed&0x80 != 0 {
		tableSize := 3 << ((packed & 0x07) + 1)
		off += tableSize
	}
	if off > len(raw) {
		return errors.New("truncated GIF global color table")
	}
	skipSubBlocks := func(pos int) (int, error) {
		for {
			if pos >= len(raw) {
				return 0, errors.New("truncated GIF sub-block")
			}
			n := int(raw[pos])
			pos++
			if n == 0 {
				return pos, nil
			}
			if pos+n > len(raw) {
				return 0, errors.New("truncated GIF sub-block data")
			}
			pos += n
		}
	}
	sawImage := false
	for off < len(raw) {
		switch raw[off] {
		case 0x3B: // trailer
			if !sawImage {
				return errors.New("GIF has no image block")
			}
			return nil
		case 0x21: // extension: label + sub-blocks
			if off+2 > len(raw) {
				return errors.New("truncated GIF extension")
			}
			var err error
			off, err = skipSubBlocks(off + 2)
			if err != nil {
				return err
			}
		case 0x2C: // image descriptor
			if off+10 > len(raw) {
				return errors.New("truncated GIF image descriptor")
			}
			imgPacked := raw[off+9]
			pos := off + 10
			if imgPacked&0x80 != 0 {
				pos += 3 << ((imgPacked & 0x07) + 1)
			}
			// LZW minimum code size, then image data sub-blocks.
			if pos >= len(raw) {
				return errors.New("truncated GIF image data")
			}
			pos++
			var err error
			off, err = skipSubBlocks(pos)
			if err != nil {
				return err
			}
			sawImage = true
		default:
			return fmt.Errorf("unexpected GIF block 0x%02x", raw[off])
		}
	}
	return errors.New("GIF is missing its trailer (truncated)")
}

// validateWebPData validates the RIFF container and walks its chunks, catching a
// truncated or miscontyed WebP body without a pixel decoder. It requires at
// least one image-describing chunk (VP8/VP8L/VP8X), not just RIFF-shaped junk.
func validateWebPData(raw []byte) error {
	if len(raw) < 12 || !bytes.Equal(raw[:4], []byte("RIFF")) || !bytes.Equal(raw[8:12], []byte("WEBP")) {
		return errors.New("missing RIFF/WEBP header")
	}
	riffSize := int64(binary.LittleEndian.Uint32(raw[4:8]))
	end := riffSize + 8
	if end < 12 {
		return errors.New("invalid RIFF size")
	}
	if end > int64(len(raw)) {
		return errors.New("RIFF size exceeds payload (truncated)")
	}
	limit := int(end)
	off := 12
	chunks := 0
	sawImage := false
	for off < limit {
		if limit-off < 8 {
			return errors.New("truncated WebP chunk header")
		}
		fourcc := string(raw[off : off+4])
		size := int64(binary.LittleEndian.Uint32(raw[off+4 : off+8]))
		if int64(off)+8+size > end {
			return errors.New("truncated WebP chunk data")
		}
		off += 8 + int(size)
		// RIFF pads odd chunk data to an even boundary. Accept both the strict
		// form (pad included in the RIFF size) and the common encoder variant
		// that omits the final pad from the reported size.
		if size%2 == 1 && off < limit {
			off++
		}
		if off > limit {
			return errors.New("truncated WebP chunk padding")
		}
		switch fourcc {
		case "VP8 ", "VP8L", "VP8X":
			sawImage = true
		}
		chunks++
	}
	if chunks == 0 {
		return errors.New("WebP has no chunks")
	}
	if !sawImage {
		return errors.New("WebP has no image chunk (VP8/VP8L/VP8X)")
	}
	return nil
}
