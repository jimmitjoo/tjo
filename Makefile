.PHONY: test test-simple cover coverage build_cli build clean changelog release release-push release-check release-test vuln lint lint-workflows docs comparison-check bench api-inventory

# Get version from git tag (exact match), fallback to "dev"
VERSION := $(shell git describe --tags --exact-match 2>/dev/null || echo "dev")
LDFLAGS := -ldflags "-X github.com/jimmitjoo/tjo/core.Version=$(VERSION) -X github.com/jimmitjoo/tjo.version=$(VERSION)"

## test: runs all tests with colors
test:
	@go run scripts/test-runner.go

## test-simple: runs all tests without colors
test-simple:
	@go test -v ./...

## vuln: reports known vulnerabilities with a call path from our own code
#
# Mirrors the `vuln` job in .github/workflows/ci.yml; keep them in step.
## The toolchain the modules pin, so the scan measures the Go this project
## builds with. `go run pkg@version` runs outside the current module, so go.mod's
## toolchain line does not apply to it -- which is how this target spent a
## release reporting seven standard-library vulnerabilities that the pinned
## toolchain had already fixed.
GOTOOLCHAIN_PINNED := $(shell awk '/^toolchain /{print $$2}' go.mod)

vuln:
	@GOTOOLCHAIN=$(GOTOOLCHAIN_PINNED) go run golang.org/x/vuln/cmd/govulncheck@v1.6.0 ./...

## lint: gofmt and staticcheck, as ci.yml's lint job runs them
#
# The staticcheck version is the one ci.yml runs; scripts/release checks that
# the two agree (#333). With the pinned toolchain for the reason on vuln.
lint:
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "$$out"; echo "gofmt -w the files above"; exit 1; fi
	@GOTOOLCHAIN=$(GOTOOLCHAIN_PINNED) go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...

## lint-workflows: checks the GitHub Actions workflows
#
# In Docker, because that is the only way to match what CI does. actionlint runs
# shellcheck over every `run:` block when shellcheck is present -- and it simply
# skips those checks when it is not. Running `go run .../actionlint` on a machine
# without shellcheck therefore reports success on scripts CI will reject, which
# is exactly what happened once: two real quoting findings were invisible
# locally and red on main.
#
# The version is the one ci.yml's actionlint job runs; scripts/release checks
# that the two agree (#331).
lint-workflows:
	@docker run --rm -v "$(PWD):/repo:ro" -w /repo rhysd/actionlint:1.7.12 -color \
		.github/workflows/ci.yml .github/workflows/release.yml .github/workflows/benchmarks.yml .github/workflows/docs.yml

## bench: runs the core benchmark suite and checks benchmarks/budget.json
bench:
	@GOTOOLCHAIN=$(GOTOOLCHAIN_PINNED) go test -run='^$$' -bench='^BenchmarkTjo' -benchmem -benchtime=200ms -count=5 \
		. ./render ./validate ./database ./jobs | go run ./scripts/benchcheck -budget benchmarks/budget.json

## docs: builds and verifies the static documentation site into dist/docs
docs:
	@go run ./scripts/docsite -in docs -out dist/docs -verify

## api-inventory: inventories all public packages and pre-v1.0 API review findings (#178)
api-inventory:
	@go run ./scripts/apireview

## cover: open coverage in browser
cover:
	@go test -coverprofile=coverage.out ./... && go tool cover -html=coverage.out

## coverage: displays test coverage
coverage:
	@go test -cover ./...

## build_cli: builds the command line tool tjo and copies it to myapp
build_cli:
	@go build $(LDFLAGS) -o ../myapp/tjo ./cmd/tjo

## build: builds the command line tool to dist directory
build:
	@go build $(LDFLAGS) -o ./dist/tjo ./cmd/tjo
	@echo "Built tjo version $(VERSION)"

## changelog: folds changes/<heading>/*.md into CHANGELOG.md's [Unreleased]
##
## Run it in the release PR, before the [Unreleased] heading gets its version.
## Each PR writes its entry to a file of its own instead of to CHANGELOG.md,
## because every PR adding to the end of the same heading put the next one in
## conflict. See changes/README.md and #406.
changelog:
	@go run ./scripts/changelog

