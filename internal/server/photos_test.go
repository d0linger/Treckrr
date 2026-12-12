package server

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"
)

// TestProcessPhotoReencodesToJPEG proves a PNG upload is re-encoded to JPEG
// (which drops any EXIF), and that a non-image is rejected.
func TestProcessPhotoReencodesToJPEG(t *testing.T) {
	// A small PNG.
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for x := 0; x < 8; x++ {
		for y := 0; y < 8; y++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 30), G: 100, B: 200, A: 255})
		}
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatalf("png encode: %v", err)
	}

	out, err := processPhoto(pngBuf.Bytes())
	if err != nil {
		t.Fatalf("processPhoto: %v", err)
	}
	// The output must decode as JPEG.
	if _, err := jpeg.Decode(bytes.NewReader(out)); err != nil {
		t.Errorf("output is not valid JPEG: %v", err)
	}
	if _, format, err := image.DecodeConfig(bytes.NewReader(out)); err != nil || format != "jpeg" {
		t.Errorf("output format = %q (err %v), want jpeg", format, err)
	}

	// A non-image is rejected.
	if _, err := processPhoto([]byte("not an image at all")); err == nil {
		t.Errorf("expected error for non-image input")
	}
}

// TestProcessPhotoOversizedRejected verifies that an image whose DECLARED
// dimensions exceed maxPhotoPixels is refused before it is decoded — the point
// being that a 12 MiB upload must not be allowed to expand into hundreds of MB
// of pixels first.
//
// The checksum below is computed, not invented. With a wrong one the PNG decoder
// rejects the header for a bad CRC and processPhoto returns that error instead,
// so the test would pass without the size check ever running — it would stay
// green even if the guard were deleted outright. Hence both the real CRC and the
// assertion on the specific error rather than on "some error happened".
func TestProcessPhotoOversizedRejected(t *testing.T) {
	// PNG signature (8) + IHDR length (4) + "IHDR" (4) + width (4) + height (4)
	// + bit depth, color type, compression, filter, interlace (5) + CRC32 (4).
	// 7000 x 7000 = 49 MP, above the 40 MP ceiling.
	header := []byte{
		0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n',
		0x00, 0x00, 0x00, 0x0d,
		'I', 'H', 'D', 'R',
		0x00, 0x00, 0x1b, 0x58, // width  7000
		0x00, 0x00, 0x1b, 0x58, // height 7000
		0x08, 0x02, 0x00, 0x00, 0x00,
		0x16, 0xf9, 0x2c, 0xd8, // crc32("IHDR" + the 13 bytes above)
	}
	// Guard the guard: if this ever stops decoding, the test below would pass for
	// the wrong reason again.
	cfg, _, err := image.DecodeConfig(bytes.NewReader(header))
	if err != nil {
		t.Fatalf("header no longer decodes (%v) — fix the CRC, or this test proves nothing", err)
	}
	if cfg.Width != 7000 || cfg.Height != 7000 {
		t.Fatalf("header declares %dx%d, want 7000x7000", cfg.Width, cfg.Height)
	}

	_, err = processPhoto(header)
	if !errors.Is(err, errPhotoTooLarge) {
		t.Errorf("processPhoto = %v, want errPhotoTooLarge", err)
	}
}

