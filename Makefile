GO ?= go
COMPOSE ?= docker compose

# PostgreSQL major under test (see docs/postgresql-version-support.md).
PG_VERSION ?= 16
PG_PORT ?= 5432
# Local dev database credentials (compose/compose.yml); test-only defaults.
PG_USER ?= pgsprite
PG_PASSWORD ?= pgsprite
PG_DATABASE ?= pgsprite
# Localhost-only test credentials, parameterized above — not a real secret.
PG_DSN_LOCAL = postgres://$(PG_USER):$(PG_PASSWORD)@localhost:$(PG_PORT)/$(PG_DATABASE)?sslmode=disable# sadscan:disable np.postgres.1

# Which corpus replay project to run (replay/<project>/project.conf).
REPLAY_PROJECT ?= buzz

# Compose file whose image pins check-image-pins verifies.
PINS_FILE ?= compose/supabase.yml
# Guide whose tested versions must name each of those pins' versions.
GUIDE_FILE ?= docs/supabase.md

.PHONY: build gen-capabilities check-capabilities check-vulnerabilities check-guide-versions check-image-pins test-image-pins test test-unit test-db test-db-slow test-db-rest test-own-server test-supported-postgres test-aws-boundary load-proof load-proof-library load-proof-library-immediate load-proof-kill slot-release-proof test-slot-release-proof-issue test-lint-fix lint setup db-up db-down demos check-demo-recordings clean demo demo-seed demo-check replay replay-refresh replay-down

# The first target is make's default goal: keep build here so a bare
# `make` builds the binary rather than rewriting a checked-in document.
.DEFAULT_GOAL := build

build:
	$(GO) build -o bin/pg-sprite ./cmd/pg-sprite
	$(GO) build ./...

test:
	$(GO) test -race ./...

# Unit tests only (no Docker required).
test-unit:
	SKIP_INTEGRATION=1 $(GO) test -race ./...

# Race detector flag for test-db and test-own-server. CI clears it (RACE=)
# on every PostgreSQL major but the newest: the code that runs goroutines
# does not branch on the server version, and the detector slows the suite
# down. `make test-db RACE=` is the faster local loop.
RACE ?= -race

# Packages test-db runs. The two shard targets below set it; set it yourself
# to run a few packages against the compose database.
TEST_PKGS ?= ./...

# The slowest package. CI's race job runs it on a runner of its own, through
# the two shard targets below, so it does not set the length of the job.
SLOW_TEST_PKG := ./pkg/schemachange

# Integration suite against the long-lived compose database (no per-test
# containers). Start it first: make db-up [PG_VERSION=14]
test-db:
	PG_DSN="$(PG_DSN_LOCAL)" $(GO) test $(RACE) -count=1 $(TEST_PKGS)

# The two halves of test-db that CI's race job runs on separate runners:
# the slowest package alone, and every other package. Together they run
# exactly what test-db runs.
test-db-slow:
	$(MAKE) test-db TEST_PKGS=$(SLOW_TEST_PKG)

test-db-rest:
	@all=$$($(GO) list ./...) || exit 1; \
	slow=$$($(GO) list $(SLOW_TEST_PKG)) || exit 1; \
	rest=$$(printf '%s\n' "$$all" | grep -vx "$$slow" | tr '\n' ' '); \
	if [ -z "$$rest" ]; then echo "test-db-rest: no packages left after excluding $$slow" >&2; exit 1; fi; \
	$(MAKE) test-db TEST_PKGS="$$rest"

