package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"billing-service/internal/model"
)

type countingRepo struct {
	*memoryRepo
	profileCalls atomic.Int64
	quotaCalls   atomic.Int64
	profileErr   error
}

func (c *countingRepo) GetBillingProfile(ctx context.Context, accountUUID string) (*model.BillingProfile, error) {
	c.profileCalls.Add(1)
	if c.profileErr != nil {
		return nil, c.profileErr
	}
	return c.memoryRepo.GetBillingProfile(ctx, accountUUID)
}

func (c *countingRepo) GetQuotaState(ctx context.Context, accountUUID string) (*model.QuotaState, error) {
	c.quotaCalls.Add(1)
	return c.memoryRepo.GetQuotaState(ctx, accountUUID)
}

func TestBillingProfileCacheTTLNegativeCloneInvalidateAndError(t *testing.T) {
	repo := &countingRepo{memoryRepo: newMemoryRepo()}
	accountID := "11111111-1111-1111-1111-111111111111"
	missingID := "22222222-2222-2222-2222-222222222222"
	repo.profiles[accountID] = model.BillingProfile{
		AccountUUID:        accountID,
		PackageName:        "pro",
		IncludedQuotaBytes: 1000,
	}

	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	cache := newBillingProfileCache(10*time.Second, 2)
	cache.now = func() time.Time { return now }
	ctx := context.Background()

	// Hit cached within TTL and returned as a clone.
	p1, err := cache.Get(ctx, repo, accountID)
	if err != nil || p1 == nil || p1.PackageName != "pro" {
		t.Fatalf("first Get failed: %+v, err=%v", p1, err)
	}
	p1.PackageName = "mutated"

	p2, err := cache.Get(ctx, repo, accountID)
	if err != nil || p2 == nil || p2.PackageName != "pro" {
		t.Fatalf("second Get should return cached clone: %+v, err=%v", p2, err)
	}
	if repo.profileCalls.Load() != 1 {
		t.Fatalf("expected 1 repo call for cached hit, got %d", repo.profileCalls.Load())
	}

	// Negative result (missing profile) cached within TTL.
	m1, err := cache.Get(ctx, repo, missingID)
	if err != nil || m1 != nil {
		t.Fatalf("missing Get failed: %+v, err=%v", m1, err)
	}
	m2, err := cache.Get(ctx, repo, missingID)
	if err != nil || m2 != nil {
		t.Fatalf("second missing Get failed: %+v, err=%v", m2, err)
	}
	if repo.profileCalls.Load() != 2 {
		t.Fatalf("expected 2 repo calls after cached miss, got %d", repo.profileCalls.Load())
	}

	// Invalidate forces refresh.
	cache.Invalidate(accountID)
	if _, err := cache.Get(ctx, repo, accountID); err != nil {
		t.Fatalf("Get after Invalidate failed: %v", err)
	}
	if repo.profileCalls.Load() != 3 {
		t.Fatalf("expected 3 repo calls after Invalidate, got %d", repo.profileCalls.Load())
	}

	// Expiry forces refresh.
	now = now.Add(10 * time.Second)
	if _, err := cache.Get(ctx, repo, accountID); err != nil {
		t.Fatalf("Get after TTL expiry failed: %v", err)
	}
	if repo.profileCalls.Load() != 4 {
		t.Fatalf("expected 4 repo calls after expiry, got %d", repo.profileCalls.Load())
	}

	// Bounded maxEntries evicts when exceeding capacity.
	thirdID := "33333333-3333-3333-3333-333333333333"
	if _, err := cache.Get(ctx, repo, thirdID); err != nil {
		t.Fatalf("third Get failed: %v", err)
	}
	cache.mu.RLock()
	size := len(cache.entries)
	cache.mu.RUnlock()
	if size > 2 {
		t.Fatalf("expected cache bounded at 2, got %d", size)
	}

	// Errors are not cached.
	errID := "44444444-4444-4444-4444-444444444444"
	repo.profileErr = errors.New("db blip")
	if _, err := cache.Get(ctx, repo, errID); err == nil {
		t.Fatalf("expected error from repo")
	}
	repo.profileErr = nil
	if _, err := cache.Get(ctx, repo, errID); err != nil {
		t.Fatalf("expected recovery after transient error, got %v", err)
	}

	// Concurrent reads/writes are race-free.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_, _ = cache.Get(ctx, repo, accountID)
				if j%5 == 0 {
					cache.Invalidate(accountID)
				}
			}
		}()
	}
	wg.Wait()
}