// TestProcessPhotoDecodedBytesBudget pins the decoder-peak estimate that sizes
// a decode's share of the slots. It counts what the standard decoders hold at
// once, not just the image they return: a 16-bit PNG decodes to 8 bytes per
// pixel, grayscale with a tRNS chunk widens to the same, every PNG keeps two
// scanlines and an interlaced one a half-height pass, a progressive JPEG
// keeps every coefficient block, and a CMYK or RGB JPEG its planes next to
// the converted image, even when the marker that selects RGB comes after the
// first scan, where DecodeConfig stops. A decode needing more than one slot
// takes both and runs alone; one needing more than all of them is refused.
func TestProcessPhotoDecodedBytesBudget(t *testing.T) {
	chunk := func(kind string, data ...byte) []byte {
		body := append([]byte(kind), data...)
		out := binary.BigEndian.AppendUint32(nil, uint32(len(data)))
		out = append(out, body...)
		return binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(body))
	}
	pngSized := func(lead []byte, width, height uint32, depth, colorType, interlace byte, extra ...[]byte) []byte {
		out := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
		out = append(out, lead...)
		ihdr := binary.BigEndian.AppendUint32(nil, width)
		ihdr = binary.BigEndian.AppendUint32(ihdr, height)
		out = append(out, chunk("IHDR", append(ihdr, depth, colorType, 0x00, 0x00, interlace)...)...)
		for _, c := range extra {
			out = append(out, c...)
		}
		return append(out, chunk("IDAT")...)
	}
	// 6300 × 6300 is 39.7 MP, just under the pixel cap.
	png := func(depth, colorType, interlace byte, extra ...[]byte) []byte {
		return pngSized(nil, 6300, 6300, depth, colorType, interlace, extra...)
	}
	// jpgParts builds SOI + APP0 (JFIF or not) + a start-of-frame header with
	// the given sampling factors (one hv byte per component) + a scan header,
	// which is all DecodeConfig reads, then the scan data and markers in tail.
	jpgParts := func(jfif bool, sof byte, width, height uint16, ids string, tail []byte, hv ...byte) []byte {
		seg := []byte{8}
		seg = binary.BigEndian.AppendUint16(seg, height)
		seg = binary.BigEndian.AppendUint16(seg, width)
		seg = append(seg, byte(len(hv)))
		for i, f := range hv {
			seg = append(seg, ids[i], f, 0)
		}
		app0 := []byte{0xff, 0xe0, 0x00, 0x04, 'x', 'x'}
		if jfif {
			app0 = []byte{0xff, 0xe0, 0x00, 0x07, 'J', 'F', 'I', 'F', 0x00}
		}
		out := append([]byte{0xff, 0xd8}, app0...)
		out = append(out, 0xff, sof)
		out = binary.BigEndian.AppendUint16(out, uint16(len(seg)+2))
		// Without a JFIF marker DecodeConfig reads on to the scan header to
		// learn the color transform.
		out = append(append(out, seg...), 0xff, 0xda, 0x00, 0x02)
		return append(out, tail...)
	}
	eoi := []byte{0xff, 0xd9}
	jpg := func(sof byte, width, height uint16, ids string, hv ...byte) []byte {
		return jpgParts(false, sof, width, height, ids, eoi, hv...)
	}
	// Scan data with a stuffed 0xff and a restart marker, then an Adobe
	// marker (transform 0: RGB, 1: YCbCr) that DecodeConfig never reaches.
	adobe := func(transform byte) []byte {
		return []byte{0xff, 0xee, 0x00, 0x0e, 'A', 'd', 'o', 'b', 'e', 0, 100, 0, 0, 0, 0, transform}
	}
	adobeAfterScan := func(transform byte) []byte {
		out := append([]byte{0x12, 0xff, 0x00, 0x34, 0xff, 0xd0, 0x56}, adobe(transform)...)
		return append(out, eoi...)
	}
	// An Adobe RGB marker ahead of the frame, which DecodeConfig reads, then
	// an Adobe YCbCr marker after the first scan, which decides the decode.
	rgbThenYCbCr := jpgParts(false, 0xc2, 6300, 6300, "\x01\x02\x03", adobeAfterScan(1), 0x22, 0x11, 0x11)
	rgbThenYCbCr = append(append(append([]byte{}, rgbThenYCbCr[:8]...), adobe(0)...), rgbThenYCbCr[8:]...)
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(rgbThenYCbCr)); err != nil || cfg.ColorModel != color.RGBAModel {
		t.Fatalf("Adobe RGB ahead of the frame decodes as %v (%v), not RGB — the case below would prove nothing", cfg.ColorModel, err)
	}
	budget := func(name string, raw []byte) int64 {
		t.Helper()
		cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
		if err != nil || cfg.Width <= 0 {
			t.Fatalf("%s: crafted header decodes as %v (%v) — this case would prove nothing", name, cfg.Width, err)
		}
		return photoDecodeBytes(raw, cfg, format)
	}

	for name, tc := range map[string]struct {
		raw   []byte
		slots int64 // 0: refused
	}{
		"8-bit RGBA PNG":             {png(8, 6, 0), 1},
		"16-bit gray PNG":            {png(16, 0, 0), 1},
		"8-bit gray PNG with tRNS":   {png(8, 0, 0, chunk("tRNS", 0x00, 0x00)), 1},
		"tRNS after the image data":  {append(png(16, 0, 0), chunk("tRNS", 0x00, 0x00)...), 1},
		"16-bit RGBA PNG":            {png(16, 6, 0), 2},
		"16-bit gray PNG with tRNS":  {png(16, 0, 0, chunk("tRNS", 0x00, 0x00)), 2},
		"8-bit RGBA PNG interlaced":  {png(8, 6, 1), 2},
		"16-bit RGBA PNG interlaced": {png(16, 6, 1), 0},
		// The decoder skips unknown chunks ahead of IHDR; one sized so that a
		// fixed-offset reader sees a non-interlaced header and an early "IDAT"
		// must not hide the real tRNS chunk.
		"leading chunk then 16-bit gray with tRNS": {pngSized(chunk("abCd", append(make([]byte, 21), 'I', 'D', 'A', 'T')...),
			6300, 6300, 16, 0, 0, chunk("tRNS", 0x00, 0x00)), 2},
		"baseline 4:2:0 JPEG":           {jpg(0xc0, 6300, 6300, "\x01\x02\x03", 0x22, 0x11, 0x11), 1},
		"baseline 4:4:4 JPEG":           {jpg(0xc0, 6300, 6300, "\x01\x02\x03", 0x11, 0x11, 0x11), 1},
		"progressive 4:2:0 JPEG":        {jpg(0xc2, 6300, 6300, "\x01\x02\x03", 0x22, 0x11, 0x11), 2},
		"progressive 4:4:4 JPEG, 12 MP": {jpg(0xc2, 4000, 3000, "\x01\x02\x03", 0x11, 0x11, 0x11), 2},
		"progressive 4:4:4 JPEG":        {jpg(0xc2, 6300, 6300, "\x01\x02\x03", 0x11, 0x11, 0x11), 0},
		"progressive gray JPEG":         {jpg(0xc2, 6300, 6300, "\x01", 0x22), 2},
		"baseline CMYK JPEG, 20 MP":     {jpg(0xc0, 5000, 4000, "\x01\x02\x03\x04", 0x11, 0x11, 0x11, 0x11), 1},
		"baseline CMYK JPEG":            {jpg(0xc0, 6300, 6300, "\x01\x02\x03\x04", 0x11, 0x11, 0x11, 0x11), 2},
		"baseline RGB JPEG":             {jpg(0xc0, 6300, 6300, "RGB", 0x11, 0x11, 0x11), 2},
		"progressive CMYK JPEG":         {jpg(0xc2, 6300, 6300, "\x01\x02\x03\x04", 0x11, 0x11, 0x11, 0x11), 0},
		"progressive 4:2:0 JPEG, Adobe RGB after the first scan": {
			jpgParts(false, 0xc2, 6300, 6300, "\x01\x02\x03", adobeAfterScan(0), 0x22, 0x11, 0x11), 0},
		"progressive 4:2:0 JPEG, Adobe YCbCr after the first scan": {
			jpgParts(false, 0xc2, 6300, 6300, "\x01\x02\x03", adobeAfterScan(1), 0x22, 0x11, 0x11), 2},
		"progressive 4:2:0 JPEG, Adobe RGB before the frame, YCbCr after the first scan": {rgbThenYCbCr, 2},
		"baseline 4:2:0 JPEG cut short": {jpgParts(false, 0xc0, 6300, 6300, "\x01\x02\x03", nil, 0x22, 0x11, 0x11), 2},
		// The unread tail could still hold an APP0 that clears JFIF.
		"baseline 4:2:0 JFIF JPEG cut short": {jpgParts(true, 0xc0, 6300, 6300, "\x01\x02\x03", nil, 0x22, 0x11, 0x11), 2},
	} {
		need := budget(name, tc.raw)
		got := photoSlotsFor(need)
		if need > maxPhotoDecodedBytes {
			got = 0
		}
		if got != tc.slots {
			t.Errorf("%s: %d bytes take %d slots, want %d", name, need, got, tc.slots)
		}
		// A refusal must name the decode budget: every case is within the
		// pixel and side limits, whose messages would mislead here.
		var want error
		if tc.slots == 0 {
			want = errPhotoTooDeep
		}
		if _, err := photoBudget(tc.raw); !errors.Is(err, want) {
			t.Errorf("%s: photoBudget = %v, want %v", name, err, want)
		}
	}

	if cfg, _, _ := image.DecodeConfig(bytes.NewReader(png(16, 6, 1))); cfg.ColorModel != color.NRGBA64Model {
		t.Fatalf("16-bit RGBA header decodes as %v", cfg.ColorModel)
	}
	if _, err := processPhoto(png(16, 6, 1)); !errors.Is(err, errPhotoTooDeep) {
		t.Errorf("16-bit interlaced 39.7 MP PNG: processPhoto = %v, want errPhotoTooDeep", err)
	}
	if got := pngLayout(png(8, 6, 0)[:40]); got != pngWorstCase {
		t.Errorf("a chunk list cut short counted as %+v, not the worst case", got)
	}
	if _, ok := jpegHeaders(jpg(0xc0, 6300, 6300, "\x01", 0x11)[:12]); ok {
		t.Error("a frame header cut short was read")
	}
	// The re-encode cannot write a side of 65,536 px; such a file is refused
	// before it takes a slot, by the side limit unless it is also over the
	// pixel cap. The widest admitted one counts both scanlines.
	if _, err := photoBudget(pngSized(nil, 65536, 1, 8, 6, 0)); !errors.Is(err, errPhotoTooWide) {
		t.Errorf("65,536 px wide PNG: photoBudget = %v, want errPhotoTooWide", err)
	}
	if _, err := photoBudget(pngSized(nil, 1, 65536, 8, 6, 0)); !errors.Is(err, errPhotoTooWide) {
		t.Errorf("65,536 px high PNG: photoBudget = %v, want errPhotoTooWide", err)
	}
	if _, err := photoBudget(pngSized(nil, 65536, 1000, 8, 6, 0)); !errors.Is(err, errPhotoTooLarge) {
		t.Errorf("65,536 x 1,000 PNG: photoBudget = %v, want errPhotoTooLarge", err)
	}
	if got, want := budget("65,535 px wide RGBA PNG", pngSized(nil, 65535, 1, 8, 6, 0)), int64(65535*4+2*(1+65535*4)); got != want {
		t.Errorf("65,535 px wide RGBA PNG counted as %d bytes, want %d (image + two scanlines)", got, want)
	}
	if got := decodedBytesPerPixel(color.ModelFunc(func(c color.Color) color.Color { return c })); got != 8 {
		t.Errorf("unknown color model counted as %d bytes per pixel, want the worst case 8", got)
	}
}