# The tests that need a server of their own (testutil.SkipOnSharedServer):
# they create a cluster-level role or a tablespace, or check which image the
# harness chose, so test-db skips them. This runs exactly those the container
# way, with PG_DSN cleared; CI's matrix and the release workflow's test job
# run it beside test-db, and internal/testutil's own-server completeness test
# holds the list here to the helper's callers.
test-own-server:
	PG_DSN= $(GO) test $(RACE) -count=1 -run '^(TestServerMajorMatchesRequestedVersion|TestCheckPrivilegesReplicationAccess|TestCheckPrivilegesTreatsAnRDSReplicationOwnerAsPrivileged|TestBuildShadowDoesNotWidenAGrantToTheRoleNamedPUBLIC|TestBuildShadowKeepsTheSourceTablespace|TestBuildShadowTreeKeepsTheRootTablespace|TestIntrospectReplicaIdentityUnderAPublicationForAllTables|TestMigrateSetTablespaceOnAPartitionedParentMovesNoPartition|TestMigrateSetTablespaceOnAPartitionedParentChecksCreateOnTheTablespace|TestMigrateForcedSetTablespaceOnAnOrdinaryTableCarriesNoPartitionDefault|TestVerifySessionSettingsReadsTheBoundsWhileTheCatalogIsLocked|TestListUnmodeledObjectsNamesOperatorClassesAndFamilies|TestListUnmodeledObjectsListsAForeignPartitionOnce|TestRunAddColumnRefusesAnUnprovenAddAsRetryable|TestCreatePartitionOnlinePutsThePartitionInTheParentsTablespace|TestCreatePartitionOnlineResumeKeepsTheTablespaceOfAStandaloneTable|TestCreatePartitionOnlineReadsTheParentsTablespaceUnderItsLock|TestCreatePartitionOnlineIsRefusedWithoutCreateOnTheParentsTablespace|TestBuildRetypeIndexCopiesRefusesAnIndexInATablespace|TestBuildRetypeIndexCopiesRefusesASessionDefaultTablespace|TestRetypeSwapCreatesThePartitionedIndexesInTheDefaultTablespace|TestRetypeSwapRefusesALeafIndexMovedToATablespace)$$' ./internal/cli ./internal/testutil ./pkg/dbconn ./pkg/executor ./pkg/migrate ./pkg/preflight ./pkg/schemachange ./pkg/schemadiff

# Full suite against every supported PostgreSQL major (14 -> 18) via
# testcontainers — the local mirror of the CI matrix.
test-supported-postgres:
	@for v in 14 15 16 17 18; do \
		echo "=== PostgreSQL $$v ==="; \
		PG_VERSION=$$v $(GO) test -race -count=1 ./... || exit 1; \
	done

# AWS-boundary tests against Ministack's RDS/Aurora control plane
# (docs/testing.md). Needs Docker only — Ministack is MIT-licensed and
# tokenless. PG_VERSION selects the major of the provisioned database.
test-aws-boundary:
	$(GO) test -tags ministack -race -count=1 -run 'AuroraControlPlane' -v ./internal/testutil/

# Operator-run load proof of the copy-and-swap route (integration/loadproof):
# the built binary retypes a large table's identity key while a concurrent
# workload writes it, judged by timing-free oracles. LOAD_PROOF_FREE_DISK is
# required: the free space on the database's data volume. Runs against the
# compose database, started here, by default; point LOAD_PROOF_DSN at any
# other server with wal_level=logical (a host other than this machine also
# needs LOAD_PROOF_ALLOW_REMOTE=1). LOAD_PROOF_ROWS, LOAD_PROOF_WORKERS,
# LOAD_PROOF_RATE, LOAD_PROOF_HOT and LOAD_PROOF_RESULTS pass through;
# results.json lands in the package directory. The recipe is not echoed, so
# the connection string's password stays off the terminal. What a run needs
# and what it proves: docs/testing.md#the-load-proof.
LOAD_PROOF_DSN ?= $(PG_DSN_LOCAL)
LOAD_PROOF_DB = $(if $(filter file,$(origin LOAD_PROOF_DSN)),db-up)
load-proof: build $(LOAD_PROOF_DB)
	@LOAD_PROOF=1 LOAD_PROOF_BIN=$(CURDIR)/bin/pg-sprite LOAD_PROOF_DSN="$(LOAD_PROOF_DSN)" $(GO) test -count=1 -timeout 3h -run '^TestLoadProof$$' -v ./integration/loadproof

# The load proof's library-path variant: the same change under the same
# load, driven in-process through migrate.Run as an importer drives it,
# cancelled mid-copy and mid-verify and resumed each time. Same variables
# and database as load-proof; no binary. What it proves:
# docs/testing.md#the-library-load-proof.
load-proof-library: $(LOAD_PROOF_DB)
	@LOAD_PROOF_LIBRARY=1 LOAD_PROOF_DSN="$(LOAD_PROOF_DSN)" $(GO) test -count=1 -timeout 3h -run '^TestLoadProofLibrary$$' -v ./integration/loadproof

# The library proof with a host that resumes at once after each stop while
# a stand-in stream still holds the slot, retrying while the resume is
# refused as resume-slot-held. Same variables and database as load-proof;
# writes results-library-immediate.json. What it proves:
# docs/testing.md#the-library-load-proof.
load-proof-library-immediate: $(LOAD_PROOF_DB)
	@LOAD_PROOF_LIBRARY_IMMEDIATE=1 LOAD_PROOF_DSN="$(LOAD_PROOF_DSN)" $(GO) test -count=1 -timeout 3h -run '^TestLoadProofLibraryImmediateResume$$' -v ./integration/loadproof

