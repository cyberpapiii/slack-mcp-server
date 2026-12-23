# If you update this file, please follow
# https://suva.sh/posts/well-documented-makefiles

.DEFAULT_GOAL := help

TAG ?=
RELEASE_REMOTE ?= personal
GO=go
PACKAGE = $(shell go list -m)
GIT_COMMIT_HASH = $(shell git rev-parse HEAD)
GIT_VERSION = $(shell git describe --tags --always --dirty)
BUILD_TIME = $(shell date -u '+%Y-%m-%dT%H:%M:%SZ')
BINARY_NAME = slack-mcp-server
AUTH_BINARY_NAME = slack-mcp-auth
# Two Developer ID certificates share the same name. Pin the 2031 certificate.
LOCAL_SIGNING_IDENTITY ?= 24AE916A48F7F01D16A908C5ACF056AB3D2865F0
LOCAL_SIGNING_TEAM := HJF7LN64XX
KEYCHAIN_INTERACTIVE ?= 0
LOCAL_SIGNING_IDENTIFIER ?= com.robdezendorf.slack-mcp.oauth
LD_FLAGS = -s -w \
	-X '$(PACKAGE)/pkg/version.CommitHash=$(GIT_COMMIT_HASH)' \
	-X '$(PACKAGE)/pkg/version.Version=$(GIT_VERSION)' \
	-X '$(PACKAGE)/pkg/version.BuildTime=$(BUILD_TIME)'
COMMON_BUILD_ARGS = -ldflags "$(LD_FLAGS)"

NPM_VERSION = $(shell git describe --tags --always | sed 's/^v//' | cut -d- -f1)
OSES = darwin linux windows
ARCHS = amd64 arm64

# Recursive, so git runs only when `clean` does, not on every make call.
CLEAN_TARGETS = '$(BINARY_NAME)'
CLEAN_TARGETS += ./build/$(BINARY_NAME) ./build/$(AUTH_BINARY_NAME)
CLEAN_TARGETS += $(foreach os,$(OSES),$(foreach arch,$(ARCHS),./build/$(BINARY_NAME)-$(os)-$(arch)$(if $(findstring windows,$(os)),.exe,)))
CLEAN_TARGETS += $(foreach os,$(OSES),$(foreach arch,$(ARCHS),./build/extension.dxt/server/$(BINARY_NAME)-$(os)-$(arch)$(if $(findstring windows,$(os)),.exe,)))
CLEAN_TARGETS += $(foreach os,$(OSES),$(foreach arch,$(ARCHS),./npm/$(BINARY_NAME)-$(os)-$(arch)/bin/))
CLEAN_TARGETS += $(foreach os,$(OSES),$(foreach arch,$(ARCHS),./npm/$(BINARY_NAME)-$(os)-$(arch)/.npmrc))
# Note: ./npm/slack-mcp-server/{LICENSE,README.md} are deliberately NOT cleaned.
# They are copied in by `npm-publish` with a plain `cp`, which overwrites them on
# the next run, and `clean` should not rm -rf paths that look like source files.
CLEAN_TARGETS += ./npm/slack-mcp-server/.npmrc build/extension.dxt/manifest.json build/extension.dxt/icon.png
CLEAN_TARGETS += ./build/slack-mcp-server.dxt ./build/slack-mcp-server-$(NPM_VERSION).dxt

# help: targets with `##` descriptions; categories via `##@`. Recipe names may include / . -
.PHONY: help
help: ## Display this help
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9\/\.-]+:.*?##/ { printf "  \033[36m%-21s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

.PHONY: clean
clean: ## Remove build artifacts
	rm -rf $(CLEAN_TARGETS)

.PHONY: build
build: clean ## Build the project (read-only: run `make prepare` for tidy+format)
	go build $(COMMON_BUILD_ARGS) -o ./build/$(BINARY_NAME) ./cmd/slack-mcp-server
	go build -o ./build/$(AUTH_BINARY_NAME) ./cmd/slack-mcp-auth

.PHONY: build-auth
build-auth: ## Build the local Slack OAuth helper
	go build -o ./build/$(AUTH_BINARY_NAME) ./cmd/slack-mcp-auth

