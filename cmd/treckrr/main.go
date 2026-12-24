// Command treckrr starts the Treckrr web application.
package main

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/d0linger/treckrr/internal/backup"
	"github.com/d0linger/treckrr/internal/config"
	"github.com/d0linger/treckrr/internal/db"
	"github.com/d0linger/treckrr/internal/mail"
	"github.com/d0linger/treckrr/internal/metrics"
	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/pdf"
	"github.com/d0linger/treckrr/internal/server"
	"github.com/d0linger/treckrr/internal/store"
)

// Audit retention separates routine security events from business records.
// Business records retain seven complete calendar years after their event year.
// This default is not a substitute for operator-managed legal holds.
const (
	auditRetentionShortYears = 1
	auditRetentionLongYears  = 7
)

// auditRetentionCutoffs returns the (short, long) purge cutoffs for a given
// reference time. Business retention starts at the year boundary, not the
// individual record's anniversary, so no part of that event year expires early.
func auditRetentionCutoffs(now time.Time) (short, long time.Time) {
	return now.AddDate(-auditRetentionShortYears, 0, 0),
		time.Date(now.Year()-auditRetentionLongYears, time.January, 1, 0, 0, 0, 0, now.Location())
}

// main configures process-wide runtime limits and dispatches the server or a
// maintenance subcommand.
func main() {
	setupLogging()
	backup.ClampGoMemLimit()

	// Subcommands (e.g. `treckrr restore <file>`); no args runs the web server.
	if len(os.Args) > 1 {
		if err := runCommand(os.Args[1], os.Args[2:]); err != nil {
			slog.Error("fatal", "err", err)
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

// setupLogging installs the process-wide structured logger. Output goes to stdout
// (captured by `docker logs`) as human-readable text by default, or JSON when
// LOG_FORMAT=json for log aggregation. LOG_LEVEL (debug|info|warn|error) sets the
// threshold; info is the default.
func setupLogging() {
	level := slog.LevelInfo
	switch strings.ToLower(os.Getenv("LOG_LEVEL")) {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	opts := &slog.HandlerOptions{Level: level}
	var h slog.Handler
	if strings.EqualFold(os.Getenv("LOG_FORMAT"), "json") {
		h = slog.NewJSONHandler(os.Stdout, opts)
	} else {
		h = slog.NewTextHandler(os.Stdout, opts)
	}
	slog.SetDefault(slog.New(h))
}

// newBackup builds the backup service. The schedule is read live from the DB
// (GUI-editable) via SettingsFn; environment defaults only seed new settings.
func newBackup(cfg *config.Config, pool *sql.DB, st *store.Store, maxBytes int64, cli bool) *backup.Service {
	return backup.New(backup.Options{
		DatabaseURL:        cfg.DatabaseURL,
		EncKey:             cfg.BackupEncryptionKey,
		Dir:                cfg.BackupDir,
		StatusFile:         cfg.BackupStatusFile,
		Keep:               cfg.BackupKeep,
		MaxBytes:           maxBytes,
		SkipStartupCleanup: cli,
		RehearseURL:        cfg.BackupRehearseURL,
		RehearseCron:       cfg.BackupRehearseCron,
		S3: backup.S3Options{
			Endpoint:     cfg.S3Endpoint,
			Bucket:       cfg.S3Bucket,
			AccessKey:    cfg.S3AccessKey,
			SecretKey:    cfg.S3SecretKey,
			Prefix:       cfg.S3Prefix,
			LegacyPrefix: cfg.S3LegacyPrefix,
			UseSSL:       cfg.S3UseSSL,
		},
		SettingsFn: func(ctx context.Context) (backup.Settings, error) {
			settings, err := st.GetBackupSettings(ctx)
			return backup.Settings(settings), err
		},
	}, pool)
}

// run initializes validated dependencies, starts background workers, and serves
// until the process receives a shutdown signal.
func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	// Non-fatal production-readiness note (T-01): without Secure cookies and without
	// a trusted proxy that terminates TLS, auth cookies travel in the clear. Fine for
	// a local HTTP test box; in production put a TLS proxy in front and set
	// TRUST_PROXY=true (or COOKIE_SECURE=true).
	if !cfg.CookieSecure && !cfg.TrustProxy {
		slog.Warn("auth cookies are not Secure and no trusted proxy is set — use HTTPS behind a TLS proxy (TRUST_PROXY=true) or COOKIE_SECURE=true in production")
	}
	if cfg.DemoMode {
		slog.Warn("DEMO_MODE: practice instance — e-mail, S3 off-box backups and restore rehearsals are disabled; PDFs carry a watermark")
		pdf.SetWatermark(config.DemoWatermark)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := db.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	appLease, err := db.AcquireApplicationLease(ctx, pool)
	if err != nil {
		return err
	}
	defer appLease.Close()

	if err := db.Migrate(ctx, pool); err != nil {
		return err
	}
	slog.Info("migrations applied")
	if super, err := db.IsSuperuser(ctx, pool); err != nil {
		slog.Warn("could not check database role privileges", "err", err)
	} else if super {
		slog.Warn("DATABASE_URL connects as a PostgreSQL superuser; use a dedicated non-superuser role (see README, APP_DB_USER)")
	}

	st := store.New(pool, cfg.EncryptionSecret)
	if err := st.HoldMailOnRecovery(ctx); err != nil {
		return fmt.Errorf("quarantine mail after interrupted restore: %w", err)
	}
	if err := st.EnsureAdmin(ctx, cfg.AdminUsername, cfg.AdminPassword, cfg.AdminPasswordReset); err != nil {
		return err
	}
	// Festschreibung: freeze a content snapshot for invoices issued before the
	// snapshot columns existed, so the Beleg renders from the frozen record. This
	// reproduces the current live values, so no displayed amount changes.
	// Non-fatal: the backfill is idempotent and only fills missing snapshots, so a
	// failure here degrades gracefully (those invoices render live) and is retried
	// on the next boot — don't block startup on it.
	if n, err := st.BackfillInvoiceSnapshots(ctx); err != nil {
		slog.Error("invoice snapshot backfill failed (continuing, retried next boot)", "err", err)
	} else if n > 0 {
		slog.Info("backfilled invoice snapshots", "count", n)
	}
	// Re-encrypt any legacy plaintext/v1 TOTP seeds to v2 (T-06). Non-fatal: the
	// dual-read still works if this fails, and it retries on the next boot.
	if n, err := st.MigrateTotpSecretsToV2(ctx); err != nil {
		slog.Error("TOTP seed migration failed (continuing, retried next boot)", "err", err)
	} else if n > 0 {
		slog.Info("migrated TOTP seeds to v2 encryption", "count", n)
	}
	slog.Info("bootstrap complete")

	// Background maintenance: purge expired sessions and stale rate-limit rows on a
	// timer, so cleanup no longer depends on /healthz being hit — and /healthz can
	// stay a cheap, side-effect-free probe instead of running DELETEs per request.
	// Waited for at shutdown like the backup loop: without the wait, pool.Close()
	// fired under an in-flight tick — a mail could be DELIVERED but its
	// status='sent' write fail on the closed pool, and the next boot re-sent it.
	var purgeWG sync.WaitGroup
	purgeWG.Add(1)

	// Encrypted backups: scheduled writer (in-app) + on-demand download handler.
	// Seed the schedule from env on first boot; thereafter it is GUI-editable.
	if err := st.EnsureBackupSettings(ctx, models.BackupSettings{
		VolumeCron: "0 3 * * *",
		VolumeKeep: cfg.BackupKeep,
		S3Cron:     "0 4 * * *",
		S3Keep:     cfg.S3Keep,
	}); err != nil {
		return err
	}
	bk := newBackup(cfg, pool, st, 0, false)
	var bkWG sync.WaitGroup
	if bk.Enabled() {
		slog.Info("encrypted backups enabled (schedule via GUI)", "dir", cfg.BackupDir)
		bkWG.Add(1)
		go func() { defer bkWG.Done(); bk.Loop(ctx, slog.Default()) }()
	} else {
		slog.Info("backups disabled (set BACKUP_ENCRYPTION_KEY to enable)")
	}

	srv, err := server.New(cfg, st, bk)
	if err != nil {
		return err
	}
	srv.SetRestoreLease(appLease.Exclusive)
	go func() { defer purgeWG.Done(); purgeLoop(ctx, cfg, st, srv) }()

	httpServer := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
		// Server-internal errors (TLS handshakes, port problems, its own panic
		// lines) otherwise go through the std log package and never reach the
		// JSON log stream everything else uses.
		ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelError),
	}

	monitor := func() error {
		if err := appLease.Monitor(ctx, 5*time.Second); err != nil {
			// Remove readiness before stopping: an offline restore may already
			// own the exclusive database lease.
			srv.FailClosed()
			return fmt.Errorf("application maintenance lease lost: %w", err)
		}
		return nil
	}
	slog.Info("listening", "addr", ":"+cfg.Port)
	return supervise(ctx, stop, monitor, httpServer.ListenAndServe, func() error {
		slog.Info("shutting down")
		return drainAndStop(srv, httpServer, &bkWG, &purgeWG, time.Now().Add(shutdownBudget))
	})
}

// supervise preserves worker failures while still allowing an orderly drain.
func supervise(ctx context.Context, stop context.CancelFunc, monitor, serve, drain func() error) error {
	var workers sync.WaitGroup
	var leaseErr, listenerErr error
	workers.Go(func() {
		leaseErr = monitor()
		if leaseErr != nil {
			stop()
		}
	})
	workers.Go(func() {
		if err := serve(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			listenerErr = fmt.Errorf("HTTP listener: %w", err)
			stop()
		}
	})
	<-ctx.Done()
	drainErr := drain()
	workers.Wait()
	return errors.Join(leaseErr, listenerErr, drainErr)
}

// Shutdown bounds. Every mail send (single, batch or outbox) has its own
// store.MailDeliveryBudget (45s); the drain must outlast one of them so an
// accepted SMTP dialog is settled rather than stranded as "sending". The total
// stays below docker-compose's stop_grace_period (120s) so the process exits
// on its own instead of being SIGKILLed mid-bookkeeping.
const (
	httpShutdownTimeout = 60 * time.Second
	shutdownBudget      = 100 * time.Second
)

// drainAndStop shuts the process down in order: stop admitting background
// work and cancel it (mail loops stop between messages), stop HTTP (in-flight
// handlers, including a batch Mahnlauf, finish their current mail), then wait
// for background tasks, the backup loop and the maintenance tick — all bounded
// by one absolute deadline.
func drainAndStop(srv *server.Server, httpServer *http.Server, bkWG, purgeWG *sync.WaitGroup, deadline time.Time) error {
	srv.BeginShutdown()
	httpDeadline := time.Now().Add(httpShutdownTimeout)
	if httpDeadline.After(deadline) {
		httpDeadline = deadline
	}
	shutdownCtx, cancel := context.WithDeadline(context.Background(), httpDeadline)
	err := httpServer.Shutdown(shutdownCtx)
	cancel()
	if err != nil {
		slog.Warn("shutdown: HTTP requests still running at the deadline", "err", err)
	}
	waitCtx, cancelWait := context.WithDeadline(context.Background(), deadline)
	if werr := srv.WaitBackground(waitCtx); werr != nil {
		slog.Warn("shutdown: background tasks still running at the deadline; exiting anyway")
	}
	cancelWait()
	// Give an in-flight scheduled backup the remaining window to finish cleanly
	// (its runs use context.WithoutCancel) rather than being killed mid-dump on
	// deploy. A run cut off here leaves its attempt marker, so the next boot
	// records it as failed instead of repeating it at once; writeFileAtomic
	// guarantees no partial file.
	if !waitTimeout(bkWG, time.Until(deadline)) {
		slog.Warn("shutdown: a scheduled backup was still running at the deadline; exiting anyway")
	}
	// The maintenance tick stops BETWEEN outbox mails on ctx cancel and each
	// mail's own budget is 45s — this wait lets an in-flight delivery finish its
	// bookkeeping instead of leaving a delivered-but-still-pending row behind.
	if !waitTimeout(purgeWG, time.Until(deadline)) {
		slog.Warn("shutdown: the maintenance tick was still running at the deadline; exiting anyway")
	}
	return err
}

// waitTimeout blocks until wg is done or d elapses; it reports whether wg
// finished within the deadline.
func waitTimeout(wg *sync.WaitGroup, d time.Duration) bool {
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// purgeLoop periodically removes expired sessions and stale rate-limit rows until
// ctx is canceled. It runs one purge shortly after boot, then on a fixed tick.
func purgeLoop(ctx context.Context, cfg *config.Config, st *store.Store, srv *server.Server) {
	purge := func() {
		srv.BackgroundTask(ctx, func(taskCtx context.Context) {
			metrics.Inc(metrics.MaintenanceRuns)
			maintenanceTask(taskCtx, 30*time.Second, func(bg context.Context) {
				if err := st.PurgeExpiredSessions(bg); err != nil {
					metrics.Inc(metrics.MaintenanceFails)
					slog.Error("purge sessions", "err", err)
				}
			})
			maintenanceTask(taskCtx, 30*time.Second, func(bg context.Context) {
				if err := st.PurgeStaleRateLimits(bg); err != nil {
					metrics.Inc(metrics.MaintenanceFails)
					slog.Error("purge rate limits", "err", err)
				}
			})
			maintenanceTask(taskCtx, 30*time.Second, func(bg context.Context) {
				if err := st.PurgeExpiredWebauthnCeremonies(bg); err != nil {
					metrics.Inc(metrics.MaintenanceFails)
					slog.Error("purge webauthn ceremonies", "err", err)
				}
			})
			maintenanceTask(taskCtx, 30*time.Second, func(bg context.Context) {
				if err := st.PurgeExpiredImportUploads(bg); err != nil {
					metrics.Inc(metrics.MaintenanceFails)
					slog.Error("purge import uploads", "err", err)
				}
			})
			maintenanceTask(taskCtx, 30*time.Second, func(bg context.Context) {
				if err := st.RecoverStalePaymentImports(bg); err != nil {
					metrics.Inc(metrics.MaintenanceFails)
					slog.Error("recover interrupted payment imports", "err", err)
				}
			})
			// Materialize any due recurring bookings (idempotent).
			maintenanceTask(taskCtx, time.Minute, func(bg context.Context) {
				n, err := st.RunDueRecurring(bg)
				if err != nil {
					metrics.Inc(metrics.MaintenanceFails)
					slog.Error("recurring generation", "err", err)
				}
				if n > 0 { // one failing rule does not undo the bookings of the others
					metrics.Add(metrics.RecurringCreated, int64(n))
					slog.Info("recurring bookings created", "count", n)
					// These are system-created bookings (no HTTP request / user), so record a
					// system-actor audit line — otherwise the entries appear in the DB with no
					// trail explaining who created them. Best-effort: a missing line must not
					// abort the maintenance tick.
					detail := fmt.Sprintf("%d Buchung(en) aus fälligen Serien erzeugt", n)
					if err := st.AddAudit(bg, nil, "system", "recurring_run", "recurring", "", detail, ""); err != nil {
						slog.Error("audit recurring run", "err", err)
					}
				}
			})
			// Optional daily release lookup (UPDATE_CHECK); a no-op otherwise.
			maintenanceTask(taskCtx, 30*time.Second, srv.CheckForUpdate)
			// Snapshot actionable states into the per-user notification center.
			// Stable event keys make every 15-minute refresh idempotent.
			maintenanceTask(taskCtx, time.Minute, func(bg context.Context) {
				if err := srv.RefreshNotifications(bg); err != nil {
					metrics.Inc(metrics.MaintenanceFails)
					slog.Error("refresh notifications", "err", err)
				}
			})
			// Staggered audit-log retention: pure security/auth/ops noise expires after the
			// short window (DSGVO Art. 5(1)(e) data minimisation); business- and tax-relevant
			// events are kept for the long window (§ 132 BAO, 7 years). The classification
			// lives in the store (shortLivedAuditActions); everything not listed defaults to
			// the long window, so a new action is never dropped early by omission.
			// Deliver parked mail (failed synchronous sends). The sender is injected so
			// the store stays free of a config dependency; each delivery gets its own
			// bounded context so one slow SMTP dialog cannot eat the whole tick.
			if cfg.MailEnabled() {
				maintenanceTask(taskCtx, time.Minute, func(bg context.Context) {
					queued, err := st.QueueWeeklyNotificationDigests(bg, time.Now(), cfg.RPOrigin)
					if err != nil {
						metrics.Inc(metrics.MaintenanceFails)
						slog.Error("weekly notification digest", "err", err)
					} else if queued > 0 {
						slog.Info("weekly notification digests queued", "count", queued)
					}
				})
				maintenanceTask(taskCtx, time.Minute, func(mailCtx context.Context) {
					// ProcessMailOutbox observes mailCtx between messages. A message
					// already accepted for delivery retains its own bounded settlement
					// budget so it cannot be sent and left pending on cancellation.
					sent, gaveUp, err := st.ProcessMailOutbox(mailCtx, func(ctx context.Context, messageID, to, subject, body, attName, attType string, attData []byte) error {
						sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
						defer cancel()
						var atts []mail.Attachment
						if attName != "" {
							atts = append(atts, mail.Attachment{Filename: attName, ContentType: attType, Data: attData})
						}
						return mail.SendWithMessageID(sctx, cfg, to, subject, body, atts, messageID)
					})
					if err != nil {
						metrics.Inc(metrics.MaintenanceFails)
						slog.Error("mail outbox", "err", err)
					}
					if sent > 0 {
						metrics.Add(metrics.MailSent, int64(sent))
						slog.Info("mail outbox delivered", "count", sent)
					}
					if gaveUp > 0 {
						metrics.Add(metrics.MailFailed, int64(gaveUp))
						slog.Warn("mail outbox gave up", "count", gaveUp)
					}
				})
			}
			maintenanceTask(taskCtx, 30*time.Second, func(bg context.Context) {
				if err := st.PurgeSentMail(bg, time.Now().Add(-30*24*time.Hour)); err != nil {
					metrics.Inc(metrics.MaintenanceFails)
					slog.Error("purge sent mail", "err", err)
				}
			})
			// Seal new audit rows into the hash chain before the purge, so the
			// purge only ever removes sealed prefixes (0091).
			maintenanceTask(taskCtx, time.Minute, func(bg context.Context) {
				if _, err := st.SealAuditLog(bg); err != nil {
					metrics.Inc(metrics.MaintenanceFails)
					slog.Error("seal audit log", "err", err)
				}
			})
			maintenanceTask(taskCtx, time.Minute, func(bg context.Context) {
				shortCutoff, longCutoff := auditRetentionCutoffs(time.Now())
				if n, err := st.PurgeAuditLog(bg, shortCutoff, longCutoff); err != nil {
					metrics.Inc(metrics.MaintenanceFails)
					slog.Error("purge audit log", "err", err)
				} else if n > 0 {
					metrics.Add(metrics.AuditPurged, n)
					slog.Info("audit log purged", "count", n)
				}
			})
			// Nightly-ish: recompute the whole chain once it is a day old. A
			// failure raises an admin notification on the next refresh.
			maintenanceTask(taskCtx, 5*time.Minute, func(bg context.Context) {
				due, err := st.AuditChainVerifyDue(bg, 24*time.Hour)
				if err != nil {
					metrics.Inc(metrics.MaintenanceFails)
					slog.Error("check audit chain verification schedule", "err", err)
					return
				}
				if !due {
					return
				}
				if report, err := st.VerifyAuditChain(bg); err != nil {
					metrics.Inc(metrics.MaintenanceFails)
					slog.Error("verify audit chain", "err", err)
				} else if !report.OK() {
					metrics.Inc(metrics.MaintenanceFails)
					slog.Error("audit chain verification failed", "problems", report.Problems)
				} else {
					slog.Info("audit chain verified", "rows", report.Checked)
				}
			})
		})
	}
	purge()
	ticker := time.NewTicker(15 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			purge()
		}
	}
}

// maintenanceTask runs one maintenance unit within the caller's lifecycle and
// a bounded deadline, skipping work once shutdown has begun.
func maintenanceTask(parent context.Context, timeout time.Duration, work func(context.Context)) {
	if parent.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	work(ctx)
}

// runCommand dispatches CLI subcommands. Destructive restore requires typed
// confirmation and an offline database lease; the GUI has its own drain gate.
//
// SIGINT/SIGTERM cancel the command's context instead of killing the process,
// so deferred cleanup still runs: pg_dump/pg_restore are stopped, and a
// rehearsal drops its scratch database (a full plaintext copy of production)
// instead of leaving it behind. After the first signal the default behavior
// returns, so a second Ctrl-C still terminates immediately.
func runCommand(cmd string, args []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop)
	switch cmd {
	case "restore":
		return runRestore(ctx, args)
	case "backup":
		return runBackupCLI(ctx, args)
	case "rotate-key":
		return runRotateKeyCLI(ctx, args)
	case "rehearse-restore":
		return runRehearseCLI(ctx, args)
	default:
		return fmt.Errorf("unknown command %q (known: restore, backup, rotate-key, rehearse-restore)", cmd)
	}
}

// openBackup loads config, connects, and builds the backup service for a CLI
// command. The caller must close the returned pool.
func openBackup(ctx context.Context) (*config.Config, *sql.DB, *backup.Service, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, nil, nil, err
	}
	pool, err := db.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, nil, nil, err
	}
	maxBytes, err := backupCLIMaxBytes(os.Getenv("BACKUP_CLI_MAX_BYTES"))
	if err != nil {
		_ = pool.Close()
		return nil, nil, nil, err
	}
	bk := newBackup(cfg, pool, store.New(pool, cfg.EncryptionSecret), maxBytes, true)
	if !bk.Enabled() {
		_ = pool.Close()
		return nil, nil, nil, fmt.Errorf("backups are not configured (set BACKUP_ENCRYPTION_KEY)")
	}
	return cfg, pool, bk, nil
}

