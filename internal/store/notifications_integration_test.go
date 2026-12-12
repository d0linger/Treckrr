package store_test

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"
)

// TestNotificationsIntegration verifies role scoping, event deduplication,
// ownership, read/dismiss state and weekly outbox idempotency on PostgreSQL.
func TestNotificationsIntegration(t *testing.T) {
	st, pool := scratchStore(t)
	ctx := context.Background()
	adminID, err := st.CreateUser(ctx, "notify-admin", "notify-admin-password-1", models.RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	editorID, err := st.CreateUser(ctx, "notify-editor", "notify-editor-password-1", models.RoleEditor)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateUserAccount(ctx, adminID, "notify-admin", "notify-admin@example.invalid"); err != nil {
		t.Fatal(err)
	}

	source := &store.NotificationSource{
		DedupeKey: "backup:failed:1", Kind: "backup", Tone: "bad", Title: "Backup fehlgeschlagen",
		Detail: "vor 2 Stunden", Href: "/admin/backup", AdminOnly: true,
	}
	if err := st.RefreshNotifications(ctx, source); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if err := st.RefreshNotifications(ctx, source); err != nil {
		t.Fatalf("deduplicated refresh: %v", err)
	}
	items, err := st.ListNotifications(ctx, adminID, 100)
	if err != nil || len(items) != 1 {
		t.Fatalf("admin notifications: %v / %+v", err, items)
	}
	if editorItems, err := st.ListNotifications(ctx, editorID, 100); err != nil || len(editorItems) != 0 {
		t.Fatalf("admin-only notification leaked to editor: %v / %+v", err, editorItems)
	}
	if count, err := st.UnreadNotificationCount(ctx, adminID); err != nil || count != 1 {
		t.Fatalf("unread count = %d, %v; want 1", count, err)
	}
	href, err := st.OpenNotification(ctx, adminID, items[0].ID)
	if err != nil || href != "/admin/backup" {
		t.Fatalf("open = %q, %v", href, err)
	}
	if _, err := st.OpenNotification(ctx, editorID, items[0].ID); err != store.ErrNotFound {
		t.Fatalf("cross-user open = %v, want ErrNotFound", err)
	}

	if err := st.UpdateNotificationPreferences(ctx, adminID, true); err != nil {
		t.Fatal(err)
	}
	prefs, err := st.NotificationPreferences(ctx, adminID)
	if err != nil || !prefs.WeeklyEmail {
		t.Fatalf("preferences: %+v / %v", prefs, err)
	}
	now := time.Now()
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).
		AddDate(0, 0, -(int(now.Weekday())+6)%7)
	if _, err := pool.ExecContext(ctx, `UPDATE notifications SET created_at=$2 WHERE id=$1`, items[0].ID, start.AddDate(0, 0, -1)); err != nil {
		t.Fatal(err)
	}
	if queued, err := st.QueueWeeklyNotificationDigests(ctx, now, "https://treckrr.example"); err != nil || queued != 1 {
		t.Fatalf("first digest: queued=%d err=%v", queued, err)
	}
	if queued, err := st.QueueWeeklyNotificationDigests(ctx, now, "https://treckrr.example"); err != nil || queued != 0 {
		t.Fatalf("duplicate digest: queued=%d err=%v", queued, err)
	}
	var mails int
	if err := pool.QueryRowContext(ctx, `SELECT count(*) FROM mail_outbox WHERE delivery_key=$1`,
		"notification-digest:"+strconv.FormatInt(adminID, 10)+":"+start.Format("2006-01-02")).Scan(&mails); err != nil || mails != 1 {
		t.Fatalf("digest intents = %d, %v; want 1", mails, err)
	}

	if err := st.DismissNotification(ctx, adminID, items[0].ID); err != nil {
		t.Fatal(err)
	}
	if items, err := st.ListNotifications(ctx, adminID, 100); err != nil || len(items) != 0 {
		t.Fatalf("dismissed notification remains visible: %v / %+v", err, items)
	}
	long := *source
	long.DedupeKey = "backup:long-display:1"
	long.Title = strings.Repeat("ä", 201)
	long.Detail = strings.Repeat("ö", 1001)
	if err := st.RefreshNotifications(ctx, &long); err != nil {
		t.Fatalf("long display text blocked refresh: %v", err)
	}
	items, err = st.ListNotifications(ctx, adminID, 100)
	if err != nil || len(items) != 1 || utf8.RuneCountInString(items[0].Title) != 200 || utf8.RuneCountInString(items[0].Detail) != 1000 {
		t.Fatalf("long display text was not safely truncated: %v / %+v", err, items)
	}
	bad := *source
	bad.DedupeKey = "bad-target"
	bad.Href = "//attacker.invalid"
	if err := st.RefreshNotifications(ctx, &bad); err == nil {
		t.Fatal("unsafe notification target must be rejected")
	}
	// A notification that names a neighbor has to link the neighbor, or an
	// erasure could not find it.
	unlinked := *source
	unlinked.DedupeKey, unlinked.Kind = "due:1:1:unlinked", "due"
	if err := st.RefreshNotifications(ctx, &unlinked); err == nil {
		t.Fatal("a notification that names a neighbor without linking it must be rejected")
	}
}