# The load proof's crash variant: the same change under the same load, run
# through the built binary, killed with SIGKILL mid-copy and mid-verify and
# run again each time, as an operator does after a crash. Same variables
# and database as load-proof; writes results-kill.json. It takes up to three
# runs' copy time plus a few minutes of slot waits that scale with the
# server's wal_sender_timeout; `go test` run directly needs a -timeout above
# the two-hour run budget plus cleanup. What it proves:
# docs/testing.md#the-kill-load-proof.
load-proof-kill: build $(LOAD_PROOF_DB)
	@LOAD_PROOF_KILL=1 LOAD_PROOF_BIN=$(CURDIR)/bin/pg-sprite LOAD_PROOF_DSN="$(LOAD_PROOF_DSN)" $(GO) test -count=1 -timeout 3h -run '^TestLoadProofKill$$' -v ./integration/loadproof

# Proof that a catch-up keeps running while PostgreSQL releases its slot at
# the server's own cadence on a busy source (pkg/applier): about a minute of
# real time a run, so `make test` skips it and the weekly Slot Release Proof
# workflow runs it on every major. PG_VERSION selects the major. What it
# proves: docs/testing.md#how-to-run.
slot-release-proof:
	SLOT_RELEASE_PROOF=1 $(GO) test -race -count=1 -timeout 10m -run '^TestCatchupKeepsRunningWhileTheServerReleasesTheSlotAtItsOwnCadence$$' -v ./pkg/applier

# Drive the script that keeps the Slot Release Proof's failure issue in step
# with its scheduled runs through each outcome, against a stand-in gh: no
# network, no token. Needs jq.
test-slot-release-proof-issue:
	@scripts/slot-release-proof-issue_test.sh

# Drive the pre-commit hook's lint step against stand-in golangci-lint, docker
# and lsof: no real lint run, no Docker daemon.
test-lint-fix:
	@scripts/lint-fix_test.sh

lint:
	golangci-lint run --allow-serial-runners

# Regenerate the marked regions of docs/capabilities.md from the embedded
# matrix (pkg/capabilities/capabilities.yaml); CI fails if they drift. The
# gate below runs the same command, so the two cannot drift apart.
GEN_CAPABILITIES = $(GO) run ./internal/cmd/gen-capabilities

gen-capabilities:
	$(GEN_CAPABILITIES)

# Regenerate the capabilities page and fail if regeneration changed it. Only the
# generator's own edits count, so an uncommitted edit to the hand-written prose
# outside the marker regions does not trip the gate. The target is a pure
# check: on failure — a generator error or a diff — it puts the page back as it
# was before the run, so a rerun fails the same way and `make gen-capabilities`
# is the only command that writes the page.
check-capabilities:
	@before=$$(mktemp); cp docs/capabilities.md "$$before"; \
	$(GEN_CAPABILITIES) || { cp "$$before" docs/capabilities.md; rm -f "$$before"; exit 1; }; \
	if ! diff -u --label docs/capabilities.md --label regenerated "$$before" docs/capabilities.md; then \
		cp "$$before" docs/capabilities.md; rm -f "$$before"; \
		echo "docs/capabilities.md disagrees with pkg/capabilities/capabilities.yaml; run make gen-capabilities and commit the result" >&2; \
		exit 1; \
	fi; \
	rm -f "$$before"

# Fail if the code calls into a known vulnerability. The script pins the
# scanner and explains why only reachable findings fail. CI runs this as a
# workflow of its own, outside all-green: the advisory database moves on its
# own, so a failure is usually not caused by the diff that triggered it.
check-vulnerabilities:
	@scripts/check-vulnerabilities.sh

# Fail if the guide's tested versions do not name each pinned version after
# its image's name. Offline:
# no registry, no Docker. PINS_FILE selects the compose file, GUIDE_FILE the
# guide.
check-guide-versions:
	@scripts/check-guide-versions.sh "$(PINS_FILE)" "$(GUIDE_FILE)"

# Run check-guide-versions, then fail if an image pin's tag no longer resolves
# to its pinned digest. Docker pulls by digest and ignores the tag, so only a
# registry lookup catches a wrong tag.
check-image-pins: check-guide-versions
	@scripts/check-image-pins.sh "$(PINS_FILE)"

# Drive both checks through each outcome, check-image-pins against a stand-in
# docker: no registry, no Docker daemon.
test-image-pins:
	@scripts/check-guide-versions_test.sh
	@scripts/check-image-pins_test.sh

# Configure git hooks (relative path so worktrees work too).
setup:
	git config core.hooksPath .githooks

