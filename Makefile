.PHONY: check test integration image smoke load k3s rules up down

check: ## formatting, vet, lint, file size, pinned actions
	golangci-lint run
	bash scripts/check_file_size.sh
	bash scripts/workflow_pin_gate.sh

test:
	go test -race -count=1 ./...

integration: ## needs BASALGO_TEST_POSTGRES_URL (a superuser on a disposable server), BASALGO_TEST_REDIS_URL and BASALGO_TEST_STRIPE_URL (stripe-mock)
	CI=1 go test -race -count=1 -tags integration ./...

image:
	docker compose build

smoke: image
	bash scripts/smoke.sh

load: image
	bash scripts/load.sh

k3s: image ## the manifests on a disposable K3S in Docker
	bash scripts/k3s.sh

rules: ## the alerts, against invented metrics
	docker run --rm -v "$(CURDIR)/deploy/monitoring:/rules:ro" -w /rules --entrypoint promtool \
		$$(sed -n 's/^ *image: \(prom.*\)/\1/p' deploy/monitoring/prometheus.yaml) test rules rules_test.yml

up: image
	docker compose up -d

down:
	docker compose down