.PHONY: build-all-platforms
build-all-platforms: clean ## Build the project for all platforms (read-only: run `make prepare` for tidy+format)
	$(foreach os,$(OSES),$(foreach arch,$(ARCHS), \
		GOOS=$(os) GOARCH=$(arch) go build $(COMMON_BUILD_ARGS) -o ./build/$(BINARY_NAME)-$(os)-$(arch)$(if $(findstring windows,$(os)),.exe,) ./cmd/slack-mcp-server; \
	))

.PHONY: build-dxt
build-dxt: ## Build DXT extension
	mkdir -p ./build/extension.dxt/server
	$(foreach os,$(OSES),$(foreach arch,$(ARCHS), \
		EXECUTABLE=$(BINARY_NAME)-$(os)-$(arch)$(if $(findstring windows,$(os)),.exe,); \
		DIRNAME=$(BINARY_NAME)-$(os)-$(arch); \
		cp ./build/$$EXECUTABLE ./build/extension.dxt/server/; \
	))
	cp npm/slack-mcp-server/bin/index.js ./build/extension.dxt/server/
	cp images/icon.png ./build/extension.dxt/
	jq '.version = "$(NPM_VERSION)"' ./manifest-dxt.json > tmp.json && mv tmp.json ./build/extension.dxt/manifest.json;
	chmod +x build/extension.dxt/server/slack-mcp-server-*
	dxt pack build/extension.dxt/ build/slack-mcp-server-${NPM_VERSION}.dxt
	cp build/slack-mcp-server-${NPM_VERSION}.dxt build/slack-mcp-server.dxt

.PHONY: npm-copy-binaries
npm-copy-binaries: build-all-platforms ## Copy the binaries to each npm package
	$(foreach os,$(OSES),$(foreach arch,$(ARCHS), \
		EXECUTABLE=$(BINARY_NAME)-$(os)-$(arch)$(if $(findstring windows,$(os)),.exe,); \
		DIRNAME=$(BINARY_NAME)-$(os)-$(arch); \
		mkdir -p ./npm/$$DIRNAME/bin; \
		cp ./build/$$EXECUTABLE ./npm/$$DIRNAME/bin/; \
	))

.PHONY: npm-publish
npm-publish: npm-copy-binaries ## Publish the npm packages
	$(foreach os,$(OSES),$(foreach arch,$(ARCHS), \
		DIRNAME="$(BINARY_NAME)-$(os)-$(arch)"; \
		cd npm/$$DIRNAME; \
		echo '//registry.npmjs.org/:_authToken=$(NPM_TOKEN)' >> .npmrc; \
		jq '.version = "$(NPM_VERSION)"' package.json > tmp.json && mv tmp.json package.json; \
		npm publish; \
		cd ../..; \
	))
	cp README.md LICENSE ./npm/slack-mcp-server/
	echo '//registry.npmjs.org/:_authToken=$(NPM_TOKEN)' >> ./npm/slack-mcp-server/.npmrc
	jq '.version = "$(NPM_VERSION)"' ./npm/slack-mcp-server/package.json > tmp.json && mv tmp.json ./npm/slack-mcp-server/package.json; \
	jq '.optionalDependencies |= with_entries(.value = "$(NPM_VERSION)")' ./npm/slack-mcp-server/package.json > tmp.json && mv tmp.json ./npm/slack-mcp-server/package.json; \
	cd npm/slack-mcp-server && npm publish

.PHONY: deps
deps: ## Download dependencies
	$(GO) mod download

.PHONY: test
test: ## Run the unit tests (with the race detector); live Slack tests are behind the integration build tag
	# No -v: a passing run is 15 lines instead of ~1800, and a failing package
	# still prints its full test output. Use `go test -v ./...` to see names.
	$(GO) test -count=1 -race -timeout 2m ./...

.PHONY: test-integration
test-integration: ## Run the live Slack tests (needs SLACK_MCP_XOXP_TOKEN, SLACK_MCP_OPENAI_API, ngrok)
	$(GO) test -count=1 -v -tags integration -run=".*Integration.*" ./...

.PHONY: lint
lint: ## Vet, check formatting and check go.mod tidiness (read-only)
	$(GO) vet ./...
	$(GO) vet -tags integration ./...
	@fmt_out=$$(gofmt -l pkg cmd); if [ -n "$$fmt_out" ]; then echo "gofmt needed:"; echo "$$fmt_out"; exit 1; fi
	$(GO) mod tidy -diff

