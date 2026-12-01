package service

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ovhipv6"
)

type AccountIPv6RotationConfig struct {
	Enabled         bool   `json:"enabled"`
	IntervalMinutes int    `json:"interval_minutes"`
	ProxyMode       string `json:"proxy_mode"`
}

func (c *AccountIPv6RotationConfig) validate() error {
	if c == nil || !c.Enabled {
		return nil
	}
	if c.IntervalMinutes < 1 || c.IntervalMinutes > 10080 {
		return errors.New("IPv6 自动切换间隔须为 1–10080 的整数分钟")
	}
	switch c.ProxyMode {
	case "ovh_ipv6", "ovh_ipv6_backup", "ovh_ipv6_next":
		return nil
	default:
		return errors.New("IPv6 自动切换须选择主池、备用池或主备轮转")
	}
}

type AccountIPv6Rotation struct {
	AccountID       int64
	RuleID          int64
	ProxyID         int64 // Zero means the account was delivered with a direct connection.
	ProxyMode       string
	IntervalMinutes int
	NextAttemptAt   time.Time
}

type accountIPv6RotationRepository interface {
	ScheduleAccountIPv6Rotation(context.Context, AccountIPv6Rotation) error
	ListDueAccountIPv6Rotations(context.Context, time.Time, int) ([]int64, error)
	GetAccountIPv6RotationForUpdate(context.Context, int64) (*AccountIPv6Rotation, error)
	CompleteAccountIPv6Rotation(context.Context, int64, int64, time.Time, time.Time) error
	DeferAccountIPv6Rotation(context.Context, int64, time.Time, time.Time, string) error
	DeleteAccountIPv6Rotation(context.Context, int64) error
}

func needsIPv6RotationTransaction(ctx context.Context, c *AccountIPv6RotationConfig) bool {
	return c != nil && c.Enabled && dbent.TxFromContext(ctx) == nil
}

func (s *adminServiceImpl) scheduleAccountIPv6Rotation(ctx context.Context, a *Account, c *AccountIPv6RotationConfig) error {
	if c == nil || !c.Enabled {
		return nil
	}
	if err := c.validate(); err != nil {
		return err
	}
	ruleID, ok := ovhipv6.RefillRule(ctx)
	if !ok || !a.IsOpenAIOAuth() || a.IsShadow() {
		return errors.New("IPv6 自动切换仅用于补号推送账号")
	}
	repo, ok := s.accountRepo.(accountIPv6RotationRepository)
	if !ok || dbent.TxFromContext(ctx) == nil {
		return errors.New("IPv6 自动切换存储不可用")
	}
	return repo.ScheduleAccountIPv6Rotation(ctx, AccountIPv6Rotation{
		AccountID: a.ID, RuleID: ruleID, ProxyID: rotationProxyID(a),
		ProxyMode: c.ProxyMode, IntervalMinutes: c.IntervalMinutes,
		NextAttemptAt: time.Now().Add(time.Duration(c.IntervalMinutes) * time.Minute),
	})
}

func rotationProxyID(a *Account) int64 {
	if a.ProxyID == nil {
		return 0
	}
	return *a.ProxyID
}

