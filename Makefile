SHELL := /bin/bash
.SHELLFLAGS := -euo pipefail -c

.PHONY: test lint build integration images verify tidy-check vuln cover race

test:
	go test ./...
	go -C tools/instance-autoscaler test ./...
	go -C tools/kubectl test ./...
	go -C tools/tofu-provider test ./...

lint:
	uvx pre-commit run --all-files

build:
	go build ./...

integration:
	go test -count=1 -tags integration ./internal/infra/minikube -run TestClusterLifecycle -v -timeout 30m

images:
	docker build --target nfs -t minikube-cloud-lab/nfs:dev .
	docker build --target cloud -t minikube-cloud-lab/cloud:dev .
	docker build --target lab -t minikube-cloud-lab/lab:dev .
	docker build --target portal -t minikube-cloud-lab/portal:dev .
	docker build --target instance-debian -t minikube-cloud-lab/instance-debian:dev .
	docker build --target instance-ubuntu -t minikube-cloud-lab/instance-ubuntu:dev .

verify: lint tidy-check vuln cover race

tidy-check:
	for module in . tools/instance-autoscaler tools/kubectl tools/tofu-provider; do go -C "$$module" mod tidy -diff && go -C "$$module" mod verify || exit 1; done

vuln:
	for module in . tools/instance-autoscaler tools/kubectl tools/tofu-provider; do \
		go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 -C "$$module" -json ./... > "$$module/vuln-report.json"; \
		go run ./tools/vulncheck < "$$module/vuln-report.json"; \
	done

race:
	go test -race ./...
	go -C tools/instance-autoscaler test -race ./...
	go -C tools/kubectl test -race ./...
	go -C tools/tofu-provider test -race ./...

cover:
	# Generated protocol bindings follow the reference project coverage scope.
	go test -coverprofile=coverage.out $$(go list ./... | grep -v -E '/internal/infra/(minikube|nfs)$$|/proto$$')
	go tool cover -func=coverage.out | awk '/^total:/ { sub(/%/, "", $$3); print "Go coverage " $$3 "% (minimum 90%)"; exit ($$3 + 0 < 90) }'

# Mount/loop operations run only inside an isolated Linux container.
storage-integration:
	bash tests/storage-backend.sh

.PHONY: portal-test portal-build
portal-test:
	npm --prefix web run typecheck
	npm --prefix web test -- --run

portal-build:
	npm --prefix web run build
	docker build --target portal -t minikube-cloud-lab/portal:dev .

.PHONY: portal-smoke
portal-smoke:
	bash tests/portal-smoke.sh