# Plug keeps its server table here; deploy-local reads it back to prove the
# slack entry is still enabled, because a timed-out `plug server enable` used
# to leave it disabled with no visible error. It also reads the two Keychain
# account names (never the tokens) from [servers.slack.env].
PLUG_CONFIG ?= $(HOME)/Library/Application Support/plug/config.toml
DEPLOY_STAGE ?= ./build/deploy-stage

# Plug runs one checkout's bin/. Elsewhere, such as in a worktree, a deploy would
# replace nothing and then wait two minutes for a restart that cannot come.
REQUIRE_PLUG_CHECKOUT = @test -r "$(PLUG_CONFIG)" || { echo "Cannot read Plug config"; exit 1; }; \
	grep -qF "\"$$PWD/bin/slack-mcp-server\"" "$(PLUG_CONFIG)" || { \
		echo "Plug does not run $$PWD/bin/slack-mcp-server. Run this from the checkout Plug's config names."; exit 1; }

# Keep the staged executable intact after approval. Overwriting a signed
# executable in place can leave macOS using its old cached signature.
.PHONY: deploy-local
deploy-local: ## Sign, verify unattended Keychain access, then restart Plug's Slack server
	$(REQUIRE_PLUG_CHECKOUT)
	@mkdir -p $(DEPLOY_STAGE)
	go build $(COMMON_BUILD_ARGS) -o $(DEPLOY_STAGE)/slack-mcp-server ./cmd/slack-mcp-server
	go build -o $(DEPLOY_STAGE)/slack-mcp-auth ./cmd/slack-mcp-auth
	@set -e; \
	for name in slack-mcp-server slack-mcp-auth; do \
		file="$(DEPLOY_STAGE)/$$name"; \
		codesign --force --sign "$(LOCAL_SIGNING_IDENTITY)" --identifier "$(LOCAL_SIGNING_IDENTIFIER)" "$$file"; \
		codesign --verify --strict -R='identifier "$(LOCAL_SIGNING_IDENTIFIER)" and anchor apple generic and certificate leaf[subject.OU] = "$(LOCAL_SIGNING_TEAM)" and certificate leaf[field.1.2.840.113635.100.6.1.13] exists' "$$file"; \
	done
	@account() { awk -v key="$$1" '/^\[servers\.slack\.env\]/{f=1;next} /^\[/{f=0} f && $$1==key {v=$$0; sub(/^[^=]*=[ \t]*/,"",v); gsub(/"/,"",v); print v}' "$(PLUG_CONFIG)" 2>/dev/null; }; \
	OAUTH_ACCOUNT=$$(account SLACK_MCP_OAUTH_KEYCHAIN_ACCOUNT); \
	BROWSER_ACCOUNT=$$(account SLACK_MCP_BROWSER_KEYCHAIN_ACCOUNT); \
	check() { env -i HOME="$$HOME" PATH="$$PATH" \
		SLACK_MCP_OAUTH_KEYCHAIN_ACCOUNT="$$OAUTH_ACCOUNT" \
		SLACK_MCP_BROWSER_KEYCHAIN_ACCOUNT="$$BROWSER_ACCOUNT" \
		"$(DEPLOY_STAGE)/slack-mcp-server" "$$1"; }; \
	if [ "$(KEYCHAIN_INTERACTIVE)" = 1 ]; then \
		echo "If prompted, choose Always Allow for the signed Slack server."; \
		check --check-keychain || exit 1; \
	fi; \
	echo "Checking Keychain access with prompts disabled"; \
	check --check-keychain-no-ui || { \
		echo "Unattended Keychain access failed. bin/ and Plug are unchanged."; \
		echo "For initial approval at the Mac, run make deploy-local KEYCHAIN_INTERACTIVE=1."; exit 1; }
	@mkdir -p ./bin
	@for name in slack-mcp-server slack-mcp-auth; do \
		[ ! -f "./bin/$$name" ] || mv -f "./bin/$$name" "./bin/$$name.previous"; \
	done
	cp $(DEPLOY_STAGE)/slack-mcp-server ./bin/slack-mcp-server
	cp $(DEPLOY_STAGE)/slack-mcp-auth ./bin/slack-mcp-auth
	@echo "Built ./bin/slack-mcp-server"
	@echo "Built ./bin/slack-mcp-auth"
	@strings ./bin/slack-mcp-server 2>/dev/null | grep -m1 'github.com/korotovsky/slack-mcp-server/pkg/version.CommitHash=' || true
	@$(MAKE) --no-print-directory restart-local

