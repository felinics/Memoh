package store_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgerrcode"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/store"
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

func TestInboxAnd4NFPreferencesWithForceRLSOnPostgres(t *testing.T) {
	ctx := t.Context()
	dbtest.RequirePostgres(t)

	cluster := dbtest.StartCluster(t, dbtest.ClusterSpec{
		Migrate: func(mCtx context.Context, cfg db.MigrateConfig) error {
			return db.MigrateUp(mCtx, cfg, migrations.FS)
		},
	})

	pools := cluster.NewDatabase(t).OpenRolePools(t)
	st := store.New()
	now := time.Now().UTC().Truncate(time.Microsecond)
	userA := uuid.NewV7()
	userB := uuid.NewV7()
	tenantA := uuid.NewV7()

	// 1. Insert free-text + templated inbox items with dedup key under actor RLS for userA.
	var insertedID public.InboxItemID
	if err := pools.App.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		return db.WithActorScope(txCtx, tx, userA, func(aCtx context.Context) error {
			item, dedup, err := st.InsertInboxItem(aCtx, tx, ports.StoredInboxItem{
				Item: public.InboxItem{
					ID:              public.NewInboxItemID(),
					RecipientUserID: userA,
					ScopeTenantID:   &tenantA,
					Category:        public.CategoryAccount,
					Severity:        public.SeverityInfo,
					Locale:          public.LocaleEnUS,
					Title:           "Welcome",
					Body:            "Hello from PG18",
					ActionPath:      "/settings",
					CreatedAt:       now,
				},
			}, "dedup:welcome:1")
			if err != nil || dedup {
				t.Fatalf("InsertInboxItem(1): dedup=%v err=%v", dedup, err)
			}
			if item.TemplateID != "" || len(item.TemplateParams) != 0 {
				t.Fatalf("expected NULL template metadata on free-text row, got (%q, %q)", item.TemplateID, string(item.TemplateParams))
			}
			insertedID = item.Item.ID

			dupItem, dedup2, err := st.InsertInboxItem(aCtx, tx, ports.StoredInboxItem{
				Item: public.InboxItem{
					ID:              public.NewInboxItemID(),
					RecipientUserID: userA,
					ScopeTenantID:   &tenantA,
					Category:        public.CategoryAccount,
					Severity:        public.SeverityInfo,
					Locale:          public.LocaleEnUS,
					Title:           "Duplicate",
					Body:            "Should return original",
					CreatedAt:       now,
				},
			}, "dedup:welcome:1")
			if err != nil || !dedup2 || dupItem.Item.ID != insertedID {
				t.Fatalf("InsertInboxItem(dup): id=%s dedup=%v err=%v", dupItem.Item.ID, dedup2, err)
			}

			tplItem, tplDedup, err := st.InsertInboxItem(aCtx, tx, ports.StoredInboxItem{
				Item: public.InboxItem{
					ID:              public.NewInboxItemID(),
					RecipientUserID: userA,
					Category:        public.CategorySecurity,
					Severity:        public.SeverityWarning,
					Locale:          public.LocaleEnUS,
					Title:           "Passkey added",
					Body:            "A passkey was added.",
					CreatedAt:       now.Add(time.Second),
				},
				TemplateID:     public.TemplateInboxSecurityAlertV1,
				TemplateParams: []byte(`{"alert_kind":"passkey_added","occurred_at_utc":"2026-12-07T12:00:00Z"}`),
			}, "")
			if err != nil || tplDedup {
				t.Fatalf("InsertInboxItem(templated): dedup=%v err=%v", tplDedup, err)
			}
			if tplItem.TemplateID != public.TemplateInboxSecurityAlertV1 || len(tplItem.TemplateParams) == 0 {
				t.Fatalf("expected round-tripped template metadata, got (%q, %q)", tplItem.TemplateID, string(tplItem.TemplateParams))
			}
			return nil
		})
	}); err != nil {
		t.Fatalf("WithinGlobalTx(inbox): %v", err)
	}

	// 2. FORCE RLS prevents userB from reading userA's inbox items.
	if err := pools.App.WithinActorRead(ctx, userB, func(aCtx context.Context, r db.GlobalReader) error {
		rows, err := st.ListInboxItems(aCtx, r, ports.InboxListQuery{
			RecipientUserID: userA,
			ReadState:       public.ReadStateAll,
			PageLimit:       10,
		})
		if err != nil {
			return err
		}
		if len(rows) != 0 {
			t.Fatalf("FORCE RLS violation: userB saw %d items belonging to userA", len(rows))
		}
		return nil
	}); err != nil {
		t.Fatalf("WithinActorRead(userB): %v", err)
	}

	// 3. 4NF UNIQUE NULLS NOT DISTINCT upsert on global (scope_tenant_id IS NULL) and tenant scopes.
	if err := pools.App.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		return db.WithActorScope(txCtx, tx, userA, func(aCtx context.Context) error {
			if _, err := st.UpsertChannelPreference(aCtx, tx, public.ChannelPreferenceEntry{
				ID:        uuid.NewV7(),
				UserID:    userA,
				Category:  public.CategoryAccount,
				Channel:   public.ChannelInApp,
				Enabled:   false,
				UpdatedAt: now,
			}); err != nil {
				return err
			}
			// Upserting same global cell updates in place (NULLS NOT DISTINCT), leaving sibling channel intact.
			if _, err := st.UpsertChannelPreference(aCtx, tx, public.ChannelPreferenceEntry{
				ID:        uuid.NewV7(),
				UserID:    userA,
				Category:  public.CategoryAccount,
				Channel:   public.ChannelInApp,
				Enabled:   true,
				UpdatedAt: now.Add(time.Minute),
			}); err != nil {
				return err
			}
			if _, err := st.UpsertChannelPreference(aCtx, tx, public.ChannelPreferenceEntry{
				ID:            uuid.NewV7(),
				UserID:        userA,
				ScopeTenantID: &tenantA,
				Category:      public.CategoryAccount,
				Channel:       public.ChannelInApp,
				Enabled:       false,
				UpdatedAt:     now.Add(2 * time.Minute),
			}); err != nil {
				return err
			}
			rows, err := st.ListUserPreferencesForScopes(aCtx, tx, userA, &tenantA)
			if err != nil {
				return err
			}
			if len(rows) != 2 {
				t.Fatalf("expected exactly 2 4NF rows (1 global updated in place + 1 tenant), got %d", len(rows))
			}
			effTenant, found, err := st.GetEffectiveChannelPreference(aCtx, tx, userA, &tenantA, public.CategoryAccount, public.ChannelInApp)
			if err != nil || !found || effTenant.Enabled {
				t.Fatalf("expected tenant override false, got (%+v, found=%v, err=%v)", effTenant, found, err)
			}
			effGlobal, found, err := st.GetEffectiveChannelPreference(aCtx, tx, userA, nil, public.CategoryAccount, public.ChannelInApp)
			if err != nil || !found || !effGlobal.Enabled {
				t.Fatalf("expected global override true, got (%+v, found=%v, err=%v)", effGlobal, found, err)
			}
			return nil
		})
	}); err != nil {
		t.Fatalf("WithinGlobalTx(4NF prefs): %v", err)
	}

	// 4. EraseUserNotifications clears both inbox items and 4NF preferences for userA.
	if err := pools.App.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		return db.WithActorScope(txCtx, tx, userA, func(aCtx context.Context) error {
			return st.EraseUserNotifications(aCtx, tx, userA)
		})
	}); err != nil {
		t.Fatalf("EraseUserNotifications: %v", err)
	}
	if err := pools.App.WithinActorRead(ctx, userA, func(aCtx context.Context, r db.GlobalReader) error {
		cnt, err := st.CountUnreadInboxItems(aCtx, r, userA, nil)
		if err != nil || cnt != 0 {
			t.Fatalf("after erasure unread count = (%d, %v), want (0, nil)", cnt, err)
		}
		prefs, err := st.ListUserPreferencesForScopes(aCtx, r, userA, &tenantA)
		if err != nil || len(prefs) != 0 {
			t.Fatalf("after erasure prefs = (%d, %v), want (0, nil)", len(prefs), err)
		}
		return nil
	}); err != nil {
		t.Fatalf("WithinActorRead(after erasure): %v", err)
	}
}