// TestParseGermanDecimalRejectsOverlongInput pins the cost guard in
// parseGermanDecimal. big.Int's base-10 parse is superlinear — a megabyte of
// digits, which limitBody permits in one field, takes seconds of CPU.
func TestParseGermanDecimalRejectsOverlongInput(t *testing.T) {
	if got := parseGermanDecimal(strings.Repeat("9", maxDecimalLen+1)); !got.IsZero() {
		t.Errorf("over-long input parsed to %s, want 0", got)
	}
	// A number a person could actually type still parses.
	if got := parseGermanDecimal("1234,56"); got.String() != "1234.56" {
		t.Errorf("ordinary input = %s, want 1234.56", got)
	}
	// A megabyte rather than a merely-too-long string: that is what limitBody
	// permits in one field, and it is the input whose parse costs seconds. Asserting
	// the RESULT rather than the elapsed time keeps this deterministic — remove the
	// guard and this input parses to a very large number instead of zero, so the
	// check still fails, without a wall-clock threshold that a loaded runner could
	// trip on its own.
	if got := parseGermanDecimal(strings.Repeat("9", 1_000_000)); !got.IsZero() {
		t.Errorf("a megabyte of digits parsed to a value, want 0 — the length guard is gone")
	}
}

// TestParseGermanDecimalRejectsScientificNotation covers what the length cap
// cannot: an exponent is short enough to pass every size check and still make the
// value ruinously expensive to touch. Measured on decimal v1.4.0 at exponent 1e6 —
// Round(2) 60 ms, String() 207 ms, GreaterThan() 58 ms — and the exponent is an
// int32, so twelve characters reach 1e2147483647.
func TestParseGermanDecimalRejectsScientificNotation(t *testing.T) {
	for _, in := range []string{"1e1000000", "1E1000000", "1e100", "-2.5e9", "1,5e6"} {
		// Never render the value itself: if the guard is gone, `got` is a number
		// with a million digits and the failure message alone would be megabytes.
		if got := parseGermanDecimal(in); !got.IsZero() {
			t.Errorf("parseGermanDecimal(%q) parsed to a value with exponent %d, want 0", in, got.Exponent())
		}
	}
	// Ordinary numbers, including the German comma, must still parse.
	for in, want := range map[string]string{"1234,56": "1234.56", "0,5": "0.5", "-40": "-40", "7": "7"} {
		if got := parseGermanDecimal(in); got.String() != want {
			t.Errorf("parseGermanDecimal(%q) = %s, want %s", in, got, want)
		}
	}
}
