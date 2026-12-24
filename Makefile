# Every setting can be overridden from the environment. The passwords are for the
# throwaway development server, which listens on this machine only. The defaults
# are repeated in core/testdb/testdb.go, so that a bare "go test" works too.
export PATCHBAY_DB_HOST            ?= 127.0.0.1
export PATCHBAY_DB_PORT            ?= 54316
export PATCHBAY_DB_NAME            ?= patchbay_dev
export PATCHBAY_TEST_DB_NAME       ?= patchbay_test
export PATCHBAY_DB_ADMIN_USER      ?= postgres
export PATCHBAY_DB_ADMIN_PASSWORD  ?= dev-admin
export PATCHBAY_DB_OWNER_PASSWORD  ?= dev-owner
export PATCHBAY_DB_ENGINE_PASSWORD ?= dev-engine

# Runs as you, so that the files it writes are yours on Linux too.
SQLC = docker run --rm --user "$$(id -u):$$(id -g)" --volume "$(CURDIR):/src" --workdir /src/core sqlc/sqlc:1.32.0

.PHONY: help db-up db-down db-reset migrate generate generate-check vet test

help:
	@echo "make db-up     start Postgres 16 and wait until it is ready"
	@echo "make migrate   start Postgres and migrate the development database"
	@echo "make test      start Postgres and run every test"
	@echo "make generate  write the Go code for spec/db/queries.sql"
	@echo "make vet       run go vet on every module"
	@echo "make db-down   stop Postgres and keep its data"
	@echo "make db-reset  stop Postgres and delete its data"

db-up:
	docker compose up --detach --wait

db-down:
	docker compose down

db-reset:
	docker compose down --volumes

migrate: db-up
	go run ./cmd/engine migrate

generate:
	$(SQLC) generate

# Fails when the committed code does not match the SQL.
generate-check:
	$(SQLC) diff

# Once for each of the two builds. The tag testkit adds the nodes for the engine's own tests.
vet:
	go vet work
	go vet -tags testkit work

test: db-up
	go test -count=1 -tags testkit work
