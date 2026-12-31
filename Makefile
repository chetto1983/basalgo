.PHONY: check test integration image smoke load up down

check: ## formatting, vet, lint, file size, pinned actions
	golangci-lint run
	bash scripts/check_file_size.sh
	bash scripts/workflow_pin_gate.sh

test:
	go test -race -count=1 ./...

integration: ## needs BASALGO_TEST_POSTGRES_URL (a superuser on a disposable server) and BASALGO_TEST_REDIS_URL
	CI=1 go test -race -count=1 -tags integration ./...

image:
	docker compose build

smoke: image
	bash scripts/smoke.sh

load: image
	bash scripts/load.sh

up: image
	docker compose up -d

down:
	docker compose down
