package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"billing-service/internal/config"
	"billing-service/internal/model"
)

type sandboxTrialFakeRepo struct {
	mu           sync.Mutex
	profile      *model.BillingProfile
	quota        *model.QuotaState
	checkpoints  map[string]model.Checkpoint
	trial        *model.SandboxTrialUsageResult
	trialStarted time.Time
	trialCalls   int
}

func newSandboxTrialFakeRepo(rule string, started time.Time) *sandboxTrialFakeRepo {
	return &sandboxTrialFakeRepo{
		profile: &model.BillingProfile{
			AccountUUID:        "11111111-1111-1111-1111-111111111111",
			PackageName:        "pro",
			IncludedQuotaBytes: 5_000_000_000,
			PricingRuleVersion: rule,
		},
		quota: &model.QuotaState{
			AccountUUID:            "11111111-1111-1111-1111-111111111111",
			RemainingIncludedQuota: 5_000_000_000,
			ProxyAccessState:       "active",
			ThrottleState:          "normal",
			SuspendState:           "active",
		},
		checkpoints:  map[string]model.Checkpoint{},
		trialStarted: started,
		trial: &model.SandboxTrialUsageResult{
			UserID:     "11111111-1111-1111-1111-111111111111",
			Status:     "active",
			QuotaBytes: 5_000_000_000,
			UsedBytes:  0,
			ExpiresAt:  started.Add(3 * 24 * time.Hour),
		},
	}
}

func (r *sandboxTrialFakeRepo) GetCheckpoint(_ context.Context, nodeID, acct string) (*model.Checkpoint, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp, ok := r.checkpoints[nodeID+":"+acct]
	if !ok {
		return nil, nil
	}
	return &cp, nil
}
func (r *sandboxTrialFakeRepo) UpsertCheckpoint(_ context.Context, cp model.Checkpoint) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.checkpoints[cp.NodeID+":"+cp.AccountUUID] = cp
	return nil
}
func (r *sandboxTrialFakeRepo) UpsertMinuteBucket(_ context.Context, _ model.MinuteBucket) (bool, error) {
	return false, nil
}
func (r *sandboxTrialFakeRepo) UpsertLedger(_ context.Context, _ model.LedgerEntry) (bool, error) {
	return false, nil
}
func (r *sandboxTrialFakeRepo) GetQuotaState(_ context.Context, _ string) (*model.QuotaState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *r.quota
	return &cp, nil
}
func (r *sandboxTrialFakeRepo) UpsertQuotaState(_ context.Context, q model.QuotaState) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.quota = &q
	return nil
}
func (r *sandboxTrialFakeRepo) ListArrearsAccounts(_ context.Context) ([]model.QuotaState, error) {
	return nil, nil
}
func (r *sandboxTrialFakeRepo) GetBillingProfile(_ context.Context, _ string) (*model.BillingProfile, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *r.profile
	return &cp, nil
}
func (r *sandboxTrialFakeRepo) GetSourceSyncState(_ context.Context, _ string) (*model.SourceSyncState, error) {
	return nil, nil
}
func (r *sandboxTrialFakeRepo) UpsertSourceSyncState(_ context.Context, _ model.SourceSyncState) error {
	return nil
}
func (r *sandboxTrialFakeRepo) UpsertCloudVendorCost(_ context.Context, _ model.CloudVendorCost) error {
	return nil
}
func (r *sandboxTrialFakeRepo) ConsumeSandboxTrialQuota(_ context.Context, _ string, deltaBytes int64, now time.Time) (*model.SandboxTrialUsageResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.trialCalls++
	if r.trial.Status != "active" {
		cp := *r.trial
		return &cp, nil
	}
	if !now.Before(r.trial.ExpiresAt) || !now.Before(r.trialStarted.Add(3*24*time.Hour)) {
		r.trial.Status = "expired"
		r.trial.EndReason = "time_limit"
		r.trial.Expired = true
		cp := *r.trial
		return &cp, nil
	}
	next := r.trial.UsedBytes + deltaBytes
	if next >= r.trial.QuotaBytes {
		r.trial.UsedBytes = r.trial.QuotaBytes
		r.trial.Status = "expired"
		r.trial.EndReason = "quota_exceeded"
		r.trial.Expired = true
	} else {
		r.trial.UsedBytes = next
	}
	cp := *r.trial
	return &cp, nil
}

