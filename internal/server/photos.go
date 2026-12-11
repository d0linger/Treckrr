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
	"net/http"
	"strings"
	"time"

	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"

	// Register decoders for the formats a phone camera produces. Decoding into a
	// plain image.Image and re-encoding as JPEG drops all EXIF metadata (the
	// stripping is a side effect of not carrying it through image.Image).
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
	// Two slots keep the worst case near 320 MB, leaving room for the ~15 MB
	// baseline and everything else in flight.
	maxConcurrentPhotoDecodes = 2
	// photoSlotWait is how long an upload waits for a free decode slot before
	// giving up. Long enough to queue behind a slow decode, short enough that the
	// user gets an answer rather than a hung request.
	photoSlotWait = 30 * time.Second
	// photoUploadDeadline is the write deadline for one multi-photo upload: every
	// file may wait photoSlotWait for a decode slot and then decode, plus slack
	// for the body read and the database writes.
	photoUploadDeadline = maxPhotosPerUpload*(photoSlotWait+15*time.Second) + time.Minute
)

// acquirePhotoSlot blocks until a decode slot is free, the caller's request is
// canceled, or photoSlotWait elapses. Release with releasePhotoSlot.
//
// Only New() sizes the channel; a Server built literally (as tests do) has a nil
// one and runs unbounded rather than blocking forever on a nil-channel send.
func (s *Server) acquirePhotoSlot(ctx context.Context) error {
	if s.photoSlots == nil {
		return nil
	}
	t := time.NewTimer(photoSlotWait)
	defer t.Stop()
	select {
	case s.photoSlots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return errPhotoBusy
	}
}

func (s *Server) releasePhotoSlot() {
	if s.photoSlots == nil {
		return
	}
	<-s.photoSlots
}

// decodePhoto runs processPhoto while holding a decode slot, releasing it via
// defer so a panic inside an image decoder cannot leak the slot and slowly
// starve every later upload.
func (s *Server) decodePhoto(ctx context.Context, raw []byte) ([]byte, error) {
	if err := s.acquirePhotoSlot(ctx); err != nil {
		return nil, err
	}
	defer s.releasePhotoSlot()
	return processPhoto(raw)
}

var errPhotoBusy = &photoError{"Gerade werden zu viele Bilder verarbeitet. Bitte in einem Moment erneut versuchen."}

// processPhoto decodes an uploaded image and re-encodes it as a JPEG, stripping
// EXIF (orientation/GPS/etc.) in the process. It rejects non-images and images
// whose declared dimensions are implausibly large before decoding them.
func processPhoto(raw []byte) ([]byte, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	// Validate non-positive dimensions and use 64-bit math to prevent overflow.
	pixels := int64(cfg.Width) * int64(cfg.Height)
	if cfg.Width <= 0 || cfg.Height <= 0 || pixels > maxPhotoPixels {
		return nil, errPhotoTooLarge
	}
	// The pixel cap alone does not bound memory: a 16-bit PNG decodes to 8 bytes
	// per pixel, twice what the decode slots are sized for, and such a file can
	// be a fraction of a megabyte on disk.
	if photoDecodeBytes(raw, cfg, format) > maxPhotoDecodedBytes {
		return nil, errPhotoTooDeep
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

var errPhotoTooLarge = &photoError{"Bild zu groß (max. 40 Megapixel). Bitte kleiner aufnehmen."}

var errPhotoTooDeep = &photoError{"Bild zu groß für die Verarbeitung. Bitte als JPEG oder kleiner speichern."}

// maxPhotoDecodedBytes caps the memory ONE decode may take. It is what the
// concurrency budget above assumes per slot: 40 MP at 4 bytes per pixel.
const maxPhotoDecodedBytes = maxPhotoPixels * 4

// photoDecodeBytes is the pixel storage the standard decoder holds at its peak
// for this image. For PNG, DecodeConfig reports the model before the decoder
// has seen a tRNS chunk, which widens grayscale to NRGBA(64), and an
// interlaced (Adam7) file keeps its last half-height pass next to the full
// image; both are read from the file's own chunks here.
func photoDecodeBytes(raw []byte, cfg image.Config, format string) int64 {
	bpp := decodedBytesPerPixel(cfg.ColorModel)
	n := int64(cfg.Width) * int64(cfg.Height)
	if format != "png" {
		return n * bpp
	}
	transparent, interlaced := pngLayout(raw)
	if transparent {
		switch cfg.ColorModel {
		case color.GrayModel:
			bpp = 4
		case color.Gray16Model:
			bpp = 8
		}
	}
	n *= bpp
	if interlaced {
		n += n / 2
	}
	return n
}

// pngLayout reports whether a PNG that DecodeConfig accepted has a tRNS chunk
// before its image data and whether it is interlaced. It walks the chunk list
// from the signature on, as the decoder does (which skips unknown chunks, even
// ahead of IHDR), instead of trusting fixed offsets. A chunk list it cannot
// walk to the image data counts as both, so a malformed file can only be
// refused, never under-budgeted.
func pngLayout(raw []byte) (transparent, interlaced bool) {
	const signature = 8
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
				return true, true
			}
			sawHeader = true
			interlaced = data[12] != 0
		case "tRNS":
			transparent = true
		case "IDAT":
			if !sawHeader {
				return true, true
			}
			return transparent, interlaced
		}
		off += 12 + size
	}
	return true, true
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
	if err := deletePhoto(r.Context(), entryID, photoID); err != nil {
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