func TestServiceCachesProfileAndCallsGetQuotaStateOncePerSample(t *testing.T) {
	t.Run("zero-byte fallthrough with nil quota", func(t *testing.T) {
		repo := &countingRepo{memoryRepo: newMemoryRepo()}
		accountID := "11111111-1111-1111-1111-111111111111"
		nodeID := "jp-xconnect-01.svc.plus"
		repo.nodeMetadata[nodeID] = model.NodePoolMetadata{
			NodeID: nodeID,
			Groups: []string{"resource:plus"},
		}
		repo.checkpoints[checkpointKey("prod:"+nodeID, accountID)] = model.Checkpoint{
			NodeID:            "prod:" + nodeID,
			AccountUUID:       accountID,
			LastUplinkTotal:   100,
			LastDownlinkTotal: 100,
			LastSeenAt:        time.Date(2026, 12, 23, 10, 0, 15, 0, time.UTC),
		}

		cfg := baseConfig()
		cfg.ExporterSources = nil
		cfg.PullEnabled = false
		svc := New(cfg, nil, repo)
		ctx := context.Background()

		// Zero-byte delta in a later minute with no existing quota row used to call GetQuotaState twice.
		for _, minute := range []int{1, 2} {
			if _, err := svc.IngestSnapshot(ctx, model.Snapshot{
				CollectedAt: time.Date(2026, 12, 23, 10, minute, 15, 0, time.UTC),
				NodeID:      nodeID,
				Env:         "prod",
				Samples: []model.Sample{{
					UUID:               accountID,
					UplinkBytesTotal:   100,
					DownlinkBytesTotal: 100,
				}},
			}); err != nil {
				t.Fatalf("IngestSnapshot minute %d: %v", minute, err)
			}
			if minute == 1 && repo.quotaCalls.Load() != 1 {
				t.Fatalf("expected 1 GetQuotaState call on nil-quota fallthrough, got %d", repo.quotaCalls.Load())
			}
		}
		if repo.profileCalls.Load() != 1 {
			t.Fatalf("expected 1 GetBillingProfile call across 2 samples within TTL, got %d", repo.profileCalls.Load())
		}
	})

	t.Run("zero-byte fallthrough with paused profile and active quota", func(t *testing.T) {
		repo := &countingRepo{memoryRepo: newMemoryRepo()}
		accountID := "22222222-2222-2222-2222-222222222222"
		nodeID := "jp-xconnect-01.svc.plus"
		repo.nodeMetadata[nodeID] = model.NodePoolMetadata{
			NodeID: nodeID,
			Groups: []string{"resource:plus"},
		}
		repo.profiles[accountID] = model.BillingProfile{
			AccountUUID:        accountID,
			PackageName:        "paused",
			PricingRuleVersion: "PLAN:PAUSED",
		}
		repo.quotas[accountID] = model.QuotaState{
			AccountUUID:      accountID,
			ProxyAccessState: "active",
		}
		repo.checkpoints[checkpointKey("prod:"+nodeID, accountID)] = model.Checkpoint{
			NodeID:            "prod:" + nodeID,
			AccountUUID:       accountID,
			LastUplinkTotal:   50,
			LastDownlinkTotal: 50,
			LastSeenAt:        time.Date(2026, 12, 23, 10, 0, 15, 0, time.UTC),
		}

		cfg := baseConfig()
		cfg.ExporterSources = nil
		cfg.PullEnabled = false
		svc := New(cfg, nil, repo)

		if _, err := svc.IngestSnapshot(context.Background(), model.Snapshot{
			CollectedAt: time.Date(2026, 12, 23, 10, 1, 15, 0, time.UTC),
			NodeID:      nodeID,
			Env:         "prod",
			Samples: []model.Sample{{
				UUID:               accountID,
				UplinkBytesTotal:   50,
				DownlinkBytesTotal: 50,
			}},
		}); err != nil {
			t.Fatalf("IngestSnapshot paused fallthrough: %v", err)
		}
		if repo.quotaCalls.Load() != 1 {
			t.Fatalf("expected 1 GetQuotaState call on paused fallthrough, got %d", repo.quotaCalls.Load())
		}
		if got := repo.quotas[accountID].ProxyAccessState; got != "paused" {
			t.Fatalf("expected quota to transition to paused, got %q", got)
		}
	})
}
