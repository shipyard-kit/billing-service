SHELL := /usr/bin/env bash

GCP_PROJECT ?= xworktech
GCP_REGION ?= asia-northeast1
CLOUD_RUN_ENV ?= preview
CLOUD_RUN_SERVICE ?= $(if $(filter prod,$(CLOUD_RUN_ENV)),billing-svc-plus,preview-billing-svc-plus)
CLOUD_RUN_SERVICE_YAML ?= deploy/gcp/cloud-run/$(CLOUD_RUN_ENV)-service.yaml
CLOUD_RUN_IMAGE_TAG ?=
CLOUD_RUN_IMAGE ?= $(if $(CLOUD_RUN_IMAGE_TAG),$(GCP_REGION)-docker.pkg.dev/$(GCP_PROJECT)/serverless/billing-service:$(CLOUD_RUN_IMAGE_TAG),)

.PHONY: test cloudrun-build cloudrun-deploy

test:
	go test ./...

cloudrun-build:
	@if [ -z "$(CLOUD_RUN_IMAGE)" ] || [ "$(CLOUD_RUN_IMAGE_TAG)" = "latest" ] || [[ "$(CLOUD_RUN_IMAGE)" == *:latest ]]; then \
		echo "error: set CLOUD_RUN_IMAGE (digest/immutable tag) or CLOUD_RUN_IMAGE_TAG (never latest)" >&2; exit 2; \
	fi
	@GCP_PROJECT='$(GCP_PROJECT)' GCP_REGION='$(GCP_REGION)' CLOUD_RUN_IMAGE='$(CLOUD_RUN_IMAGE)' bash scripts/cloudrun-build.sh

cloudrun-deploy:
	@if [ -z "$(CLOUD_RUN_IMAGE)" ] || [ "$(CLOUD_RUN_IMAGE_TAG)" = "latest" ] || [[ "$(CLOUD_RUN_IMAGE)" == *:latest ]]; then \
		echo "error: set CLOUD_RUN_IMAGE (digest/immutable tag) or CLOUD_RUN_IMAGE_TAG (never latest)" >&2; exit 2; \
	fi
	@GCP_PROJECT='$(GCP_PROJECT)' GCP_REGION='$(GCP_REGION)' CLOUD_RUN_SERVICE='$(CLOUD_RUN_SERVICE)' CLOUD_RUN_SERVICE_YAML='$(CLOUD_RUN_SERVICE_YAML)' CLOUD_RUN_IMAGE='$(CLOUD_RUN_IMAGE)' bash scripts/cloudrun-deploy.sh
