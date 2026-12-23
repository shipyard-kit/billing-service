package service

import (
	"context"
	"sync"
	"time"

	"billing-service/internal/model"
	"billing-service/internal/repository"
)

const (
	defaultBillingProfileCacheTTL        = 10 * time.Second
	defaultBillingProfileCacheMaxEntries = 10000
)

type cachedBillingProfile struct {
	profile   model.BillingProfile
	found     bool
	expiresAt time.Time
}

// billingProfileCache caches account_billing_profiles lookups (including
// misses) for a short TTL so hot sample rating paths do not hit PostgreSQL on
// every sample. billing-service does not write account_billing_profiles; the
// accounts service owns mutations, so staleness is bounded by ttl.
type billingProfileCache struct {
	ttl        time.Duration
	maxEntries int
	now        func() time.Time

	mu      sync.RWMutex
	entries map[string]cachedBillingProfile
}

func newBillingProfileCache(ttl time.Duration, maxEntries int) *billingProfileCache {
	if ttl <= 0 {
		ttl = defaultBillingProfileCacheTTL
	}
	if maxEntries <= 0 {
		maxEntries = defaultBillingProfileCacheMaxEntries
	}
	return &billingProfileCache{
		ttl:        ttl,
		maxEntries: maxEntries,
		now:        func() time.Time { return time.Now().UTC() },
		entries:    make(map[string]cachedBillingProfile),
	}
}

func (c *billingProfileCache) Get(ctx context.Context, repo repository.Repository, accountUUID string) (*model.BillingProfile, error) {
	now := c.now()
	c.mu.RLock()
	cached, ok := c.entries[accountUUID]
	c.mu.RUnlock()
	if ok && now.Before(cached.expiresAt) {
		if !cached.found {
			return nil, nil
		}
		cloned := cached.profile
		return &cloned, nil
	}

	profile, err := repo.GetBillingProfile(ctx, accountUUID)
	if err != nil {
		return nil, err
	}

	entry := cachedBillingProfile{
		found:     profile != nil,
		expiresAt: c.now().Add(c.ttl),
	}
	if profile != nil {
		entry.profile = *profile
	}

	c.mu.Lock()
	if _, exists := c.entries[accountUUID]; !exists && len(c.entries) >= c.maxEntries {
		c.evictLocked(c.now())
	}
	c.entries[accountUUID] = entry
	c.mu.Unlock()

	if profile == nil {
		return nil, nil
	}
	cloned := *profile
	return &cloned, nil
}

func (c *billingProfileCache) Invalidate(accountUUID string) {
	c.mu.Lock()
	delete(c.entries, accountUUID)
	c.mu.Unlock()
}

func (c *billingProfileCache) evictLocked(now time.Time) {
	for k, v := range c.entries {
		if !now.Before(v.expiresAt) {
			delete(c.entries, k)
		}
	}
	if len(c.entries) < c.maxEntries {
		return
	}
	// Still at capacity after purging expired entries; drop one entry to stay bounded.
	for k := range c.entries {
		delete(c.entries, k)
		return
	}
}