// RotateRefillAccountIPv6 rechecks the durable deadline under the account lock.
// Allocation, old-address retirement and timer advancement commit together.
func (s *adminServiceImpl) RotateRefillAccountIPv6(ctx context.Context, id int64, now time.Time) (bool, error) {
	repo, ok := s.accountRepo.(accountIPv6RotationRepository)
	if !ok {
		return false, errors.New("IPv6 自动切换存储不可用")
	}
	rotated := false
	_, err := s.scopedAdminTransaction(ctx, id, false, func(txctx context.Context) (*Account, error) {
		job, err := repo.GetAccountIPv6RotationForUpdate(txctx, id)
		if err != nil || job == nil || job.NextAttemptAt.After(now) {
			return nil, err
		}
		if current := time.Now(); current.After(now) {
			now = current
		}
		a, err := s.accountRepo.GetByID(txctx, id)
		if errors.Is(err, ErrAccountNotFound) {
			return nil, repo.DeleteAccountIPv6Rotation(txctx, id)
		}
		if err != nil {
			return nil, err
		}
		// A manual proxy change cancels this account's automatic policy.
		if !a.IsOpenAIOAuth() || a.IsShadow() || rotationProxyID(a) != job.ProxyID {
			return a, repo.DeleteAccountIPv6Rotation(txctx, id)
		}
		if !accountIPv6RotationEligible(a, now) {
			return a, repo.DeferAccountIPv6Rotation(txctx, id, now, now.Add(time.Minute), "")
		}
		c := &AccountIPv6RotationConfig{Enabled: true, IntervalMinutes: job.IntervalMinutes, ProxyMode: job.ProxyMode}
		if err := c.validate(); err != nil {
			return nil, err
		}
		updated, err := s.UpdateAccount(ovhipv6.ForRefillRule(txctx, job.RuleID), id, &UpdateAccountInput{ProxyMode: job.ProxyMode})
		if err != nil {
			return nil, err
		}
		// Never replay missed intervals after downtime. Count the next interval
		// from this switch, including time spent obtaining the new address.
		completed := time.Now()
		if completed.Before(now) {
			completed = now
		}
		next := completed.Add(time.Duration(job.IntervalMinutes) * time.Minute)
		if err := repo.CompleteAccountIPv6Rotation(txctx, id, rotationProxyID(updated), completed, next); err != nil {
			return nil, err
		}
		rotated = true
		return updated, nil
	})
	return rotated && err == nil, err
}

func accountIPv6RotationEligible(a *Account, now time.Time) bool {
	if a == nil || !a.IsOpenAIOAuth() || a.IsShadow() || !a.IsActive() || !a.Schedulable {
		return false
	}
	if deadline := a.SchedulingExpiresAt(); deadline != nil && !deadline.After(now) {
		return false
	}
	// Do not consume addresses after the supplier has reclaimed the account,
	// even if a local grace or health-duration deadline is later.
	if deadline, _ := a.SourceExpiresAt(); deadline != nil && !deadline.After(now) {
		return false
	}
	return true
}

// Independent of purchasing, push switches and supplier requests. Stopping
// automatic refill must not stop an already delivered account's saved timer.
func (s *AccountRefillService) runAccountIPv6Rotations(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		s.tickAccountIPv6Rotations(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *AccountRefillService) tickAccountIPv6Rotations(ctx context.Context) {
	repo, ok := s.accounts.(accountIPv6RotationRepository)
	if !ok {
		return
	}
	admin, ok := s.admin.(interface {
		RotateRefillAccountIPv6(context.Context, int64, time.Time) (bool, error)
	})
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	ids, err := repo.ListDueAccountIPv6Rotations(ctx, time.Now(), 100)
	if err != nil {
		slog.Warn("account_ipv6_rotation_scan_failed")
		return
	}
	jobs := make(chan int64, len(ids))
	for _, id := range ids {
		jobs <- id
	}
	close(jobs)
	var wg sync.WaitGroup
	for range min(4, len(ids)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range jobs {
				if ctx.Err() != nil {
					return
				}
				now := time.Now()
				attemptCtx, stop := context.WithTimeout(ctx, 10*time.Second)
				rotated, err := admin.RotateRefillAccountIPv6(attemptCtx, id, now)
				stop()
				if err != nil {
					// A later success wins over an older failed worker's retry.
					if retryErr := repo.DeferAccountIPv6Rotation(ctx, id, now, time.Now().Add(time.Minute), "IPv6 领取或切换失败，保留原代理，稍后重试"); retryErr != nil {
						slog.Warn("account_ipv6_rotation_retry_failed", "account_id", id)
					}
					slog.Warn("account_ipv6_rotation_failed", "account_id", id)
				} else if rotated {
					slog.Info("account_ipv6_rotated", "account_id", id)
				}
			}
		}()
	}
	wg.Wait()
}
