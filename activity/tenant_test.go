package activity_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/activity"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/tenant"
)

// Fail-first regression (#603): activity.Entry carries Tenant stamped from
// tenant.From(ctx), reads/mutations/prunes isolate to a single tenant when
// ctx has one, TenantOwned() fails closed on unscoped contexts, and MySQL/
// MariaDB preserve exact tenant IDs via sqlkeys NO PAD collation.
func TestActivityTenantRecordAndIsolation(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		ctx := context.Background()
		db := e.Open(t)
		table := fmt.Sprintf("tjo_act_ten_%d", time.Now().UnixNano()%1_000_000_000)

		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		log := activity.New(db, driverName(e)).WithTable(table)
		log.SetClock(func() time.Time { return now })
		if err := log.Migrate(ctx); err != nil {
			t.Fatalf("Migrate: %v", err)
		}

		ctxA := tenant.With(ctx, "acme")
		ctxASpace := tenant.With(ctx, "acme ")
		ctxB := tenant.With(ctx, "beta")
		ctxAll := tenant.All(ctx, "platform-job")

		// Record under tenant A, tenant A with trailing space, tenant B, All (NULL), and All with explicit Tenant A.
		if err := log.Record(ctxA, db, activity.Entry{
			Actor: "user:1", Action: "admin.update", Subject: "orders", SubjectID: "1",
			Changes: map[string]activity.Change{"status": {From: "draft", To: "paid"}},
		}); err != nil {
			t.Fatalf("Record A: %v", err)
		}
		now = now.Add(time.Second)
		if err := log.Record(ctxASpace, db, activity.Entry{
			Actor: "user:1", Action: "admin.update", Subject: "orders", SubjectID: "1",
			Changes: map[string]activity.Change{"status": {From: "draft", To: "space"}},
		}); err != nil {
			t.Fatalf("Record A-space: %v", err)
		}
		now = now.Add(time.Second)
		if err := log.Record(ctxB, db, activity.Entry{
			Actor: "user:1", Action: "admin.update", Subject: "orders", SubjectID: "1",
			Changes: map[string]activity.Change{"status": {From: "draft", To: "shipped"}},
		}); err != nil {
			t.Fatalf("Record B: %v", err)
		}
		now = now.Add(time.Second)
		if err := log.Record(ctxAll, db, activity.Entry{
			Actor: "user:1", Action: "admin.update", Subject: "orders", SubjectID: "1",
			Changes: map[string]activity.Change{"status": {From: "draft", To: "global"}},
		}); err != nil {
			t.Fatalf("Record All: %v", err)
		}
		now = now.Add(time.Second)
		if err := log.Record(ctxAll, db, activity.Entry{
			Tenant: "acme", Actor: "ops:9", Action: "admin.update", Subject: "orders", SubjectID: "1",
			Changes: map[string]activity.Change{"note": {To: "operator fix"}},
		}); err != nil {
			t.Fatalf("Record All explicit tenant: %v", err)
		}

		// Fail-closed Record checks: mismatching explicit Tenant or invalid Tenant.
		if err := log.Record(ctxA, db, activity.Entry{
			Tenant: "beta", Actor: "user:1", Action: "admin.update", Subject: "orders", SubjectID: "1",
		}); !errors.Is(err, activity.ErrTenantMismatch) {
			t.Errorf("Record mismatch = %v, want ErrTenantMismatch", err)
		}
		if err := log.Record(ctxAll, db, activity.Entry{
			Tenant: "../evil", Actor: "user:1", Action: "admin.update", Subject: "orders", SubjectID: "1",
		}); !errors.Is(err, activity.ErrInvalidTenant) {
			t.Errorf("Record invalid tenant = %v, want ErrInvalidTenant", err)
		}

		// Tenant-scoped reads see only their own tenant (and "acme" != "acme " on MySQL/MariaDB).
		forA, err := log.For(ctxA, "orders", "1", 20)
		if err != nil {
			t.Fatalf("For(ctxA): %v", err)
		}
		if len(forA) != 2 {
			t.Fatalf("For(ctxA) len = %d, want 2: %+v", len(forA), forA)
		}
		for _, entry := range forA {
			if entry.Tenant != "acme" {
				t.Errorf("For(ctxA) returned tenant %q, want acme", entry.Tenant)
			}
		}

		recentA, err := log.Recent(ctxA, 20)
		if err != nil || len(recentA) != 2 {
			t.Fatalf("Recent(ctxA) = %d, %v; want 2", len(recentA), err)
		}
		recentB, err := log.Recent(ctxB, 20)
		if err != nil || len(recentB) != 1 || recentB[0].Tenant != "beta" {
			t.Fatalf("Recent(ctxB) = %+v, %v; want 1 beta entry", recentB, err)
		}
		recentAll, err := log.Recent(ctxAll, 20)
		if err != nil || len(recentAll) != 5 {
			t.Fatalf("Recent(ctxAll) = %d, %v; want 5", len(recentAll), err)
		}

		byActorA, err := log.ByActor(ctxA, "user:1")
		if err != nil || len(byActorA) != 1 || byActorA[0].Tenant != "acme" {
			t.Fatalf("ByActor(ctxA, user:1) = %+v, %v; want 1 acme entry", byActorA, err)
		}
		aboutB, err := log.About(ctxB, "orders", "1")
		if err != nil || len(aboutB) != 1 || aboutB[0].Tenant != "beta" {
			t.Fatalf("About(ctxB) = %+v, %v; want 1 beta entry", aboutB, err)
		}

		// ForTenant checks: explicit read, empty/invalid rejected, cross-tenant ctx refused.
		ftA, err := log.ForTenant(ctxAll, "acme", 20)
		if err != nil || len(ftA) != 2 {
			t.Fatalf("ForTenant(acme) = %d, %v; want 2", len(ftA), err)
		}
		if _, err := log.ForTenant(ctxAll, "", 20); !errors.Is(err, activity.ErrInvalidTenant) {
			t.Errorf("ForTenant('') = %v, want ErrInvalidTenant", err)
		}
		if _, err := log.ForTenant(ctxA, "beta", 20); !errors.Is(err, activity.ErrTenantMismatch) {
			t.Errorf("ForTenant(ctxA, beta) = %v, want ErrTenantMismatch", err)
		}

		// Tenant-scoped ReplaceActor, Redact, PrunePrefix, Prune must not touch other tenants.
		if err := log.ReplaceActor(ctxA, "user:1", "anon:a"); err != nil {
			t.Fatalf("ReplaceActor(ctxA): %v", err)
		}
		if entriesB, err := log.ByActor(ctxB, "user:1"); err != nil || len(entriesB) != 1 {
			t.Fatalf("ReplaceActor(ctxA) leaked into tenant B: %+v, %v", entriesB, err)
		}
		if err := log.Redact(ctxA, "orders", "1"); err != nil {
			t.Fatalf("Redact(ctxA): %v", err)
		}
		if entriesB, err := log.About(ctxB, "orders", "1"); err != nil || len(entriesB) != 1 || len(entriesB[0].Changes) == 0 {
			t.Fatalf("Redact(ctxA) leaked into tenant B: %+v, %v", entriesB, err)
		}

		now = now.Add(2 * time.Hour)
		prunedA, err := log.PrunePrefix(ctxA, "admin.", time.Hour)
		if err != nil || prunedA != 2 {
			t.Fatalf("PrunePrefix(ctxA) = %d, %v; want 2", prunedA, err)
		}
		if remaining, err := log.Recent(ctxAll, 20); err != nil || len(remaining) != 3 {
			t.Fatalf("PrunePrefix(ctxA) touched other tenants: remaining=%d, %v", len(remaining), err)
		}

		prunedB, err := log.Prune(ctxB, time.Hour)
		if err != nil || prunedB != 1 {
			t.Fatalf("Prune(ctxB) = %d, %v; want 1", prunedB, err)
		}
		if remaining, err := log.Recent(ctxAll, 20); err != nil || len(remaining) != 2 {
			t.Fatalf("Prune(ctxB) touched other tenants: remaining=%d, %v", len(remaining), err)
		}

		// TenantOwned() fails closed on unscoped context for every operation.
		strict := activity.New(db, driverName(e)).WithTable(table).TenantOwned()
		strict.SetClock(func() time.Time { return now })
		if err := strict.Record(ctx, db, activity.Entry{Action: "x", Subject: "s", SubjectID: "1"}); !errors.Is(err, activity.ErrNoTenant) {
			t.Errorf("TenantOwned Record(unscoped) = %v, want ErrNoTenant", err)
		}
		if _, err := strict.For(ctx, "orders", "1", 10); !errors.Is(err, activity.ErrNoTenant) {
			t.Errorf("TenantOwned For(unscoped) = %v, want ErrNoTenant", err)
		}
		if _, err := strict.ByActor(ctx, "user:1"); !errors.Is(err, activity.ErrNoTenant) {
			t.Errorf("TenantOwned ByActor(unscoped) = %v, want ErrNoTenant", err)
		}
		if _, err := strict.About(ctx, "orders", "1"); !errors.Is(err, activity.ErrNoTenant) {
			t.Errorf("TenantOwned About(unscoped) = %v, want ErrNoTenant", err)
		}
		if _, err := strict.Recent(ctx, 10); !errors.Is(err, activity.ErrNoTenant) {
			t.Errorf("TenantOwned Recent(unscoped) = %v, want ErrNoTenant", err)
		}
		if err := strict.ReplaceActor(ctx, "user:1", "anon"); !errors.Is(err, activity.ErrNoTenant) {
			t.Errorf("TenantOwned ReplaceActor(unscoped) = %v, want ErrNoTenant", err)
		}
		if err := strict.Redact(ctx, "orders", "1"); !errors.Is(err, activity.ErrNoTenant) {
			t.Errorf("TenantOwned Redact(unscoped) = %v, want ErrNoTenant", err)
		}
		if _, err := strict.Prune(ctx, time.Hour); !errors.Is(err, activity.ErrNoTenant) {
			t.Errorf("TenantOwned Prune(unscoped) = %v, want ErrNoTenant", err)
		}
		if _, err := strict.PrunePrefix(ctx, "admin.", time.Hour); !errors.Is(err, activity.ErrNoTenant) {
			t.Errorf("TenantOwned PrunePrefix(unscoped) = %v, want ErrNoTenant", err)
		}
	})
}

