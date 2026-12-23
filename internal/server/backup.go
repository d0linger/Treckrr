package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/d0linger/treckrr/internal/backup"
	"github.com/d0linger/treckrr/internal/models"
)

// backupStatus is the admin-panel view of the backup status.json.
type backupStatus struct {
	Settings            backup.Settings
	SettingsUnavailable bool
	Enabled             bool   // a BACKUP_ENCRYPTION_KEY is configured (on-demand available)
	Configured          bool   // a status.json exists (scheduled backups have run)
	State               string // "ok" | "stale" | "failed" | "none" | "unknown"
	LastBackup          time.Time
	AgeHours            int
	SizeLabel           string
	Offhost             string
	Encrypted           bool
	SchemaVersion       string
	RestoreTested       time.Time
	ArchiveVerified     time.Time
	S3                  string
	VolumeHealth        backup.ScheduleHealth
	S3Health            backup.ScheduleHealth
	RehearsalNote       string
	RehearsalFailed     bool
}

// readBackupStatus loads and classifies the backup status file. Any problem
// (path empty, file missing, malformed) is reported as an unconfigured state
// rather than an error — the panel is informational.
func readBackupStatus(path string, schedules ...backup.Settings) backupStatus {
	if path == "" {
		return backupStatus{State: "none"}
	}
	// path is operator configuration (cfg.BackupStatusFile), never user input.
	// Read it through an os.Root scoped to its directory so the access can't
	// traverse outside that directory (satisfies gosec G304 without a blanket
	// suppression).
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return backupStatus{State: "none"}
	}
	defer root.Close()
	f, err := root.Open(filepath.Base(path))
	if err != nil {
		return backupStatus{State: "none"}
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		return backupStatus{State: "none"}
	}
	var d *backup.Status
	if err := json.Unmarshal(b, &d); err != nil || d == nil {
		return backupStatus{State: "none"}
	}
	st := backupStatus{
		Configured:      true,
		LastBackup:      d.LastBackup,
		SizeLabel:       humanSize(d.SizeBytes),
		Offhost:         "—",
		Encrypted:       d.Encrypted,
		SchemaVersion:   d.SchemaVersion,
		RestoreTested:   d.RestoreTested,
		ArchiveVerified: d.ArchiveVerified,
		RehearsalNote:   d.RehearsalNote,
		RehearsalFailed: d.RehearsalOK != nil && !*d.RehearsalOK,
	}
	if d.OffhostOK != nil {
		if *d.OffhostOK {
			st.Offhost = "ok"
		} else {
			st.Offhost = "fehlgeschlagen"
		}
	}
	if d.S3OK != nil {
		if *d.S3OK {
			st.S3 = "ok"
		} else {
			st.S3 = "fehlgeschlagen"
		}
	}
	set := backup.Settings{VolumeCron: "0 3 * * *"}
	if len(schedules) > 0 {
		set = schedules[0]
	}
	now := time.Now()
	st.VolumeHealth = backup.CheckSchedule(set.VolumeCron, d.LastBackup, !d.OK, now)
	st.S3Health = backup.CheckSchedule(set.S3Cron, d.S3LastSuccess(), d.S3OK != nil && !*d.S3OK, now)
	age := now.Sub(d.LastBackup)
	// A future timestamp (clock skew or a bad write) is not trustworthy: clamp the
	// reported age to zero and treat it as stale rather than silently "ok".
	future := age < 0
	if future {
		age = 0
	}
	st.AgeHours = int(age.Hours())
	st.State = backupOverallState(st.VolumeHealth.State, st.S3Health.State)
	return st
}

// backupOverallState keeps inactive destinations neutral and failures dominant.
func backupOverallState(states ...string) string {
	result := "none"
	for _, state := range states {
		if state == "failed" {
			return "failed"
		}
		if state == "stale" || state == "never" || state == "invalid" {
			result = "stale"
		}
		if state == "ok" && result == "none" {
			result = "ok"
		}
	}
	return result
}

