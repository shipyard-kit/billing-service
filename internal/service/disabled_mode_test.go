package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"billing-service/internal/config"
	"billing-service/internal/model"
)

func TestDisabledIngestModeHealthyAndRejectsWrites(t *testing.T) {
	svc := New(config.Config{
		IngestMode:  "disabled",
		PullEnabled: false,
	}, nil, nil)

	if ok, _ := svc.Health(); !ok {
		t.Fatal("disabled mode must report initial healthy state without exporter pulls")
	}

	collectRes, collectErr := svc.RunCollectAndRate(context.Background(), "collect-and-rate")
	if collectErr == nil || collectRes.Status != "disabled" {
		t.Fatalf("expected disabled collect result, got status=%q err=%v", collectRes.Status, collectErr)
	}

	ingestRes, ingestErr := svc.IngestSnapshot(context.Background(), model.Snapshot{
		CollectedAt: time.Now().UTC(),
		NodeID:      "node-1",
		Env:         "prod",
	})
	if ingestErr == nil || ingestRes.Status != "disabled" {
		t.Fatalf("expected disabled ingest result, got status=%q err=%v", ingestRes.Status, ingestErr)
	}
	if !strings.Contains(ingestRes.Error, "canary/read-only") {
		t.Fatalf("expected canary/read-only explanation, got %q", ingestRes.Error)
	}

	malformed := New(config.Config{
		IngestMode:  "disabled",
		PullEnabled: true,
	}, nil, nil)
	if ok, _ := malformed.Health(); ok {
		t.Fatal("inconsistent disabled configuration with PullEnabled=true must not report initial healthy")
	}
	if malformed.pullEnabled() {
		t.Fatal("disabled ingest mode must force pullEnabled() to false")
	}
}
