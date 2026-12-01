//go:build unit

package service

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRefill558669TimeoutUnblocksAtConfiguredDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(time.Date(2026, time.November, 29, 0, 0, 0, 0, time.UTC)))
		ctx := context.Background()
		s, store, provider, accounts := harness558669(t)
		provider.status = "review"
		reserve558669(t, s)
		require.NoError(t, s.run(ctx, false))
		created := read558669(t, store).Jobs[0].CreatedAt
		accounts.accounts = []Account{refillTestAccount(created.Add(3 * time.Hour))}
		store.mutate(t, func(state *accountRefillState) {
			minutes := 17
			state.Config.Enabled, state.Config.MonitorEnabled = true, true
			state.Config.TimeoutRetryMinutes = &minutes
			state.Config.MinReady, state.Config.MaxReady = 2, 2
			state.Jobs[0].NextAttemptAt = created.Add(time.Hour)
			state.NextCheckAt = created.Add(time.Hour)
		})
		time.Sleep(time.Until(created.Add(17*time.Minute - time.Nanosecond)))
		require.NoError(t, s.run(ctx, false))
		require.Len(t, provider.submitted, 1)
		time.Sleep(time.Nanosecond)
		require.NoError(t, s.run(ctx, false))
		state := read558669(t, store)
		require.Len(t, provider.submitted, 2)
		require.Equal(t, "review", state.Jobs[1].Status)
		require.NotNil(t, state.Jobs[1].TimeoutIgnoredAt)
		require.False(t, state.Jobs[1].BudgetReleased)
		require.Equal(t, 24.0, state.Supplier558669.Usage[created.In(refillTimezone).Format("2006-01-02")].Points)
		for range 3 {
			time.Sleep(5 * time.Second)
			require.NoError(t, s.run(ctx, false))
		}
		require.Len(t, provider.submitted, 2, "the new in-flight order covers the shortage")
	})
}

func TestRefill558669ManualReleaseKeepsReservationAndLateDelivery(t *testing.T) {
	ctx := context.Background()
	s, store, provider, accounts := harness558669(t)
	provider.status = "review"
	reserve558669(t, s)
	require.NoError(t, s.run(ctx, false))
	store.mutate(t, func(state *accountRefillState) {
		disabled := false
		state.Config.TimeoutRetryEnabled = &disabled
	})
	before := read558669(t, store)
	job := before.Jobs[0]
	require.NoError(t, s.ReleaseScheduling(ctx, job.ID))
	state := read558669(t, store)
	require.Equal(t, before.Supplier558669.Usage, state.Supplier558669.Usage)
	require.Equal(t, job.NextAttemptAt, state.Jobs[0].NextAttemptAt, "respect original supplier backoff")
	require.Equal(t, job.SupplierID, state.Jobs[0].SupplierID)
	require.Equal(t, "review", state.Jobs[0].Status)
	require.False(t, state.Jobs[0].BudgetReleased)
	require.True(t, refillJobTimedOut(state.Config, state.Jobs[0], time.Now()))
	require.NotNil(t, state.Jobs[0].SchedulingReleasedAt)
	require.Nil(t, captureRefillTimeoutNotice(&state, time.Now()), "manual release is not an automatic timeout alert")
	evaluation := evaluateAccountRefill(state.Config, nil, nil, state.Jobs, time.Now())
	require.Zero(t, evaluation.Pending)
	require.Zero(t, evaluation.PendingCapacity)
	require.False(t, evaluation.waitingForReview)
	raw := store.raw
	require.NoError(t, s.ReleaseScheduling(ctx, job.ID))
	require.Equal(t, raw, store.raw, "manual release is idempotent")
	require.Len(t, provider.submitted, 1, "release itself does not purchase")
	provider.status, provider.ready = "succeeded", true
	store.mutate(t, func(state *accountRefillState) { state.Jobs[0].NextAttemptAt = time.Time{} })
	require.NoError(t, s.run(ctx, false))
	state = read558669(t, store)
	require.Equal(t, "imported", state.Jobs[0].Status)
	require.Len(t, accounts.accounts, 1)
	require.Equal(t, []string{job.SupplierID}, provider.statusIDs)
	require.NoError(t, s.run(ctx, false))
	require.Len(t, accounts.accounts, 1, "late delivery imports only once")
	require.Len(t, provider.submitted, 1)
}

func TestRefillManualReleaseResumesConfiguredProviderAndPreventsLateRebuy(t *testing.T) {
	s, store, provider, accounts := failureRefillHarness(t)
	seedStalledRefill(t, store, "review", time.Now())
	accounts.accounts = []Account{refillTestAccount(time.Now().Add(3 * time.Hour))}
	store.mutate(t, func(state *accountRefillState) {
		disabled := false
		state.Config.TimeoutRetryEnabled = &disabled
		state.Config.MinReady, state.Config.MaxReady = 2, 2
		state.Config.CooldownSeconds = 15
		state.LastSubmitAt = time.Now().Add(-time.Minute)
		state.Jobs[0].Provider = refillProvider558669
	})
	require.NoError(t, s.ReleaseScheduling(context.Background(), "stalled"))
	require.NoError(t, s.run(context.Background(), false))
	require.Len(t, provider.orders, 1)
	require.Empty(t, provider.orders[0].Provider, "use the configured 1208 provider")
	state, err := decodeAccountRefillState(store.raw)
	require.NoError(t, err)
	require.False(t, state.Jobs[1].BudgetReleased)
	require.NotNil(t, state.Jobs[1].SchedulingReleasedAt)
	state.Jobs[1].Status, state.Jobs[1].SupplierStatus, state.Jobs[1].BudgetReleased = "failed", "failed", true
	now := time.Now()
	state.Jobs[1].FinishedAt = &now
	markRefillFailureReplacement(&state, &state.Jobs[1])
	require.False(t, state.Jobs[1].ReplacementPending)
	require.Empty(t, refillMuzeFailures(&state), "late failure cannot generate another backup purchase")
}