func TestWorkerCleanupGlobalTxRLSAndTightenedPreferencesGrantsOnPostgres(t *testing.T) {
	ctx := t.Context()
	dbtest.RequirePostgres(t)

	cluster := dbtest.StartCluster(t, dbtest.ClusterSpec{
		Migrate: func(mCtx context.Context, cfg db.MigrateConfig) error {
			return db.MigrateUp(mCtx, cfg, migrations.FS)
		},
	})

	pools := cluster.NewDatabase(t).OpenRolePools(t)
	st := store.New()
	now := time.Now().UTC().Truncate(time.Microsecond)
	userA := uuid.NewV7()
	userB := uuid.NewV7()
	tenantDoomed := uuid.NewV7()
	tenantKeep := uuid.NewV7()

	// Seed aged + fresh inbox items and tenant/global preferences under actor RLS.
	old1ID := public.NewInboxItemID()
	old2ID := public.NewInboxItemID()
	freshKeepID := public.NewInboxItemID()
	doomedTenantItemID := public.NewInboxItemID()
	keepTenantItemID := public.NewInboxItemID()

	seedUser := func(uid uuid.UUID, items []public.InboxItem, prefs []public.ChannelPreferenceEntry) {
		t.Helper()
		if err := pools.App.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
			return db.WithActorScope(txCtx, tx, uid, func(aCtx context.Context) error {
				for _, item := range items {
					if _, _, insErr := st.InsertInboxItem(aCtx, tx, ports.StoredInboxItem{Item: item}, ""); insErr != nil {
						return insErr
					}
				}
				for _, pref := range prefs {
					if _, upErr := st.UpsertChannelPreference(aCtx, tx, pref); upErr != nil {
						return upErr
					}
				}
				return nil
			})
		}); err != nil {
			t.Fatalf("seed user %s: %v", uid, err)
		}
	}

	seedUser(userA, []public.InboxItem{
		{ID: old1ID, RecipientUserID: userA, Category: public.CategorySystem, Severity: public.SeverityInfo, Locale: public.LocaleEnUS, Title: "Old1", Body: "B", CreatedAt: now.Add(-120 * 24 * time.Hour)},
		{ID: old2ID, RecipientUserID: userA, Category: public.CategorySystem, Severity: public.SeverityInfo, Locale: public.LocaleEnUS, Title: "Old2", Body: "B", CreatedAt: now.Add(-95 * 24 * time.Hour)},
		{ID: freshKeepID, RecipientUserID: userA, Category: public.CategorySystem, Severity: public.SeverityInfo, Locale: public.LocaleEnUS, Title: "Fresh", Body: "B", CreatedAt: now.Add(-24 * time.Hour)},
		{ID: doomedTenantItemID, RecipientUserID: userA, ScopeTenantID: &tenantDoomed, Category: public.CategoryTenant, Severity: public.SeverityInfo, Locale: public.LocaleEnUS, Title: "Doomed", Body: "B", CreatedAt: now.Add(-time.Hour)},
		{ID: keepTenantItemID, RecipientUserID: userA, ScopeTenantID: &tenantKeep, Category: public.CategoryTenant, Severity: public.SeverityInfo, Locale: public.LocaleEnUS, Title: "KeepTenant", Body: "B", CreatedAt: now.Add(-time.Hour)},
	}, []public.ChannelPreferenceEntry{
		{ID: uuid.NewV7(), UserID: userA, ScopeTenantID: &tenantDoomed, Category: public.CategoryTenant, Channel: public.ChannelInApp, Enabled: false, UpdatedAt: now},
		{ID: uuid.NewV7(), UserID: userA, ScopeTenantID: &tenantKeep, Category: public.CategoryTenant, Channel: public.ChannelInApp, Enabled: false, UpdatedAt: now},
		{ID: uuid.NewV7(), UserID: userA, Category: public.CategoryAccount, Channel: public.ChannelInApp, Enabled: false, UpdatedAt: now},
	})
	seedUser(userB, []public.InboxItem{
		{ID: public.NewInboxItemID(), RecipientUserID: userB, ScopeTenantID: &tenantDoomed, Category: public.CategoryTenant, Severity: public.SeverityInfo, Locale: public.LocaleEnUS, Title: "DoomedB", Body: "B", CreatedAt: now.Add(-time.Hour)},
	}, []public.ChannelPreferenceEntry{
		{ID: uuid.NewV7(), UserID: userB, ScopeTenantID: &tenantDoomed, Category: public.CategoryTenant, Channel: public.ChannelInApp, Enabled: false, UpdatedAt: now},
	})

	// 1. Tightened role_worker grants on notif_preferences: INSERT and UPDATE must fail with SQLSTATE 42501.
	_, workerInsErr := pools.Worker.RawPool().Exec(ctx, `
INSERT INTO public.notif_preferences (id, user_id, scope_tenant_id, category, channel, enabled, updated_at)
VALUES ($1, $2, NULL, 'SYSTEM', 'in_app', false, $3)`, uuid.NewV7(), userA, now)
	dbtest.AssertSQLState(t, workerInsErr, pgerrcode.InsufficientPrivilege)

	_, workerUpdErr := pools.Worker.RawPool().Exec(ctx, `UPDATE public.notif_preferences SET enabled = true WHERE user_id = $1`, userA)
	dbtest.AssertSQLState(t, workerUpdErr, pgerrcode.InsufficientPrivilege)

	// 2. role_worker WithinActorRead stays strictly actor-isolated (userA sees only userA, never userB).
	if err := pools.Worker.WithinActorRead(ctx, userA, func(aCtx context.Context, r db.GlobalReader) error {
		rowsB, listErr := st.ListUserPreferencesForScopes(aCtx, r, userB, &tenantDoomed)
		if listErr != nil {
			return listErr
		}
		if len(rowsB) != 0 {
			t.Fatalf("role_worker WithinActorRead leaked %d rows for userB under userA actor scope", len(rowsB))
		}
		effA, foundA, effErr := st.GetEffectiveChannelPreference(aCtx, r, userA, &tenantDoomed, public.CategoryTenant, public.ChannelInApp)
		if effErr != nil || !foundA || effA.Enabled {
			t.Fatalf("expected userA tenant pref false via role_worker WithinActorRead, got (%+v, found=%v, err=%v)", effA, foundA, effErr)
		}
		return nil
	}); err != nil {
		t.Fatalf("role_worker WithinActorRead: %v", err)
	}

	// 3. Bare role_worker connection (no app.global_tx='on') and WithinTenantTx (app.tenant_id set) delete 0 rows under RLS.
	bareTag, err := pools.Worker.RawPool().Exec(ctx, `DELETE FROM public.notif_inbox_items WHERE created_at < $1`, now.Add(-90*24*time.Hour))
	if err != nil {
		t.Fatalf("bare worker delete inbox: %v", err)
	}
	if bareTag.RowsAffected() != 0 {
		t.Fatalf("bare role_worker deleted %d inbox rows without app.global_tx='on', want 0", bareTag.RowsAffected())
	}
	barePrefTag, err := pools.Worker.RawPool().Exec(ctx, `DELETE FROM public.notif_preferences WHERE scope_tenant_id = $1`, tenantDoomed)
	if err != nil {
		t.Fatalf("bare worker delete prefs: %v", err)
	}
	if barePrefTag.RowsAffected() != 0 {
		t.Fatalf("bare role_worker deleted %d preference rows without app.global_tx='on', want 0", barePrefTag.RowsAffected())
	}

	// 4. PurgeAgedInboxItems under role_worker WithinGlobalTx purges oldest expired items in bounded batches.
	cutoff := now.Add(-90 * 24 * time.Hour)
	var batch1, batch2, batch3 int64
	if err := pools.Worker.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var pErr error
		batch1, pErr = st.PurgeAgedInboxItems(txCtx, tx, cutoff, 1)
		if pErr != nil {
			return pErr
		}
		batch2, pErr = st.PurgeAgedInboxItems(txCtx, tx, cutoff, 10)
		if pErr != nil {
			return pErr
		}
		batch3, pErr = st.PurgeAgedInboxItems(txCtx, tx, cutoff, 10)
		return pErr
	}); err != nil {
		t.Fatalf("PurgeAgedInboxItems: %v", err)
	}
	if batch1 != 1 || batch2 != 1 || batch3 != 0 {
		t.Fatalf("PurgeAgedInboxItems batches = (%d, %d, %d), want (1, 1, 0)", batch1, batch2, batch3)
	}

	// 5. DeleteTenantInboxItems & DeleteTenantPreferences under role_worker WithinGlobalTx remove only doomedTenant rows.
	var delItems1, delItems2, delPrefs1, delPrefs2 int64
	if err := pools.Worker.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var dErr error
		delItems1, dErr = st.DeleteTenantInboxItems(txCtx, tx, tenantDoomed, 1)
		if dErr != nil {
			return dErr
		}
		delItems2, dErr = st.DeleteTenantInboxItems(txCtx, tx, tenantDoomed, 10)
		if dErr != nil {
			return dErr
		}
		delPrefs1, dErr = st.DeleteTenantPreferences(txCtx, tx, tenantDoomed, 1)
		if dErr != nil {
			return dErr
		}
		delPrefs2, dErr = st.DeleteTenantPreferences(txCtx, tx, tenantDoomed, 10)
		return dErr
	}); err != nil {
		t.Fatalf("DeleteTenant* under WithinGlobalTx: %v", err)
	}
	if delItems1 != 1 || delItems2 != 1 || delPrefs1 != 1 || delPrefs2 != 1 {
		t.Fatalf("DeleteTenant batches = items(%d,%d) prefs(%d,%d), want (1,1) (1,1)", delItems1, delItems2, delPrefs1, delPrefs2)
	}

	// Verify surviving rows on role_admin_ro: freshKeepID + keepTenantItemID remain; global + tenantKeep prefs remain.
	var remInbox, remDoomedInbox, remPrefs, remDoomedPrefs int
	if err := pools.AdminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.notif_inbox_items`).Scan(&remInbox); err != nil {
		t.Fatalf("count remaining inbox: %v", err)
	}
	if err := pools.AdminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.notif_inbox_items WHERE scope_tenant_id = $1`, tenantDoomed).Scan(&remDoomedInbox); err != nil {
		t.Fatalf("count remaining doomed inbox: %v", err)
	}
	if err := pools.AdminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.notif_preferences`).Scan(&remPrefs); err != nil {
		t.Fatalf("count remaining prefs: %v", err)
	}
	if err := pools.AdminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.notif_preferences WHERE scope_tenant_id = $1`, tenantDoomed).Scan(&remDoomedPrefs); err != nil {
		t.Fatalf("count remaining doomed prefs: %v", err)
	}
	if remInbox != 2 || remDoomedInbox != 0 || remPrefs != 2 || remDoomedPrefs != 0 {
		t.Fatalf("surviving counts = inbox=%d (doomed=%d) prefs=%d (doomed=%d), want 2 (0) / 2 (0)",
			remInbox, remDoomedInbox, remPrefs, remDoomedPrefs)
	}
}
