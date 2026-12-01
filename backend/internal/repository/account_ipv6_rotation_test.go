//go:build unit

package repository

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ovhipv6"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type ipv6RotationAdmin interface {
	RotateRefillAccountIPv6(context.Context, int64, time.Time) (bool, error)
}

func rotationFixture(t *testing.T) (*sql.DB, *proxyRepository, *ovhTestHost, *accountRepository, service.AdminService) {
	t.Helper()
	db, proxies, host := ovhRepoFixtureWithAccountSchema(t, true)
	migration, err := os.ReadFile(filepath.Join("..", "..", "migrations", "266_account_ipv6_rotation.sql"))
	require.NoError(t, err)
	_, err = db.Exec(string(migration))
	require.NoError(t, err)
	_, err = db.Exec(`CREATE TABLE settings(id BIGSERIAL PRIMARY KEY,key TEXT UNIQUE,value TEXT,updated_at TIMESTAMPTZ DEFAULT NOW());
		CREATE TABLE scheduler_outbox(id BIGSERIAL PRIMARY KEY,event_type TEXT NOT NULL,account_id BIGINT,group_id BIGINT,payload JSONB,dedup_key TEXT);
		CREATE UNIQUE INDEX scheduler_outbox_dedup ON scheduler_outbox(dedup_key) WHERE dedup_key IS NOT NULL`)
	require.NoError(t, err)
	accounts := newAccountRepositoryWithSQL(proxies.client, db, nil)
	admin := service.NewAdminService(nil, nil, NewAdminGroupRepository(proxies.client, db), accounts, proxies, nil, nil, nil, nil, nil, nil, nil, nil, proxies.client, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	return db, proxies, host, accounts, admin
}

func createRotationAccount(t *testing.T, admin service.AdminService, mode string) *service.Account {
	t.Helper()
	a, err := admin.CreateAccount(ovhipv6.ForRefillRule(context.Background(), 17), &service.CreateAccountInput{
		Name: "rotation fixture", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Credentials: map[string]any{}, Extra: map[string]any{"same_account_retry_count": 0},
		Concurrency: 1, SkipDefaultGroupBind: true, ProxyMode: mode,
		IPv6Rotation: &service.AccountIPv6RotationConfig{Enabled: true, IntervalMinutes: 20, ProxyMode: "ovh_ipv6"},
	})
	require.NoError(t, err)
	return a
}

func rotationDue(t *testing.T, db *sql.DB, id int64) time.Time {
	t.Helper()
	var due time.Time
	require.NoError(t, db.QueryRow("SELECT next_attempt_at FROM account_ipv6_rotations WHERE account_id=$1", id).Scan(&due))
	return due
}

func TestAccountIPv6RotationAtomicLifecycleAndConcurrentWorkers(t *testing.T) {
	db, proxies, host, accounts, admin := rotationFixture(t)
	ctx := context.Background()
	started := time.Now()
	a := createRotationAccount(t, admin, "ovh_ipv6")
	due := rotationDue(t, db, a.ID)
	require.WithinDuration(t, started.Add(20*time.Minute), due, 10*time.Second)
	rotator := admin.(ipv6RotationAdmin)
	rotated, err := rotator.RotateRefillAccountIPv6(ctx, a.ID, due.Add(-time.Second))
	require.NoError(t, err)
	require.False(t, rotated)
	old := *a.ProxyID
	var count atomic.Int32
	errs := make(chan error, 8)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := rotator.RotateRefillAccountIPv6(ctx, a.ID, due)
			errs <- err
			if ok {
				count.Add(1)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.EqualValues(t, 1, count.Load(), "multiple instances must allocate only once")
	require.Equal(t, 2, host.issued)
	updated, err := accounts.GetByID(ctx, a.ID)
	require.NoError(t, err)
	require.NotEqual(t, old, *updated.ProxyID)
	var state string
	require.NoError(t, db.QueryRow("SELECT state FROM yoshub_ovh_ipv6_leases WHERE proxy_id=$1", old).Scan(&state))
	require.Equal(t, "retiring", state)
	require.NoError(t, proxies.SyncOVHIPv6(ctx))
	var remaining int
	require.NoError(t, db.QueryRow("SELECT count(*) FROM yoshub_ovh_ipv6_leases WHERE proxy_id=$1", old).Scan(&remaining))
	require.Zero(t, remaining)
	// A fresh service instance reads the same timer after a restart.
	restarted := service.NewAdminService(nil, nil, NewAdminGroupRepository(proxies.client, db), accounts, proxies, nil, nil, nil, nil, nil, nil, nil, nil, proxies.client, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	next := rotationDue(t, db, a.ID)
	require.Equal(t, due.Add(20*time.Minute), next)
	rotated, err = restarted.(ipv6RotationAdmin).RotateRefillAccountIPv6(ctx, a.ID, next.Add(2*time.Hour))
	require.NoError(t, err)
	require.True(t, rotated)
	require.Equal(t, 3, host.issued, "missed intervals must not allocate a burst of addresses")
	require.Equal(t, next.Add(140*time.Minute), rotationDue(t, db, a.ID))
}

func TestAccountIPv6RotationFailureRollsBackProxyAndTimer(t *testing.T) {
	db, proxies, host, accounts, admin := rotationFixture(t)
	ctx := context.Background()
	a := createRotationAccount(t, admin, "ovh_ipv6")
	due := rotationDue(t, db, a.ID)
	rotator := admin.(ipv6RotationAdmin)
	host.mu.Lock()
	host.fail = true
	host.mu.Unlock()
	ok, err := rotator.RotateRefillAccountIPv6(ctx, a.ID, due)
	require.Error(t, err)
	require.False(t, ok)
	updated, err := accounts.GetByID(ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, *a.ProxyID, *updated.ProxyID)
	require.Equal(t, due, rotationDue(t, db, a.ID))
	require.NoError(t, accounts.DeferAccountIPv6Rotation(ctx, a.ID, due, due.Add(time.Minute), "retry"))
	host.mu.Lock()
	host.fail = false
	host.mu.Unlock()
	// Fail after allocation and binding, while advancing the timer.
	_, err = db.Exec(`CREATE FUNCTION reject_rotation_completion() RETURNS TRIGGER AS $$
		BEGIN IF NEW.last_rotated_at IS NOT NULL THEN RAISE EXCEPTION 'fixture'; END IF; RETURN NEW; END $$ LANGUAGE plpgsql;
		CREATE TRIGGER reject_rotation_completion BEFORE UPDATE ON account_ipv6_rotations FOR EACH ROW EXECUTE FUNCTION reject_rotation_completion()`)
	require.NoError(t, err)
	ok, err = rotator.RotateRefillAccountIPv6(ctx, a.ID, due.Add(time.Minute))
	require.Error(t, err)
	require.False(t, ok)
	require.Equal(t, 2, host.issued, "failed transaction still consumes the host sequence")
	updated, err = accounts.GetByID(ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, *a.ProxyID, *updated.ProxyID)
	var state string
	require.NoError(t, db.QueryRow("SELECT state FROM yoshub_ovh_ipv6_leases WHERE proxy_id=$1", *a.ProxyID).Scan(&state))
	require.Equal(t, "bound", state)
	_, err = db.Exec("DROP TRIGGER reject_rotation_completion ON account_ipv6_rotations")
	require.NoError(t, err)
	ok, err = rotator.RotateRefillAccountIPv6(ctx, a.ID, due.Add(time.Minute))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, 3, host.issued, "a consumed IPv6 must never be issued again")
	completedDue := rotationDue(t, db, a.ID)
	require.NoError(t, accounts.DeferAccountIPv6Rotation(ctx, a.ID, due, due.Add(time.Minute), "stale failure"))
	require.Equal(t, completedDue, rotationDue(t, db, a.ID))
	require.NoError(t, proxies.SyncOVHIPv6(ctx))
}

func TestAccountIPv6RotationPoolPolicyAndManualOverride(t *testing.T) {
	db, proxies, _, accounts, admin := rotationFixture(t)
	ctx := context.Background()
	var backup *ovhTestHost
	proxies.ipv6Backup, backup = newTestPoolHost(t, "2001:db8:2::/64", 11980)
	a := createRotationAccount(t, admin, "direct")
	require.Nil(t, a.ProxyID)
	_, err := db.Exec("UPDATE account_ipv6_rotations SET proxy_mode='ovh_ipv6_next' WHERE account_id=$1", a.ID)
	require.NoError(t, err)
	rotator := admin.(ipv6RotationAdmin)
	for _, enabled := range []bool{false, true, true} {
		_, err := proxies.SetOVHIPv6(ovhipv6.WithPool(ctx, ovhipv6.Backup), enabled)
		require.NoError(t, err)
		ok, err := rotator.RotateRefillAccountIPv6(ctx, a.ID, rotationDue(t, db, a.ID))
		require.NoError(t, err)
		require.True(t, ok)
	}
	require.Equal(t, 1, backup.issued, "disabled backup uses primary, then saved rule cursor alternates")
	_, err = admin.UpdateAccount(ctx, a.ID, &service.UpdateAccountInput{ProxyMode: "direct"})
	require.NoError(t, err)
	ok, err := rotator.RotateRefillAccountIPv6(ctx, a.ID, rotationDue(t, db, a.ID))
	require.NoError(t, err)
	require.False(t, ok)
	ids, err := accounts.ListDueAccountIPv6Rotations(ctx, time.Now().Add(24*time.Hour), 100)
	require.NoError(t, err)
	require.Empty(t, ids, "manual proxy changes cancel automatic rotation")
}

func TestAccountIPv6RotationScheduleIdempotencePauseAndDeletion(t *testing.T) {
	db, proxies, host, accounts, admin := rotationFixture(t)
	ctx := context.Background()
	a := createRotationAccount(t, admin, "ovh_ipv6")
	due := rotationDue(t, db, a.ID)
	tx, err := proxies.client.Tx(ctx)
	require.NoError(t, err)
	txctx := dbent.NewTxContext(ctx, tx)
	require.NoError(t, accounts.ScheduleAccountIPv6Rotation(txctx, service.AccountIPv6Rotation{AccountID: a.ID, RuleID: 17, ProxyID: *a.ProxyID, ProxyMode: "ovh_ipv6_next", IntervalMinutes: 60, NextAttemptAt: due.Add(time.Hour)}))
	require.NoError(t, tx.Commit())
	require.Equal(t, due, rotationDue(t, db, a.ID), "recovery must not restart the timer")
	require.NoError(t, accounts.SetSchedulable(ctx, a.ID, false))
	ids, err := accounts.ListDueAccountIPv6Rotations(ctx, due, 100)
	require.NoError(t, err)
	require.Empty(t, ids, "paused timers must not fill the live rotation batch")
	rotator := admin.(ipv6RotationAdmin)
	ok, err := rotator.RotateRefillAccountIPv6(ctx, a.ID, due)
	require.NoError(t, err)
	require.False(t, ok)
	require.Equal(t, 1, host.issued)
	require.NoError(t, accounts.SetSchedulable(ctx, a.ID, true))
	ids, err = accounts.ListDueAccountIPv6Rotations(ctx, due.Add(time.Minute), 100)
	require.NoError(t, err)
	require.Equal(t, []int64{a.ID}, ids)
	ok, err = rotator.RotateRefillAccountIPv6(ctx, a.ID, rotationDue(t, db, a.ID))
	require.NoError(t, err)
	require.True(t, ok)
	_, err = db.Exec("UPDATE accounts SET deleted_at=NOW() WHERE id=$1", a.ID)
	require.NoError(t, err)
	ok, err = rotator.RotateRefillAccountIPv6(ctx, a.ID, rotationDue(t, db, a.ID))
	require.NoError(t, err)
	require.False(t, ok)
	var rows int
	require.NoError(t, db.QueryRow("SELECT count(*) FROM account_ipv6_rotations WHERE account_id=$1", a.ID).Scan(&rows))
	require.Zero(t, rows)
}

func TestAccountIPv6RotationMuzeAdoptionAndCredentialRefreshKeepTimer(t *testing.T) {
	db, proxies, _, accounts, admin := rotationFixture(t)
	ctx := ovhipv6.ForRefillRule(context.Background(), 17)
	a, err := proxies.client.Account.Create().SetName("pushed").SetPlatform(service.PlatformOpenAI).
		SetType(service.AccountTypeOAuth).SetCredentials(map[string]any{"email": "fixture@example.test"}).
		SetExtra(map[string]any{}).Save(ctx)
	require.NoError(t, err)
	adopter := admin.(interface {
		AdoptRefillAccount(context.Context, int64, *service.CreateAccountInput) (*service.Account, error)
	})
	input := &service.CreateAccountInput{
		Name: "saved", Credentials: map[string]any{"email": "fixture@example.test"},
		Extra:       map[string]any{"refill_job_id": "rotation-job", "refill_supplier_id": "supplier-fixture", "import_source": "muze_api"},
		Concurrency: 1, ProxyMode: "ovh_ipv6",
		IPv6Rotation: &service.AccountIPv6RotationConfig{Enabled: true, IntervalMinutes: 20, ProxyMode: "ovh_ipv6_backup"},
	}
	adopted, err := adopter.AdoptRefillAccount(ctx, a.ID, input)
	require.NoError(t, err)
	require.NotNil(t, adopted.ProxyID)
	due := rotationDue(t, db, a.ID)
	input.IPv6Rotation.IntervalMinutes = 60
	_, err = adopter.AdoptRefillAccount(ctx, a.ID, input)
	require.NoError(t, err)
	require.Equal(t, due, rotationDue(t, db, a.ID))
	require.NoError(t, accounts.UpdateCredentials(ctx, a.ID, map[string]any{"expires_at": time.Now().Add(time.Hour).Unix()}))
	require.Equal(t, due, rotationDue(t, db, a.ID))
	var interval int
	require.NoError(t, db.QueryRow("SELECT interval_minutes FROM account_ipv6_rotations WHERE account_id=$1", a.ID).Scan(&interval))
	require.Equal(t, 20, interval)
}

func TestAccountIPv6RotationDueScanSkipsExpiredSupplierLeaseAndResumesRenewal(t *testing.T) {
	db, _, _, accounts, admin := rotationFixture(t)
	ctx := context.Background()
	a := createRotationAccount(t, admin, "ovh_ipv6")
	due := rotationDue(t, db, a.ID)
	_, err := db.Exec(`UPDATE accounts SET expires_at=$2,extra=extra || jsonb_build_object($3::text,$4::bigint,$5::text,'supplier_api'::text) WHERE id=$1`,
		a.ID, due.Add(time.Hour), service.AccountSourceExpiryExtraKey, due.Add(-time.Second).Unix(), service.AccountSourceExpiryOriginExtraKey)
	require.NoError(t, err)
	ids, err := accounts.ListDueAccountIPv6Rotations(ctx, due, 100)
	require.NoError(t, err)
	require.Empty(t, ids, "local retention must not keep spending IPv6 after supplier expiry")
	_, err = db.Exec(`UPDATE accounts SET extra=extra || jsonb_build_object($2::text,$3::bigint) WHERE id=$1`,
		a.ID, service.AccountSourceExpiryExtraKey, due.Add(time.Hour).Unix())
	require.NoError(t, err)
	ids, err = accounts.ListDueAccountIPv6Rotations(ctx, due, 100)
	require.NoError(t, err)
	require.Equal(t, []int64{a.ID}, ids)
}