// currentBackupStatus shares a single policy and status snapshot across a request.
func (s *Server) currentBackupStatus(ctx context.Context) backupStatus {
	if memo, ok := ctx.Value(userCacheKey).(*userCache); ok {
		memo.backupOnce.Do(func() { memo.backupStatus = s.loadBackupStatus(ctx) })
		return memo.backupStatus
	}
	return s.loadBackupStatus(ctx)
}

func (s *Server) loadBackupStatus(ctx context.Context) backupStatus {
	if s.backup == nil || !s.backup.Enabled() {
		return readBackupStatus(s.cfg.BackupStatusFile, backup.Settings{})
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	set, err := s.backup.Schedule(ctx)
	effective := set
	if !s.backup.S3Enabled() {
		effective.S3Cron = ""
	}
	st := readBackupStatus(s.cfg.BackupStatusFile, effective)
	st.Enabled, st.Settings = true, set
	if err != nil {
		st.State, st.SettingsUnavailable = "unknown", true
		return st
	}
	if !st.Configured {
		now := time.Now()
		st.VolumeHealth = backup.CheckSchedule(effective.VolumeCron, time.Time{}, false, now)
		st.S3Health = backup.CheckSchedule(effective.S3Cron, time.Time{}, false, now)
		st.State = backupOverallState(st.VolumeHealth.State, st.S3Health.State)
	}
	return st
}

func humanSize(n int64) string {
	switch {
	case n <= 0:
		return "—"
	case n < 1<<20:
		return fmt.Sprintf("%.0f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	}
}

// humanAgeDE renders how long ago t was, in compact German ("vor 3 Std.", "vor 2
// Tagen"). A zero or future time renders as an em dash / "gerade eben".
func humanAgeDE(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	d := time.Since(t)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Hour:
		if m := int(d.Minutes()); m > 1 {
			return fmt.Sprintf("vor %d Min.", m)
		}
		return "gerade eben"
	case d < 24*time.Hour:
		return fmt.Sprintf("vor %d Std.", int(d.Hours()))
	default:
		days := int(d.Hours()) / 24
		if days == 1 {
			return "vor 1 Tag"
		}
		return fmt.Sprintf("vor %d Tagen", days)
	}
}

// backupHealthView is the compact dashboard tile summarizing backup health, so an
// admin sees at a glance whether the last backup succeeded and how old it is
// without opening the full panel. Tone drives the tile color.
type backupHealthView struct {
	Tone      string // "ok" | "warn" | "bad"
	Title     string
	AgeLabel  string // "vor 3 Std." (empty when there is no successful backup)
	S3        string // "ok" | "fehlgeschlagen" | ""
	Encrypted bool
}

// backupHealth builds the dashboard tile from the same status.json + classifier the
// admin panel uses, so the two never disagree. Callers gate this on the admin role.
func (st backupStatus) health() backupHealthView {
	if !st.Enabled {
		return backupHealthView{Tone: "warn", Title: "Backups nicht aktiviert"}
	}
	if st.SettingsUnavailable {
		return backupHealthView{Tone: "bad", Title: "Backup-Einstellungen nicht lesbar"}
	}
	if !st.Configured {
		if st.State == "none" {
			return backupHealthView{Tone: "warn", Title: "Backup-Zeitpläne deaktiviert"}
		}
		return backupHealthView{Tone: "warn", Title: "Noch kein automatisches Backup"}
	}
	v := backupHealthView{
		AgeLabel:  humanAgeDE(st.LastBackup),
		S3:        st.S3,
		Encrypted: st.Encrypted,
	}
	switch st.State {
	case "ok":
		v.Tone, v.Title = "ok", "Backup aktuell"
	case "stale":
		v.Tone, v.Title = "warn", "Backup veraltet"
	case "failed":
		v.Tone, v.Title = "bad", "Letztes Backup fehlgeschlagen"
	case "none":
		v.Tone, v.Title = "warn", "Backup-Zeitpläne deaktiviert"
	default:
		v.Tone, v.Title = "warn", "Backup-Status unklar"
	}
	if st.RehearsalFailed {
		v.Tone, v.Title = "bad", "Restore-Probe fehlgeschlagen"
	}
	return v
}

// noticeIdentity names the problem health reports, in the same order of
// precedence. A dismissed notification hides only that problem; whatever
// health reports next gets its own key and a fresh notification.
func (st backupStatus) noticeIdentity() string {
	episode := st.State + ":" + strconv.FormatInt(st.LastBackup.Unix(), 10)
	switch {
	case !st.Enabled:
		return "disabled"
	case st.SettingsUnavailable, !st.Configured:
		// health reports these before any rehearsal result.
		return episode
	case st.RehearsalFailed:
		// Retries share one episode until a successful rehearsal resets it.
		return "rehearsal_failed:" + st.RestoreTested.UTC().Format(time.RFC3339Nano)
	}
	return episode
}

// handleBackupStatus renders the admin Backup panel from status.json.
func (s *Server) handleBackupStatus(w http.ResponseWriter, r *http.Request) {
	st := s.currentBackupStatus(r.Context())
	data := s.newPage(w, r, "Backup", "backup")
	data["Backup"] = st
	s3on := st.Enabled && s.backup.S3Enabled()
	data["S3Enabled"] = s3on
	data["RehearsalCron"] = backup.DescribeCron(s.cfg.BackupRehearseCron)
	if st.Enabled {
		if files, err := s.backup.List(); err == nil {
			data["Files"], data["FilesMore"] = headTail(toFileViews(files), backupListLimit)
		} else {
			slog.Error("backup panel: list volume backups", "err", sanitizeLog(err.Error()))
		}
	}
	if s3on {
		data["S3Bucket"] = s.cfg.S3Bucket
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		if objs, err := s.backup.S3List(ctx); err == nil {
			data["S3Files"], data["S3FilesMore"] = headTail(toFileViews(objs), backupListLimit)
		} else {
			data["S3Error"] = sanitizeLog(err.Error())
		}
	}
	if st.Enabled && !st.SettingsUnavailable {
		data["Settings"] = st.Settings
		data["VolumeCronDesc"] = backup.DescribeCron(st.Settings.VolumeCron)
		data["S3CronDesc"] = backup.DescribeCron(st.Settings.S3Cron)
		nv, ns := s.backup.NextRuns(st.Settings)
		data["NextVolume"] = fmtNext(nv)
		data["NextS3"] = fmtNext(ns)
	}
	// Mail parked by a restore is listed regardless of the backup configuration:
	// an offline CLI restore holds it too.
	if held, err := s.store.ListHeldMail(r.Context(), heldMailListLimit); err == nil {
		data["HeldMail"] = held
	} else {
		slog.Error("backup panel: list held mail", "err", sanitizeLog(err.Error()))
	}
	s.render(w, r, "backup", data)
}

// handleBackupRunScheduled runs a volume backup now (the panel's manual trigger).
func (s *Server) handleBackupRunScheduled(w http.ResponseWriter, r *http.Request) {
	if s.backup == nil || !s.backup.Enabled() {
		s.setFlash(w, r, "error", "Backups sind nicht konfiguriert.")
		redirect(w, r, "/admin/backup")
		return
	}
	extendWriteDeadline(w, 15*time.Minute)
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	if err := s.backup.ManualVolume(ctx); err != nil {
		slog.Error("manual backup failed", "err", sanitizeLog(err.Error()))
		s.setFlash(w, r, "error", "Backup fehlgeschlagen.")
	} else {
		s.audit(r, "backup_run", "backup", 0, "Volume-Backup manuell erstellt")
		s.setFlash(w, r, "success", "Volume-Backup erstellt.")
	}
	redirect(w, r, "/admin/backup")
}

// handleBackupS3Run creates a fresh encrypted dump and uploads it to S3 now —
// the panel's "Jetzt in S3 sichern". Independent of the volume schedule.
func (s *Server) handleBackupS3Run(w http.ResponseWriter, r *http.Request) {
	if s.backup == nil || !s.backup.Enabled() {
		s.setFlash(w, r, "error", "Backups sind nicht konfiguriert.")
		redirect(w, r, "/admin/backup")
		return
	}
	if !s.backup.S3Enabled() {
		s.setFlash(w, r, "error", "S3 ist nicht konfiguriert (S3_* setzen).")
		redirect(w, r, "/admin/backup")
		return
	}
	// The upload can take a while; extend the write deadline for this response.
	extendWriteDeadline(w, 15*time.Minute)
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Minute)
	defer cancel()
	name, err := s.backup.ManualS3(ctx)
	if err != nil {
		slog.Error("manual S3 backup failed", "err", sanitizeLog(err.Error()))
		s.setFlash(w, r, "error", "S3-Sicherung fehlgeschlagen.")
	} else {
		s.audit(r, "backup_s3_run", "backup", 0, "Backup manuell nach S3 gesichert · "+name)
		s.setFlash(w, r, "success", "Backup nach S3 gesichert: "+name)
	}
	redirect(w, r, "/admin/backup")
}

// maxBackupInputLen bounds the free-text backup-panel inputs (re-entered key, cron
// expressions) before the expensive work they feed — Argon2id key derivation and
// the cron parser — so an oversized value can't drive CPU/memory exhaustion. A real
// key or cron string is far shorter (PR #104 / defense-in-depth).
const maxBackupInputLen = 100

// handleBackupSettings persists the GUI-edited backup schedule.
func (s *Server) handleBackupSettings(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	bs := models.BackupSettings{
		VolumeCron: strings.TrimSpace(r.FormValue("volume_cron")),
		VolumeKeep: clampAtoi(r.FormValue("volume_keep"), 7),
		S3Cron:     strings.TrimSpace(r.FormValue("s3_cron")),
		S3Keep:     clampAtoi(r.FormValue("s3_keep"), 0),
	}
	if len(bs.VolumeCron) > maxBackupInputLen || len(bs.S3Cron) > maxBackupInputLen {
		s.setFlash(w, r, "error", "Cron-Ausdruck darf höchstens 100 Zeichen lang sein.")
		redirect(w, r, "/admin/backup")
		return
	}
	if !backup.ValidCron(bs.VolumeCron) || !backup.ValidCron(bs.S3Cron) {
		s.setFlash(w, r, "error", "Ungültiger Cron-Ausdruck (Format: Minute Stunde Tag Monat Wochentag).")
		redirect(w, r, "/admin/backup")
		return
	}
	if err := s.store.UpdateBackupSettings(r.Context(), bs); err != nil {
		s.flashFailure(w, r, "Speichern fehlgeschlagen.", err)
	} else {
		s.audit(r, "backup_settings", "backup", 0,
			fmt.Sprintf("Volume %q/behalte %d · S3 %q/behalte %d",
				bs.VolumeCron, bs.VolumeKeep, bs.S3Cron, bs.S3Keep))
		msg := "Backup-Zeitplan gespeichert."
		// Valid but hazardous around the DST change: save, and say so.
		for _, expr := range []string{bs.VolumeCron, bs.S3Cron} {
			if warning := backup.CronDSTWarning(expr); warning != "" {
				msg += " " + warning
				break
			}
		}
		s.setFlash(w, r, "success", msg)
	}
	redirect(w, r, "/admin/backup")
}

// fmtNext renders a next-run time for the panel ("—" when unknown/disabled).
func fmtNext(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.Format("02.01.2006 15:04")
}

// clampAtoi parses a non-negative int form value, falling back to def and
// clamping to a sane ceiling.
func clampAtoi(v string, def int) int {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return def
	}
	if n > 24*365 {
		n = 24 * 365
	}
	return n
}

