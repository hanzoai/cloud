# Every app at once. Each recipe delegates to mk/plugin.mk. Apps are separate
# targets so that make -k runs all of them and names each failure.

# lastword is this file, whether included or run with -f.
ROOT := $(abspath $(dir $(lastword $(MAKEFILE_LIST)))..)
include $(ROOT)/mk/go.mk

# The apps are the directories with a Makefile.
APPDIRS := $(patsubst %/Makefile,%,$(wildcard $(ROOT)/apps/*/Makefile))

# Same as mk/plugin.mk.
BIN := $(ROOT)/bin

# Release binaries are named <app>-<os>-<arch>, the key of manifest/release.go.
override DIST := $(ROOT)/dist

# linux/amd64 runs the clusters; linux/arm64 the builders and dev machines.
PLATFORMS ?= linux/amd64 linux/arm64

# Apps from other modules, which have no directory here.
EXTERNAL := authz metrics blueprint template

FLEET := $(sort $(notdir $(APPDIRS)) $(EXTERNAL))

# Run a target of one app, through its Makefile when it has one.
app = $(if $(wildcard $(ROOT)/apps/$1/Makefile), \
        $(MAKE) --no-print-directory -C $(ROOT)/apps/$1, \
        $(MAKE) --no-print-directory -f $(ROOT)/mk/plugin.mk ROOT=$(ROOT) APPS=$1)

# These need a pubsub broker to mount, so they are built but not described.
OPENAPI_NEEDS_BROKER := kafka amqp resp

# Coresident apps mount only on a sibling's router: built, not described.
CORESIDENT := $(shell sed -n 's/.*{Name: "\([^"]*\)".*Coresident: true.*/\1/p' $(ROOT)/manifest/apps.go)

DESCRIBABLE := $(filter-out $(OPENAPI_NEEDS_BROKER) $(CORESIDENT),$(FLEET))
UNMOUNTABLE := $(filter $(OPENAPI_NEEDS_BROKER) $(CORESIDENT),$(FLEET))

# J apps at once, P compilers each: J*P must fit the machine.
# P is 2, what the CI runner sets.
FLEET_P ?= 2

# J is bounded by cores and by memory (3 GiB an app), reading the cgroup first.
JOBS := $(or $(JOBS),$(shell \
	  m=$$(cat /sys/fs/cgroup/memory.max 2>/dev/null || cat /sys/fs/cgroup/memory/memory.limit_in_bytes 2>/dev/null); \
	  [ -n "$${m%%[!0-9]*}" ] || m=$$(awk '/MemAvailable/{printf "%d", $$2*1024}' /proc/meminfo 2>/dev/null); \
	  [ -n "$${m%%[!0-9]*}" ] || m=8589934592; \
	  c=$$(( $(NPROC) / $(FLEET_P) )); j=$$((m / 3221225472)); \
	  [ "$$j" -gt "$$c" ] && j=$$c; [ "$$j" -lt 1 ] && j=1; echo $$j))

# Sweeps keep going past a failure.
fan = $(MAKE) -k -j$(JOBS) GOFLAGS=-p=$(FLEET_P) $1

##@ Generated documents and release binaries

.PHONY: binaries describe dist openapi documents paths check

# OUT is the composed private.yaml; openapi.yaml, the published part, is written beside it.
openapi: ## Compose the app documents (OUT=path).
	@cd $(ROOT) && $(SAFEGO) test -count=1 ./openapi -compose="$(abspath $(if $(OUT),$(OUT),$(ROOT)/private.yaml))"
	@cd $(ROOT) && $(SAFEGO) run ./cmd/closure -write -describable="$(DESCRIBABLE)"
	@echo ">> openapi.yaml — $$(grep -c '^  /' $(ROOT)/openapi.yaml) paths (the customer contract)"
	@echo ">> private.yaml — $$(grep -c '^  /' $(ROOT)/private.yaml) paths (everything the fleet serves)"

# Static pattern rules, so an unknown app is an error.
$(addprefix build/,$(FLEET)): build/%:
	+@$(call app,$*) build

$(addprefix describe/,$(DESCRIBABLE)): describe/%:
	+@$(call app,$*) describe

# Every app links on its own, with no exemption.
binaries: ## Build every app plugin, each on its own.
	+@$(call fan,$(addprefix build/,$(FLEET)))
	@echo ">> binaries: $(words $(FLEET)) plugins in $(BIN) ($$(du -sh $(BIN) | cut -f1))"

# CGO is off: a fetched plugin runs on a machine we did not build.
dist: ## Build every app for every platform into dist/.
	@rm -rf $(DIST) && mkdir -p $(DIST)
	+@for p in $(PLATFORMS); do \
	  echo ">> $$p"; \
	  export GOOS=$${p%%/*} GOARCH=$${p##*/}; \
	  $(call fan,BIN=$(DIST) SUFFIX=-$$GOOS-$$GOARCH $(addprefix build/,$(FLEET))) || exit 1; \
	done
	@echo ">> dist: $$(ls $(DIST) | wc -l) binaries for $(words $(PLATFORMS)) platforms ($$(du -sh $(DIST) | cut -f1))"

# Every app is attempted; under set -e the first failure would hide the rest.
describe: ## Write every app's document.
	@GOOS= GOARCH= GO="$(SAFEGO)" sh $(ROOT)/mk/zipdoc.sh write
	@echo ">> build-only: $(UNMOUNTABLE) — no standalone mount to project (broker / coresident)"
	+@$(call fan,$(addprefix describe/,$(DESCRIBABLE)) $(addprefix build/,$(UNMOUNTABLE)))
	@echo ">> $$(ls $(ROOT)/plugin/*/openapi.json | wc -l) app documents"
	# The witness, written by the sweep that generates the documents rather than
	# beside it: openapi/closure.json says what these documents were generated FROM,
	# and it is only true if the same run produced both. `make closure-check` reads
	# it back in two seconds, which is how a go.mod bump stops being invisible until
	# the fifty-minute gate. Here rather than in the per-app describe because 121
	# concurrent writers to one file is a race, and one `go list` covers the fleet.
	@cd $(ROOT) && $(SAFEGO) run ./cmd/closure -write -describable="$(DESCRIBABLE)"

# check regenerates from source and fails on any change, untracked files
# included. A moved openapi/closure.json alone is not a failure here.
documents: describe ## Write every generated document.
	@out=$$($(MAKE) --no-print-directory openapi OUT=$(ROOT)/private.yaml 2>&1) \
	  || { echo "$$out"; echo "!! the compose refused; nothing was written"; exit 1; }
	@cd $(ROOT) && GOWORK=off $(SAFEGO) run ./plugin/gen-client-catalog . >/dev/null
	@cd $(ROOT) && GOWORK=off $(SAFEGO) run ./plugin/gen-mcp-catalog . >/dev/null
	@cd $(ROOT) && GOWORK=off $(SAFEGO) run ./plugin/gen-skills . >/dev/null

# The generated paths. override: a caller cannot narrow what check judges.
override DOCUMENTS := openapi.yaml private.yaml openapi/floor.json openapi/untyped.json openapi/closure.json client/catalog.json plugin/ apps/skills/catalog/

paths: ## Print the generated paths.
	@echo $(DOCUMENTS)

check: documents ## Fail if a generated document is stale.
	@stale=$$(git -C $(ROOT) status --porcelain -- $(DOCUMENTS)); \
	only_witness=$$(printf '%s\n' "$$stale" | grep -vc 'openapi/closure.json' 2>/dev/null || true); \
	if [ -n "$$stale" ] && [ "$$only_witness" = "0" ]; then \
	  echo ">> the witness moved and no document did: a dependency changed, and every one of"; \
	  echo "   the documents generated from it regenerated IDENTICAL. Commit"; \
	  echo "   openapi/closure.json to record what they were built from."; \
	  echo ""; \
	  echo "   Not a failure HERE, and only here: this target just regenerated the whole"; \
	  echo "   fleet from source, so 'the surface is unchanged' is a measurement it took"; \
	  echo "   rather than a claim it inherited. 'make closure-check' regenerates nothing,"; \
	  echo "   so there the same drift stays fatal — a witness refreshed beside documents"; \
	  echo "   nobody rebuilt is exactly how a partial rebuild gets laundered as fresh."; \
	  echo ""; \
	  stale=""; \
	fi; \
	if [ -n "$$stale" ]; then \
	  echo "$$stale"; \
	  git -C $(ROOT) diff --stat -- $(DOCUMENTS); \
	  echo ""; \
	  echo "STALE: regenerating the document from source produced something other than what is"; \
	  echo "committed. The list above is published surface — routes that exist and are"; \
	  echo "undocumented, or documented and gone. The SDK repos pull this file, so a route"; \
	  echo "missing here is a route no generated client can reach."; \
	  echo ""; \
	  echo "  fix:  dispatch the Documents workflow (.hanzo/workflows/documents.yml). It runs this"; \
	  echo "        same sweep on a linux runner — quiet checkout, RAM-backed scratch, no root"; \
	  echo "        needed — and commits what it wrote."; \
	  echo ""; \
	  echo "        by hand:  make gen  # then commit \$$(make -s paths)"; \
	  echo ""; \
	  echo "  openapi/closure.json alone means only dependencies moved — run 'make gen'"; \
	  echo "  to refresh generated outputs and metadata."; \
	  echo ""; \
	  exit 1; \
	fi
	@echo ">> openapi.yaml regenerated from source and unchanged — $$(grep -c '^  /' $(ROOT)/openapi.yaml) paths (the customer contract)"
	@echo ">> private.yaml regenerated from source and unchanged — $$(grep -c '^  /' $(ROOT)/private.yaml) paths (everything the fleet serves)"
