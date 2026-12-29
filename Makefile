# -------------------------------------------------------------------------------
# S3 Orchestrator - Build, Package, and Push
#
# Author: Alex Freidah
#
# Go S3 orchestrator for unified S3-compatible storage access. Builds multi-arch
# container images and Debian packages.
# -------------------------------------------------------------------------------

REGISTRY   ?= $(or $(DOCKER_REGISTRY),registry.example.com)
IMAGE      := s3-orchestrator
VERSION    ?= $(shell cat .version)
# Debian versions carry no leading v, and goreleaser's snapshot template reads
# this rather than deriving a version from the newest git tag.
DEB_VERSION := $(patsubst v%,%,$(VERSION))

FULL_TAG   := $(REGISTRY)/$(IMAGE):$(VERSION)
PLATFORMS  := linux/amd64,linux/arm64

# Install location for `make install` (override e.g. BINDIR=$(HOME)/.local/bin
# for a no-sudo user install).
PREFIX     ?= /usr/local
BINDIR     ?= $(PREFIX)/bin

# --- Go build flags ---
GO_LDFLAGS := -s -w -X github.com/afreidah/s3-orchestrator/internal/observe/telemetry.Version=$(VERSION)


# -------------------------------------------------------------------------
# DEFAULT TARGET
# -------------------------------------------------------------------------

