package server

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/d0linger/treckrr/internal/auth"
	"github.com/d0linger/treckrr/internal/store"
)

// Operator side of the portal link: create, revoke and show once. A portal
// link belongs to the neighbor, not to a billing year, so its card on the
// account page carries the year only to return to the same view.
const (
	portalOnceCookie  = "treckrr_nachbar_once"
	portalQRCookie    = "treckrr_nachbar_qr"
	portalDefaultDays = 90
)

// portalDayOptions are the validities offered for a portal link. They are
// longer than those of a single document, because the link is meant to stay
// with the neighbor over the season.
var portalDayOptions = []int{30, 90, 365}

func portalDays(v string) int {
	for _, days := range portalDayOptions {
		if v == strconv.Itoa(days) {
			return days
		}
	}
	return portalDefaultDays
}

// portalAccountURL is the account page anchor holding the portal link card.
func portalAccountURL(r *http.Request, neighborID int64) string {
	target := "/neighbors/" + itoa64(neighborID)
	if id, err := strconv.ParseInt(r.URL.Query().Get("year"), 10, 64); err == nil && id > 0 {
		target += "?year=" + itoa64(id)
	}
	return target + "#nachbarportal"
}

// portalRights names what a link allows, for the audit trail and the link list.
func portalRights(p store.PortalPermissions) string {
	rights := []string{"Lesen und Rückmelden"}
	if p.Jobs {
		rights = append(rights, "Arbeit anfragen")
	}
	if p.Usage {
		rights = append(rights, "Nutzung melden")
	}
	if p.Contact {
		rights = append(rights, "Kontaktdaten vorschlagen")
	}
	return strings.Join(rights, ", ")
}

// handlePortalShareCreate mints a portal link for one neighbor.
func (s *Server) handlePortalShareCreate(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	neighbor, err := s.store.GetNeighbor(r.Context(), id)
	if s.lookupFailed(w, r, "portal share: neighbor", err) {
		return
	}
	days := portalDays(trimmed(r, "days"))
	perms := store.PortalPermissions{
		Jobs: r.FormValue("allow_jobs") == "1", Contact: r.FormValue("allow_contact") == "1",
		Usage: r.FormValue("allow_usage") == "1",
	}
	raw, err := auth.NewToken()
	if err != nil {
		s.serverError(w, "portal share: token", err)
		return
	}
	expires := time.Now().Add(time.Duration(days) * 24 * time.Hour)
	createdBy := ""
	if u := userFromCtx(r); u != nil {
		createdBy = u.Username
	}
	_, err = s.store.CreatePortalShare(r.Context(), store.HashToken(raw), neighbor.ID, expires, perms, createdBy)
	switch {
	case errors.Is(err, store.ErrNeighborAnonymized), errors.Is(err, store.ErrNotFound):
		s.setFlash(w, r, "error", "Für diesen Nachbarn kann kein Portal-Link erzeugt werden.")
		redirect(w, r, portalAccountURL(r, neighbor.ID))
		return
	case err != nil:
		s.serverError(w, "portal share: store", err)
		return
	}
	s.audit(r, "portal_share", "neighbor", neighbor.ID,
		neighbor.Name+" · Nachbarportal gültig "+strconv.Itoa(days)+" Tage (bis "+expires.Format("02.01.2006")+") · "+portalRights(perms))
	// The raw token never enters a URL: one render of the account page shows it.
	s.setCookie(w, r, &http.Cookie{Name: portalOnceCookie, Value: raw, MaxAge: 60})
	s.setCookie(w, r, &http.Cookie{Name: portalQRCookie, Value: raw, MaxAge: 300})
	redirect(w, r, portalAccountURL(r, neighbor.ID))
}