func toFileViews(files []backup.BackupFile) []backupFileView {
	views := make([]backupFileView, 0, len(files))
	for _, f := range files {
		views = append(views, backupFileView{Name: f.Name, Size: humanSize(f.Size), ModTime: f.ModTime})
	}
	return views
}

// backupListLimit is how many stored backups the panel shows before the rest
// collapse behind a "+ N weitere" disclosure (so a high retention like 100
// doesn't render 100 rows).
const backupListLimit = 8

// headTail splits views into the first n (always shown) and the remainder
// (collapsed). tail is nil when there is nothing to collapse.
func headTail(views []backupFileView, n int) (head, tail []backupFileView) {
	if len(views) <= n {
		return views, nil
	}
	return views[:n], views[n:]
}

// handleBackupS3Test checks the bucket is reachable and reports success/failure.
func (s *Server) handleBackupS3Test(w http.ResponseWriter, r *http.Request) {
	if s.backup == nil || !s.backup.S3Enabled() {
		s.setFlash(w, r, "error", "S3 ist nicht konfiguriert (S3_* setzen).")
		redirect(w, r, "/admin/backup")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := s.backup.S3Test(ctx); err != nil {
		s.setFlash(w, r, "error", "S3-Verbindung fehlgeschlagen: "+sanitizeLog(err.Error()))
	} else {
		s.setFlash(w, r, "success", "S3-Verbindung ok — Bucket erreichbar.")
	}
	redirect(w, r, "/admin/backup")
}

// handleBackupS3File streams a stored dump from the bucket (still encrypted).
func (s *Server) handleBackupS3File(w http.ResponseWriter, r *http.Request) {
	if s.backup == nil || !s.backup.S3Enabled() {
		s.notFound(w, r)
		return
	}
	name := r.PathValue("name")
	extendWriteDeadline(w, 10*time.Minute)
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	data, err := s.backup.S3Get(ctx, name)
	if err != nil {
		s.notFound(w, r)
		return
	}
	s.audit(r, "backup_download", "backup", 0, "S3 · "+name)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

// backupFileView is one row in the panel's stored-backups list.
type backupFileView struct {
	Name    string
	Size    string
	ModTime time.Time
}

// handleBackupFile streams a stored (scheduled) encrypted dump for download.
func (s *Server) handleBackupFile(w http.ResponseWriter, r *http.Request) {
	if s.backup == nil || !s.backup.Enabled() {
		s.notFound(w, r)
		return
	}
	name := r.PathValue("name")
	extendWriteDeadline(w, 10*time.Minute)
	data, err := s.backup.OpenContext(r.Context(), name)
	if err != nil {
		s.notFound(w, r)
		return
	}
	s.audit(r, "backup_download", "backup", 0, name)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

// handleBackupValidate decrypts an uploaded backup with the re-entered key and
// validates the archive — no DB change. For an AJAX request it returns JSON so
// the panel can show the result inline without a reload (keeping the file/key
// selection); a plain form POST falls back to a flash + redirect.
func (s *Server) handleBackupValidate(w http.ResponseWriter, r *http.Request) {
	if !strings.Contains(r.Header.Get("Accept"), "application/json") {
		s.backupUpload(w, r, false)
		return
	}
	reply := func(ok bool, msg string) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": ok, "message": msg})
	}
	if s.backup == nil || !s.backup.Enabled() {
		reply(false, "Backups sind nicht konfiguriert.")
		return
	}
	ctx, cleanup, err := readBackupUpload(w, r)
	defer cleanup()
	if err != nil {
		reply(false, "Upload fehlgeschlagen (Datei zu groß?).")
		return
	}
	key := r.FormValue("key")
	if strings.TrimSpace(key) == "" {
		reply(false, "Bitte den Backup-Schlüssel eingeben.")
		return
	}
	if len(key) > maxBackupInputLen {
		reply(false, "Backup-Schlüssel darf höchstens 100 Zeichen lang sein.")
		return
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		reply(false, "Bitte eine Backup-Datei (.dump.enc) wählen.")
		return
	}
	defer file.Close()
	enc, err := io.ReadAll(file)
	if err != nil {
		reply(false, "Datei konnte nicht gelesen werden.")
		return
	}
	raw, err := backup.DecryptWith(enc, key)
	if err != nil {
		s.audit(r, "backup_validate_failed", "backup", 0, "Entschlüsselung fehlgeschlagen (falscher Schlüssel oder beschädigte Datei)")
		reply(false, "Entschlüsselung fehlgeschlagen — falscher Schlüssel oder beschädigte Datei.")
		return
	}
	objects, err := s.backup.ValidateArchive(ctx, raw)
	if err != nil {
		reply(false, "Kein gültiges Backup-Archiv: "+sanitizeLog(err.Error()))
		return
	}
	s.audit(r, "backup_validate", "backup", 0, fmt.Sprintf("Upload validiert · %d Objekte", objects))
	msg := fmt.Sprintf("Gültig ✓ — entschlüsselt, %d Objekte im Archiv.", objects)
	if !s.backup.MatchesKey(key) {
		msg += " " + foreignKeyRestoreMsg
	}
	reply(true, msg)
}

const foreignKeyRestoreMsg = "Über die Oberfläche lassen sich nur Backups mit dem BACKUP_ENCRYPTION_KEY dieser Instanz einspielen. " +
	"Backups mit einem anderen Schlüssel bitte offline per CLI wiederherstellen und dabei den zugehörigen Schlüssel als BACKUP_ENCRYPTION_KEY setzen."

// handleBackupRestore validates an uploaded backup and, only after the operator
// re-enters the key and types RESTORE, overwrites the live database.
func (s *Server) handleBackupRestore(w http.ResponseWriter, r *http.Request) {
	s.backupUpload(w, r, true)
}

// restoreStepTime limits each of the two steps of a restore: decrypting and
// checking the file, and replacing the database.
const restoreStepTime = 10 * time.Minute

// readBackupUpload parses the upload. Only then, however long the upload took,
// the time for the answer starts, and with it the first step, which ctx limits.
// A restore whose answer is lost could be repeated and would then overwrite
// newer work. The caller always runs cleanup.
func readBackupUpload(w http.ResponseWriter, r *http.Request) (ctx context.Context, cleanup func(), err error) {
	removeFiles, err := parseUpload(r)
	extendWriteDeadline(w, 2*restoreStepTime+time.Minute)
	ctx, cancel := context.WithTimeout(r.Context(), restoreStepTime)
	return ctx, func() { cancel(); removeFiles() }, err
}

// backupUpload is the shared upload+decrypt+validate flow. When doRestore is
// true and the typed confirmation matches, it restores over the live DB.
func (s *Server) backupUpload(w http.ResponseWriter, r *http.Request, doRestore bool) {
	if s.backup == nil || !s.backup.Enabled() {
		s.setFlash(w, r, "error", "Backups sind nicht konfiguriert (BACKUP_ENCRYPTION_KEY setzen).")
		redirect(w, r, "/admin/backup")
		return
	}
	ctx, cleanup, err := readBackupUpload(w, r)
	defer cleanup()
	if err != nil {
		s.setFlash(w, r, "error", "Upload fehlgeschlagen (Datei zu groß?).")
		redirect(w, r, "/admin/backup")
		return
	}
	key := r.FormValue("key")
	if strings.TrimSpace(key) == "" {
		s.setFlash(w, r, "error", "Bitte den Backup-Schlüssel eingeben.")
		redirect(w, r, "/admin/backup")
		return
	}
	if len(key) > maxBackupInputLen {
		s.setFlash(w, r, "error", "Backup-Schlüssel darf höchstens 100 Zeichen lang sein.")
		redirect(w, r, "/admin/backup")
		return
	}
	// An application admin must also know the deployment key before supplying
	// SQL to pg_restore. The CLI remains available for old or foreign keys.
	if doRestore && !s.backup.MatchesKey(key) {
		s.audit(r, "backup_restore_failed", "backup", 0, "Schlüssel entspricht nicht dem BACKUP_ENCRYPTION_KEY dieser Instanz")
		s.setFlash(w, r, "error", foreignKeyRestoreMsg)
		redirect(w, r, "/admin/backup")
		return
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		s.setFlash(w, r, "error", "Bitte eine Backup-Datei (.dump.enc) wählen.")
		redirect(w, r, "/admin/backup")
		return
	}
	defer file.Close()
	enc, err := io.ReadAll(file)
	if err != nil {
		s.setFlash(w, r, "error", "Datei konnte nicht gelesen werden.")
		redirect(w, r, "/admin/backup")
		return
	}
	// The key is re-entered here and used only transiently — never stored.
	raw, err := backup.DecryptWith(enc, key)
	if err != nil {
		// A failed decryption is security-relevant (wrong key / brute force): audit it.
		action := "backup_validate_failed"
		if doRestore {
			action = "backup_restore_failed"
		}
		s.audit(r, action, "backup", 0, "Entschlüsselung fehlgeschlagen (falscher Schlüssel oder beschädigte Datei)")
		s.setFlash(w, r, "error", "Entschlüsselung fehlgeschlagen — falscher Schlüssel oder beschädigte Datei.")
		redirect(w, r, "/admin/backup")
		return
	}
	if doRestore {
		if strings.TrimSpace(r.FormValue("confirm")) != "RESTORE" {
			s.setFlash(w, r, "error", "Zum Ausführen bitte RESTORE eintippen (Großschreibung beachten).")
			redirect(w, r, "/admin/backup")
			return
		}
		// Refuse a PostgreSQL client/server major mismatch before any side
		// effect: before ValidateArchive stages a plaintext copy, and before
		// maintenance mode, which a failed restore keeps on until an operator
		// steps in, so a late refusal would turn a clear error into an outage.
		if err := s.backup.CheckRestoreClient(ctx, s.cfg.DatabaseURL); err != nil {
			slog.Error("restore refused before maintenance", "err", sanitizeLog(err.Error()))
			s.audit(r, "backup_restore_failed", "backup", 0, sanitizeLog(err.Error()))
			s.setFlash(w, r, "error", "Wiederherstellung nicht möglich: "+sanitizeLog(err.Error()))
			redirect(w, r, "/admin/backup")
			return
		}
	}
	validate := s.backup.ValidateArchive
	if doRestore {
		validate = s.backup.ValidateRestoreArchive
	}
	objects, err := validate(ctx, raw)
	if err != nil {
		s.setFlash(w, r, "error", "Backup-Prüfung fehlgeschlagen: "+sanitizeLog(err.Error()))
		redirect(w, r, "/admin/backup")
		return
	}
	if !doRestore {
		s.audit(r, "backup_validate", "backup", 0, fmt.Sprintf("Upload validiert · %d Objekte", objects))
		msg := fmt.Sprintf("Backup gültig ✓ — entschlüsselt, %d Objekte im Archiv. Zum Einspielen unten RESTORE eintippen.", objects)
		if !s.backup.MatchesKey(key) {
			msg = fmt.Sprintf("Backup gültig ✓ — entschlüsselt, %d Objekte im Archiv. %s", objects, foreignKeyRestoreMsg)
		}
		s.setFlash(w, r, "success", msg)
		redirect(w, r, "/admin/backup")
		return
	}
	// A restore is destructive (drop + recreate). Detach from the request context
	// so a client disconnect can't cancel pg_restore mid-way and leave the DB
	// half-restored; give it its own fresh deadline.
	rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), restoreStepTime)
	defer rcancel()
	// [T-05] Enter maintenance mode for the whole restore + reconcile: other requests
	// get a 503 so none can read/write a half-restored schema. This admin request
	// already passed the gate. Reopen traffic only after verified reconciliation.
	finish, err := s.beginRestore(rctx)
	if err != nil {
		s.flashFailure(w, r, "Wiederherstellung nicht möglich: andere App-Instanzen stoppen und erneut versuchen.", err)
		redirect(w, r, "/admin/backup")
		return
	}
	reconciled := false
	defer func() { finish(reconciled) }()
	if err := s.backup.RestoreRaw(rctx, raw, s.cfg.DatabaseURL); err != nil {
		// A lost connection can make COMMIT's outcome uncertain. Keep traffic
		// stopped until an operator verifies recovery, even on a restore error.
		slog.Error("restore failed", "err", sanitizeLog(err.Error()))
		s.setFlash(w, r, "error", "Wiederherstellung fehlgeschlagen.")
		redirect(w, r, "/admin/backup")
		return
	}
	// A restored backup can be a schema version behind this binary, and the
	// --clean restore left the pool holding stale cached plans. Reconcile in one
	// shot (reset pool → migrate → backfill) so no container restart is needed.
	if err := s.store.ReconcileAfterRestore(rctx); err == nil {
		// Mirror the two idempotent boot steps main runs: a dump old enough can
		// predate the backup_settings row or carry no matching admin, and without
		// these the instance limps until the next container restart. Failures are
		// logged, not fatal — the restore itself succeeded.
		if err := s.store.EnsureAdmin(rctx, s.cfg.AdminUsername, s.cfg.AdminPassword, false); err != nil {
			slog.Warn("post-restore: ensure admin failed", "err", sanitizeLog(err.Error()))
		}
		if err := s.store.EnsureBackupSettings(rctx, models.BackupSettings{
			VolumeCron: "0 3 * * *", VolumeKeep: s.cfg.BackupKeep, S3Cron: "0 4 * * *", S3Keep: s.cfg.S3Keep,
		}); err != nil {
			slog.Warn("post-restore: ensure backup settings failed", "err", sanitizeLog(err.Error()))
		}
	} else if err != nil {
		slog.Error("post-restore reconcile failed", "err", sanitizeLog(err.Error()))
		s.audit(r, "backup_restore_partial", "backup", 0, "Wiederhergestellt, aber Schema-Reconcile fehlgeschlagen")
		s.setFlash(w, r, "error", "Wiederhergestellt, aber das Schema-Upgrade schlug fehl — bitte die App neu starten, um es abzuschließen.")
		redirect(w, r, "/admin/backup")
		return
	}
	s.audit(r, "backup_restore", "backup", 0, fmt.Sprintf("%d Objekte aus Upload wiederhergestellt", objects))
	reconciled = true
	msg := "Wiederherstellung abgeschlossen (Schema aktualisiert, kein Neustart nötig). Bitte neu anmelden. Links zu Belegen, Zwischenständen und Nachbarportalen sowie Kalender-Abos bitte neu erstellen."
	if held, err := s.store.HeldMailCount(rctx); err != nil {
		slog.Error("post-restore: count held mail", "err", sanitizeLog(err.Error()))
	} else if held > 0 {
		msg += fmt.Sprintf(" %d ausstehende E-Mail(s) aus dem Backup wurden angehalten, weil sie nach dem Backup schon versendet worden sein könnten — bitte unter „Angehaltene E-Mails“ freigeben oder verwerfen.", held)
	}
	s.setFlash(w, r, "success", msg)
	redirect(w, r, "/admin/backup")
}

// handleBackupRun makes an encrypted dump on demand and streams it to the browser
// as a download — the operator stores it wherever they like. The DB is never
// touched destructively here.
func (s *Server) handleBackupRun(w http.ResponseWriter, r *http.Request) {
	if s.backup == nil || !s.backup.Enabled() {
		s.setFlash(w, r, "error", "Backups sind nicht konfiguriert (BACKUP_ENCRYPTION_KEY setzen).")
		redirect(w, r, "/admin/backup")
		return
	}
	// Before the dump, not after it: WriteTimeout is measured from the start of the
	// request, so a 5-minute CreateEncrypted would already have blown it by the time
	// a later extension ran.
	extendWriteDeadline(w, 10*time.Minute)
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	data, filename, err := s.backup.CreateEncrypted(ctx)
	if err != nil {
		slog.Error("on-demand backup failed", "err", sanitizeLog(err.Error()))
		s.setFlash(w, r, "error", "Backup fehlgeschlagen.")
		redirect(w, r, "/admin/backup")
		return
	}
	s.audit(r, "backup_download", "backup", 0, filename+" · "+humanSize(int64(len(data))))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}