.PHONY: rollback-local
rollback-local: ## Swap bin/ with the binaries the last deploy replaced, then restart (run again to undo)
	$(REQUIRE_PLUG_CHECKOUT)
	@test -f ./bin/slack-mcp-server.previous && test -f ./bin/slack-mcp-auth.previous || { echo "No previous binaries in bin/"; exit 1; }
	@set -e; for name in slack-mcp-server slack-mcp-auth; do \
		mv -f "./bin/$$name" "./bin/$$name.swap"; \
		mv -f "./bin/$$name.previous" "./bin/$$name"; \
		mv -f "./bin/$$name.swap" "./bin/$$name.previous"; \
	done
	@$(MAKE) --no-print-directory restart-local

.PHONY: restart-local
restart-local: ## Stop the Slack server and wait for Plug to start it again
	$(REQUIRE_PLUG_CHECKOUT)
	@# plug server off is refused while http.slack_events needs the slack upstream,
	@# and Plug reconnects a stopped stdio server within about a minute.
	@if ! command -v plug >/dev/null 2>&1; then \
		echo "plug not in PATH: restart Plug manually"; \
		exit 0; \
	fi; \
	slack_pid() { ps -axww -o pid=,command= | awk -v cmd="$$PWD/bin/slack-mcp-server --transport stdio" '{ pid=$$1; sub(/^[[:space:]]*[0-9]+[[:space:]]+/, ""); if ($$0 == cmd) { print pid; exit } }'; }; \
	OLD_PID=$$(slack_pid); \
	[ -z "$$OLD_PID" ] || kill "$$OLD_PID"; \
	NEW_PID=""; \
	for attempt in $$(seq 1 120); do \
		sleep 1; \
		NEW_PID=$$(slack_pid); \
		if [ -n "$$NEW_PID" ] && [ "$$NEW_PID" != "$$OLD_PID" ]; then break; fi; \
		NEW_PID=""; \
	done; \
	if [ -z "$$NEW_PID" ]; then \
		echo "ERROR: Plug did not restart slack-mcp-server within 120s, check plug status"; \
		exit 1; \
	fi; \
	echo "slack-mcp-server running as PID $$NEW_PID (started $$(ps -o lstart= -p $$NEW_PID))"
	@STATE=$$(awk '/^\[servers\.slack\]/{f=1;next} /^\[/{f=0} f && /^enabled/{print $$3}' "$(PLUG_CONFIG)" 2>/dev/null); \
	if [ "$$STATE" = "false" ]; then \
		echo "ERROR: plug still has the slack server disabled. Run: plug server on slack"; \
		exit 1; \
	fi; \
	echo "Plug slack server is enabled"

.PHONY: format
format: ## Format the code
	$(GO) fmt ./...

.PHONY: tidy
tidy: ## Tidy the go modules
	$(GO) mod tidy

.PHONY: prepare
prepare: tidy format ## Tidy modules and format the code (the mutating half of the old `build`)

.PHONY: release
release: ## Create release tag. Usage: make release TAG=v1.2.3 [RELEASE_REMOTE=personal]
	@if [ -z "$(TAG)" ]; then \
	  echo "Usage: make release TAG=vX.Y.Z [RELEASE_REMOTE=<remote>]"; exit 1; \
	fi
	@git remote get-url "$(RELEASE_REMOTE)" >/dev/null 2>&1 || { echo "unknown remote $(RELEASE_REMOTE); origin is upstream, set RELEASE_REMOTE to your fork"; exit 1; }
	git tag -a "$(TAG)" -m "Release $(TAG)"
	git push "$(RELEASE_REMOTE)" "$(TAG)"

.PHONY: test-protocol
test-protocol: ## Independent demo clients, temporary home and loopback only
	@set -eu; d=$$(mktemp -d); trap 'rm -rf "$$d"' EXIT; \
	$(GO) build -o "$$d/candidate" ./cmd/slack-mcp-server; \
	python3 scripts/protocol-check.py "$$d/candidate" $(BASELINE)

.PHONY: check
check: lint test test-protocol ## The whole verification gate, as CI runs it

.PHONY: check-upgrades
check-upgrades: ## Rehearse Go patch releases in a temporary copy of HEAD
	bash scripts/check-upgrades.sh