func TestSandboxTrialQuotaAndTimeCutoff(t *testing.T) {
	start := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)

	t.Run("multi_node_shared_5GB_quota_pauses_immediately", func(t *testing.T) {
		repo := newSandboxTrialFakeRepo("sandbox_trial:PRO-MONTHLY-V2", start)
		svc := New(config.Config{DefaultRegion: "jp", DualBucketQuotaEnforce: true}, nil, repo)
		// Node A consumes 3GB (even on Pro-EC2-Pool, Sandbox uses single shared bucket).
		_, err := svc.IngestSnapshot(context.Background(), model.Snapshot{
			CollectedAt: start.Add(time.Hour),
			NodeID:      "node-a",
			Env:         "prod",
			RoutingPool: PoolProEC2,
			Samples:     []model.Sample{{UUID: "11111111-1111-1111-1111-111111111111", UplinkBytesTotal: 1_000_000_000, DownlinkBytesTotal: 2_000_000_000}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if repo.quota.ProxyAccessState != "active" || repo.quota.RemainingIncludedQuota != 2_000_000_000 {
			t.Fatalf("unexpected quota after 3GB: %+v", repo.quota)
		}
		// Node B consumes 2GB -> total 5GB -> immediately paused.
		_, err = svc.IngestSnapshot(context.Background(), model.Snapshot{
			CollectedAt: start.Add(2 * time.Hour),
			NodeID:      "node-b",
			Env:         "prod",
			RoutingPool: PoolMedia,
			Samples:     []model.Sample{{UUID: "11111111-1111-1111-1111-111111111111", UplinkBytesTotal: 1_000_000_000, DownlinkBytesTotal: 1_000_000_000}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if repo.quota.ProxyAccessState != "paused" || !repo.quota.QuotaExhaustedPause || repo.quota.RemainingIncludedQuota != 0 {
			t.Fatalf("expected immediate pause at 5GB, got %+v", repo.quota)
		}
		if repo.trial.EndReason != "quota_exceeded" {
			t.Fatalf("expected quota_exceeded, got %+v", repo.trial)
		}
	})

	t.Run("idle_account_pauses_at_day3", func(t *testing.T) {
		repo := newSandboxTrialFakeRepo("sandbox_trial:PRO-MONTHLY-V2", start)
		svc := New(config.Config{DefaultRegion: "jp"}, nil, repo)
		_, err := svc.IngestSnapshot(context.Background(), model.Snapshot{
			CollectedAt: start.Add(time.Minute),
			NodeID:      "node-a",
			Env:         "prod",
			Samples:     []model.Sample{{UUID: "11111111-1111-1111-1111-111111111111", UplinkBytesTotal: 100, DownlinkBytesTotal: 100}},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = svc.IngestSnapshot(context.Background(), model.Snapshot{
			CollectedAt: start.Add(3 * 24 * time.Hour),
			NodeID:      "node-a",
			Env:         "prod",
			Samples:     []model.Sample{{UUID: "11111111-1111-1111-1111-111111111111", UplinkBytesTotal: 100, DownlinkBytesTotal: 100}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if repo.quota.ProxyAccessState != "paused" || repo.trial.EndReason != "time_limit" {
			t.Fatalf("expected time_limit pause on idle day3 sample, trial=%+v quota=%+v", repo.trial, repo.quota)
		}
	})

	t.Run("one_time_trial_pauses_at_day3", func(t *testing.T) {
		repo := newSandboxTrialFakeRepo("plan:TRIAL-5GB-ONCE", start)
		repo.profile.PackageName = "trial"
		end := start.Add(3 * 24 * time.Hour)
		repo.quota.PeriodStart = &start
		repo.quota.PeriodEnd = &end
		svc := New(config.Config{DefaultRegion: "jp"}, nil, repo)
		_, err := svc.IngestSnapshot(context.Background(), model.Snapshot{
			CollectedAt: end,
			NodeID:      "node-a",
			Env:         "prod",
			Samples:     []model.Sample{{UUID: "11111111-1111-1111-1111-111111111111", UplinkBytesTotal: 100, DownlinkBytesTotal: 100}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if repo.quota.ProxyAccessState != "paused" || !repo.quota.QuotaExhaustedPause || repo.quota.RemainingIncludedQuota != 0 {
			t.Fatalf("expected one-time trial paused at day3, quota=%+v", repo.quota)
		}
	})

	t.Run("legacy_free_pauses_at_period_end_idle_and_rated", func(t *testing.T) {
		end := start.Add(3 * 24 * time.Hour)
		for _, tc := range []struct {
			name string
			idle bool
		}{
			{name: "rated", idle: false},
			{name: "idle_zero_delta", idle: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				repo := newSandboxTrialFakeRepo("plan:FREE", start)
				repo.profile.PackageName = "free"
				repo.quota.PeriodStart = &start
				repo.quota.PeriodEnd = &end
				repo.quota.RemainingIncludedQuota = 2_000_000_000
				repo.quota.RemainingHighSpeedQuota = 500_000_000
				svc := New(config.Config{DefaultRegion: "jp"}, nil, repo)
				if tc.idle {
					_, err := svc.IngestSnapshot(context.Background(), model.Snapshot{
						CollectedAt: start.Add(time.Minute),
						NodeID:      "node-a",
						Env:         "prod",
						Samples:     []model.Sample{{UUID: "11111111-1111-1111-1111-111111111111", UplinkBytesTotal: 100, DownlinkBytesTotal: 100}},
					})
					if err != nil {
						t.Fatal(err)
					}
				}
				_, err := svc.IngestSnapshot(context.Background(), model.Snapshot{
					CollectedAt: end,
					NodeID:      "node-a",
					Env:         "prod",
					Samples:     []model.Sample{{UUID: "11111111-1111-1111-1111-111111111111", UplinkBytesTotal: 100, DownlinkBytesTotal: 100}},
				})
				if err != nil {
					t.Fatal(err)
				}
				if repo.quota.ProxyAccessState != "paused" || !repo.quota.QuotaExhaustedPause || repo.quota.RemainingIncludedQuota != 0 || repo.quota.RemainingHighSpeedQuota != 0 {
					t.Fatalf("%s: expected legacy free paused at period end, quota=%+v", tc.name, repo.quota)
				}
			})
		}
	})

	t.Run("whitelist_not_paused_at_period_end", func(t *testing.T) {
		end := start.Add(3 * 24 * time.Hour)
		for _, tc := range []struct {
			name string
			pkg  string
			rule string
		}{
			{name: "package_whitelist", pkg: "whitelist", rule: "plan:WHITELIST-FREE"},
			{name: "package_free_with_whitelist_rule", pkg: "free", rule: "plan:WHITELIST-FREE"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				repo := newSandboxTrialFakeRepo(tc.rule, start)
				repo.profile.PackageName = tc.pkg
				repo.quota.PeriodStart = &start
				repo.quota.PeriodEnd = &end
				repo.quota.RemainingIncludedQuota = 2_000_000_000
				svc := New(config.Config{DefaultRegion: "jp"}, nil, repo)
				_, err := svc.IngestSnapshot(context.Background(), model.Snapshot{
					CollectedAt: end,
					NodeID:      "node-a",
					Env:         "prod",
					Samples:     []model.Sample{{UUID: "11111111-1111-1111-1111-111111111111", UplinkBytesTotal: 100, DownlinkBytesTotal: 100}},
				})
				if err != nil {
					t.Fatal(err)
				}
				if repo.quota.ProxyAccessState != "active" || repo.quota.QuotaExhaustedPause || repo.quota.RemainingIncludedQuota <= 0 {
					t.Fatalf("%s: whitelist must NOT be paused, quota=%+v", tc.name, repo.quota)
				}
			})
		}
	})

	t.Run("formal_production_plan_never_calls_sandbox_writer", func(t *testing.T) {
		repo := newSandboxTrialFakeRepo("plan:PRO-MONTHLY-V2", start)
		svc := New(config.Config{DefaultRegion: "jp"}, nil, repo)
		_, err := svc.IngestSnapshot(context.Background(), model.Snapshot{
			CollectedAt: start.Add(time.Hour),
			NodeID:      "node-a",
			Env:         "prod",
			Samples:     []model.Sample{{UUID: "11111111-1111-1111-1111-111111111111", UplinkBytesTotal: 1_000, DownlinkBytesTotal: 2_000}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if repo.trialCalls != 0 {
			t.Fatalf("formal plan must not invoke ConsumeSandboxTrialQuota, got %d calls", repo.trialCalls)
		}
	})
}
