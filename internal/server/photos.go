package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"

	// Register decoders for the formats a phone camera produces. Decoding into a
	// plain image.Image and re-encoding as JPEG drops all EXIF metadata (the
	// stripping is a side effect of not carrying it through image.Image). The
	// orientation is applied before (uprightImage).
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
)

const (
	// maxPhotoUpload caps the raw upload size read for a booking photo.
	maxPhotoUpload = 12 << 20 // 12 MiB
	// maxPhotoPixels rejects absurdly large images BEFORE a full decode, so a
	// crafted header can't drive a huge allocation (a 12 MiB JPEG can otherwise
	// decode to hundreds of MB). 40 MP covers any real phone camera.
	maxPhotoPixels = 40_000_000
	// maxConcurrentPhotoDecodes bounds how many uploads may be decoding at once.
	// The per-pixel cap above limits ONE decode, not the sum of them: at 40 MP a
	// JPEG decodes to ~60 MB (YCbCr 4:2:0) and a PNG to ~160 MB (RGBA), so a
	// handful of simultaneous uploads can exceed the container's 768 MB memory
	// limit and get the process OOM-killed — taking every other request with it.
	// Two slots of photoSlotBytes keep the worst case near 320 MB, leaving room
	// for the ~15 MB baseline and everything else in flight. A decode whose peak
	// exceeds one slot takes both and runs alone.
	maxConcurrentPhotoDecodes = 2
	// photoSlotBytes is the decoder memory one slot stands for: a 40 MP RGBA
	// image plus slack for scanline buffers and decoder bookkeeping.
	photoSlotBytes = maxPhotoPixels*4 + 2<<20
	// photoSlotWait is how long an upload waits for a free decode slot before
	// giving up. Long enough to queue behind a slow decode, short enough that the
	// user gets an answer rather than a hung request.
	photoSlotWait = 30 * time.Second
	// photoUploadDeadline is the write deadline for one multi-photo upload: every
	// file may wait photoSlotWait for a decode slot and then decode, plus slack
	// for the body read and the database writes.
	photoUploadDeadline = maxPhotosPerUpload*(photoSlotWait+15*time.Second) + time.Minute
)

// acquirePhotoSlots blocks until n decode slots are free, the caller's request
// is canceled, or photoSlotWait elapses. Release with releasePhotoSlots. The
// semaphore grants waiters in order, so a decode that needs both slots is not
// starved by a stream of single-slot ones.
//
// Only New() creates the semaphore; a Server built literally (as tests do) has
// none and runs unbounded.
func (s *Server) acquirePhotoSlots(ctx context.Context, n int64) error {
	if s.photoSlots == nil {
		return nil
	}
	wait, cancel := context.WithTimeout(ctx, photoSlotWait)
	defer cancel()
	if err := s.photoSlots.Acquire(wait, n); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errPhotoBusy
	}
	return nil
}

func (s *Server) releasePhotoSlots(n int64) {
	if s.photoSlots == nil {
		return
	}
	s.photoSlots.Release(n)
}

// decodePhoto runs processPhoto while holding as many decode slots as the
// image's decoder peak needs, releasing them via defer so a panic inside an
// image decoder cannot leak them and slowly starve every later upload.
func (s *Server) decodePhoto(ctx context.Context, raw []byte) ([]byte, error) {
	need, err := photoBudget(raw)
	if err != nil {
		return nil, err
	}
	slots := photoSlotsFor(need)
	if err := s.acquirePhotoSlots(ctx, slots); err != nil {
		return nil, err
	}
	defer s.releasePhotoSlots(slots)
	return processPhoto(raw)
}

// maxJPEGSide is the longest side image/jpeg can encode.
const maxJPEGSide = 1<<16 - 1

// photoSlotsFor is how many decode slots a decode of need bytes occupies.
func photoSlotsFor(need int64) int64 {
	return max(1, (need+photoSlotBytes-1)/photoSlotBytes)
}