// runRestore handles `treckrr restore [--test | --into-empty] <file.dump.enc>`.
func runRestore(parent context.Context, args []string) error {
	var file string
	test := false
	intoEmpty := false
	for _, a := range args {
		switch {
		case a == "--test":
			test = true
		case a == "--into-empty":
			intoEmpty = true
		case strings.HasPrefix(a, "-"):
			return fmt.Errorf("unknown flag %q", a)
		default:
			file = a
		}
	}
	if file == "" || (test && intoEmpty) {
		return fmt.Errorf("usage: treckrr restore [--test | --into-empty] <file.dump.enc>")
	}
	cfg, pool, bk, err := openBackup(parent)
	if err != nil {
		return err
	}
	defer pool.Close()
	ctx, cancel := context.WithTimeout(parent, 10*time.Minute)
	defer cancel()

	if test {
		objects, err := bk.TestRestore(ctx, file)
		if err != nil {
			return err
		}
		slog.Info("test-restore OK", "objects", objects)
		return nil
	}

	// Destructive: require an explicit typed confirmation on the terminal.
	fmt.Fprintf(os.Stderr,
		"WARNING: this OVERWRITES the live database with %s.\nType RESTORE to continue: ", file)
	if answer, err := readLine(ctx, os.Stdin); err != nil || strings.TrimSpace(answer) != "RESTORE" {
		return fmt.Errorf("aborted")
	}
	lease, err := db.AcquireOfflineRestoreLease(ctx, pool)
	if err != nil {
		return err
	}
	defer lease.Close()
	restore := bk.Restore
	if intoEmpty {
		restore = bk.RestoreIntoEmpty
	}
	if err := restore(ctx, file, cfg.DatabaseURL); err != nil {
		return err
	}
	reconcileCtx, cancelReconcile := restoreReconcileContext(ctx)
	defer cancelReconcile()
	st := store.New(pool, cfg.EncryptionSecret)
	if err := st.ReconcileAfterRestore(reconcileCtx); err != nil {
		return fmt.Errorf("restore completed but reconciliation failed; keep the app stopped: %w", err)
	}
	slog.Info("restore complete; reissue public receipt, statement and neighbor portal links and calendar subscriptions", "file", file)
	if held, err := st.HeldMailCount(reconcileCtx); err == nil && held > 0 {
		slog.Warn("restored outbox mail is held; release or discard it on the admin backup page",
			"held", held)
	}
	return nil
}

