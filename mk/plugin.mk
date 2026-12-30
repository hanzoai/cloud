# The build contract of one app, included by apps/<app>/Makefile. APPS names
# the plugins it backs; it is not inferred from the directory.

# Resolved from the including Makefile, not the caller's directory.
APPDIR := $(patsubst %/,%,$(dir $(abspath $(firstword $(MAKEFILE_LIST)))))
ROOT   ?= $(abspath $(APPDIR)/../..)

# SUFFIX tells platforms apart in a flat release directory.
SUFFIX ?=

ifeq ($(strip $(APPS)),)
$(error APPS is unset — a Makefile including mk/plugin.mk must name the app(s) it backs)
endif

include $(ROOT)/mk/go.mk

BIN ?= $(ROOT)/bin

.DEFAULT_GOAL := help
.PHONY: help generate build test vet describe clean

help: ## Show this help.
	@awk 'BEGIN{FS=":.*##";printf "\n%s: make <target>\n\n", "$(APPS)"} /^[a-zA-Z_-]+:.*##/{printf "  \033[36m%-10s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

# zipdoc lifts doc comments into zipdoc_gen.go, which is committed. It is a
# host tool, so GOOS and GOARCH are cleared.
generate: ## Lift this app's typed-handler doc comments into zipdoc_gen.go.
	@ls $(APPDIR)/*.go >/dev/null 2>&1 || exit 0; \
	 GOOS= GOARCH= $(SAFEGO) generate -run zipdoc $(APPDIR)/...

# -trimpath keeps the digest independent of the build directory. Go runs from
# the module root, so a symlinked checkout still resolves.
build: generate ## Build this app's binary into <root>/bin.
	@mkdir -p $(BIN) $(TMPDIR)
	@for a in $(APPS); do \
	  echo ">> build $$a$(SUFFIX)"; \
	  (cd $(ROOT) && CGO_ENABLED=$(CGO_ENABLED) $(SAFEGO) build -trimpath -ldflags="$(LDFLAGS)" -o $(BIN)/$$a$(SUFFIX) ./plugin/$$a) || exit 1; \
	done

test: ## Run this app's tests.
	@$(NOKEYS) $(TEST_ENV) CGO_ENABLED=$(CGO_ENABLED) $(GO) test -tags "$(TEST_TAGS)" $(APPDIR)/...

vet: ## go vet this app and its entrypoint(s).
	@cd $(ROOT) && CGO_ENABLED=$(CGO_ENABLED) $(SAFEGO) vet $(APPDIR)/... $(foreach a,$(APPS),./plugin/$(a))

# The document is projected from the app's own router, so build first. The
# binary gets a directory: its dependencies write to stdout.
describe: build ## Emit this app's own OpenAPI subset into plugin/<app>/.
	@for a in $(APPS); do \
	  echo ">> describe $$a"; \
	  PUBSUB_PORT=0 $(NOKEYS) $(BIN)/$$a describe $(ROOT)/plugin/$$a || exit 1; \
	done

# plugin/<app>/openapi.json is committed; clean leaves it.
clean: ## Remove this app's built binary.
	@rm -f $(foreach a,$(APPS),$(BIN)/$(a))