# Start / stop the local development database (compose/compose.yml).
COMPOSE_ENV = PG_VERSION=$(PG_VERSION) PG_PORT=$(PG_PORT) PG_USER=$(PG_USER) PG_PASSWORD=$(PG_PASSWORD) PG_DATABASE=$(PG_DATABASE)

db-up:
	$(COMPOSE_ENV) $(COMPOSE) -f compose/compose.yml up --wait -d

db-down:
	$(COMPOSE_ENV) $(COMPOSE) -f compose/compose.yml down -v

# Record and render the README/docs demo GIFs (docs/demos/scenes/*.json):
# record.cjs runs each scene's commands against the compose database, and
# render.cjs draws the recording in a headless browser. Needs node, the
# playwright package where node finds it (NODE_PATH), and ImageMagick.
# DEMO_SCENES=<scene> on the command line records and renders one scene.
DEMO_SCENES = $(basename $(notdir $(wildcard docs/demos/scenes/*.json)))
demos: build db-up
	for s in $(DEMO_SCENES); do \
	  $(COMPOSE_ENV) PGS="$(CURDIR)/bin/pg-sprite" PG_DSN="$(PG_DSN_LOCAL)" \
	    PSQL='$(COMPOSE) -f "$(CURDIR)/compose/compose.yml" exec -T postgres psql -U $(PG_USER) -d $(PG_DATABASE)' \
	    node scripts/demos/record.cjs $$s && node scripts/demos/render.cjs $$s || exit 1; \
	done

# Record every scene again and fail when a committed recording no longer
# matches what the CLI prints, when its GIF was rendered from another
# recording, or when a recording has no scene (CI's demo job runs it).
# Needs only node: it renders nothing. Fix a failure with the make demos
# command it prints and commit the result.
check-demo-recordings: build db-up
	node --test scripts/demos/mask.test.cjs
	status=0; for r in docs/demos/recordings/*.json; do \
	  s=$$(basename "$$r" .json); \
	  [ -f "docs/demos/scenes/$$s.json" ] || { echo "$$r has no scene in docs/demos/scenes: delete it with docs/demos/$$s.gif and its .rendered file"; status=1; }; \
	done; \
	for s in $(DEMO_SCENES); do \
	  $(COMPOSE_ENV) PGS="$(CURDIR)/bin/pg-sprite" PG_DSN="$(PG_DSN_LOCAL)" \
	    PSQL='$(COMPOSE) -f "$(CURDIR)/compose/compose.yml" exec -T postgres psql -U $(PG_USER) -d $(PG_DATABASE)' \
	    node scripts/demos/record.cjs $$s --check || status=1; \
	done; exit $$status

clean:
	rm -rf bin

# Runnable product tour: build the binary, start the compose database,
# reseed the demo tables, and walk the CLI through every planner route,
# the declarative diff, the offline commands, and real executions
# (demo/tour.sh). Rerunnable — each run starts from the same seed. The
# database is left running; stop it with make db-down.
demo: build db-up demo-seed
	PGS="$(CURDIR)/bin/pg-sprite" PG_DSN="$(PG_DSN_LOCAL)" demo/tour.sh

# Reseed the demo tables to the baseline (psql runs inside the compose
# container, so no local client is required). Depends on db-up so it works
# standalone and never races the database under parallel make.
demo-seed: db-up
	$(COMPOSE_ENV) $(COMPOSE) -f compose/compose.yml exec -T postgres \
		psql -v ON_ERROR_STOP=1 -U $(PG_USER) -d $(PG_DATABASE) < demo/seed.sql

# The same tour as a packaged-binary smoke test (CI runs this): asserts on
# --json fields and exit codes only. Needs jq.
demo-check: build db-up demo-seed
	CHECK=1 PGS="$(CURDIR)/bin/pg-sprite" PG_DSN="$(PG_DSN_LOCAL)" demo/tour.sh

# Corpus replay (replay/README.md): replay a real project's schema-change
# history through the built binary, asserting per statement that pg-sprite
# executes it or refuses with exactly the expected typed reason, class, and
# owner. Fetches the pinned corpus and starts (or resets) the project's own
# throwaway container as needed; stop it with make replay-down. Operator-run,
# not a CI gate.
replay: build
	replay/fetch.sh $(REPLAY_PROJECT)
	PGS="$(CURDIR)/bin/pg-sprite" replay/replay.sh $(REPLAY_PROJECT)

# Report corpus drift beyond the project's pin (read-only; see replay/README.md).
replay-refresh:
	replay/fetch.sh $(REPLAY_PROJECT) refresh

replay-down:
	replay/harness.sh $(REPLAY_PROJECT) down