help: ## Display available Make targets
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage: make \033[36m<target>\033[0m\n"} \
		/^[a-zA-Z0-9_-]+:.*?## / { \
			gsub(/[A-Z_][A-Z0-9_]*=[a-zA-Z0-9_|-]+/, "\033[33m&\033[0m", $$2); \
			printf "  \033[36m%-24s\033[0m %s\n", $$1, $$2 \
		} \
		/^##@/ {printf "\n\033[1m%s\033[0m\n", substr($$0, 5)}' $(MAKEFILE_LIST)

##@ Build

# -------------------------------------------------------------------------
# BUILDX SETUP
# -------------------------------------------------------------------------

builder: ## Ensure the Buildx builder exists
	@docker buildx inspect s3-orchestrator-builder >/dev/null 2>&1 || \
		docker buildx create --name s3-orchestrator-builder --driver-opt network=host --use
	@docker buildx inspect --bootstrap

# -------------------------------------------------------------------------
# BUILD
# -------------------------------------------------------------------------

build: ## Build the Go binary for the local platform
	go build -ldflags="$(GO_LDFLAGS)" -o s3-orchestrator ./cmd/s3-orchestrator

install: build ## Install the binary to BINDIR (default /usr/local/bin; needs sudo, or set BINDIR=$(HOME)/.local/bin)
	install -d $(BINDIR)
	install -m 0755 s3-orchestrator $(BINDIR)/s3-orchestrator
	@echo "installed s3-orchestrator $(VERSION) -> $(BINDIR)/s3-orchestrator"

uninstall: ## Remove the installed binary from BINDIR
	rm -f $(BINDIR)/s3-orchestrator
	@echo "removed $(BINDIR)/s3-orchestrator"

# -------------------------------------------------------------------------
# DOCKER
# -------------------------------------------------------------------------

docker: ## Build Docker image for local architecture
	@echo "Building $(FULL_TAG) for local architecture"
	docker build --pull --build-arg VERSION=$(VERSION) -t $(FULL_TAG) .

scan: docker ## Scan Docker image for vulnerabilities with Trivy
	trivy image --severity CRITICAL,HIGH $(FULL_TAG)

# -------------------------------------------------------------------------
# BUILD AND PUSH (MULTI-ARCH)
# -------------------------------------------------------------------------

push: builder ## Build and push multi-arch images to registry
	@echo "Building and pushing $(FULL_TAG) for $(PLATFORMS)"
	docker buildx build \
	  --pull \
	  --platform $(PLATFORMS) \
	  --build-arg VERSION=$(VERSION) \
	  -t $(FULL_TAG) \
	  --output type=image,push=true \
	  .

##@ Quality

# -------------------------------------------------------------------------
# DEVELOPMENT
# -------------------------------------------------------------------------

generate: ## Generate sqlc query code and interface mocks
	go tool sqlc generate
	go generate ./...
	@$(MAKE) --no-print-directory strip-mock-package-docs

# mockgen writes "Package X is a generated GoMock package." above every package
# clause. In a package whose mocks are not _test.go files that comment is a real
# package comment, and go/doc concatenates it onto the one in doc.go. Strip it
# from the non-test mocks so doc.go stays the only package comment.
strip-mock-package-docs:
	@for f in $$(git ls-files '*.go' | grep -v '_test\.go$$' | xargs grep -l 'is a generated GoMock package\.'); do \
		perl -0pi -e 's{\n// Package \w+ is a generated GoMock package\.\n(package )}{\n$$1}' $$f; \
		echo "  stripped mockgen package comment: $$f"; \
	done

# cloc counts what is written here, not what is vendored into the tree. It does
# not read .gitignore, so --vcs=git is what restricts it to tracked files and
# keeps an installed node_modules out of the total; without it the worker's
# dependencies read as hundreds of thousands of lines of TypeScript.
#
# The theme and the rendered site are tracked but are not this project's code:
# they carry vendored mermaid, MathJax and swagger-ui bundles, which is the same
# exclusion sonar-project.properties already makes for web/**.
cloc: ## Count the lines this project actually holds, excluding vendored code
	cloc . --vcs=git --exclude-dir=node_modules,public

test: ## Run Go tests with coverage
	go test -race -cover ./...

test-fast: ## Run Go tests without race or coverage for quick iteration
	go test ./...

vet: ## Run Go vet static analysis
	go vet ./...

check: ## Run fast local checks for contributor iteration
	$(MAKE) test-fast
	$(MAKE) vet
	$(MAKE) doc-stub-check

# Prefer a golangci-lint already on PATH over building one. CI installs the
# release binary at the version its lint job names, so keep the two in sync.
GOLANGCI_VERSION ?= v2.14.0
GOLANGCI := $(shell command -v golangci-lint 2>/dev/null || echo go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_VERSION))

# Which modernizers exist is decided by this pin; which ones apply is decided
# by the go directive in go.mod, so only this has to be bumped by hand.
GOPLS_VERSION ?= v0.22.0

# loadtest and the Terraform provider are separate Go modules, so the root ./...
# never reaches them and they would go unlinted entirely. Every module has to be
# named explicitly.
GO_MODULE_DIRS := . loadtest terraform/terraform-provider-s3-orchestrator

lint: ## Run Go linter
	@for dir in $(GO_MODULE_DIRS); do \
		echo "==> lint $$dir"; \
		(cd $$dir && $(GOLANGCI) run ./...) || exit 1; \
	done

fmt: ## Apply the formatting lint enforces (gofmt + goimports)
	@for dir in $(GO_MODULE_DIRS); do \
		echo "==> fmt $$dir"; \
		(cd $$dir && $(GOLANGCI) fmt ./...) || exit 1; \
	done

modernize: ## Report gopls modernization/hygiene hints (skips generated files)
	GOFLAGS=-tags=integration go run golang.org/x/tools/gopls@$(GOPLS_VERSION) check -severity=hint \
		$$(git ls-files '*.go' | xargs grep -L 'DO NOT EDIT')

openapi: ## Regenerate docs/openapi.yaml from the admin route table
	go test ./internal/transport/admin/ -run TestOpenAPISpec_MatchesRouteTable -update

# The oasdiff pin lives here alone; CI invokes this target rather than
# repeating the version, so the two cannot drift apart.
OASDIFF_VERSION ?= v1.26.1
OASDIFF_BASE    ?= origin/main
OASDIFF_FORMAT  ?= text

openapi-breaking: ## Report admin API contract breaks against OASDIFF_BASE
	@git show $(OASDIFF_BASE):docs/openapi.yaml > /tmp/openapi-base.yaml
	@go run github.com/oasdiff/oasdiff@$(OASDIFF_VERSION) breaking \
		/tmp/openapi-base.yaml docs/openapi.yaml -f $(OASDIFF_FORMAT)

# The registry renders the provider's documentation from Markdown committed in
# its docs/ directory, so it is generated and checked in rather than built at
# publish time. Content comes from the schema's descriptions and the examples
# directory, which is why both are worth writing well.
#
# The name is passed explicitly: it is otherwise taken from the directory, which
# says s3-orchestrator where every resource type says s3orchestrator.
provider-docs: ## Regenerate the Terraform provider's registry documentation
	cd terraform/terraform-provider-s3-orchestrator && go tool tfplugindocs generate --provider-name s3orchestrator

# The registry only reads repositories named after the provider, which this one
# is not, so the provider directory is mirrored to one that is. git subtree
# rewrites it as that repository's whole history, and the tag pushed afterwards
# is what the mirror's release workflow builds from.
#
# The tag is created through the API rather than pushed, because a local tag
# names a commit in this repository and the mirror has no such commit.
#
# Documentation is regenerated first and the target stops if that changed
# anything: the registry renders the committed docs/, so publishing a tag whose
# documentation was never regenerated ships pages describing the last release.
PROVIDER_PREFIX := terraform/terraform-provider-s3-orchestrator
PROVIDER_REPO   ?= afreidah/terraform-provider-s3-orchestrator
PROVIDER_REMOTE ?= mirror

provider-publish: provider-docs ## Mirror the provider subtree and tag it, which releases it to the registry
	@git diff --quiet -- $(PROVIDER_PREFIX)/docs || { echo "provider docs were stale; commit the regenerated docs/ first"; exit 1; }
	@git remote get-url $(PROVIDER_REMOTE) >/dev/null 2>&1 || git remote add $(PROVIDER_REMOTE) git@github.com:$(PROVIDER_REPO).git
	git subtree push --prefix=$(PROVIDER_PREFIX) $(PROVIDER_REMOTE) main
	gh api repos/$(PROVIDER_REPO)/git/refs -f ref=refs/tags/$(VERSION) -f sha=$$(git ls-remote $(PROVIDER_REMOTE) refs/heads/main | cut -f1)

doc-stub-check: ## Fail if tautological '// Foo foo.' doc-comment stubs reappear
	bash scripts/check-doc-stubs.sh

govulncheck: ## Scan Go dependencies for known vulnerabilities
	go tool govulncheck ./...

# -------------------------------------------------------------------------
# COVERAGE (used by SonarCloud and local sonar-scan target)
# -------------------------------------------------------------------------

# Flags mirror .github/workflows/ci.yml so the local profile matches what
# the CI sonarqube job consumes. -coverpkg=./... measures cross-package
# coverage; -covermode=atomic is required for race-enabled runs.
COVER_FLAGS := -race -coverprofile=coverage.out -covermode=atomic -coverpkg=./...
INTEGRATION_COVER_FLAGS := -race -v -tags integration -count=1 \
	-coverprofile=integration-coverage.out -covermode=atomic -coverpkg=./...

coverage: ## Generate coverage.out from unit tests (mirrors CI test job)
	go test $(COVER_FLAGS) ./...

integration-coverage: ## Generate integration-coverage.out (requires Docker for testcontainers)
	go test $(INTEGRATION_COVER_FLAGS) ./internal/integration/ ./internal/store/postgres/

# -------------------------------------------------------------------------
# SONARCLOUD
# -------------------------------------------------------------------------

# SONAR_TOKEN must be set in the environment. Generate one at
# https://sonarcloud.io/account/security and export it from your shell rc.
# The scanner reads sonar-project.properties for project key, organisation,
# and coverage report paths.
sonar-scan: ## Run SonarCloud analysis on the current branch (requires SONAR_TOKEN, coverage.out, integration-coverage.out)
	@test -n "$$SONAR_TOKEN" || { echo "Error: SONAR_TOKEN is not set. Generate one at https://sonarcloud.io/account/security."; exit 1; }
	@test -f coverage.out || { echo "Error: coverage.out missing. Run 'make coverage' first (or 'make sonar-pr' to do everything)."; exit 1; }
	@test -f integration-coverage.out || { echo "Error: integration-coverage.out missing. Run 'make integration-coverage' first (or 'make sonar-pr')."; exit 1; }
	@branch="$$(git branch --show-current)"; \
	if [ -z "$$branch" ]; then echo "Error: detached HEAD; check out a branch first."; exit 1; fi; \
	echo "Scanning branch: $$branch"; \
	docker run --rm \
		-e SONAR_TOKEN \
		-e SONAR_HOST_URL=https://sonarcloud.io \
		-v "$$PWD:/usr/src" \
		sonarsource/sonar-scanner-cli:latest \
		-Dsonar.branch.name="$$branch"

sonar-pr: ## End-to-end pre-PR check: lint + unit coverage + integration coverage + SonarCloud scan
	@test -n "$$SONAR_TOKEN" || { echo "Error: SONAR_TOKEN is not set. Generate one at https://sonarcloud.io/account/security."; exit 1; }
	$(MAKE) lint
	$(MAKE) coverage
	$(MAKE) integration-coverage
	$(MAKE) sonar-scan

preflight: ## Run the full release preflight locally (mirrors CI release workflow)
	go tool sqlc diff
	$(MAKE) lint
	go test -race ./...
	go test -race -v -tags integration -count=1 ./internal/integration/

##@ Benchmarks and Fuzzing

BENCH_COUNT    ?= 10
BENCH_TIME     ?= 2s
FUZZ_TIME      ?= 30s
BENCH_RAW_FILE := benchmarks/raw/$(shell date +%Y-%m-%d)-$(shell git rev-parse --short HEAD).txt
BENCH_FILE     := benchmarks/$(shell date +%Y-%m-%d)-$(shell git rev-parse --short HEAD).txt

# Capture the full unfiltered go-test output to benchmarks/raw/ so future
# tooling and post-hoc debugging keep every field go-test emits, then
# pipe through the benchstat-friendly filter to benchmarks/ for the
# trend-tracking summary.
bench: ## Run all benchmarks (override: BENCH_COUNT=10 BENCH_TIME=3s make bench)
	@mkdir -p benchmarks/raw
	go test -bench=. -benchmem -count=$(BENCH_COUNT) -benchtime=$(BENCH_TIME) -run='^$$' -timeout=30m ./... \
		| tee $(BENCH_RAW_FILE) \
		| grep -E '^(Benchmark|pkg:|goos:|goarch:|cpu:)' \
		| tee $(BENCH_FILE)
	@echo ""
	@echo "Raw output:        $(BENCH_RAW_FILE)"
	@echo "Filtered summary:  $(BENCH_FILE)"

bench-auth: ## Run auth hot-path benchmarks (SigV4, signing key cache, token auth)
	go test -bench=Benchmark -benchmem -count=$(BENCH_COUNT) -benchtime=$(BENCH_TIME) -run='^$$' -timeout=10m ./internal/transport/auth/

bench-crypto: ## Run encryption throughput benchmarks (encrypt, decrypt, round-trip)
	go test -bench=Benchmark -benchmem -count=$(BENCH_COUNT) -benchtime=$(BENCH_TIME) -run='^$$' -timeout=10m ./internal/encryption/

bench-compression: ## Run compression throughput benchmarks (encode, decode, incompressible vs compressible)
	go test -bench=Benchmark -benchmem -count=$(BENCH_COUNT) -benchtime=$(BENCH_TIME) -run='^$$' -timeout=10m ./internal/compression/

bench-cache: ## Run cache and buffer pool benchmarks (LocationCache, TTLCache, bufpool)
	go test -bench=Benchmark -benchmem -count=$(BENCH_COUNT) -benchtime=$(BENCH_TIME) -run='^$$' -timeout=10m ./internal/proxy/object/ ./internal/util/syncutil/ ./internal/util/bufpool/

bench-usage: ## Run usage tracking benchmarks (WithinLimits, Record)
	go test -bench=Benchmark -benchmem -count=$(BENCH_COUNT) -benchtime=$(BENCH_TIME) -run='^$$' -timeout=10m ./internal/counter/

bench-quota: ## Run striped quota benchmarks (requires Docker - stripe fan-out, claim admit/decline)
	go test -bench=Benchmark -benchmem -count=$(BENCH_COUNT) -benchtime=$(BENCH_TIME) -run='^$$' -timeout=30m -tags integration ./internal/store/postgres/

bench-integration: ## Run integration benchmarks (requires Docker - PutObject, ListObjects, Rebalance)
	go test -bench=Benchmark -benchmem -count=$(BENCH_COUNT) -benchtime=$(BENCH_TIME) -run='^$$' -timeout=30m -tags integration ./internal/integration/

bench-compare: ## Compare two benchmark runs (OLD=file NEW=file, defaults to two most recent)
	@OLD="$(OLD)"; NEW="$(NEW)"; \
	if [ -z "$$OLD" ] || [ -z "$$NEW" ]; then \
		files=$$(ls -1t benchmarks/*.txt 2>/dev/null | head -2); \
		if [ "$$(echo "$$files" | wc -l)" -lt 2 ]; then \
			echo "bench-compare: need at least 2 files in benchmarks/"; exit 1; \
		fi; \
		NEW=$$(echo "$$files" | sed -n '1p'); \
		OLD=$$(echo "$$files" | sed -n '2p'); \
		echo "Comparing OLD=$$OLD NEW=$$NEW"; \
	fi; \
	benchstat "$$OLD" "$$NEW"

fuzz: ## Run fuzz tests (override: FUZZ_TIME=5m make fuzz)
	go test -fuzz=FuzzParseSigV4Fields -fuzztime=$(FUZZ_TIME) ./internal/transport/auth/
	go test -fuzz=FuzzBuildCanonicalRequest -fuzztime=$(FUZZ_TIME) ./internal/transport/auth/
	go test -fuzz=FuzzBuildPresignedCanonicalRequest -fuzztime=$(FUZZ_TIME) ./internal/transport/auth/
	go test -fuzz=FuzzParsePath -fuzztime=$(FUZZ_TIME) ./internal/transport/s3api/
	go test -fuzz=FuzzDeleteObjectsXML -fuzztime=$(FUZZ_TIME) ./internal/transport/s3api/
	go test -fuzz=FuzzCompleteMultipartXML -fuzztime=$(FUZZ_TIME) ./internal/transport/s3api/
	go test -fuzz=FuzzIsValidRequestID -fuzztime=$(FUZZ_TIME) ./internal/transport/s3api/
	go test -fuzz=FuzzExtractClientIP -fuzztime=$(FUZZ_TIME) ./internal/transport/httputil/
	go test -fuzz=FuzzValidMetadataToken -fuzztime=$(FUZZ_TIME) ./internal/transport/s3api/
	go test -fuzz=FuzzLoginThrottle_RemoteAddr -fuzztime=$(FUZZ_TIME) ./internal/transport/httputil/
	go test -fuzz=FuzzPatternMatches -fuzztime=$(FUZZ_TIME) ./internal/transport/cors/
	go test -fuzz=FuzzParseHeaderList -fuzztime=$(FUZZ_TIME) ./internal/transport/cors/
	go test -fuzz=FuzzParse -fuzztime=$(FUZZ_TIME) ./internal/util/byterange/
	go test -fuzz=FuzzQueryCount -fuzztime=$(FUZZ_TIME) ./internal/transport/httputil/
	go test -fuzz=FuzzParseHeader -fuzztime=$(FUZZ_TIME) ./internal/encryption/
	go test -fuzz=FuzzCiphertextRange -fuzztime=$(FUZZ_TIME) ./internal/encryption/
	go test -fuzz=FuzzUnpackKeyData -fuzztime=$(FUZZ_TIME) ./internal/encryption/

fuzz-import: ## Import crashing inputs from the latest nightly fuzz CI run
	@echo "Downloading fuzz corpus artifacts from latest fuzz workflow run..."
	@run_id=$$(gh run list -w fuzz.yml --status failure --limit 1 --json databaseId --jq '.[0].databaseId'); \
	if [ -z "$$run_id" ]; then echo "No failed fuzz runs found."; exit 0; fi; \
	echo "Run ID: $$run_id"; \
	tmpdir=$$(mktemp -d); \
	gh run download "$$run_id" -D "$$tmpdir" -p 'fuzz-corpus-*' 2>/dev/null || true; \
	count=0; \
	for f in $$(find "$$tmpdir" -path '*/testdata/fuzz/*/*' -type f 2>/dev/null); do \
		rel=$${f#$$tmpdir/}; \
		dest=$$rel; \
		mkdir -p $$(dirname "$$dest"); \
		if [ ! -f "$$dest" ]; then \
			cp "$$f" "$$dest"; \
			echo "  Added $$dest"; \
			count=$$((count + 1)); \
		fi; \
	done; \
	rm -rf "$$tmpdir"; \
	echo "Imported $$count new corpus file(s)."

##@ Development

run: ## Run locally (starts MinIO backends via Docker, uses SQLite by default)
	docker compose -f $(COMPOSE_FILE) up -d --wait minio-1 minio-2 minio-3
	docker compose -f $(COMPOSE_FILE) run --rm minio-setup
	@bash scripts/run-banner.sh config.yaml &
	go run ./cmd/s3-orchestrator -config config.yaml

docs: ## Serve godoc locally at http://localhost:8080
	go run golang.org/x/pkgsite/cmd/pkgsite@latest -http=localhost:8080

migration: ## Create a new database migration file
	@read -p "Migration name: " name; \
	last=$$(ls internal/store/migrations/*.sql 2>/dev/null | sed 's/.*\///' | sort -n | tail -1 | grep -oE '^[0-9]+'); \
	next=$$(printf '%05d' $$(( $${last:-0} + 1 ))); \
	file="internal/store/migrations/$${next}_$${name}.sql"; \
	printf -- '-- +goose Up\n\n-- +goose Down\n' > "$$file"; \
	echo "Created $$file"

##@ Testing

# -------------------------------------------------------------------------
# INTEGRATION TESTS
# -------------------------------------------------------------------------

COMPOSE_FILE := docker-compose.test.yml

integration-test: ## Run integration tests (testcontainers - no docker-compose needed)
	go test -race -v -tags integration -count=1 ./internal/integration/ ./internal/store/postgres/

# The image is built here rather than by the tests because the Dockerfile uses
# BuildKit's platform arguments, which the Docker client library testcontainers
# builds through does not provide. Set S3O_TEST_IMAGE to run one already built.
ACCEPTANCE_IMAGE := $(IMAGE):acceptance

provider-test: ## Run Terraform provider acceptance tests (testcontainers)
	docker build -t $(ACCEPTANCE_IMAGE) .
	cd terraform/terraform-provider-s3-orchestrator && TF_ACC=1 S3O_TEST_IMAGE=$(ACCEPTANCE_IMAGE) go test -v -count=1 -timeout 20m ./internal/provider/

dev-deps: ## Start dev environment services (MinIO + PostgreSQL + Redis + observability)
	docker compose -f $(COMPOSE_FILE) up -d --wait

dev-clean: ## Stop and remove dev environment containers
	docker compose -f $(COMPOSE_FILE) down -v

##@ Tools

# -------------------------------------------------------------------------
# TOOL INSTALLATION
# -------------------------------------------------------------------------

tools: ## Install build and packaging dependencies
	go install github.com/princjef/gomarkdoc/cmd/gomarkdoc@latest
	go install golang.org/x/perf/cmd/benchstat@latest
	sudo apt-get update && sudo apt-get install -y lintian
	curl -sfL https://raw.githubusercontent.com/aquasecurity/trivy/main/contrib/install.sh | sudo sh -s -- -b /usr/local/bin
	curl -sSfL https://raw.githubusercontent.com/anchore/syft/main/install.sh | sudo sh -s -- -b /usr/local/bin

##@ Packaging and Release

# -------------------------------------------------------------------------
# DEBIAN PACKAGING
# -------------------------------------------------------------------------

prep-changelog: ## Compress changelog for Debian packaging
	@gzip -9 -n -c packaging/changelog > packaging/changelog.gz

# SBOMs describe the release archives, which a snapshot does not publish, and
# generating them needs syft on the builder. Skipped here; the tagged release
# still produces them.
deb: prep-changelog ## Build .deb packages via GoReleaser snapshot
	DEB_VERSION=$(DEB_VERSION) goreleaser release --snapshot --clean --skip=publish,sign,sbom

# Versions from the tag rather than the snapshot template, for publishing a
# release. --skip=publish is explicit here because, unlike snapshot mode,
# a real release would otherwise try to create a GitHub release of its own.
deb-release: prep-changelog ## Build .deb packages for the checked-out tag
	goreleaser release --clean --skip=publish,sign

deb-lint: deb ## Run lintian on the .deb packages
	@for f in dist/*.deb; do echo "--- $$f ---"; lintian --tag-display-limit 0 "$$f"; done

# -------------------------------------------------------------------------
# APTLY PUBLISHING
# -------------------------------------------------------------------------

APTLY_URL             ?= $(or $(APTLY_ENDPOINT),https://apt.munchbox.cc)
APTLY_REPO            ?= $(or $(APTLY_REPOSITORY),munchbox)
APTLY_USER            ?= admin
APTLY_PUBLISH_PREFIX  ?= $(or $(APTLY_PREFIX),s3:munchbox:)
APTLY_DISTRIBUTION    ?= stable
APTLY_ARCHITECTURES   ?= amd64,arm64
DEB_DIR               ?= dist
SNAPSHOT_NAME         ?= $(IMAGE)-$(shell date +%Y%m%d-%H%M%S)

publish-deb: ## Publish .deb packages to Aptly repository
	@if [ -z "$(APTLY_PASS)" ]; then echo "Error: APTLY_PASS not set"; exit 1; fi
	@echo "Publishing packages to $(APTLY_URL)..."
	@for deb in $(DEB_DIR)/*.deb; do \
		echo "Uploading $$(basename $$deb)..."; \
		curl -fsS -u "$(APTLY_USER):$(APTLY_PASS)" \
			-X POST -F "file=@$$deb" \
			"$(APTLY_URL)/api/files/$(IMAGE)" || exit 1; \
	done
	@echo "Adding packages to repo $(APTLY_REPO)..."
	@curl -fsS -u "$(APTLY_USER):$(APTLY_PASS)" \
		-X POST "$(APTLY_URL)/api/repos/$(APTLY_REPO)/file/$(IMAGE)?forceReplace=1" || exit 1
	@echo "Creating snapshot $(SNAPSHOT_NAME)..."
	@curl -fsS -u "$(APTLY_USER):$(APTLY_PASS)" \
		-X POST -H 'Content-Type: application/json' \
		-d '{"Name":"$(SNAPSHOT_NAME)"}' \
		"$(APTLY_URL)/api/repos/$(APTLY_REPO)/snapshots" || exit 1
	@echo "Updating published repo at $(APTLY_PUBLISH_PREFIX) ($(APTLY_DISTRIBUTION))..."
	@body=$$(mktemp); \
	status=$$(curl -sS -u "$(APTLY_USER):$(APTLY_PASS)" \
		-o "$$body" -w '%{http_code}' \
		-X PUT -H 'Content-Type: application/json' \
		-d '{"Snapshots":[{"Component":"main","Name":"$(SNAPSHOT_NAME)"}],"ForceOverwrite":true}' \
		'$(APTLY_URL)/api/publish/$(APTLY_PUBLISH_PREFIX)/$(APTLY_DISTRIBUTION)'); \
	if [ "$$status" = "200" ]; then \
		echo "Updated existing publication."; \
		rm -f "$$body"; \
	elif [ "$$status" = "404" ]; then \
		echo "No publication at $(APTLY_PUBLISH_PREFIX)/$(APTLY_DISTRIBUTION); bootstrapping..."; \
		rm -f "$$body"; \
		archs=$$(echo '$(APTLY_ARCHITECTURES)' | sed 's/,/","/g'); \
		curl -fsS -u "$(APTLY_USER):$(APTLY_PASS)" \
			-X POST -H 'Content-Type: application/json' \
			-d "{\"SourceKind\":\"snapshot\",\"Sources\":[{\"Component\":\"main\",\"Name\":\"$(SNAPSHOT_NAME)\"}],\"Architectures\":[\"$$archs\"],\"Distribution\":\"$(APTLY_DISTRIBUTION)\"}" \
			'$(APTLY_URL)/api/publish/$(APTLY_PUBLISH_PREFIX)' || exit 1; \
		echo "Bootstrapped publication."; \
	else \
		echo "Publish update failed: HTTP $$status"; \
		echo "Server response:"; cat "$$body"; echo; \
		rm -f "$$body"; \
		exit 1; \
	fi
	@echo "Cleaning up uploaded files..."
	@curl -fsS -u "$(APTLY_USER):$(APTLY_PASS)" \
		-X DELETE "$(APTLY_URL)/api/files/$(IMAGE)" || true
	@echo "Published successfully!"

# -------------------------------------------------------------------------
# CHANGELOG
# -------------------------------------------------------------------------

changelog: ## Generate CHANGELOG.md from git history
	git cliff -o CHANGELOG.md

# -------------------------------------------------------------------------
# RELEASE
# -------------------------------------------------------------------------

release: ## Tag and push to trigger a GitHub Release (reads .version)
	git tag $(VERSION)
	git push origin $(VERSION)

release-local: prep-changelog ## Dry-run GoReleaser locally (no publish)
	DEB_VERSION=$(DEB_VERSION) goreleaser release --snapshot --clean --skip=sign

##@ Load Testing

# -------------------------------------------------------------------------
# LOAD TESTING
# -------------------------------------------------------------------------

LOADTEST_RATE        ?= 100
LOADTEST_DURATION    ?= 30s
LOADTEST_SIZE        ?= 1024
LOADTEST_SIZES       ?=
LOADTEST_SEED        ?= 100
LOADTEST_WORKERS     ?= 10
LOADTEST_ENDPOINT    ?= http://localhost:9000
LOADTEST_BUCKET      ?= photos
LOADTEST_OUTPUT_JSON ?=

# Sweep mode flag: -sizes wins when LOADTEST_SIZES is non-empty so a single
# `LOADTEST_SIZES=...` invocation switches into the per-size matrix run.
LOADTEST_SIZE_FLAG    = $(if $(LOADTEST_SIZES),-sizes $(LOADTEST_SIZES),-size $(LOADTEST_SIZE))
LOADTEST_OUTPUT_FLAG  = $(if $(LOADTEST_OUTPUT_JSON),-output-json $(LOADTEST_OUTPUT_JSON),)

loadtest-build: ## Build the vegeta load test binary
	cd loadtest && go build -buildvcs=false -o s3-loadtest .

loadtest-put: loadtest-build ## Run PUT-only load test (use LOADTEST_RATE, LOADTEST_DURATION, LOADTEST_SIZE or LOADTEST_SIZES)
	./loadtest/s3-loadtest \
		-endpoint $(LOADTEST_ENDPOINT) -bucket $(LOADTEST_BUCKET) \
		-op put -rate $(LOADTEST_RATE) -duration $(LOADTEST_DURATION) \
		$(LOADTEST_SIZE_FLAG) -workers $(LOADTEST_WORKERS) $(LOADTEST_OUTPUT_FLAG)

loadtest-get: loadtest-build ## Run GET-only load test (use LOADTEST_SEED for pre-seeded object count)
	./loadtest/s3-loadtest \
		-endpoint $(LOADTEST_ENDPOINT) -bucket $(LOADTEST_BUCKET) \
		-op get -rate $(LOADTEST_RATE) -duration $(LOADTEST_DURATION) \
		$(LOADTEST_SIZE_FLAG) -seed $(LOADTEST_SEED) -workers $(LOADTEST_WORKERS) $(LOADTEST_OUTPUT_FLAG)

loadtest-mixed: loadtest-build ## Run mixed PUT/GET load test
	./loadtest/s3-loadtest \
		-endpoint $(LOADTEST_ENDPOINT) -bucket $(LOADTEST_BUCKET) \
		-op mixed -rate $(LOADTEST_RATE) -duration $(LOADTEST_DURATION) \
		$(LOADTEST_SIZE_FLAG) -seed $(LOADTEST_SEED) -workers $(LOADTEST_WORKERS) $(LOADTEST_OUTPUT_FLAG)

LOADTEST_LIST_PREFIX   ?= loadtest/
LOADTEST_LIST_MAX_KEYS ?= 1000

loadtest-listobjects: loadtest-build ## Run ListObjectsV2 load test against a pre-seeded prefix (use LOADTEST_SEED for object count)
	./loadtest/s3-loadtest \
		-endpoint $(LOADTEST_ENDPOINT) -bucket $(LOADTEST_BUCKET) \
		-op listobjects -rate $(LOADTEST_RATE) -duration $(LOADTEST_DURATION) \
		$(LOADTEST_SIZE_FLAG) -seed $(LOADTEST_SEED) -workers $(LOADTEST_WORKERS) \
		-list-prefix $(LOADTEST_LIST_PREFIX) -list-max-keys $(LOADTEST_LIST_MAX_KEYS) \
		$(LOADTEST_OUTPUT_FLAG)

loadtest-tagging: loadtest-build ## Run PutObjectTagging/GetObjectTagging/DeleteObjectTagging load test against a pre-seeded set (use LOADTEST_SEED)
	./loadtest/s3-loadtest \
		-endpoint $(LOADTEST_ENDPOINT) -bucket $(LOADTEST_BUCKET) \
		-op tagging -rate $(LOADTEST_RATE) -duration $(LOADTEST_DURATION) \
		$(LOADTEST_SIZE_FLAG) -seed $(LOADTEST_SEED) -workers $(LOADTEST_WORKERS) $(LOADTEST_OUTPUT_FLAG)

loadtest-put-tagged: loadtest-build ## Run PUT with x-amz-tagging; diff against loadtest-put at the same rate and size for the inline-tagging cost
	./loadtest/s3-loadtest \
		-endpoint $(LOADTEST_ENDPOINT) -bucket $(LOADTEST_BUCKET) \
		-op puttagged -rate $(LOADTEST_RATE) -duration $(LOADTEST_DURATION) \
		$(LOADTEST_SIZE_FLAG) -workers $(LOADTEST_WORKERS) $(LOADTEST_OUTPUT_FLAG)

loadtest-cache: loadtest-build ## Run cache stress test (seeds more data than cache capacity to exercise eviction)
	./loadtest/s3-loadtest \
		-endpoint $(LOADTEST_ENDPOINT) -bucket $(LOADTEST_BUCKET) \
		-op mixed -rate $(LOADTEST_RATE) -duration $(LOADTEST_DURATION) \
		-size 262144 -seed 2000 -workers $(LOADTEST_WORKERS)

loadtest-burst: ## Run k6 burst/admission-control test (requires k6)
	@command -v k6 >/dev/null 2>&1 || { echo "Error: k6 is not installed. Install it from https://grafana.com/docs/k6/latest/set-up/install-k6/"; exit 1; }
	k6 run loadtest/k6/burst.js \
		--env S3_ENDPOINT=$(LOADTEST_ENDPOINT) --env S3_BUCKET=$(LOADTEST_BUCKET)

loadtest-burst-read: ## Run k6 read burst test (requires k6, use PEAK_VUS, SEED_COUNT, HOLD_DURATION)
	@command -v k6 >/dev/null 2>&1 || { echo "Error: k6 is not installed. Install it from https://grafana.com/docs/k6/latest/set-up/install-k6/"; exit 1; }
	k6 run loadtest/k6/burst-read.js \
		--env S3_ENDPOINT=$(LOADTEST_ENDPOINT) --env S3_BUCKET=$(LOADTEST_BUCKET)

PERF_PROFILE ?= smoke

# The cold-read scenario signs its cache-flush call with the admin keypair the
# demo wrote alongside the perf credential. Targeting another deployment means
# exporting S3O_ACCESS_KEY_ID and S3O_SECRET_ACCESS_KEY; without them that one
# scenario is skipped and the rest of the suite still runs.
perf: loadtest-build ## Run the full perf-envelope suite (PERF_PROFILE=smoke|baseline|saturation)
	@./loadtest/run-suite.sh $(PERF_PROFILE)

LOADTEST_MPU_CONCURRENCY ?= 10
LOADTEST_MPU_PART_COUNT  ?= 5
LOADTEST_MPU_PART_SIZE   ?= 5242880

loadtest-multipart: ## Run k6 concurrent multipart upload test (requires k6, use LOADTEST_MPU_*)
	@command -v k6 >/dev/null 2>&1 || { echo "Error: k6 is not installed. Install it from https://grafana.com/docs/k6/latest/set-up/install-k6/"; exit 1; }
	k6 run loadtest/k6/multipart.js \
		--env S3_ENDPOINT=$(LOADTEST_ENDPOINT) --env S3_BUCKET=$(LOADTEST_BUCKET) \
		--env CONCURRENCY=$(LOADTEST_MPU_CONCURRENCY) \
		--env PART_COUNT=$(LOADTEST_MPU_PART_COUNT) \
		--env PART_SIZE=$(LOADTEST_MPU_PART_SIZE)

loadtest-k6: ## Run k6 mixed CRUD workflow test (requires k6)
	@command -v k6 >/dev/null 2>&1 || { echo "Error: k6 is not installed. Install it from https://grafana.com/docs/k6/latest/set-up/install-k6/"; exit 1; }
	k6 run loadtest/k6/mixed.js \
		--env S3_ENDPOINT=$(LOADTEST_ENDPOINT) --env S3_BUCKET=$(LOADTEST_BUCKET)

##@ Deployment Demos

# -------------------------------------------------------------------------
# DEPLOYMENT DEMOS
# -------------------------------------------------------------------------

kubernetes-demo: ## Run the s3-orchestrator in k3d with the Helm chart (requires docker, k3d, kubectl, helm)
	./deploy/kubernetes/local/demo.sh

nomad-demo: ## Run the s3-orchestrator in Nomad dev mode with the pack (requires docker, nomad, nomad-pack)
	./deploy/nomad/local/demo.sh

##@ Deployment Packaging

# -------------------------------------------------------------------------
# DEPLOYMENT PACKAGING
# -------------------------------------------------------------------------

HELM_CHART       := deploy/helm/s3-orchestrator
NOMAD_PACK       := deploy/nomad/packs/s3_orchestrator
NOMAD_JOB        := deploy/nomad/s3-orchestrator.nomad.hcl
NOMAD_JOB_VARS   := deploy/nomad/s3-orchestrator.vars.hcl
NOMAD_JOB_README := deploy/nomad/README.md
PACK_REPO        ?= afreidah/nomad-pack-s3-orchestrator
JOB_REPO         ?= afreidah/nomad-job-s3-orchestrator
CHART_VERSION    := $(patsubst v%,%,$(VERSION))
KUBECONFORM      := go run github.com/yannh/kubeconform/cmd/kubeconform@v0.8.0
KUBECONFORM_CRDS := https://raw.githubusercontent.com/datreeio/CRDs-catalog/main/{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json

# An address nothing listens on, so validating a job never reaches a cluster
# the shell happens to be configured for.
NOMAD_LOCAL := NOMAD_ADDR=http://127.0.0.1:1

helm-check: ## Lint the Helm chart and schema-check what each ci/ values file renders
	helm lint --strict $(HELM_CHART) -f $(HELM_CHART)/ci/default-values.yaml
	@for f in $(HELM_CHART)/ci/*.yaml; do \
		echo "--- $$f ---"; \
		helm template s3-orchestrator $(HELM_CHART) -f $$f \
			| $(KUBECONFORM) -strict -summary -schema-location default -schema-location '$(KUBECONFORM_CRDS)' || exit 1; \
	done

pack-check: ## Format-check the Nomad pack and job, and validate the jobs they produce
	nomad-pack fmt -check -recursive $(NOMAD_PACK)
	nomad fmt -check $(NOMAD_JOB) $(NOMAD_JOB_VARS)
	@out=$$(mktemp -d); trap 'rm -rf "$$out"' EXIT; \
	for case in "" "-f deploy/nomad/local/s3-orchestrator.vars.hcl --var count=3" "--var tls_mode=tls"; do \
		echo "--- pack $${case:-defaults} ---"; \
		nomad-pack render $(NOMAD_PACK) -o "$$out" -y $$case \
			--var version=$(VERSION) --var config_file=deploy/local/config.yaml >/dev/null || exit 1; \
		$(NOMAD_LOCAL) nomad job validate "$$out/s3_orchestrator/s3_orchestrator.nomad" || exit 1; \
	done; \
	for case in "-var-file=$(NOMAD_JOB_VARS)" "-var=worker_count=1 -var=tls_mode=mtls"; do \
		echo "--- job with $$case ---"; \
		$(NOMAD_LOCAL) nomad job validate $$case -var=version=$(VERSION) \
			-var=config_file=deploy/local/config.yaml $(NOMAD_JOB) || exit 1; \
	done

chart-package: ## Package the Helm chart at the release version into dist/
	helm package $(HELM_CHART) --version $(CHART_VERSION) --app-version $(VERSION) -d dist

pack-package: ## Stamp the Nomad pack with the release and archive it into dist/
	@rm -rf dist/pack && mkdir -p dist/pack && cp -r $(NOMAD_PACK) dist/pack/
	sed -i 's/^  version     = "0.0.0-dev"$$/  version     = "$(CHART_VERSION)"/' dist/pack/s3_orchestrator/metadata.hcl
	awk '/^variable "version"/ { inblock = 1 } inblock && /^  default / { sub(/""/, "\"$(VERSION)\""); inblock = 0 } { print }' \
		$(NOMAD_PACK)/variables.hcl > dist/pack/s3_orchestrator/variables.hcl
	grep -q '"$(CHART_VERSION)"' dist/pack/s3_orchestrator/metadata.hcl
	grep -q '"$(VERSION)"' dist/pack/s3_orchestrator/variables.hcl
	tar -czf dist/s3_orchestrator-pack-$(VERSION).tar.gz -C dist/pack s3_orchestrator

# Registries such as Ramble read a pack from the root of a repository's main
# branch, so each release replaces that repository's contents and tags it.
pack-publish: pack-package ## Push the stamped Nomad pack to its own repository and tag it
	@rm -rf dist/pack-repo
	git clone --quiet git@github.com:$(PACK_REPO).git dist/pack-repo
	git -C dist/pack-repo symbolic-ref HEAD refs/heads/main
	find dist/pack-repo -mindepth 1 -maxdepth 1 ! -name .git -exec rm -rf {} +
	cp -r dist/pack/s3_orchestrator/. LICENSE dist/pack-repo/
	git -C dist/pack-repo add -A
	git -C dist/pack-repo commit --quiet -m "s3_orchestrator pack $(VERSION)"
	git -C dist/pack-repo tag $(VERSION)
	git -C dist/pack-repo push --quiet origin main $(VERSION)

job-package: ## Stamp the Nomad job with the release and copy it into dist/
	@rm -rf dist/job && mkdir -p dist/job
	awk '/^variable "version"/ { inblock = 1 } inblock && /^  default / { sub(/""/, "\"$(VERSION)\""); inblock = 0 } { print }' \
		$(NOMAD_JOB) > dist/job/s3-orchestrator.nomad.hcl
	cp $(NOMAD_JOB_VARS) $(NOMAD_JOB_README) dist/job/
	grep -q '^  default     = "$(VERSION)"$$' dist/job/s3-orchestrator.nomad.hcl

# Ramble reads a job file from a repository of its own, so each release
# replaces that repository's contents and tags it, as it does for the pack.
job-publish: job-package ## Push the stamped Nomad job to its own repository and tag it
	@rm -rf dist/job-repo
	git clone --quiet git@github.com:$(JOB_REPO).git dist/job-repo
	git -C dist/job-repo symbolic-ref HEAD refs/heads/main
	find dist/job-repo -mindepth 1 -maxdepth 1 ! -name .git -exec rm -rf {} +
	cp -r dist/job/. LICENSE dist/job-repo/
	git -C dist/job-repo add -A
	git -C dist/job-repo commit --quiet -m "s3-orchestrator job $(VERSION)"
	git -C dist/job-repo tag $(VERSION)
	git -C dist/job-repo push --quiet origin main $(VERSION)

##@ Website

# -------------------------------------------------------------------------
# WEBSITE
# -------------------------------------------------------------------------

WEB_IMAGE  := $(REGISTRY)/s3-orchestrator-web
WEB_TAG    ?= $(VERSION)

# GODOC_EXCLUDES filters auto-discovered internal packages out of the godoc
# build. Anchored regex: each alternative matches a complete sub-path under
# internal/. Adjust here when adding a new test-only or generated package.
GODOC_EXCLUDES := ^(integration|testutil|testutil/.*|backend/backendtest|store/postgres/sqlc|store/postgres/migrations|.*/testdata|.*/testdata/.*)$$

web-tools: ## Install Hugo and gomarkdoc for local website development
	go install github.com/gohugoio/hugo@latest
	go install github.com/princjef/gomarkdoc/cmd/gomarkdoc@latest

# web-godoc auto-discovers every internal/ Go package and generates a
# matching Hugo godoc page, avoiding the maintenance hazard of a hand-kept
# package list. The page filename is the package's basename; nested
# packages produce non-colliding bases (e.g. transport/admin -> admin.md,
# cli/adminctl -> adminctl.md).
#
# Each page carries the package synopsis as its description. gomarkdoc output
# yields no summary the theme can fall back on, so without it every generated
# page ships an empty meta description and search engines see one duplicate.
web-godoc: ## Generate Go API reference markdown for the website
	@mkdir -p web/content/godoc
	@go list -f '{{.ImportPath}}' ./internal/... \
		| sed 's|^github.com/afreidah/s3-orchestrator/internal/||' \
		| grep -vE '$(GODOC_EXCLUDES)' \
		| sort \
		| while read pkg; do \
			name=$$(basename $$pkg); \
			doc=$$(go list -f '{{.Doc}}' ./internal/$$pkg | sed 's/"/\\"/g'); \
			echo "  godoc: internal/$$pkg -> $$name.md"; \
			printf -- '---\ntitle: "%s"\ndescription: "%s"\n---\n\n' "$$name" "$$doc" > web/content/godoc/$$name.md; \
			gomarkdoc ./internal/$$pkg >> web/content/godoc/$$name.md; \
			sed -i '/^# '"$$name"'$$/d' web/content/godoc/$$name.md; \
		done

web-serve: web-godoc ## Serve the project website locally
	cd web && hugo serve

web-build: web-godoc ## Build the project website
	cd web && hugo --minify

web-docker: ## Build website Docker image for local architecture
	docker build --pull -f web/Dockerfile -t $(WEB_IMAGE):$(WEB_TAG) .

web-push: builder ## Build and push multi-arch website image to registry
	docker buildx build \
	  --pull \
	  --platform $(PLATFORMS) \
	  -f web/Dockerfile \
	  -t $(WEB_IMAGE):$(WEB_TAG) \
	  --output type=image,push=true \
	  .

##@ Edge Proxy

# -------------------------------------------------------------------------
# EDGE PROXY WORKER
# -------------------------------------------------------------------------

# The Cloudflare worker is the one TypeScript component in a Go repository. It
# carries its own npm toolchain under deploy/cloudflare-worker rather than
# adding a Node dependency to any Go target, so a contributor who never touches
# the worker never installs it.
WORKER_DIR := deploy/cloudflare-worker

worker-install: ## Install the edge proxy worker's npm dependencies
	cd $(WORKER_DIR) && npm ci --ignore-scripts

worker-typecheck: ## Typecheck the edge proxy worker
	cd $(WORKER_DIR) && npm run typecheck

worker-test: ## Run the edge proxy worker test suite
	cd $(WORKER_DIR) && npm test

worker-coverage: ## Run the edge proxy worker suite with coverage thresholds enforced
	cd $(WORKER_DIR) && npm run coverage

worker-check: worker-typecheck worker-coverage ## Run every edge proxy worker check

worker-deploy: ## Publish the edge proxy worker (requires wrangler login and secrets)
	cd $(WORKER_DIR) && npx wrangler deploy

# Cloudflare runs JavaScript, so the worker's TypeScript has to be bundled into
# a single module before anything can upload it. `wrangler deploy` does that
# implicitly; Terraform cannot, because cloudflare_workers_script takes finished
# script text. These targets produce that artifact and put it where Terraform
# can read it back.
# The key is scoped to this project, because the bucket it lands in is not: a
# prefix like "cloudflare-worker" alone would collide with anything else that
# ever publishes a worker there.
WORKER_BUNDLE := $(WORKER_DIR)/dist/worker.js
WORKER_KEY    := s3-orchestrator/cloudflare-worker/$(VERSION)/worker.js
S3O_ENDPOINT  ?= http://s3-orchestrator.service.consul:9000
S3O_BUCKET    ?= artifacts

worker-build: worker-install ## Bundle the edge proxy worker into a single ESM script
	cd $(WORKER_DIR) && npm run build

# The key carries the version and is never "latest", so munchbox pins what it
# reads and a rebuild cannot change deployed infrastructure on an unrelated
# apply. Content type is load-bearing: Terraform's S3 object data source only
# exposes a body it considers textual.
worker-publish: worker-build ## Upload the bundled worker to the artifact bucket
	aws --endpoint-url $(S3O_ENDPOINT) s3 cp $(WORKER_BUNDLE) \
		s3://$(S3O_BUCKET)/$(WORKER_KEY) --content-type text/plain
	@echo "published s3://$(S3O_BUCKET)/$(WORKER_KEY)"

# The dashboard is the same shape of artifact as the worker: built here, read
# back by whatever deploys it, and pinned by version so a republish cannot
# change a running deployment on an unrelated apply. text/plain for the same
# reason the worker uses it.
GRAFANA_DASHBOARD := grafana/s3-orchestrator.json
GRAFANA_KEY       := s3-orchestrator/grafana/$(VERSION)/s3-orchestrator.json

grafana-publish: ## Upload the grafana dashboard to the artifact bucket
	aws --endpoint-url $(S3O_ENDPOINT) s3 cp $(GRAFANA_DASHBOARD) \
		s3://$(S3O_BUCKET)/$(GRAFANA_KEY) --content-type text/plain
	@echo "published s3://$(S3O_BUCKET)/$(GRAFANA_KEY)"

artifacts-publish: worker-publish grafana-publish ## Publish every artifact a deployment reads back

##@ Cleanup

# -------------------------------------------------------------------------
# CLEANUP
# -------------------------------------------------------------------------

clean: ## Remove build artifacts, demo environments, containers, and volumes
	# --- Stop the Nomad demo: its jobs, the dev agent, and its volumes (the
	#     script pins NOMAD_*/CONSUL_* to localhost, so it never hits a real cluster) ---
	./deploy/nomad/local/demo.sh down
	# --- Delete k3d cluster ---
	k3d cluster delete s3-orchestrator-demo 2>/dev/null || true
	# --- Tear down compose services and volumes ---
	docker compose -f $(COMPOSE_FILE) down -v --remove-orphans 2>/dev/null || true
	# --- Remove orphaned volumes from previous runs ---
	docker volume prune -f 2>/dev/null || true
	# --- SQLite dev database ---
	rm -f dev-data.db dev-data.db-shm dev-data.db-wal
	# --- Build artifacts ---
	go clean
	rm -f s3-orchestrator loadtest/s3-loadtest
	rm -f coverage.out integration-coverage.out
	rm -rf dist/ *.deb packaging/changelog.gz
	docker rmi $(FULL_TAG) 2>/dev/null || true
	docker rmi s3-orchestrator:local 2>/dev/null || true

.PHONY: openapi openapi-breaking help builder build install uninstall docker push generate test vet lint cloc govulncheck coverage integration-coverage sonar-scan sonar-pr bench bench-compare run docs migration integration-test provider-test provider-docs provider-publish dev-deps dev-clean tools prep-changelog deb deb-release deb-lint publish-deb changelog release release-local loadtest-build loadtest-put loadtest-get loadtest-mixed loadtest-listobjects loadtest-multipart loadtest-burst loadtest-burst-read loadtest-k6 perf kubernetes-demo nomad-demo web-tools web-godoc web-serve web-build web-docker web-push worker-install worker-typecheck worker-test worker-coverage worker-check worker-deploy worker-build worker-publish grafana-publish artifacts-publish clean
.DEFAULT_GOAL := help
