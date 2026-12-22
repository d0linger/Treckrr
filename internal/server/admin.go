package server

import (
	"errors"
	"log/slog"
	"net/http"
	"net/mail"
	"strings"
	"unicode/utf8"

	"github.com/d0linger/treckrr/internal/auth"
	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"
)

// Input-length ceilings on the admin user endpoints (defense against oversized-
// payload abuse). Username is bounded by code points to match the "Zeichen"
// wording; e-mail by octets, the natural unit for RFC 5321's 254-char limit.
const (
	maxUsernameLen = 100
	maxEmailLen    = 254
)

// A retired account keeps its name for the audit trail, so the list of active
// users may not show who has it.
const msgUsernameTaken = "Dieser Benutzername ist bereits vergeben, eventuell an ein deaktiviertes Konto."

// validRole reports whether the given role string is one of the known roles.
func validRole(role string) bool {
	switch role {
	case models.RoleAdmin, models.RoleEditor, models.RoleViewer:
		return true
	default:
		return false
	}
}

// passwordPolicyError validates a password against the policy and returns a
// German error message, or "" when the password is acceptable.
func passwordPolicyError(pw string) string {
	switch err := auth.ValidatePassword(pw); {
	case errors.Is(err, auth.ErrPasswordTooShort):
		return "Passwort muss mindestens 8 Zeichen haben."
	case errors.Is(err, auth.ErrPasswordTooLong):
		return "Passwort darf höchstens 72 Byte lang sein."
	case errors.Is(err, auth.ErrPasswordComplexity):
		return "Passwort muss Buchstaben und Ziffern enthalten."
	case err != nil:
		return "Passwort ist ungültig."
	default:
		return ""
	}
}

func (s *Server) handleUsers(w http.ResponseWriter, r *http.Request) {
	users, err := s.store.ListUsers(r.Context())
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	data := s.newPage(w, r, "Benutzerverwaltung", "admin")
	data["Users"] = users
	data["Roles"] = []string{models.RoleAdmin, models.RoleEditor, models.RoleViewer}
	policy, err := s.securityPolicy(r.Context())
	if err != nil {
		s.serverError(w, "security policy", err)
		return
	}
	data["Policy"] = policy
	data["GraceOptions"] = []int{0, 3, 7, 14, 30}
	s.render(w, r, "admin", data)
}

func (s *Server) handleUserCreate(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")
	role := r.FormValue("role")
	if !validRole(role) {
		s.setFlash(w, r, "error", "Unbekannte Rolle.")
		redirect(w, r, "/admin/users")
		return
	}
	if username == "" {
		s.setFlash(w, r, "error", "Benutzername ist erforderlich.")
		redirect(w, r, "/admin/users")
		return
	}
	if utf8.RuneCountInString(username) > maxUsernameLen {
		s.setFlash(w, r, "error", "Benutzername darf höchstens 100 Zeichen lang sein.")
		redirect(w, r, "/admin/users")
		return
	}
	if msg := passwordPolicyError(password); msg != "" {
		s.setFlash(w, r, "error", msg)
		redirect(w, r, "/admin/users")
		return
	}
	_, err := s.store.CreateAccount(r.Context(), store.NewAccount{
		Username: username, Password: password, Role: role,
		MustChangePassword: r.FormValue("force_change") == "on",
	})
	if errors.Is(err, store.ErrUsernameTaken) {
		s.setFlash(w, r, "error", msgUsernameTaken)
		redirect(w, r, "/admin/users")
		return
	}
	if err != nil {
		s.flashFailure(w, r, "Anlegen fehlgeschlagen.", err)
		redirect(w, r, "/admin/users")
		return
	}
	s.setFlash(w, r, "success", "Benutzer angelegt.")
	redirect(w, r, "/admin/users")
}

// handleUserPassword validates an administrator's password reset and revokes the
// target user's sessions on success, optionally requiring a change at next login.
func (s *Server) handleUserPassword(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	password := r.FormValue("password")
	if msg := passwordPolicyError(password); msg != "" {
		s.setFlash(w, r, "error", msg)
		redirect(w, r, "/admin/users")
		return
	}
	if err := s.store.ResetPassword(r.Context(), id, password, r.FormValue("force_change") == "on"); err != nil {
		s.flashFailure(w, r, "Änderung fehlgeschlagen.", err)
		redirect(w, r, "/admin/users")
		return
	}
	s.notifySecurityByID(r, id, securityEvent{Key: "admin-password", Title: "Passwort von einem Administrator zurückgesetzt", Detail: "Ein bestehendes Kalender-Abo bitte im Profil neu erstellen.", Mail: true})
	s.setFlash(w, r, "success", "Passwort gesetzt. Bestehende Sitzungen wurden beendet und Passkeys entfernt. Ein Kalender-Abo muss neu eingerichtet werden.")
	redirect(w, r, "/admin/users")
}