func TestNotificationRefreshWithOneConnectionIntegration(t *testing.T) {
	st, pool := scratchStore(t)
	pool.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := st.RefreshNotifications(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestDigestRecipientAtDeliveryIntegration(t *testing.T) {
	st, pool := scratchStore(t)
	ctx := t.Context()
	for _, scenario := range []string{"unchanged", "changed address", "disabled", "opted out", "unknown owner"} {
		t.Run(scenario, func(t *testing.T) {
			name := strings.ReplaceAll(scenario, " ", "-")
			address := name + "@example.invalid"
			user, err := st.CreateUser(ctx, name, "synthetic-password-for-digest-1", models.RoleEditor)
			if err != nil {
				t.Fatal(err)
			}
			if err := st.UpdateUserAccount(ctx, user, name, address); err != nil {
				t.Fatal(err)
			}
			if err := st.UpdateNotificationPreferences(ctx, user, true); err != nil {
				t.Fatal(err)
			}
			key := "notification-digest:" + strconv.FormatInt(user, 10) + ":2026-11-02"
			if scenario == "unknown owner" {
				key = "legacy-without-owner"
			}
			intent, _, err := st.CreateMailIntent(ctx, store.OutboxMail{Kind: "digest", Recipient: address,
				Subject: "Wochenübersicht", Body: "Bericht", DeliveryKey: key})
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "changed address":
				err = st.UpdateUserAccount(ctx, user, name, "new-"+address)
			case "disabled":
				err = st.DeleteUserSafe(ctx, user)
			case "opted out":
				err = st.UpdateNotificationPreferences(ctx, user, false)
			}
			if err != nil {
				t.Fatal(err)
			}
			// A newly created intent has an initial grace period for the
			// immediate sender. Exercise the background retry after it is due.
			if _, err := pool.ExecContext(ctx, "UPDATE mail_outbox SET next_attempt_at=now() WHERE id=$1", intent.ID); err != nil {
				t.Fatal(err)
			}
			calls := 0
			delivered, _, err := st.ProcessMailOutbox(ctx, func(context.Context, string, string, string, string, string, string, []byte) error {
				calls++
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			wantCalls, wantStatus := 0, store.MailStatusHeld
			if scenario == "unchanged" {
				wantCalls, wantStatus = 1, store.MailStatusSent
			}
			var status string
			if err := pool.QueryRowContext(ctx, "SELECT status FROM mail_outbox WHERE id=$1", intent.ID).Scan(&status); err != nil ||
				calls != wantCalls || delivered != wantCalls || status != wantStatus {
				t.Fatalf("digest delivery: calls=%d delivered=%d status=%q err=%v", calls, delivered, status, err)
			}
		})
	}
}

func TestWeeklyDigestNeighborErasureIntegration(t *testing.T) {
	st, pool, _, neighbor := scratchBookingFixture(t)
	ctx := t.Context()
	other, err := st.CreateNeighbor(ctx, "Other synthetic neighbor", "")
	if err != nil {
		t.Fatal(err)
	}
	user, err := st.CreateUser(ctx, "digest-editor", "digest-editor-password-1", models.RoleEditor)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateUserAccount(ctx, user, "digest-editor", "digest@example.invalid"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateNotificationPreferences(ctx, user, true); err != nil {
		t.Fatal(err)
	}
	notice := &store.NotificationSource{
		DedupeKey: "test-digest-feedback", Kind: "feedback", Tone: "warn", Title: "Einwand", Detail: "Synthetic private text",
		Href: "/neighbors/" + strconv.FormatInt(neighbor, 10), WriterOnly: true, NeighborID: neighbor,
	}
	if err := st.RefreshNotifications(ctx, notice); err != nil {
		t.Fatal(err)
	}
	week := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	if _, err := pool.ExecContext(ctx, `UPDATE notifications SET created_at=$1 WHERE dedupe_key=$2`, week.AddDate(0, 0, -1), notice.DedupeKey); err != nil {
		t.Fatal(err)
	}
	if n, err := st.QueueWeeklyNotificationDigests(ctx, week, "https://example.invalid"); err != nil || n != 1 {
		t.Fatalf("queue weekly digest: %d, %v", n, err)
	}
	var body string
	if err := pool.QueryRowContext(ctx, `SELECT body FROM mail_outbox WHERE kind='digest'`).Scan(&body); err != nil ||
		strings.Contains(body, notice.Detail) || !strings.Contains(body, "https://example.invalid/notifications") {
		t.Fatalf("new digest contains personal data or lacks its inbox link: %q, %v", body, err)
	}
	legacy := func(date, href string) int64 {
		t.Helper()
		m, _, err := st.CreateMailIntent(ctx, store.OutboxMail{Kind: "digest", Recipient: "digest@example.invalid",
			Subject: "Wochenübersicht", Body: "- Einwand: Synthetic private text\n  https://example.invalid" + href + "\n",
			DeliveryKey: "notification-digest:" + strconv.FormatInt(user, 10) + ":" + date})
		if err != nil {
			t.Fatal(err)
		}
		return m.ID
	}
	erasedMail := legacy("2026-11-02", notice.Href)
	prefixedMail := legacy("2026-11-09", "/apps/treckrr"+notice.Href)
	retained := legacy("2026-11-16", "/neighbors/"+strconv.FormatInt(other, 10)+"?year=1")
	if err := st.AnonymizeNeighbor(ctx, neighbor); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id          int64
		wantDetails bool
	}{{erasedMail, false}, {prefixedMail, false}, {retained, true}} {
		if err := pool.QueryRowContext(ctx, `SELECT body FROM mail_outbox WHERE id=$1`, tc.id).Scan(&body); err != nil || strings.Contains(body, notice.Detail) != tc.wantDetails {
			t.Fatalf("stored legacy digest %d: body=%q err=%v", tc.id, body, err)
		}
	}
	// Simulate a pre-upgrade queued digest for an erasure that already ran.
	id := legacy("2026-11-23", "/apps/treckrr/recurring")
	if _, err := pool.ExecContext(ctx, `UPDATE mail_outbox SET next_attempt_at=
		CASE WHEN id IN ($1,$2) THEN now() ELSE now()+interval '1 day' END`, id, retained); err != nil {
		t.Fatal(err)
	}
	var sentBodies []string
	delivered, exhausted, err := st.ProcessMailOutbox(ctx, func(_ context.Context, _, _, _, text, _, _ string, _ []byte) error {
		sentBodies = append(sentBodies, text)
		return nil
	})
	if err != nil || delivered != 2 || exhausted != 0 || len(sentBodies) != 2 {
		t.Fatalf("legacy worker delivery: bodies=%q delivered=%d exhausted=%d err=%v", sentBodies, delivered, exhausted, err)
	}
	for _, body := range sentBodies {
		if !strings.Contains(body, "Benachrichtigungen") || strings.Contains(body, notice.Detail) {
			t.Fatalf("unsafe legacy worker delivery: %q", body)
		}
	}
}

// TestDemotionDropsAdminNotificationsIntegration pins that admin-only notices
// leave an account together with its administrator role, while its other
// notices stay, and that an admin-only source cannot link outside /admin/.
func TestDemotionDropsAdminNotificationsIntegration(t *testing.T) {
	st, _ := scratchStore(t)
	ctx := context.Background()
	demotedID, err := st.CreateUser(ctx, "demote-admin", "demote-admin-password-1", models.RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateUser(ctx, "remaining-admin", "remaining-admin-password-1", models.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	if err := st.RefreshNotifications(ctx, &store.NotificationSource{
		DedupeKey: "audit:chain:demote", Kind: "security", Tone: "bad", Title: "Prüfkette verletzt",
		Href: "/admin/system", AdminOnly: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.NotifyUser(ctx, demotedID, store.NotificationSource{
		DedupeKey: "security:own", Kind: "security", Tone: "warn", Title: "Passwort geändert", Href: "/profile",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetRoleSafe(ctx, demotedID, models.RoleEditor); err != nil {
		t.Fatal(err)
	}
	items, err := st.ListNotifications(ctx, demotedID, 100)
	if err != nil || len(items) != 1 || items[0].Href != "/profile" {
		t.Fatalf("after demotion: %v / %+v; want only the account's own notice", err, items)
	}
	if err := st.RefreshNotifications(ctx, &store.NotificationSource{
		DedupeKey: "bad:admin", Kind: "backup", Tone: "bad", Title: "x", Href: "/mahnwesen", AdminOnly: true,
	}); err == nil {
		t.Fatal("admin-only source linking outside /admin/ was accepted")
	}
}

// TestDemotionWaitsForInFlightRefreshIntegration pins the ordering between a
// demotion and a notification refresh that is fanning an admin-only notice out
// at the same moment. The refresh is simulated by a transaction that holds the
// refresh's lock and has inserted, but not committed, an admin notice for the
// account. The demotion must wait for it; a cleanup that ran first could not
// see the uncommitted row, which would then outlive the demotion.
func TestDemotionWaitsForInFlightRefreshIntegration(t *testing.T) {
	st, pool := scratchStore(t)
	ctx := context.Background()
	demotedID, err := st.CreateUser(ctx, "inflight-admin", "inflight-admin-password-1", models.RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateUser(ctx, "inflight-other", "inflight-other-password-1", models.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	refresh, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = refresh.Rollback() }()
	var refreshPID int
	if err := refresh.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&refreshPID); err != nil {
		t.Fatal(err)
	}
	if _, err := refresh.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('neighbor-notifications', 3))`); err != nil {
		t.Fatal(err)
	}
	if _, err := refresh.ExecContext(ctx, `INSERT INTO notifications (user_id,dedupe_key,kind,tone,title,detail,href)
		VALUES ($1,'audit:chain:inflight','security','bad','Prüfkette verletzt','','/admin/system')`, demotedID); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- st.SetRoleSafe(ctx, demotedID, models.RoleEditor) }()
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	waitForDatabaseBlock(t, wait, pool, refreshPID)
	if err := refresh.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var left int
	if err := pool.QueryRowContext(ctx, `SELECT count(*) FROM notifications WHERE user_id=$1 AND starts_with(href,'/admin/')`, demotedID).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("%d admin-only notices outlived the demotion", left)
	}
}