// restoreReconcileContext gives committed restore state a bounded settlement
// window even when the signal-aware restore context is canceled immediately
// after pg_restore succeeds.
func restoreReconcileContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
}

// readLine reads one line from r, giving up when ctx ends (for example on
// Ctrl-C while waiting for the typed confirmation).
func readLine(ctx context.Context, r io.Reader) (string, error) {
	type result struct {
		line string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		line, err := bufio.NewReader(r).ReadString('\n')
		if err == io.EOF && line != "" {
			err = nil
		}
		done <- result{line, err}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case res := <-done:
		return res.line, res.err
	}
}

// runBackupCLI handles `treckrr backup` — write one encrypted dump to BACKUP_DIR
// (the same path the scheduler uses). Handy for an external cron if preferred.
func runBackupCLI(ctx context.Context, args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("usage: treckrr backup")
	}
	_, pool, bk, err := openBackup(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := bk.RunScheduled(ctx); err != nil {
		return err
	}
	slog.Info("encrypted backup written")
	return nil
}

// runRotateKeyCLI re-encrypts every stored dump from the previous key to the one
// now in BACKUP_ENCRYPTION_KEY. CLI-only: it rewrites every recovery point.
//
// The previous key is read from BACKUP_ENCRYPTION_KEY_OLD rather than an
// argument, so it never lands in the shell history or a process list.
func runRotateKeyCLI(ctx context.Context, args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("usage: treckrr rotate-key   (set BACKUP_ENCRYPTION_KEY to the new key and BACKUP_ENCRYPTION_KEY_OLD to the previous one)")
	}
	oldKey := os.Getenv("BACKUP_ENCRYPTION_KEY_OLD")
	if oldKey == "" {
		return fmt.Errorf("BACKUP_ENCRYPTION_KEY_OLD is not set — it must hold the key the existing dumps were written with")
	}
	_, pool, bk, err := openBackup(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	res, err := bk.RotateKey(ctx, oldKey)
	for _, n := range res.Rotated {
		slog.Info("rotated", "file", n)
	}
	for _, n := range res.Current {
		slog.Info("already uses the current key", "file", n)
	}
	for _, n := range res.Skipped {
		slog.Warn("skipped", "detail", n)
	}
	if errors.Is(err, backup.ErrRotationIncomplete) {
		slog.Error("key rotation incomplete: the skipped dumps still need BACKUP_ENCRYPTION_KEY_OLD — do not retire it; fix the cause and run rotate-key again",
			"rotated", len(res.Rotated), "skipped", len(res.Skipped))
	}
	if err != nil {
		return err
	}
	slog.Info("key rotation finished", "rotated", len(res.Rotated), "already_current", len(res.Current))
	if bk.S3Enabled() {
		slog.Warn("only local backups were rotated; keep the previous key in secure recovery storage for older S3 archives")
	}
	return nil
}

func backupCLIMaxBytes(raw string) (int64, error) {
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 1<<20 || n > 16<<30 {
		return 0, fmt.Errorf("BACKUP_CLI_MAX_BYTES must be between 1 MiB and 16 GiB; provision offline memory accordingly")
	}
	return n, nil
}

// runRehearseCLI restores the newest dump into a scratch database and queries it
// — the real drill behind the panel's "Restore getestet" line.
func runRehearseCLI(ctx context.Context, args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("usage: treckrr rehearse-restore   (needs BACKUP_REHEARSE_URL)")
	}
	_, pool, bk, err := openBackup(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	files, err := bk.List()
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("no stored dump to rehearse")
	}
	enc, err := bk.Open(files[0].Name)
	if err != nil {
		return err
	}
	rep, err := bk.RehearseRestore(ctx, enc)
	if err != nil {
		return err
	}
	slog.Info("restore rehearsal succeeded",
		"file", files[0].Name, "migrations", rep.Migrations,
		"tables", rep.Tables, "rows", rep.Rows, "took", rep.Duration.String())
	return nil
}
