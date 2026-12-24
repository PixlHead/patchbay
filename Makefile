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

.PHONY: help db-up db-down db-reset migrate vet test

help:
	@echo "make db-up     start Postgres 16 and wait until it is ready"
	@echo "make migrate   start Postgres and migrate the development database"
	@echo "make test      start Postgres and run every test"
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

vet:
	go vet work

test: db-up
	go test -count=1 work
