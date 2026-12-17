# mcp-sandbox build system interface (R07).
#
# CI binds to this interface — it calls `make <target>`, never raw
# language-specific commands. `container-image` is deliberately NOT declared:
# this is a Local stdio-only server that produces no image (B03/R01/N31).

COVERAGE_THRESHOLD := 95

.PHONY: build test lint shellcheck mutate release security-scan arch e2e clean coverage

## build — produce binaries for all architectures via goreleaser (B01/B02).
## Snapshot mode: verifies the release pipeline in CI without publishing.
build:
	goreleaser release --snapshot --clean

## release — publish real goreleaser binaries + GitHub Release on tags (B01).
## Used by the release CI job only (never in the default gate).
release:
	goreleaser release --clean

## test — unit tests with race detector + coverage ≥ 95% gate (C01/C04GO).
test:
	go test -race -coverprofile=coverage.out ./...
	@go tool cover -func=coverage.out | awk -v t="$(COVERAGE_THRESHOLD)" \
		'$$1=="total:" { gsub("%","",$$3); if ($$3+0 < t) { \
			print "coverage " $$3 "% is below the " t "% threshold"; exit 1 } }'

## coverage — print the coverage report (helper, not part of the gate).
coverage:
	go test -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out

## e2e — build-tagged e2e smoke tests (C09GO/N07GO/T02/C04). The darwin
## e2e tests live in platform-tagged files (//go:build e2e && darwin), so
## this generic target picks them up automatically on a macOS runner and
## excludes them elsewhere. Excluded from the default unit pass via the
## `e2e` build tag; CI runs it on its dedicated `e2e` job (macos-latest).
e2e:
	go test -tags e2e ./...

## lint — static analysis gate (C03GO/C05GO/C06GO/C07GO, + shellcheck).
lint:
	golangci-lint run ./...
	go vet ./...
	gosec -quiet ./...
	scripts/govulncheck.sh
	go-arch-lint check
	shellcheck scripts/*.sh

## shellcheck — shell-script static analysis (conditional linter: the repo
## ships shell scripts in scripts/). Findings fixed, not suppressed (S05).
shellcheck:
	shellcheck scripts/*.sh

## security-scan — dedicated SAST/vuln gate (C05GO/C06GO). CI calls this so
## it binds to the make interface (R07/N31) instead of raw scanner commands.
security-scan:
	gosec -quiet ./...
	scripts/govulncheck.sh

## arch — dedicated layer-boundary gate (C07GO). CI calls this via make (R07).
arch:
	go-arch-lint check

## mutate — gremlins mutation testing hard gate 80/80 (C02/C08GO).
## Run from the module root without a path argument: passing a path makes
## gremlins treat it as the module directory and it finds no source files.
mutate:
	gremlins unleash --threshold-efficacy=80 --threshold-mcover=80

## clean — remove build/test artifacts.
clean:
	rm -rf dist coverage.out
