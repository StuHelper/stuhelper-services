override GOWORK := off
export GOWORK

.PHONY: setup generate check-generated require-test-dsns check test build
setup:
	LEFTHOOK=0 pnpm install --frozen-lockfile
generate:
	node scripts/generate.mjs
check-generated:
	node scripts/generate.mjs --check
require-test-dsns:
	@: "$${STUHELPER_MODERATION_TEST_DSN:?Set STUHELPER_MODERATION_TEST_DSN to an isolated PostgreSQL test server}"
	@: "$${STUHELPER_NOTIFICATIONS_TEST_DSN:?Set STUHELPER_NOTIFICATIONS_TEST_DSN to an isolated PostgreSQL test server}"
	@: "$${STUHELPER_FAVORITES_TEST_DSN:?Set STUHELPER_FAVORITES_TEST_DSN to an isolated PostgreSQL test server}"
	@: "$${STUHELPER_INFORMATION_QUERY_TEST_DSN:?Set STUHELPER_INFORMATION_QUERY_TEST_DSN to an isolated PostgreSQL test server}"
	@: "$${STUHELPER_SEARCH_TEST_DSN:?Set STUHELPER_SEARCH_TEST_DSN to an isolated PostgreSQL test server}"
check: require-test-dsns check-generated
	pnpm exec stuhelper-check repository
	pnpm exec stuhelper-check contracts
	pnpm exec stuhelper-check standards --gates=go-pgxpool,go-sqlc,go-outbox,go-etag --require-l3-cache --require-outbox
	node scripts/check-module.mjs
	pnpm exec stuhelper-check docs
	files=$$(gofmt -l .) && { test -z "$$files" || { printf '%s\n' "$$files"; exit 1; }; }
	go vet ./...
	go test -race ./...
	go build ./...
	pnpm exec stuhelper-check workflows
test: require-test-dsns
	go test -race -count=1 ./...
build:
	go build ./...