func TestRefillReleaseSchedulingValidationAndPersistence(t *testing.T) {
	for _, kind := range []string{"missing", "unsubmitted", "imported", "failed", "account exists", "retired", "save failure"} {
		t.Run(kind, func(t *testing.T) {
			s, store, _, _ := refillHarness(t)
			seedStalledRefill(t, store, "review", time.Now())
			store.mutate(t, func(state *accountRefillState) {
				switch kind {
				case "missing":
					state.Jobs = nil
				case "unsubmitted":
					state.Jobs[0].SupplierID = ""
				case "imported", "failed":
					state.Jobs[0].Status = kind
				case "account exists":
					state.Jobs[0].AccountID = 99
				case "retired":
					state.Jobs[0].Provider = retiredRefillProvider
				}
			})
			store.failSave = kind == "save failure"
			before := store.raw
			require.Error(t, s.ReleaseScheduling(context.Background(), "stalled"))
			require.Equal(t, before, store.raw)
		})
	}
}

func TestRefill558669UnblockedImportFailureContinuesPolling(t *testing.T) {
	s, store, provider, _ := harness558669(t)
	reserve558669(t, s)
	require.NoError(t, s.run(context.Background(), false))
	store.mutate(t, func(state *accountRefillState) { state.Jobs[0].Status = "import_failed" })
	job := read558669(t, store).Jobs[0]
	require.NoError(t, s.ReleaseScheduling(context.Background(), job.ID))
	store.mutate(t, func(state *accountRefillState) { state.Jobs[0].NextAttemptAt = time.Time{} })
	require.NoError(t, s.run(context.Background(), false))
	require.Equal(t, []string{job.SupplierID}, provider.statusIDs)
	require.NotNil(t, read558669(t, store).Jobs[0].SchedulingReleasedAt)
	require.Len(t, provider.submitted, 1)
}

func TestRefill558669ReleasedOrdersRemainInFairPollingQueue(t *testing.T) {
	s, store, provider, _ := harness558669(t)
	provider.status = "review"
	reserve558669(t, s)
	require.NoError(t, s.run(context.Background(), false))
	state := read558669(t, store)
	now := time.Now()
	old := state.Jobs[0]
	old.SchedulingReleasedAt = &now
	old.NextAttemptAt = now.Add(-time.Minute)
	fresh := old
	fresh.ID, fresh.SupplierID = "fresh-local", "fresh-remote"
	fresh.SchedulingReleasedAt = nil
	fresh.NextAttemptAt = now.Add(-time.Second)
	state.Jobs = []AccountRefillJob{fresh, old}
	persist := func() error { return nil }
	require.NoError(t, s.advance558669Jobs(context.Background(), &state, now, persist))
	require.Equal(t, []string{old.SupplierID}, provider.statusIDs)
	require.NoError(t, s.advance558669Jobs(context.Background(), &state, now, persist))
	require.Equal(t, []string{old.SupplierID, fresh.SupplierID}, provider.statusIDs)
}

func TestRefill558669TimeoutRetainsPurchaseGuards(t *testing.T) {
	for _, guard := range []string{"disabled", "monitor paused", "push paused", "daily budget", "unit price", "balance"} {
		t.Run(guard, func(t *testing.T) {
			s, store, provider, _ := harness558669(t)
			provider.status = "review"
			reserve558669(t, s)
			require.NoError(t, s.run(context.Background(), false))
			store.mutate(t, func(state *accountRefillState) {
				state.Config.Enabled, state.Config.MonitorEnabled, state.Config.PushEnabled = true, true, true
				state.Jobs[0].CreatedAt = time.Now().Add(-20 * time.Minute)
				state.LastSubmitAt = state.Jobs[0].CreatedAt
				state.Config.Supplier558669 = &Refill558669Limits{MaxUnitPrice: 20, DailyMaxPoints: 1000}
				switch guard {
				case "disabled":
					state.Config.Enabled = false
				case "monitor paused":
					state.Config.MonitorEnabled = false
				case "push paused":
					state.Config.PushEnabled = false
				case "daily budget":
					state.Config.Supplier558669.DailyMaxPoints = 12
				case "unit price":
					state.Config.Supplier558669.MaxUnitPrice = 1
				case "balance":
					provider.available = 0
				}
			})
			require.NoError(t, s.run(context.Background(), false))
			require.Len(t, provider.submitted, 1)
			state := read558669(t, store)
			require.Len(t, state.Jobs, 1)
			require.False(t, state.Jobs[0].BudgetReleased)
		})
	}
}
