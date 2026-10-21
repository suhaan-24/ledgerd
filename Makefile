# Local database from docker-compose.yml (host port 5433).
DATABASE_URL ?= postgres://ledgerd:ledgerd@localhost:5433/ledgerd?sslmode=disable
IMAGE        ?= ledgerd:dev
BASE_URL     ?= http://localhost:8080

.PHONY: help run db-up db-down up test test-short test-db cover fuzz reconcile lint lint-spec migrate docker-build loadtest

help: ## List targets
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-14s %s\n", $$1, $$2}'

db-up: ## Start only Postgres (port 5433) in the background
	docker compose up -d --wait db

db-down: ## Stop Postgres and delete its data volume
	docker compose down -v

up: ## Build and start app + Postgres
	docker compose up --build

run: db-up ## Run the API locally against the compose Postgres
	DATABASE_URL='$(DATABASE_URL)' JWT_SECRET=$${JWT_SECRET:-local-dev-only-secret-change-me-0123456789} go run ./cmd/ledgerd

migrate: ## Apply pending migrations and exit
	DATABASE_URL='$(DATABASE_URL)' JWT_SECRET=unused-for-migrate-0123456789abcdef go run ./cmd/ledgerd -migrate

test: ## All tests with the race detector (starts a throwaway Postgres container)
	go test -race -count=1 ./...

test-short: ## Unit tests only, no database
	go test -race -short -count=1 ./...

test-db: db-up ## All tests against the compose Postgres instead of testcontainers
	TEST_DATABASE_URL='$(DATABASE_URL)' go test -race -count=1 ./...

cover: ## Tests with coverage merged across all packages, printed per package
	go test -race -count=1 -coverpkg=./internal/... -coverprofile=coverage.out ./...
	@go tool cover -func=coverage.out | tail -1
	@awk 'NR>1{split($$1,a,":"); n=split(a[1],parts,"/"); k=$$1; st[k]=$$2; if($$3>0) hit[k]=1; pk[k]=parts[n-1]} \
	  END{for(k in st){tot[pk[k]]+=st[k]; if(hit[k]) cov[pk[k]]+=st[k]} for(q in tot) printf "  %-8s %5.1f%%\n", q, 100*cov[q]/tot[q]}' coverage.out | sort

fuzz: ## Run each fuzz target for 30s
	go test -run='^$$' -fuzz=FuzzParseAmount -fuzztime=30s ./internal/ledger/
	go test -run='^$$' -fuzz=FuzzDecodeTransferRequest -fuzztime=30s ./internal/api/

reconcile: ## Recompute every balance from ledger entries; non-zero exit on mismatch
	DATABASE_URL='$(DATABASE_URL)' JWT_SECRET=unused-for-reconcile-0123456789abcdef go run ./cmd/ledgerd -reconcile

lint: ## go vet + golangci-lint
	go vet ./...
	golangci-lint run ./...

lint-spec: ## Validate api/openapi.yaml (needs Node)
	npx --yes @redocly/cli@2.77.0 lint api/openapi.yaml

docker-build: ## Build the production image
	docker build -t $(IMAGE) .

loadtest: ## Run the k6 load test against BASE_URL
	k6 run -e BASE_URL=$(BASE_URL) loadtest/transfer.js
