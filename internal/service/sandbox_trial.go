package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"billing-service/internal/model"
	"billing-service/internal/repository"
)

const sandboxTrialPricingRulePrefix = "sandbox_trial:"

func isSandboxTrialPricingRule(version string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(version)), sandboxTrialPricingRulePrefix)
}

func (s *Service) enforceSandboxTrialQuota(ctx context.Context, accountUUID string, deltaBytes int64, now time.Time, quota *model.QuotaState) (bool, error) {
	writer, ok := s.repo.(repository.SandboxTrialWriter)
	if !ok {
		return false, nil
	}
	res, err := writer.ConsumeSandboxTrialQuota(ctx, accountUUID, deltaBytes, now.UTC())
	if err != nil {
		return false, fmt.Errorf("consume sandbox trial quota %s: %w", accountUUID, err)
	}
	if res == nil || quota == nil {
		return false, nil
	}
	if res.Expired || res.Status != "active" {
		quota.RemainingIncludedQuota = 0
		quota.RemainingHighSpeedQuota = 0
		quota.ProxyAccessState = "paused"
		quota.QuotaExhaustedPause = true
		quota.EffectiveAt = now.UTC()
		if err := s.repo.UpsertQuotaState(ctx, *quota); err != nil {
			return false, fmt.Errorf("pause expired sandbox trial %s: %w", accountUUID, err)
		}
		return true, nil
	}
	remaining := res.QuotaBytes - res.UsedBytes
	if remaining < 0 {
		remaining = 0
	}
	quota.RemainingIncludedQuota = remaining
	quota.RemainingHighSpeedQuota = 0
	return false, nil
}