// handleUserRole assigns a role to a user, protecting the last admin.
func (s *Server) handleUserRole(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	if err := r.ParseMultipartForm(32 << 20); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	role := r.FormValue("role")
	if !validRole(role) {
		s.setFlash(w, r, "error", "Unbekannte Rolle.")
		redirect(w, r, "/admin/users")
		return
	}
	// Change the role and protect the last admin atomically (SH-04): the check and
	// the update run in one transaction, failing closed on any error.
	switch err := s.store.SetRoleSafe(r.Context(), id, role); {
	case errors.Is(err, store.ErrLastAdmin):
		s.setFlash(w, r, "error", "Der letzte Administrator kann nicht herabgestuft werden.")
	case errors.Is(err, store.ErrNotFound):
		s.setFlash(w, r, "error", "Benutzer nicht gefunden.")
	case err != nil:
		slog.Error("set role failed", "user", id, "err", sanitizeLog(err.Error()))
		s.setFlash(w, r, "error", "Änderung fehlgeschlagen.")
	default:
		s.notifySecurityByID(r, id, securityEvent{Key: "role", Title: "Rolle geändert", Mail: true})
		s.setFlash(w, r, "success", "Rolle aktualisiert. Sitzungen des Benutzers wurden beendet.")
	}
	redirect(w, r, "/admin/users")
}

// handleUserUpdate changes a user's username and e-mail. The username is unique,
// so a clash is reported rather than swallowed.
func (s *Server) handleUserUpdate(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	if err := r.ParseMultipartForm(32 << 20); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	username := trimmed(r, "username")
	email := trimmed(r, "email")
	if username == "" {
		s.setFlash(w, r, "error", "Benutzername darf nicht leer sein.")
		redirect(w, r, "/admin/users")
		return
	}
	// Bound input size on this admin endpoint (defense against oversized-payload
	// abuse); the username column and RFC 5321's 254-char address limit are the
	// natural ceilings.
	if utf8.RuneCountInString(username) > maxUsernameLen {
		s.setFlash(w, r, "error", "Benutzername darf höchstens 100 Zeichen lang sein.")
		redirect(w, r, "/admin/users")
		return
	}
	if len(email) > maxEmailLen {
		s.setFlash(w, r, "error", "E‑Mail‑Adresse darf höchstens 254 Zeichen lang sein.")
		redirect(w, r, "/admin/users")
		return
	}
	// E-mail is optional, but if present it must be a valid address (the client
	// type="email" is bypassable, so validate server-side too).
	if email != "" {
		if _, err := mail.ParseAddress(email); err != nil {
			s.setFlash(w, r, "error", "Ungültige E‑Mail‑Adresse.")
			redirect(w, r, "/admin/users")
			return
		}
	}
	if _, err = s.store.GetUser(r.Context(), id); err != nil {
		s.notFound(w, r)
		return
	}
	if err := s.store.UpdateUserAccount(r.Context(), id, username, email); errors.Is(err, store.ErrUsernameTaken) {
		s.setFlash(w, r, "error", msgUsernameTaken)
		redirect(w, r, "/admin/users")
		return
	} else if err != nil {
		s.flashFailure(w, r, "Speichern fehlgeschlagen.", err)
		redirect(w, r, "/admin/users")
		return
	}
	s.setFlash(w, r, "success", "Zugangsdaten aktualisiert.")
	redirect(w, r, "/admin/users")
}

// handleUserResetTotp lets an admin disable & clear a user's 2FA (e.g. when the
// user lost their authenticator device and their recovery codes).
func (s *Server) handleUserResetTotp(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	if err := r.ParseMultipartForm(32 << 20); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	target, err := s.store.GetUser(r.Context(), id)
	if err != nil {
		s.notFound(w, r)
		return
	}
	// One transaction: disable the factor, discard the recovery codes, revoke every
	// session and passkey. An admin presses this because an account is compromised
	// or an authenticator is lost, and a partial result is the worst possible
	// outcome — the second factor off while the sessions (or an attacker's
	// passkey, which skips TOTP) keep working. All of it therefore applies
	// together or not at all.
	if err := s.store.ResetTotpForUser(r.Context(), id); err != nil {
		s.serverError(w, "2fa reset", err)
		return
	}
	s.notifySecurity(r, target, securityEvent{Key: "admin-2fa-reset", Title: "Zwei-Faktor-Anmeldung von einem Administrator zurückgesetzt", Detail: "Ein bestehendes Kalender-Abo bitte im Profil neu erstellen.", Mail: true})
	s.setFlash(w, r, "success", "2FA für "+target.Username+" zurückgesetzt, bestehende Sitzungen beendet und Passkeys entfernt. Ein Kalender-Abo muss ebenfalls neu eingerichtet werden.")
	redirect(w, r, "/admin/users")
}

// handleUserDelete retires an account without deleting its audit history.
// It rejects self-deactivation and honors the store's last-administrator safeguard.
func (s *Server) handleUserDelete(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	if err := r.ParseMultipartForm(32 << 20); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	current := userFromCtx(r)
	if current.ID == id {
		s.setFlash(w, r, "error", "Sie können sich nicht selbst deaktivieren.")
		redirect(w, r, "/admin/users")
		return
	}
	// Retire access without rewriting or deleting immutable audit history.
	switch err := s.store.DeleteUserSafe(r.Context(), id); {
	case errors.Is(err, store.ErrLastAdmin):
		s.setFlash(w, r, "error", "Der letzte Administrator kann nicht deaktiviert werden.")
	case errors.Is(err, store.ErrNotFound):
		s.setFlash(w, r, "error", "Benutzer nicht gefunden.")
	case err != nil:
		slog.Error("deactivate user failed", "user", id, "err", sanitizeLog(err.Error()))
		s.setFlash(w, r, "error", "Deaktivieren fehlgeschlagen.")
	default:
		s.setFlash(w, r, "success", "Benutzer deaktiviert. Sitzungen und Zugangsdaten wurden widerrufen; die Historie bleibt erhalten.")
	}
	redirect(w, r, "/admin/users")
}