## release: creates a new release (usage: make release v=0.7.0)
##
## If this release fixes a vulnerability, publish the advisory AND request a CVE
## for it (gh api -X POST repos/jimmitjoo/tjo/security-advisories/GHSA-xxxx/cve).
##
## The CVE request is the load-bearing half. A repository advisory does not enter
## GitHub's global database on its own, so it never reaches OSV and never reaches
## vuln.go.dev -- which is what govulncheck reads. Publishing without it produces
## an advisory that the exact tool we tell users to run cannot see. All four of
## our advisories shipped that way before anyone checked; see #67.
##
## One module, one tag. Until v0.15.0 email, llm, otel, sms and websocket were
## separate modules tagged in lockstep, and a release that tagged only the root
## left half of itself unpublished. They are packages of the root now.
release:
	@if [ -z "$(v)" ]; then echo "Usage: make release v=0.7.0"; exit 1; fi
	@# Staged changes and untracked files count too: the release commit and tag
	@# must hold exactly what main holds plus the version references (#331).
	@test -z "$$(git status --porcelain)" || { echo "Working tree is not clean (changed, staged or untracked files); commit or remove them first."; git status --short; exit 1; }
	@# A fragment left in changes/ is an entry this release would ship without.
	@go run ./scripts/changelog -check | grep -q '^0 fragment' || { echo "changes/ has fragments; run make changelog in the release PR first."; exit 1; }
	@# The release PR names the version in the changelog and in both llms files;
	@# a tag on a tree that does not is a release documented as another one.
	@grep -qF '## [$(v)]' CHANGELOG.md || { echo "CHANGELOG.md has no '## [$(v)]' heading; the release PR names the version first."; exit 1; }
	@grep -qF 'Version: v$(v).' llms.txt || { echo "llms.txt does not say 'Version: v$(v).'; the release PR updates it."; exit 1; }
	@grep -qF 'Version v$(v).' llms-full.txt || { echo "llms-full.txt does not say 'Version v$(v).'; the release PR updates it."; exit 1; }
	@minor=$$(printf '%s' '$(v)' | cut -d. -f1-2); grep -qF "v$${minor}.x" .github/SECURITY.md || { echo ".github/SECURITY.md does not say 'v$${minor}.x'; the release PR updates it."; exit 1; }
	@# A patch release never breaks an application, from v1.0 only a major does,
	@# and a removal follows a deprecation in an earlier minor (docs/stability.md).
	@go run ./scripts/changelog -release $(v)
	@echo "Creating release v$(v)..."
	@echo ""
	@echo "Updating version references..."
	@# The scaffolding template pins the framework version for new projects.
	@sed -i.bak 's|github.com/jimmitjoo/tjo v[0-9.]*|github.com/jimmitjoo/tjo v$(v)|g' \
		cmd/tjo/templates/go.mod.txt && rm -f cmd/tjo/templates/go.mod.txt.bak
	@# Only the file this target changes, never whatever else lies in the tree.
	@git add cmd/tjo/templates/go.mod.txt
	@git diff --cached --quiet || git commit -m "Update version references to v$(v)"
	@echo ""
	@echo "Tagging..."
	@git tag -a v$(v) -m "Release v$(v)"
	@echo ""
	@echo "Release v$(v) created locally. Nothing is published until you run:"
	@echo ""
	@echo "  make release-push v=$(v)"

## release-push: pushes the tags and starts the build
##
## This exists because the previous instructions were a list of commands to run
## by hand, and one of them silently did nothing. The release workflow declared
## a tag trigger that never fired once: GitHub does not create workflow runs
## when more than three tags are pushed at once, and a release then pushed five.
## The first v0.7.0 and v0.8.0 builds were both skipped that way.
##
## The trigger is gone and this dispatches the workflow explicitly, so there is
## one code path instead of an automation that looks like it works. See #61.
release-push:
	@if [ -z "$(v)" ]; then echo "Usage: make release-push v=0.9.0"; exit 1; fi
	@echo "Pushing..."
	@git push origin main
	@# Fully-qualified refs, because a branch named after the release makes
	@# "v$(v)" ambiguous and git refuses the push outright: "src refspec v0.11.0
	@# matches more than one". Naming a release branch after its version is a
	@# reasonable thing to do, and it broke this target once.
	@git push origin refs/tags/v$(v)
	@echo ""
	@echo "Starting the release build..."
	@gh workflow run release.yml -f version=v$(v)
	@echo "  dispatched; watch with: gh run watch"
	@echo ""
	@echo "Once it finishes:"
	@echo "  make release-check"
	@echo "  make comparison-check   # refreshes docs/framework-comparison.md's landscape"

## release-check: verifies the release the way a user sees it
release-check:
	@echo "Checking for known vulnerabilities..."
	@$(MAKE) --no-print-directory vuln >/dev/null 2>&1 && echo "  vuln      OK" || { echo "  vuln      FAILED -- run 'make vuln'"; exit 1; }
	@echo ""
	@echo "Building and testing..."
	@go build ./... && echo "  build     OK" || { echo "  build     FAILED"; exit 1; }
	@$(MAKE) --no-print-directory release-test
	@echo ""
	@echo "Still to run by hand, because it needs the network:"
	@echo "  make comparison-check"

## release-test: go vet and the short tests with -race
##
## Plain commands, so make stops on the first failure with its output in view.
## The test line used to be `go test -short ./... >/dev/null 2>&1 && echo OK ||
## echo FAILED`, which hid the output and exited 0 either way (#331). AGENTS.md
## calls -race not optional. PKGS narrows it; scripts/release's tests use that.
PKGS ?= ./...
release-test:
	@go vet $(PKGS)
	@go test -short -race $(PKGS)

## comparison-check: refreshes the framework landscape from the GitHub API
##
## Reports the current stars and last-push date for every framework tabulated in
## docs/framework-comparison.md, names any whose recorded date has drifted, and
## flags any not pushed in a year -- a column whose repository has been quiet
## for that long should not read as a live option.
##
## Not in CI, deliberately: it needs the network, so it would fail for reasons
## unrelated to the change under test. Run it before a release. Set GITHUB_TOKEN
## to avoid the sixty-an-hour anonymous rate limit.
comparison-check:
	@TJO_COMPARISON_CHECK=1 go test ./docs/ -run TestTheTabulatedFrameworksAreStillAlive -v -count=1

clean:
	@rm -rf ./dist/*