// Fail-first regression (#603): Migrate upgrades an existing pre-#603
// tjo_activity table (no tenant column or tenant index) in place without
// losing existing rows, and is idempotent when called again.
func TestActivityMigrateUpgradesLegacyTableWithoutDataLoss(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		ctx := context.Background()
		db := e.Open(t)
		table := fmt.Sprintf("tjo_act_leg_%d", time.Now().UnixNano()%1_000_000_000)

		var createSQL string
		switch e.Kind {
		case testdb.KindPostgres:
			createSQL = `CREATE TABLE ` + table + ` (id BIGSERIAL PRIMARY KEY, at BIGINT NOT NULL, actor VARCHAR(191), action VARCHAR(191) NOT NULL, subject VARCHAR(191) NOT NULL, subject_id VARCHAR(191) NOT NULL, request_id VARCHAR(191), changes TEXT)`
		case testdb.KindMySQL:
			createSQL = `CREATE TABLE ` + table + ` (id BIGINT AUTO_INCREMENT PRIMARY KEY, at BIGINT NOT NULL, actor VARCHAR(191), action VARCHAR(191) NOT NULL, subject VARCHAR(191) NOT NULL, subject_id VARCHAR(191) NOT NULL, request_id VARCHAR(191), changes MEDIUMTEXT, INDEX ` + table + `_subject (subject, subject_id, at))`
		default:
			createSQL = `CREATE TABLE ` + table + ` (id INTEGER PRIMARY KEY AUTOINCREMENT, at BIGINT NOT NULL, actor VARCHAR(191), action VARCHAR(191) NOT NULL, subject VARCHAR(191) NOT NULL, subject_id VARCHAR(191) NOT NULL, request_id VARCHAR(191), changes TEXT)`
		}
		if _, err := db.ExecContext(ctx, createSQL); err != nil {
			t.Fatalf("create legacy table: %v", err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO `+table+` (at, actor, action, subject, subject_id, request_id, changes) VALUES (1700000000000, 'user:old', 'order.created', 'orders', '99', 'req-0', '{}')`); err != nil {
			t.Fatalf("insert legacy row: %v", err)
		}

		log := activity.New(db, driverName(e)).WithTable(table)
		if err := log.Migrate(ctx); err != nil {
			t.Fatalf("first Migrate on legacy table: %v", err)
		}
		if err := log.Migrate(ctx); err != nil {
			t.Fatalf("second Migrate on upgraded table: %v", err)
		}

		// Verify the tenant index exists on every engine (including SQLite).
		idxName := table + "_tenant"
		var (
			idxCount int
			idxErr   error
		)
		switch e.Kind {
		case testdb.KindPostgres:
			idxErr = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT to_regclass($1) AS rel) found WHERE rel IS NOT NULL`, idxName).Scan(&idxCount)
		case testdb.KindMySQL:
			idxErr = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = ? AND index_name = ?`, table, idxName).Scan(&idxCount)
		default:
			idxErr = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, idxName).Scan(&idxCount)
		}
		if idxErr != nil || idxCount == 0 {
			t.Fatalf("expected tenant index %s to exist after Migrate: count=%d err=%v", idxName, idxCount, idxErr)
		}

		// Legacy row survives with empty Tenant, visible unscoped and hidden from scoped tenant readers.
		all, err := log.For(ctx, "orders", "99", 10)
		if err != nil || len(all) != 1 || all[0].Actor != "user:old" || all[0].Tenant != "" {
			t.Fatalf("legacy row after upgrade = %+v, %v", all, err)
		}
		ctxA := tenant.With(ctx, "acme")
		scoped, err := log.For(ctxA, "orders", "99", 10)
		if err != nil || len(scoped) != 0 {
			t.Fatalf("legacy NULL row leaked into tenant acme: %+v, %v", scoped, err)
		}

		// New tenant-scoped row records and reads back cleanly.
		if err := log.Record(ctxA, db, activity.Entry{
			Actor: "user:new", Action: "order.updated", Subject: "orders", SubjectID: "99",
		}); err != nil {
			t.Fatalf("Record after upgrade: %v", err)
		}
		gotA, err := log.ForTenant(ctx, "acme", 10)
		if err != nil || len(gotA) != 1 || gotA[0].Tenant != "acme" || gotA[0].Actor != "user:new" {
			t.Fatalf("ForTenant(acme) after upgrade = %+v, %v", gotA, err)
		}
	})
}