// handlePortalShareRevoke deletes one portal link of the neighbor.
func (s *Server) handlePortalShareRevoke(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	shareID := formInt64(r, "share_id")
	if shareID <= 0 {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	revoked, err := s.store.RevokePortalShare(r.Context(), shareID, id)
	if err != nil {
		s.serverError(w, "portal share revoke", err)
		return
	}
	if revoked {
		s.audit(r, "portal_share_revoke", "neighbor", id, s.neighborName(r, id)+" · Nachbarportal-Link gelöscht")
		s.setFlash(w, r, "success", "Nachbarportal-Link gelöscht — er ist ab sofort ungültig.")
	} else {
		s.setFlash(w, r, "info", "Der Link war bereits gelöscht oder abgelaufen.")
	}
	redirect(w, r, portalAccountURL(r, id))
}

// handlePortalShareQR renders the freshly created link as a QR code without
// the raw token appearing in this endpoint's URL or access log.
func (s *Server) handlePortalShareQR(w http.ResponseWriter, r *http.Request) {
	token, ok := s.shareQRToken(r, portalQRCookie)
	if !ok {
		s.notFound(w, r)
		return
	}
	_, ok, err := s.store.PortalShareNeighbor(r.Context(), store.HashToken(token))
	if err != nil {
		s.serverError(w, "portal share qr: link", err)
		return
	}
	if !ok {
		s.notFound(w, r)
		return
	}
	png, err := qrPNG(s.absoluteURL(r, "/s/nachbar/"+token))
	if err != nil {
		s.serverError(w, "portal share qr", err)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(png)
}

// portalEventView is one access-log line on the account page.
type portalEventView struct {
	Label     string
	CreatedAt time.Time
}

// portalShareView is one active link on the account page.
type portalShareView struct {
	store.PortalShare
	Rights string
}

// portalShareData adds the portal card to the account page: the neighbor's
// undecided requests for everyone, and for writers the active links, the
// access log and the one-time raw link.
func (s *Server) portalShareData(w http.ResponseWriter, r *http.Request, data pageData, neighborID int64) error {
	requests, err := s.store.ListPortalRequests(r.Context(), store.PortalRequestFilter{NeighborID: neighborID, Limit: 50})
	if err != nil {
		return err
	}
	data["PortalRequests"] = len(requests)
	user := userFromCtx(r)
	if user == nil || !user.CanWrite() {
		return nil
	}
	shares, err := s.store.ListPortalShares(r.Context(), neighborID)
	if err != nil {
		return err
	}
	views := make([]portalShareView, 0, len(shares))
	for _, share := range shares {
		views = append(views, portalShareView{PortalShare: share, Rights: portalRights(share.PortalPermissions)})
	}
	data["PortalShares"] = views
	data["PortalDayOptions"], data["PortalDefaultDays"] = portalDayOptions, portalDefaultDays
	events, err := s.store.ListPortalEvents(r.Context(), neighborID, 12)
	if err != nil {
		return err
	}
	eventViews := make([]portalEventView, 0, len(events))
	for _, event := range events {
		eventViews = append(eventViews, portalEventView{Label: portalEventLabel(event.Event), CreatedAt: event.CreatedAt})
	}
	data["PortalEvents"] = eventViews
	// A failed lookup keeps the cookie, so reloading shows the link.
	token, err := s.onceCookieToken(w, r, portalOnceCookie, func(token string) (bool, error) {
		owner, ok, err := s.store.PortalShareNeighbor(r.Context(), store.HashToken(token))
		return ok && owner == neighborID, err
	})
	if err != nil {
		return err
	}
	if token != "" {
		data["PortalShareToken"], data["PortalShareURL"] = token, s.absoluteURL(r, "/s/nachbar/"+token)
		data["PortalShareQRKey"] = shareQRKey(token)
	}
	return nil
}

// portalEventLabel is the German name of an access-log event.
func portalEventLabel(event string) string {
	switch event {
	case "access":
		return "Portal geöffnet"
	case "download":
		return "Dokument geladen"
	case "request":
		return "Anfrage gesendet"
	case "reply":
		return "Antwort gesendet"
	case "confirm":
		return "Stand bestätigt"
	case "dispute":
		return "Einwand gemeldet"
	default:
		return event
	}
}