var errPhotoBusy = &photoError{"Gerade werden zu viele Bilder verarbeitet. Bitte in einem Moment erneut versuchen."}

// processPhoto decodes an uploaded image and re-encodes it upright as a JPEG,
// stripping EXIF (GPS etc.) in the process. It rejects non-images and images
// whose declared dimensions are implausibly large before decoding them.
func processPhoto(raw []byte) ([]byte, error) {
	if _, err := photoBudget(raw); err != nil {
		return nil, err
	}
	img, format, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	if format == "jpeg" {
		if f, _ := jpegHeaders(raw); f.orientation > 1 {
			img = uprightImage{img, f.orientation}
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// uprightImage shows an image the way its EXIF orientation (2 to 8) asks for. It
// maps each pixel as it is read, so turning a photo needs no second image in
// memory and the decode budget holds.
type uprightImage struct {
	image.Image
	orientation int
}

// sideways reports whether the stored rows are the columns of the photo.
func (u uprightImage) sideways() bool { return u.orientation >= 5 }

func (u uprightImage) Bounds() image.Rectangle {
	size := u.Image.Bounds().Size()
	if u.sideways() {
		size.X, size.Y = size.Y, size.X
	}
	return image.Rectangle{Max: size}
}

func (u uprightImage) At(x, y int) color.Color {
	if u.sideways() {
		x, y = y, x
	}
	stored := u.Image.Bounds()
	switch u.orientation {
	case 2, 3, 7, 8:
		x = stored.Dx() - 1 - x
	}
	switch u.orientation {
	case 3, 4, 6, 7:
		y = stored.Dy() - 1 - y
	}
	return u.Image.At(stored.Min.X+x, stored.Min.Y+y)
}

// exifOrientation returns the orientation (1 to 8) that a camera noted in the
// metadata of its picture, or 0 if there is none to be read.
func exifOrientation(exif []byte) int {
	tiff, ok := bytes.CutPrefix(exif, []byte("Exif\x00\x00"))
	if !ok || len(tiff) < 8 {
		return 0
	}
	var order binary.ByteOrder
	switch string(tiff[:4]) {
	case "II*\x00":
		order = binary.LittleEndian
	case "MM\x00*":
		order = binary.BigEndian
	default:
		return 0
	}
	// The first directory: a count, then 12 bytes per entry (tag, type, number of
	// values, value).
	directory := int64(order.Uint32(tiff[4:]))
	if directory+2 > int64(len(tiff)) {
		return 0
	}
	entries := tiff[directory+2:]
	for n := order.Uint16(tiff[directory:]); n > 0 && len(entries) >= 12; n-- {
		if order.Uint16(entries) == 0x0112 {
			const short = 3 // a 16-bit number
			if v := order.Uint16(entries[8:]); order.Uint16(entries[2:]) == short && order.Uint32(entries[4:]) == 1 && v <= 8 {
				return int(v)
			}
			return 0
		}
		entries = entries[12:]
	}
	return 0
}

// photoBudget reads only the image header and returns the decoder memory a
// full decode will hold at its peak, refusing images whose dimensions or peak
// exceed the limits.
func photoBudget(raw []byte) (int64, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return 0, err
	}
	// Validate non-positive dimensions and use 64-bit math to prevent overflow.
	pixels := int64(cfg.Width) * int64(cfg.Height)
	if cfg.Width <= 0 || cfg.Height <= 0 || pixels > maxPhotoPixels {
		return 0, errPhotoTooLarge
	}
	// The re-encode cannot write a side of 65,536 px or more; refuse such a
	// file before it takes a decode slot rather than after decoding it, and say
	// which limit it hit: it can be far below the pixel cap.
	if cfg.Width > maxJPEGSide || cfg.Height > maxJPEGSide {
		return 0, errPhotoTooWide
	}
	// The pixel cap alone does not bound memory: a 16-bit PNG decodes to 8 bytes
	// per pixel and a progressive JPEG keeps every coefficient block besides its
	// pixels, and such a file can be a fraction of a megabyte on disk.
	need := photoDecodeBytes(raw, cfg, format)
	if need > maxPhotoDecodedBytes {
		return 0, errPhotoTooDeep
	}
	return need, nil
}

var errPhotoTooLarge = &photoError{"Bild zu groß (max. 40 Megapixel). Bitte kleiner aufnehmen."}

var errPhotoTooWide = &photoError{"Bild zu breit oder zu hoch (max. 65.535 Pixel pro Seite). Bitte kleiner aufnehmen."}

var errPhotoTooDeep = &photoError{"Bild zu groß für die Verarbeitung. Bitte als JPEG oder kleiner speichern."}

// maxPhotoDecodedBytes caps the memory ONE decode may take: every decode slot,
// so the largest admitted image decodes alone.
const maxPhotoDecodedBytes = maxConcurrentPhotoDecodes * photoSlotBytes

// photoDecodeBytes is the storage the standard decoder holds at its peak for
// this image, read from the file's own headers: not only the image it returns
// but the buffers it holds alongside.
func photoDecodeBytes(raw []byte, cfg image.Config, format string) int64 {
	switch format {
	case "png":
		return pngPeakBytes(raw, cfg)
	case "jpeg":
		return jpegPeakBytes(raw, cfg)
	}
	return int64(cfg.Width) * int64(cfg.Height) * decodedBytesPerPixel(cfg.ColorModel)
}

// pngPeakBytes counts the decoded image, the current and previous scanline
// the decoder filters with, and for an interlaced (Adam7) file its last
// half-height pass, which it keeps next to the full image. DecodeConfig
// reports the model before the decoder has seen a tRNS chunk, which widens
// grayscale to NRGBA(64); that is read from the chunks too.
func pngPeakBytes(raw []byte, cfg image.Config) int64 {
	bpp := decodedBytesPerPixel(cfg.ColorModel)
	l := pngLayout(raw)
	if l.transparent {
		switch cfg.ColorModel {
		case color.GrayModel:
			bpp = 4
		case color.Gray16Model:
			bpp = 8
		}
	}
	n := int64(cfg.Width) * int64(cfg.Height) * bpp
	if l.interlaced {
		n += n / 2
	}
	rowBits := l.bitsPerPixel
	if rowBits == 0 {
		rowBits = 64
	}
	return n + 2*(1+(rowBits*int64(cfg.Width)+7)/8)
}

// pngInfo is what the budget needs from a PNG's chunks. bitsPerPixel 0 means
// the header could not be read and counts as the widest format.
type pngInfo struct {
	transparent, interlaced bool
	bitsPerPixel            int64
}

// pngWorstCase is how a PNG counts whose chunks cannot be walked to the image
// data: a malformed file can only be refused, never under-budgeted.
var pngWorstCase = pngInfo{transparent: true, interlaced: true}

// pngLayout reports whether a PNG that DecodeConfig accepted has a tRNS chunk
// before its image data, whether it is interlaced, and its bits per pixel. It
// walks the chunk list from the signature on, as the decoder does (which skips
// unknown chunks, even ahead of IHDR), instead of trusting fixed offsets.
func pngLayout(raw []byte) pngInfo {
	const signature = 8
	var info pngInfo
	sawHeader := false
	for off := signature; off+8 <= len(raw); {
		size := int(binary.BigEndian.Uint32(raw[off:]))
		if size < 0 || size > len(raw)-off-12 {
			break
		}
		data := raw[off+8 : off+8+size]
		switch string(raw[off+4 : off+8]) {
		case "IHDR":
			if size != 13 {
				return pngWorstCase
			}
			sawHeader = true
			info.interlaced = data[12] != 0
			info.bitsPerPixel = int64(data[8]) * pngChannels(data[9])
		case "tRNS":
			info.transparent = true
		case "IDAT":
			if !sawHeader {
				return pngWorstCase
			}
			return info
		}
		off += 12 + size
	}
	return pngWorstCase
}

// pngChannels is the sample count of a PNG color type; an unknown type counts
// as 0, which the budget reads as the widest format.
func pngChannels(colorType byte) int64 {
	switch colorType {
	case 0, 3: // gray, palette index
		return 1
	case 4: // gray + alpha
		return 2
	case 2: // RGB
		return 3
	case 6: // RGBA
		return 4
	}
	return 0
}

// jpegPeakBytes counts what the standard JPEG decoder holds at once: its
// component planes, padded to whole MCUs; for a progressive file, the
// coefficient blocks of every component (64 int32s per 8×8 block), kept until
// the last scan; and for a CMYK or RGB file, the 4-byte-per-pixel image it
// converts into while the planes are still live. Headers it cannot read count
// as the widest case: four full-resolution progressive components converted
// to CMYK.
func jpegPeakBytes(raw []byte, cfg image.Config) int64 {
	pixels := int64(cfg.Width) * int64(cfg.Height)
	f, ok := jpegHeaders(raw)
	if !ok {
		return pixels * (4 + 4*4*4 + 4)
	}
	maxH, maxV := 1, 1
	for _, c := range f.comps {
		maxH, maxV = max(maxH, c.h), max(maxV, c.v)
	}
	mxx := int64((f.width + 8*maxH - 1) / (8 * maxH))
	myy := int64((f.height + 8*maxV - 1) / (8 * maxV))
	block := 64 * mxx * myy // one 8×8 block per MCU, per unit of sampling factor
	luma := block * int64(maxH*maxV)
	var planes, coeffs int64
	for i, c := range f.comps {
		size := block * int64(c.h*c.v)
		coeffs += 4 * size
		switch {
		case i == 0 || len(f.comps) == 1:
			planes += luma
		case i < 3 && f.flex(maxH, maxV):
			planes += luma // non-standard subsampling decodes chroma at full size
		default:
			planes += size
		}
	}
	n := planes
	if f.progressive {
		n += coeffs
	}
	// Not cfg.ColorModel: DecodeConfig stops at the first scan, the full decode
	// converts by the markers it has seen at the end of the image.
	if len(f.comps) == 4 || f.convertsToRGB() {
		n += 4 * pixels
	}
	return n
}

// jpegComponent is one component's identifier and sampling factors.
type jpegComponent struct {
	id   byte
	h, v int
}

// jpegInfo is what the decoder sizes its buffers by: the start-of-frame
// header, and the markers that decide whether a three-component file is
// converted to RGB. complete reports that the walk reached the end of the
// image; the color markers of an unread tail are unknown. orientation is the
// first one noted (exifOrientation), which the decoder ignores.
type jpegInfo struct {
	progressive   bool
	width, height int
	comps         []jpegComponent
	jfif          bool
	adobe         bool
	adobeRGB      bool
	complete      bool
	orientation   int
}

// convertsToRGB mirrors the decoder's choice, which it makes after the last
// scan: DecodeConfig stops at the first scan and can miss an Adobe marker
// placed between scans. A tail the walk could not read counts as converting.
func (f jpegInfo) convertsToRGB() bool {
	if len(f.comps) != 3 {
		return false
	}
	// An unread tail can still hold an APP0 that clears JFIF or an Adobe
	// marker that selects RGB, so a walk that stopped early counts as RGB.
	if !f.complete {
		return true
	}
	if f.jfif {
		return false
	}
	return (f.adobe && f.adobeRGB) || (f.comps[0].id == 'R' && f.comps[1].id == 'G' && f.comps[2].id == 'B')
}

// flex reports whether the decoder stores Cb and Cr at full resolution, as it
// does for any subsampling other than the standard YCbCr ratios.
func (f jpegInfo) flex(maxH, maxV int) bool {
	if len(f.comps) < 3 {
		return false
	}
	y, cb, cr := f.comps[0], f.comps[1], f.comps[2]
	if cb.h != cr.h || cb.v != cr.v || y.h != maxH || y.v != maxV || maxH%cb.h != 0 || maxV%cb.v != 0 {
		return true
	}
	switch (maxH/cb.h)<<4 | maxV/cb.v {
	case 0x11, 0x12, 0x21, 0x22, 0x41, 0x42:
		return false
	}
	return true
}

// jpegHeaders walks a JPEG's markers to the end of the image as the decoder
// does: fill bytes, stray non-marker bytes and standalone markers are skipped,
// every other segment by its length, and a scan's entropy-coded data up to the
// next real marker. It reads the start-of-frame segment the decoder accepts
// (baseline, extended or progressive), the JFIF and Adobe markers, and the EXIF
// orientation; like the decoder, a later APP0 or APP14 overrides an earlier one.
// ok is false if no frame header was found.
func jpegHeaders(raw []byte) (info jpegInfo, ok bool) {
	if len(raw) < 2 || raw[0] != 0xff || raw[1] != 0xd8 {
		return info, false
	}
	frame := false
	for off := 2; off+1 < len(raw); {
		if raw[off] != 0xff {
			off++
			continue
		}
		marker := raw[off+1]
		switch {
		case marker == 0xff:
			off++
			continue
		case marker == 0x00, marker >= 0xd0 && marker <= 0xd7:
			off += 2
			continue
		case marker == 0xd9:
			info.complete = true
			return info, frame
		}
		if off+4 > len(raw) {
			break
		}
		size := int(binary.BigEndian.Uint16(raw[off+2:]))
		if size < 2 || off+2+size > len(raw) {
			break
		}
		seg := raw[off+4 : off+2+size]
		switch {
		case marker >= 0xc0 && marker <= 0xc2 && !frame:
			if info, ok = parseJPEGFrame(info, seg, marker == 0xc2); !ok {
				return info, false
			}
			frame = true
		case marker == 0xe0 && len(seg) >= 5:
			info.jfif = string(seg[:5]) == "JFIF\x00"
		case marker == 0xe1 && info.orientation == 0:
			info.orientation = exifOrientation(seg)
		case marker == 0xee && len(seg) >= 12 && string(seg[:5]) == "Adobe":
			info.adobe, info.adobeRGB = true, seg[11] == 0
		}
		off += 2 + size
		if marker == 0xda {
			// Entropy-coded data: a 0xff is a marker only when followed by
			// something other than a stuffed zero, a restart marker or fill.
			for off+1 < len(raw) && (raw[off] != 0xff || raw[off+1] == 0x00 || raw[off+1] == 0xff ||
				(raw[off+1] >= 0xd0 && raw[off+1] <= 0xd7)) {
				off++
			}
		}
	}
	return info, frame
}

func parseJPEGFrame(f jpegInfo, seg []byte, progressive bool) (jpegInfo, bool) {
	f.progressive = progressive
	if len(seg) < 6 {
		return f, false
	}
	n := int(seg[5])
	if (n != 1 && n != 3 && n != 4) || len(seg) < 6+3*n {
		return f, false
	}
	f.height = int(binary.BigEndian.Uint16(seg[1:]))
	f.width = int(binary.BigEndian.Uint16(seg[3:]))
	for i := range n {
		hv := seg[7+3*i]
		h, v := int(hv>>4), int(hv&0x0f)
		if n == 1 {
			h, v = 1, 1 // a single component is never subsampled
		}
		if h < 1 || h > 4 || v < 1 || v > 4 {
			return f, false
		}
		f.comps = append(f.comps, jpegComponent{id: seg[6+3*i], h: h, v: v})
	}
	return f, true
}

// decodedBytesPerPixel is the in-memory size per pixel of the image type the
// standard decoders return for a color model. Unknown models count as the
// largest (8 bytes), so a new decoder can only be refused, never under-budgeted.
func decodedBytesPerPixel(m color.Model) int64 {
	switch m {
	case color.GrayModel:
		return 1
	case color.Gray16Model:
		return 2
	case color.YCbCrModel:
		return 3 // 4:4:4 worst case; subsampled JPEGs need less
	case color.RGBAModel, color.NRGBAModel, color.CMYKModel, color.NYCbCrAModel:
		return 4
	case color.RGBA64Model, color.NRGBA64Model:
		return 8
	}
	if _, ok := m.(color.Palette); ok {
		return 1
	}
	return 8
}

type photoError struct{ msg string }

func (e *photoError) Error() string { return e.msg }

// handleEntryPhotoUpload attaches a re-encoded photo to a booking.
func (s *Server) handleEntryPhotoUpload(w http.ResponseWriter, r *http.Request) {
	s.handleBookingPhotoUpload(w, r, false)
}

// handleLedgerPhotoUpload uses the same decoder and limits for incoming evidence.
func (s *Server) handleLedgerPhotoUpload(w http.ResponseWriter, r *http.Request) {
	s.handleBookingPhotoUpload(w, r, true)
}

// photoBooking resolves a source-qualified booking for shared receipt controls.
func (s *Server) photoBooking(r *http.Request, id int64, ledger bool) (*models.Entry, error) {
	if !ledger {
		return s.store.GetEntry(r.Context(), id)
	}
	yearID, neighborID, posting, err := s.store.GetLedgerEntry(r.Context(), id)
	if err != nil {
		return nil, err
	}
	if posting.Booking == nil || posting.TransferID != "" {
		return nil, store.ErrNotFound
	}
	return &models.Entry{ID: id, NeighborID: neighborID, BillingYearID: yearID}, nil
}

// photoRoute keeps identical IDs from the two source tables unambiguous.
func photoRoute(ledger bool, id int64) string {
	if ledger {
		return "/ledger/" + itoa64(id)
	}
	return "/entries/" + itoa64(id)
}

// handleBookingPhotoUpload shares image validation for both accounting directions.
func (s *Server) handleBookingPhotoUpload(w http.ResponseWriter, r *http.Request, ledger bool) {
	entryID, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	entry, err := s.photoBooking(r, entryID, ledger)
	if err != nil {
		s.notFound(w, r)
		return
	}
	// Receipt photos are evidence for the booking: once its year is closed or the
	// invoice is festgeschrieben, the booking is frozen and its attachments can't
	// change either (same guard the edit/void handlers use).
	if !s.entryYearOpen(w, r, entry, "Das Abrechnungsjahr ist abgeschlossen – Belege können nicht mehr geändert werden.") {
		return
	}
	// Up to maxPhotosPerUpload decodes, each of which may first queue up to
	// photoSlotWait for a slot, do not fit the server's global 30 s
	// WriteTimeout. Past it the photos still commit but the 303 is dropped, and
	// the operator, seeing an error, uploads the same receipts again. The
	// deadline is absolute, so it is extended before the body is even parsed.
	extendWriteDeadline(w, photoUploadDeadline)
	if err := r.ParseMultipartForm(maxPhotoUpload); err != nil {
		s.setFlash(w, r, "error", "Upload zu groß oder ungültig.")
		redirect(w, r, photoRoute(ledger, entryID)+"/edit")
		return
	}
	defer func() { _ = r.MultipartForm.RemoveAll() }()
	back := photoRoute(ledger, entryID) + "/edit"
	// Several files per round-trip (Ausbaukarte 75): a Wiegeschein is rarely a
	// single page. Each is decoded and stored on its own, so one unreadable
	// image does not discard the ones that were fine — it is reported instead.
	files := r.MultipartForm.File["photo"]
	if len(files) == 0 {
		s.setFlash(w, r, "error", "Bitte ein Bild wählen.")
		redirect(w, r, back)
		return
	}
	// Anything over the cap is reported, never silently dropped: the operator
	// picked those files and would otherwise read "10 Foto(s) angehängt" and
	// believe the Wiegeschein was complete.
	dropped := 0
	if len(files) > maxPhotosPerUpload {
		dropped = len(files) - maxPhotosPerUpload
		files = files[:maxPhotosPerUpload]
	}
	added, failed, duplicates := 0, 0, 0
	lastMsg := ""
	// auditAdded writes the § 132 trail for what is stored so far. It runs on
	// the normal path and before an early error return alike: each photo
	// commits on its own, so an error on file k must not leave files 1..k-1
	// stored without a trace.
	auditAdded := func() {
		if added > 0 {
			s.audit(r, "photo_add", photoAuditSource(ledger), entryID, fmt.Sprintf("%s · %d Foto(s)", s.neighborName(r, entry.NeighborID), added))
		}
	}
	for _, fh := range files {
		file, err := fh.Open()
		if err != nil {
			failed++
			continue
		}
		raw, err := io.ReadAll(io.LimitReader(file, maxPhotoUpload))
		_ = file.Close()
		if err != nil {
			auditAdded()
			s.serverError(w, r.URL.Path, err)
			return
		}
		// Bound concurrent decodes: this is the one request path that can allocate
		// hundreds of MB, and nothing else caps how many run at once.
		img, perr := s.decodePhoto(r.Context(), raw)
		if perr != nil {
			failed++
			lastMsg = "Kein gültiges Bild."
			if pe, ok := perr.(*photoError); ok {
				lastMsg = pe.msg
			}
			continue
		}
		addPhoto := s.store.AddEntryPhoto
		if ledger {
			addPhoto = s.store.AddLedgerPhoto
		}
		if _, err := addPhoto(r.Context(), entryID, img, "image/jpeg"); errors.Is(err, store.ErrDuplicatePhoto) {
			// A retry of an upload whose response was lost: already stored.
			duplicates++
			continue
		} else if err != nil {
			auditAdded()
			s.serverError(w, r.URL.Path, err)
			return
		}
		added++
	}
	auditAdded()
	if r.Header.Get("X-Treckrr-Share-Upload") == "1" {
		complete := failed == 0 && dropped == 0 && added+duplicates == len(files)
		w.Header().Set("Content-Type", "application/json")
		if !complete {
			w.WriteHeader(http.StatusUnprocessableEntity)
		}
		_ = json.NewEncoder(w).Encode(struct {
			Uploaded bool `json:"uploaded"`
		}{complete})
		return
	}
	over := ""
	if dropped > 0 {
		over = fmt.Sprintf(" %d weitere(s) Bild(er) über dem Limit von %d wurden nicht übernommen — bitte einzeln nachreichen.",
			dropped, maxPhotosPerUpload)
	}
	if duplicates > 0 {
		over += fmt.Sprintf(" %d Bild(er) waren bereits an dieser Buchung und wurden nicht doppelt gespeichert.", duplicates)
	}
	switch {
	case added == 0 && failed == 0 && duplicates > 0:
		s.setFlash(w, r, "info", strings.TrimSpace(over))
	case added == 0:
		s.setFlash(w, r, "error", orDefault(lastMsg, "Kein gültiges Bild.")+over)
	case failed > 0 || dropped > 0 || duplicates > 0:
		msg := fmt.Sprintf("%d Foto(s) angehängt.", added)
		if failed > 0 {
			msg = fmt.Sprintf("%d Foto(s) angehängt, %d abgelehnt: %s", added, failed, lastMsg)
		}
		s.setFlash(w, r, "info", msg+over)
	default:
		s.setFlash(w, r, "success", fmt.Sprintf("%d Foto(s) angehängt.", added))
	}
	redirect(w, r, back)
}

// handleEntryPhotoServe streams a stored photo (scoped to its booking).
func (s *Server) handleEntryPhotoServe(w http.ResponseWriter, r *http.Request) {
	s.handleBookingPhotoServe(w, r, false)
}

// handleLedgerPhotoServe serves incoming evidence within its source namespace.
func (s *Server) handleLedgerPhotoServe(w http.ResponseWriter, r *http.Request) {
	s.handleBookingPhotoServe(w, r, true)
}

// handleBookingPhotoServe retains authenticated no-store caching for evidence.
func (s *Server) handleBookingPhotoServe(w http.ResponseWriter, r *http.Request, ledger bool) {
	entryID, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	photoID, err := formInt64FromPath(r, "pid")
	if err != nil {
		s.notFound(w, r)
		return
	}
	getPhoto := s.store.GetEntryPhoto
	if ledger {
		getPhoto = s.store.GetLedgerPhoto
	}
	img, ct, err := getPhoto(r.Context(), entryID, photoID)
	if err != nil {
		s.notFound(w, r)
		return
	}
	w.Header().Set("Content-Type", ct)
	// Keep s.auth's Cache-Control: no-store — a receipt is sensitive, per-user
	// content and must not linger in the browser cache (recoverable via the back
	// button after logout, or on a shared machine). Don't override it here.
	_, _ = w.Write(img)
}

// handleEntryPhotoDelete removes a photo from a booking.
func (s *Server) handleEntryPhotoDelete(w http.ResponseWriter, r *http.Request) {
	s.handleBookingPhotoDelete(w, r, false)
}

// handleLedgerPhotoDelete applies the same immutability rules to incoming photos.
func (s *Server) handleLedgerPhotoDelete(w http.ResponseWriter, r *http.Request) {
	s.handleBookingPhotoDelete(w, r, true)
}

// handleBookingPhotoDelete removes only evidence owned by this source and booking.
func (s *Server) handleBookingPhotoDelete(w http.ResponseWriter, r *http.Request, ledger bool) {
	entryID, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	photoID, err := formInt64FromPath(r, "pid")
	if err != nil {
		s.notFound(w, r)
		return
	}
	entry, err := s.photoBooking(r, entryID, ledger)
	if err != nil {
		s.notFound(w, r)
		return
	}
	// Same immutability guard as upload: no removing evidence from a frozen booking.
	if !s.entryYearOpen(w, r, entry, "Das Abrechnungsjahr ist abgeschlossen – Belege können nicht mehr geändert werden.") {
		return
	}
	deletePhoto := s.store.DeleteEntryPhoto
	if ledger {
		deletePhoto = s.store.DeleteLedgerPhoto
	}
	if err := deletePhoto(r.Context(), entryID, photoID); errors.Is(err, store.ErrNotFound) {
		s.setFlash(w, r, "info", "Dieses Foto ist nicht mehr vorhanden.")
	} else if err != nil {
		slog.Error("photo delete failed", "source", photoAuditSource(ledger), "booking", entryID, "err", sanitizeLog(err.Error()))
		s.setFlash(w, r, "error", "Löschen fehlgeschlagen.")
	} else {
		s.audit(r, "photo_delete", photoAuditSource(ledger), entryID, s.neighborName(r, entry.NeighborID)+" · Foto entfernt")
		s.setFlash(w, r, "success", "Foto entfernt.")
	}
	redirect(w, r, photoRoute(ledger, entryID)+"/edit")
}

// photoAuditSource distinguishes evidence events from different booking tables.
func photoAuditSource(ledger bool) string {
	if ledger {
		return "ledger"
	}
	return "entry"
}

// maxPhotosPerUpload bounds one multi-file upload. Each photo is decoded and
// re-encoded, so an unbounded set is an easy way to tie up the decode budget.
const maxPhotosPerUpload = 10

// orDefault returns s, or fallback when s is empty.
func orDefault(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}
