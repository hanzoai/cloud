# Hanzo Cloud (open-source edition). `make` lists the targets.
# `make up` runs this checkout on loopback with embedded SQLite, never as mainnet.

.DEFAULT_GOAL := help

# Guards use override, so no command line, environment or MAKEFLAGS replaces them.
override SHELL := /bin/sh
override .SHELLFLAGS := -c

GO              ?= go
export GOWORK   := off

HANZO           ?= hanzo
HANZO_CLOUD     ?= $(HANZO) cloud

# go.mod pins a tag of this module that only Hanzo Factory has. These variables send go
# and git there, signed in through the CLI, without writing any config file.
FACTORY         ?= https://git.hanzo.ai
FACTORY_MODULE    := hanzozt/sdk-golang
ifeq ($(GIT_CONFIG_COUNT),)
export GIT_CONFIG_COUNT := 5
export GIT_CONFIG_KEY_0 = url.$(FACTORY)/$(FACTORY_MODULE).insteadOf
export GIT_CONFIG_VALUE_0 = https://github.com/$(FACTORY_MODULE)
# The empty helper drops any global one, which would otherwise store the token.
export GIT_CONFIG_KEY_1 = credential.$(FACTORY).helper
export GIT_CONFIG_VALUE_1 =
export GIT_CONFIG_KEY_2 = credential.$(FACTORY).helper
export GIT_CONFIG_VALUE_2 = !$(HANZO) auth git-credential
# Fetches use HTTPS; pushes go over ZT SSH.
export GIT_CONFIG_KEY_3 = url.git@git.hanzo.zt:$(FACTORY_MODULE).pushInsteadOf
export GIT_CONFIG_VALUE_3 = https://github.com/$(FACTORY_MODULE)
export GIT_CONFIG_KEY_4 = url.git@git.hanzo.zt:$(FACTORY_MODULE).pushInsteadOf
export GIT_CONFIG_VALUE_4 = $(FACTORY)/$(FACTORY_MODULE)
endif

# FLEET is the app list in mk/fleet.mk, not a setting.
ifneq ($(filter core full,$(FLEET)),)
$(error FLEET=$(FLEET) is not a setting: use PACK=$(FLEET))
endif

LDFLAGS         ?= -s -w
DEBUG           ?= 0
ifeq ($(DEBUG),1)
override LDFLAGS :=
DEBUG_GCFLAGS = -gcflags="all=-N -l"
else
DEBUG_GCFLAGS =
endif

VERSION         ?= $(shell git describe --tags --always --dirty 2>/dev/null)
REVISION        ?= $(shell git describe --always --abbrev=40 --match='' --dirty 2>/dev/null)
stamp            = -X hanzo.ai/cloud/sdk/env.version=$(1) -X hanzo.ai/cloud/sdk/env.revision=$(REVISION)

CGO_ENABLED     ?= 0
TAGS            := $(if $(filter 1,$(CGO_ENABLED)),libsqlite3 sqlite_fts5 sqlite_math_functions,sqlite_fts5 sqlite_math_functions)
ifeq ($(CGO_ENABLED),1)
export CGO_CFLAGS  := -DSQLITE_HAS_CODEC -DSQLITE_USE_URI=1 -I/usr/include/sqlcipher
export CGO_LDFLAGS := -lsqlcipher
endif
TEST_TAGS       := sqlite_fts5 sqlite_math_functions

APPS            := $(shell sed -n '/Coresident: *true/d; s/.*{Name: "\([^"]*\)".*/\1/p' manifest/apps.go)
# Removed with rm -rf, so it cannot be moved.
override COMPOSE_DIR := .compose
COMPOSE_JOBS    ?= 8
# Plugin pack for the slim multi-call binary: core | full.
PACK            ?= core

include mk/fleet.mk

.PHONY: help setup up down status logs smoke devnet testnet mainnet env hooks \
        build apps ship plugin derive hanzo image host hypervisor \
        guards credentials prose closure compose lint test ci tidy clean \
        gen test-guards test-git zipdoc-check closure-check test-ci \
        local-image vm-host vm-host-install

override SOCKETS = command -v lsof >/dev/null 2>&1 || command -v ss >/dev/null 2>&1

##@ Runtime

help: ## List targets (the default).
	@awk 'BEGIN{FS=":.*## "} /^##@ /{printf "\n%s\n", substr($$0,5); next} /^[a-zA-Z0-9_-]+:.*## /{printf "  make %-16s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

setup: ## Verify toolchain, Go runtime, and Factory auth; installs nothing.
	@bad=0; \
	  need=$$(awk '$$1=="go"{print $$2; exit}' go.mod); \
	  if command -v $(GO) >/dev/null 2>&1; then \
	    have=$$(cd / && GOTOOLCHAIN=local $(SAFEGO) env GOVERSION | sed 's/^go//'); \
	    if [ "$$(printf '%s\n%s\n' "$$need" "$$have" | sort -V | head -n1)" = "$$need" ]; then echo "ok       go $$have (go.mod: $$need)"; \
	    elif [ "$$(cd / && $(SAFEGO) env GOTOOLCHAIN)" = auto ]; then echo "ok       go $$have; it downloads go$$need on the first build (GOTOOLCHAIN=auto)"; \
	    else echo "missing  go $$need (have $$have): install it from https://go.dev/dl/"; bad=1; fi; \
	  else echo "missing  go $$need: install it from https://go.dev/dl/"; bad=1; fi; \
	  for t in git openssl curl; do \
	    if command -v $$t >/dev/null 2>&1; then echo "ok       $$t"; else echo "missing  $$t: install it with your package manager"; bad=1; fi; \
	  done; \
	  if $(SOCKETS); then echo "ok       lsof or ss"; else echo "missing  lsof or ss: install one with your package manager"; bad=1; fi; \
	  mods=$$(awk '$$1 ~ /^\/\//{next} $$1==")"{b="";next} ($$1=="require"||$$1=="replace")&&$$2=="("{b=$$1;next} {k=b;i=1} $$1=="require"||$$1=="replace"{k=$$1;i=2} k=="require"&&NF>i{v[$$i]=$$(i+1)} k=="replace"{for(j=i;j<=NF;j++) if($$j=="=>") to[$$i]=(j+2<=NF) ? $$(j+1) " " $$(j+2) : ""} END{for(m in v) if(!(m in to)) print m, v[m]; else if(to[m]!="") print to[m]}' go.mod); \
	  absent=$$(printf '%s\n' "$$mods" | xargs -n2 -P32 sh -c 'p=$$(printf %s "$$0" | sed "s/[A-Z]/!&/g" | tr A-Z a-z); c=$$(curl -s -o /dev/null -w "%{http_code}" --max-time 20 --retry 3 "https://proxy.golang.org/$$p/@v/$$1.info"); [ "$$c" = 200 ] || echo "$$c $$0 $$1"'); \
	  if [ -z "$$absent" ]; then echo "ok       every module in go.mod is on the public proxy"; \
	  elif printf '%s\n' "$$absent" | grep -qv -e '^404 ' -e '^410 '; then echo "missing  no answer from proxy.golang.org for these (check the network, run make setup again):"; printf '%s\n' "$$absent" | grep -v -e '^404 ' -e '^410 ' | head -5; bad=1; \
	  else \
	    printf '%s\n' "$$absent" | { rc=0; while read -r code m ver; do \
	      repo=$$(printf %s "$$m" | cut -d/ -f1-3); \
	      ok=; for try in 1 2 3; do if err=$$(GIT_TERMINAL_PROMPT=0 git ls-remote --exit-code "https://$$repo" "refs/tags/$$ver" 2>&1 </dev/null >/dev/null); then ok=1; break; fi; [ $$try = 3 ] || sleep 3; done; \
	      if [ -n "$$ok" ]; then echo "note     $$m@$$ver is NOT on the public proxy; it is fetched from $(FACTORY)"; continue; fi; \
	      rc=1; printf '%s\n' "$$err" | grep -E 'remote:|fatal:|error:|signed out' | head -3 | sed 's/^/         git: /'; \
	      if printf %s "$$err" | grep -qiE 'signed out' || ! $(HANZO) auth whoami >/dev/null 2>&1 </dev/null; then \
	        echo "missing  $$m@$$ver: you are not signed in: $(HANZO) auth login"; \
	      elif printf %s "$$err" | grep -qiE 'unavailable|error: 5[0-9][0-9]|HTTP 5[0-9][0-9]|could not resolve|failed to connect|couldn.t connect|timed out|connection (refused|reset)|empty reply'; then \
	        echo "missing  $$m@$$ver: Hanzo Factory at $(FACTORY) is not answering. This is not your sign-in; run make setup again later"; \
	      elif [ -z "$$err" ]; then echo "missing  $$m@$$ver: Hanzo Factory has no such tag"; \
	      else echo "missing  $$m@$$ver: you are signed in but Hanzo Factory refused; you need read access to $(FACTORY)/$(FACTORY_MODULE)"; fi; \
	    done; exit $$rc; } || bad=1; \
	  fi; \
	  if ! command -v $(HANZO) >/dev/null 2>&1; then echo "missing  hanzo CLI: npm i -g hanzo"; bad=1; \
	  elif $(HANZO) auth whoami >/dev/null 2>&1; then echo "ok       hanzo CLI, signed in"; \
	  else echo "missing  sign-in: $(HANZO) auth login"; bad=1; fi; \
	  [ "$$(git config core.hooksPath)" = .githooks ] || echo "note     pre-push guard is off: make hooks"; \
	  exit $$bad

# up and compose start servers with an empty environment plus RUN_ENV (from the shell
# or .env), PASS_ENV="A B", and the sandbox. An unset CLOUD_NETWORK means mainnet.
NETWORK         ?= devnet
override RUN_ENV = PATH USER LOGNAME LANG LC_ALL TZ TMPDIR XDG_RUNTIME_DIR \
                   AI_BASE_URL CLOUD_AI_BASE_URL CLOUD_AI_API_KEY \
                   GITHUB_CLIENT_ID GITHUB_CLIENT_SECRET GITHUB_APP_ID GITHUB_APP_CLIENT_ID GITHUB_APP_CLIENT_SECRET \
                   GOOGLE_CLIENT_ID GOOGLE_CLIENT_SECRET IAM_DEV_EMAIL_OTP \
                   CLOUD_BRAND CLOUD_CONSOLE_SITE CLOUD_IAM_ISSUER CLOUD_OIDC_DISCOVERY CLOUD_PLUGINS CLOUD_ENABLE_STAGED CLOUD_HEALTH_LISTEN CLOUD_DEV_UNENCRYPTED
override ALLOWED = for k in $(RUN_ENV) $(PASS_ENV); do [ "$$k" != HANZO_API_KEY ] || continue; if v=$$(printenv "$$k"); then set -- "$$@" "$$k=$$v"; fi; done
override SANDBOX = CLOUD_ENV=local CLOUD_NETWORK="$(NETWORK)" SQUARE_ENVIRONMENT=sandbox PAYPAL_ENVIRONMENT=sandbox KUBECONFIG=/dev/null
override GUARD = case "$(NETWORK)" in devnet|testnet) ;; *) echo "make $@ runs devnet or testnet only, not NETWORK=$(NETWORK)" >&2; exit 1 ;; esac

# The shell that execs a server loads its environment and refuses all but the sandbox.
override LAUNCH = set -eu; f=$$1; shift; \
  [ -f "$$f" ] || { echo "launch refused: no environment file" >&2; exit 1; }; . "$$f"; /bin/rm -f "$$f"; \
  case "$${CLOUD_NETWORK:-}" in devnet|testnet) ;; *) echo "launch refused: CLOUD_NETWORK is not devnet or testnet" >&2; exit 1 ;; esac; \
  [ "$${CLOUD_ENV:-}" = local ] && [ "$${SQUARE_ENVIRONMENT:-}" = sandbox ] && [ "$${PAYPAL_ENVIRONMENT:-}" = sandbox ] && [ "$${KUBECONFIG:-}" = /dev/null ] \
    && [ -z "$${KUBERNETES_SERVICE_HOST+x}$${KUBERNETES_SERVICE_PORT+x}$${HANZO_API_KEY+x}" ] || { echo "launch refused: not the local sandbox environment" >&2; exit 1; }; \
  exec "$$@"

# Writes "$$@" to $$envfile (0600), so no value shows on a command line.
override WRITE_ENV = ( umask 077; /bin/rm -f "$$envfile"; for a in "$$@"; do k=$${a%%=*}; \
  case "$$k" in ""|[0-9]*|*[!A-Za-z0-9_]*) echo "not a variable name: $$k" >&2; exit 1 ;; esac; \
  printf "export %s='%s'\n" "$$k" "$$(printf %s "$${a\#*=}" | sed "s/'/'\\\\''/g")"; done > "$$envfile" )

# The core profile has no platform app, which would act on a cluster.
UP_APPS         ?= $(shell sed -n 's/^var core = \[\]string{\(.*\)}/\1/p' manifest/profile/profile.go | tr -d '",')
UP_LISTEN       ?= 127.0.0.1:8080
UP_ZAP_LISTEN   ?= 127.0.0.1:9653
# By default the copy calls nothing off this machine.
override LOCAL_ENGINE = http://127.0.0.1:1234/v1
override QUIET = set -- O11Y_PROBES=false CLOUD_CONSOLE_SITE=off; \
    [ -n "$${CLOUD_IAM_ISSUER:-}" ] || set -- "$$@" CLOUD_IAM_ISSUER="http://$(UP_LISTEN)" CLOUD_OIDC_DISCOVERY="http://$(UP_LISTEN)/.well-known/openid-configuration"; \
    if [ -n "$${AI_BASE_URL:-}" ]; then set -- "$$@" CLOUD_AI_BASE_URL="$$AI_BASE_URL"; elif [ -n "$${CLOUD_AI_BASE_URL:-}$${CLOUD_AI_API_KEY:-}" ]; then :; elif [ -n "$${HANZO_API_KEY:-}" ]; then set -- "$$@" CLOUD_AI_API_KEY="$$HANZO_API_KEY"; else set -- "$$@" CLOUD_AI_BASE_URL="$(LOCAL_ENGINE)"; fi
# True, setting $$pid, while the pid file names the process up started.
override RUNNING = { [ -f .dev/cloud.pid ] && pid=$$(cat .dev/cloud.pid) \
    && [ "$$(ps -ww -p "$$pid" -o args= 2>/dev/null)" = "$$(pwd -P)/bin/cloud" ] \
    && if [ -e /proc/$$pid/cwd ]; then [ "$$(readlink /proc/$$pid/cwd)" = "$$(pwd -P)" ]; \
       else [ "$$(LC_ALL=C ps -p "$$pid" -o lstart=)" = "$$(cat .dev/cloud.start 2>/dev/null)" ]; fi; }
# The pid file was written from another directory.
override ELSEWHERE = [ -f .dev/cloud.pid ] && [ "$$(cat .dev/cloud.dir 2>/dev/null)" != "$$(pwd -P)" ]
override FOREIGN = pid=$$(cat .dev/cloud.pid); echo "found .dev/cloud.pid: pid $$pid, started in $$(cat .dev/cloud.dir 2>/dev/null || echo an unrecorded directory), not here ($$(pwd -P))" >&2; \
    echo "that pid now runs: $$(ps -ww -p "$$pid" -o args= 2>/dev/null || echo nothing)" >&2; \
    echo "if it is your cloud, stop it with: kill $$pid   then: rm .dev/cloud.pid" >&2
# $$pid listens on $$port.
override LISTENS = { if command -v ss >/dev/null 2>&1; then ss -ltnpH "sport = :$$port" 2>/dev/null | grep -q "pid=$$pid,"; \
    else lsof -nP -a -p "$$pid" -iTCP:"$$port" -sTCP:LISTEN >/dev/null 2>&1; fi; }
# Prints something while a process uses .dev/data, or when that cannot be told.
override HOLDS = d="$$(pwd -P)/.dev/data"; if [ ! -d "$$d" ]; then :; \
  elif command -v lsof >/dev/null 2>&1; then lsof -t +D "$$d" 2>/dev/null | head -n1; \
  elif [ -d /proc/self/fd ]; then ls -l /proc/[0-9]*/fd /proc/[0-9]*/cwd 2>/dev/null | awk -v d="$$d" '{i=index($$0," -> "); if(!i) next; t=substr($$0,i+4); if(t==d||index(t,d "/")==1){print; exit}}'; \
  else echo unknown; fi
override LISTENING = $$(cat .dev/cloud.listen 2>/dev/null || echo $(UP_LISTEN))
# busy ADDR: something answers or holds the address.
override BUSY = busy() { rc=0; curl -s -o /dev/null --max-time 2 "http://$$1/" || rc=$$?; [ "$$rc" != 7 ]; }

up: ## Run this checkout on 127.0.0.1:8080 (NETWORK=devnet|testnet).
	@$(GUARD)
	@$(NOKEYS) $(MAKE) --no-print-directory build
	@set -eu; \
	  if $(RUNNING); then echo "already running (pid $$pid) on http://$(LISTENING); make down first to change it"; exit 0; fi; \
	  if $(ELSEWHERE) && kill -0 "$$(cat .dev/cloud.pid)" 2>/dev/null; then $(FOREIGN); exit 1; fi; \
	  $(SOCKETS) || { echo "make up needs lsof or ss to see who owns the port" >&2; exit 1; }; \
	  $(BUSY); for a in "$(UP_LISTEN)" "$(UP_ZAP_LISTEN)"; do \
	    ! busy "$$a" || { echo "$$a is already in use; stop what listens there or set UP_LISTEN / UP_ZAP_LISTEN" >&2; exit 1; }; done; \
	  mkdir -p bin .dev/data .dev/home; chmod 700 .dev/home; \
	  [ -f .dev/master.key ] || (umask 077 && openssl rand -base64 32 > .dev/master.key); \
	  [ -f .dev/csrf.key ] || (umask 077 && openssl rand -base64 32 > .dev/csrf.key); \
	  $(NOKEYS) CGO_ENABLED=$(CGO_ENABLED) $(SAFEGO) run ./cmd/fleet -apps "$(UP_APPS)" -tags "$(TAGS)" -ldflags="$(LDFLAGS)" -o bin/core -links bin; \
	  if [ -f .env ]; then set -a; . ./.env; set +a; fi; \
	  csrf="$${CONSOLE_CSRF_KEY:-$$(cat .dev/csrf.key)}"; $(QUIET); $(ALLOWED); \
	  set -- "$$@" $(SANDBOX) HOME="$$(pwd -P)/.dev/home" CLOUD_PROFILE=core \
	    CLOUD_LISTEN="$(UP_LISTEN)" CLOUD_ZAP_LISTEN="$(UP_ZAP_LISTEN)" CLOUD_DATA_DIR="$$(pwd -P)/.dev/data" \
	    CLOUD_KMS_MASTER_KEY_REF="$$(cat .dev/master.key)" CONSOLE_CSRF_KEY="$$csrf"; \
	  envfile="$$(pwd -P)/.dev/env"; trap '/bin/rm -f "$$envfile"' EXIT; trap 'exit 130' INT TERM; $(WRITE_ENV); \
	  nohup env -i /bin/sh -c '$(LAUNCH)' launch "$$envfile" "$$(pwd -P)/bin/cloud" >.dev/cloud.log 2>&1 & \
	  pid=$$!; echo "$$pid" > .dev/cloud.pid; \
	  LC_ALL=C ps -p "$$pid" -o lstart= > .dev/cloud.start || true; \
	  pwd -P > .dev/cloud.dir; echo "$(UP_LISTEN)" > .dev/cloud.listen; echo "$(UP_ZAP_LISTEN)" > .dev/cloud.zap; echo "$(NETWORK)" > .dev/cloud.network; \
	  port=$$(echo "$(UP_LISTEN)" | sed 's/.*://'); end=$$(($$(date +%s) + 60)); \
	  while [ "$$(date +%s)" -lt "$$end" ]; do \
	    if ! kill -0 "$$pid" 2>/dev/null; then \
	      echo "cloud failed to start; end of .dev/cloud.log:" >&2; tail -n 20 .dev/cloud.log >&2; rm -f .dev/cloud.pid; exit 1; fi; \
	    if $(LISTENS) && curl -fsS --max-time 5 "http://$(UP_LISTEN)/healthz" >/dev/null 2>&1 \
	      && curl -fsS --max-time 10 "http://$(UP_LISTEN)/v1/iam/health" >/dev/null 2>&1; then \
	      echo "Hanzo Cloud ($(NETWORK)) ready on http://$(UP_LISTEN) (pid $$pid, make logs)"; exit 0; fi; \
	    sleep 0.5; \
	  done; \
	  echo "not ready: pid $$pid must own port $$port and /healthz and /v1/iam/health answer 200; see make logs, stop with make down. IAM says:" >&2; \
	  curl -sS --max-time 5 "http://$(UP_LISTEN)/v1/iam/health" >&2 || true; echo >&2; exit 1

down: ## Stop the local copy; data is kept.
	@if $(RUNNING); then \
	    kill "$$pid"; \
	    for i in $$(seq 1 150); do kill -0 "$$pid" 2>/dev/null || break; sleep 0.2; done; \
	    if kill -0 "$$pid" 2>/dev/null; then echo "pid $$pid is still running after 30s" >&2; exit 1; fi; \
	    rm -f .dev/cloud.pid; echo "stopped (pid $$pid); data kept in .dev/data"; \
	  elif $(ELSEWHERE); then $(FOREIGN); exit 1; \
	  else rm -f .dev/cloud.pid; echo "not running"; fi

status: ## Show whether the local copy runs.
	@if $(RUNNING); then \
	    url="http://$(LISTENING)"; echo "running  pid $$pid, $$url, $$(cat .dev/cloud.network 2>/dev/null)"; \
	    curl -fsS --max-time 5 "$$url/v1/health" && echo || echo "no answer from /v1/health"; \
	  else echo "not running (make up)"; fi

logs: ## Follow its log.
	@test -f .dev/cloud.log || { echo "no .dev/cloud.log yet: make up" >&2; exit 1; }
	@tail -n 100 -f .dev/cloud.log

smoke: ## Probe the local copy, or SMOKE_BASE_URL.
	@mkdir -p bin
	$(SAFEGO) build -o bin/smoke ./plugin/smoke
	SMOKE_BASE_URL="$(SMOKE_BASE_URL)" ./bin/smoke $(SMOKE_ABSENT)

# Only the local copy runs a partial set; elsewhere a missing app fails.
override SMOKE_ABSENT = $(if $(filter file,$(origin SMOKE_BASE_URL)),-allow-absent)

SMOKE_BASE_URL  ?= http://$(shell cat .dev/cloud.listen 2>/dev/null || echo $(UP_LISTEN))

##@ Networks (read-only: nothing here deploys)

define NETWORK_NOTE
@echo "$@ is deployed from the production overlay and declared in the declarations repository."
@echo "Change it with a reviewed merge there; nothing here applies anything."
@echo "Public API: $(API)"
@out=$$(curl -sS --max-time 10 -w ' (HTTP %{http_code})' "$(API)/v1/health" 2>/dev/null) || out="no answer"; \
  printf '/v1/health: %.300s\n' "$$(printf %s "$$out" | tr -dc '[:print:]')"
@echo "To point the hanzo CLI on this machine at it:  $(HANZO_CLOUD) network use $@"
@echo "To see where it points now:                    $(HANZO_CLOUD) network current"
endef

devnet:  API := https://api-dev.hanzo.ai
testnet: API := https://api-test.hanzo.ai
mainnet: API := https://api.hanzo.ai

devnet: ## Show the devnet API and how to use it.
	$(NETWORK_NOTE)

testnet: ## Show the testnet API and how to use it.
	$(NETWORK_NOTE)

mainnet: ## The same for mainnet (CONFIRM=mainnet, admin sign-in).
	@[ "$(CONFIRM)" = mainnet ] || { echo "refused: run make mainnet CONFIRM=mainnet" >&2; exit 1; }
	@$(HANZO) --as admin auth whoami >/dev/null 2>&1 || { echo "refused: no admin sign-in; run $(HANZO) auth login" >&2; exit 1; }
	$(NETWORK_NOTE)

##@ Build

build: ## Compile host (cloud) and confinement supervisor (confine) into ./bin.
	@mkdir -p bin
	CGO_ENABLED=$(CGO_ENABLED) $(SAFEGO) build $(DEBUG_GCFLAGS) -tags "$(TAGS)" -ldflags="$(LDFLAGS) $(call stamp,$(VERSION))" -o bin/cloud ./cmd/cloud
	CGO_ENABLED=$(CGO_ENABLED) $(SAFEGO) build -trimpath -ldflags="$(LDFLAGS)" -o bin/confine ./cmd/confine
	@echo ">> bin/cloud — $$(CGO_ENABLED=$(CGO_ENABLED) $(SAFEGO) list -deps ./cmd/cloud | wc -l) packages, $$(du -h bin/cloud | cut -f1)"

PLUGIN_BUILD = CGO_ENABLED=$(CGO_ENABLED) $(SAFEGO) build $(if $(filter 1,$(DEBUG)),,-trimpath) $(DEBUG_GCFLAGS) -tags "$(TAGS)" -ldflags="$(LDFLAGS)" -o bin/

apps: ## Compile all plugin binaries into ./bin.
	@mkdir -p bin
	$(PLUGIN_BUILD) $(addprefix ./plugin/,$(APPS))
	@echo ">> apps: $(words $(APPS)) binaries in ./bin ($$(du -sh bin | cut -f1))"

ship: build apps ## Compile host and all plugin binaries into ./bin.
	@echo ">> ship: cloud + $(words $(APPS)) per-app plugins in ./bin ($$(du -sh bin | cut -f1))"

plugin: ## Compile one plugin binary (APP=iam).
	@test -n "$(APP)" || { echo "usage: make plugin APP=<name>"; echo "apps: $(APPS)"; exit 1; }
	@echo "$(APPS)" | tr ' ' '\n' | grep -qx "$(APP)" || { echo "no app named $(APP) in manifest/apps.go"; exit 1; }
	@mkdir -p bin
	$(PLUGIN_BUILD) ./plugin/$(APP)

derive: ## Derive code, clients, specs, catalogs, and closure witness from source.
	$(SAFEGO) run ./plugin/gen-app-cmds
	$(SAFEGO) run ./client/gen
	@$(MAKE) --no-print-directory documents

hanzo: ## Compile control CLI into ./bin.
	@mkdir -p bin
	CGO_ENABLED=$(CGO_ENABLED) $(SAFEGO) build -ldflags="$(LDFLAGS) -X main.version=$(VERSION)" -o bin/$@ ./cmd/$@

##@ Invariants

# gate NAME COMMAND...: every gate runs; SUMMARY reports the failures.
override GATE = failed=""; ran=0; gate() { n=$$1; shift; echo "== $$n"; ran=$$((ran+1)); "$$@" || failed="$$failed $$n"; }
override SUMMARY = if [ -n "$$failed" ]; then echo "$@: $$ran gates ran; FAILED:$$failed" >&2; exit 1; fi; echo "$@: all $$ran gates passed"
# Tests carry CLOUD_TEST_RUN; processes that still carry it afterwards are stopped.
override TRACKED = mark="CLOUD_TEST_RUN=$$$$-$$(date +%s)"; \
    stray() { for p in $$(ps axeww -o pid=,command= 2>/dev/null | grep -E "$$mark( |$$)" | awk '{print $$1}'); do \
      [ "$$p" = "$$$$" ] || { kill "$$p" 2>/dev/null && echo "stopped a process the tests left: pid $$p"; }; done; return 0; }; \
    trap 'exit 130' INT TERM
CLOSURE          = $(SAFEGO) run ./cmd/closure -describable="$(DESCRIBABLE)"
ZIPDOC           = env GO="$(SAFEGO)" sh mk/zipdoc.sh check
# $(MAKE) spelled in a recipe line would run that line under make -n.
override SELF = $(MAKE)

guards: ## Prove sandbox isolation invariants hold under override attempts (stubs).
	@MAKE="$(SELF)" sh mk/guards.sh

credentials: ## Prove credential isolation restricts Factory tokens to CLI helper (stubs).
	@[ "$(origin GIT_CONFIG_KEY_0)" = file ] || { echo "skip credentials: the caller set GIT_CONFIG_COUNT"; exit 0; }; \
	  set -eu; dir=$$(mktemp -d); trap 'rm -rf "$$dir"' EXIT; \
	  printf '#!/bin/sh\necho username=stub\necho password=stub-token\n' > "$$dir/hanzo"; \
	  printf '#!/bin/sh\ntouch "%s/leaked"\n' "$$dir" > "$$dir/other"; chmod +x "$$dir/hanzo" "$$dir/other"; \
	  printf '[credential]\n\thelper = !%s/other\n[credential "%s"]\n\thelper = !%s/other\n' "$$dir" "$(FACTORY)" "$$dir" > "$$dir/gitconfig"; \
	  export HOME="$$dir" XDG_CONFIG_HOME="$$dir" GIT_CONFIG_GLOBAL="$$dir/gitconfig" GIT_CONFIG_NOSYSTEM=1 GIT_TERMINAL_PROMPT=0 GIT_CONFIG_VALUE_2="!$$dir/hanzo"; \
	  cd "$$dir"; got=$$(printf 'url=%s/%s\n\n' "$(FACTORY)" "$(FACTORY_MODULE)" | git credential fill); \
	  printf '%s\n\n' "$$got" | git credential approve; \
	  printf '%s\n\n' "$$got" | git credential reject; \
	  case "$$got" in *password=stub-token*) ;; *) echo "FAIL: the CLI helper was not asked" >&2; exit 1 ;; esac; \
	  [ ! -e leaked ] || { echo "FAIL: another credential helper saw the Factory token" >&2; exit 1; }; \
	  echo "ok credentials"

# CI also runs generated-current, host-is-light, oss-proxy-build, race and perf steps.
test: ## Execute all local invariant proofs, unit tests, license, and egress checks.
	@$(GATE); $(TRACKED); trap stray EXIT; \
	  gate guards $(SELF) --no-print-directory guards; \
	  gate credentials $(SELF) --no-print-directory credentials; \
	  gate closure $(CLOSURE); \
	  gate prose $(ZIPDOC); \
	  gate tests $(NOKEYS) "$$mark" $(TEST_ENV) CGO_ENABLED=$(CGO_ENABLED) $(GO) test -tags "$(TEST_TAGS)" ./...; \
	  gate license env CGO_ENABLED=0 $(SAFEGO) run ./cmd/license ./cmd/cloud ./plugin/...; \
	  gate egress env CGO_ENABLED=0 $(SAFEGO) run ./cmd/egress; \
	  $(SUMMARY)

ci: ## Reproduce full CI pipeline locally (CLOUD_TEST_SQL_DSN, WRITE=1).
	@set -eu; dir=$$(mktemp -d); $(TRACKED); trap 'stray; rm -rf "$$dir"' EXIT; \
	  awk -v dir="$$dir" '/^test:/{t=1;next} /^[^ #]/{t=0} !t{next} /^  - name:/{f=sprintf("%s/%02d-%s.sh",dir,++n,$$3); r=0; next} /^    run: \|/{r=1;next} r{sub(/^      /,""); print > f}' hanzo.yml; \
	  echo "ci runs these steps of hanzo.yml:"; \
	  for s in "$$dir"/*.sh; do n=$${s##*/[0-9][0-9]-}; n=$${n%.sh}; case $$n in \
	      oss-proxy-build) what="fetches modules into your Go module cache, then builds and vets every package" ;; \
	      generated-current) what="regenerates sources, in a temporary copy unless WRITE=1" ;; \
	      perf-regression-gate) what="needs PostgreSQL in CLOUD_TEST_SQL_DSN; installs and downloads nothing" ;; \
	      *) what="builds and tests" ;; esac; echo "  $$n: $$what"; done; \
	  failed=""; ran=0; for s in "$$dir"/*.sh; do n=$${s##*/[0-9][0-9]-}; n=$${n%.sh}; echo "== $$n"; ran=$$((ran+1)); case $$n in \
	      perf-regression-gate) \
	        if [ -n "$${CLOUD_TEST_SQL_DSN:-}" ]; then $(NOKEYS) "$$mark" GOWORK=off bash scripts/perf-gate.sh --out "$$dir/perf-gate-receipt.json"; \
	        else echo "refused: needs PostgreSQL; install it yourself and set CLOUD_TEST_SQL_DSN, or run this gate in CI" >&2; false; fi ;; \
	      generated-current) \
	        if [ "$(WRITE)" = 1 ]; then $(NOKEYS) "$$mark" bash "$$s"; else \
	          mkdir "$$dir/copy" && git ls-files -z -co --exclude-standard | tar --null -T - -cf - | tar -xf - -C "$$dir/copy" \
	            && ( cd "$$dir/copy" && git init -q && git add -A -f && git -c user.name=ci -c user.email=ci@localhost -c core.hooksPath=/dev/null -c commit.gpgsign=false commit -qm copy && $(NOKEYS) "$$mark" bash "$$s" ); fi ;; \
	      *) $(NOKEYS) "$$mark" bash "$$s" ;; esac || failed="$$failed $$n"; done; \
	  $(SUMMARY)

lint: prose ## Run static analyzer (go vet) and source prose verification.
	CGO_ENABLED=$(CGO_ENABLED) $(SAFEGO) vet -tags "$(TEST_TAGS)" ./...

prose: ## Verify lifted doc prose matches annotated source declarations.
	@$(ZIPDOC)
	@echo ">> prose: every lifted file matches its source"

closure: ## Verify dependency graph closure matches emitted specification witness.
	@$(CLOSURE)

compose: ## Boot every plugin in isolation and prove route graph composition.
	@$(GUARD)
	@$(NOKEYS) $(MAKE) --no-print-directory apps
	@rm -rf $(COMPOSE_DIR) && mkdir -p $(COMPOSE_DIR)/home && chmod 700 $(COMPOSE_DIR)/home
	@set -- O11Y_PROBES=false CLOUD_CONSOLE_SITE=off CLOUD_IAM_ISSUER=http://127.0.0.1:9 CLOUD_OIDC_DISCOVERY=http://127.0.0.1:9/.well-known/openid-configuration CLOUD_AI_BASE_URL=http://127.0.0.1:9/v1; $(ALLOWED); set -- "$$@" $(SANDBOX) HOME="$$(pwd -P)/$(COMPOSE_DIR)/home"; \
	envfile="$$(pwd -P)/$(COMPOSE_DIR)/env"; trap '/bin/rm -f "$$envfile"' EXIT; $(WRITE_ENV); \
	printf '%s\n' $(APPS) | env -i /bin/sh -c '$(LAUNCH)' launch "$$envfile" xargs -P$(COMPOSE_JOBS) -n1 sh -c '\
	  a=$$0; d=$(COMPOSE_DIR)/$$0; mkdir -p $$d/rt; \
	  out=$$(CLOUD_DATA_DIR=$$d ZIP_RUNTIME_DIR=$$d/rt \
	         CLOUD_LISTEN=:0 CLOUD_ZAP_LISTEN=:0 \
	         CLOUD_HEALTH_LISTEN=:0 CLOUD_ADMIN_LISTEN=:0 \
	         timeout 25 ./bin/$$a 2>&1); rc=$$?; \
	  if printf "%s" "$$out" | grep -q "does not compose"; then \
	    { echo "PANIC $$a"; printf "%s\n" "$$out" | grep -E "zip: (the group|GET|POST|PUT|PATCH|DELETE)" | sed "s/^/    /" | head -4; } > $$d.fail; \
	  elif [ $$rc -ne 124 ]; then \
	    echo "DIED  $$a (rc=$$rc): $$(printf "%s" "$$out" | tail -1 | cut -c1-140)" > $$d.fail; \
	  fi'
	@set -- $(COMPOSE_DIR)/*.fail; \
	if [ -e "$$1" ]; then cat $(COMPOSE_DIR)/*.fail; n=$$(ls $(COMPOSE_DIR)/*.fail | wc -l); \
	  rm -rf $(COMPOSE_DIR); echo ">> compose FAILED: $$n of $(words $(APPS)) apps"; exit 1; \
	else rm -rf $(COMPOSE_DIR); echo ">> compose: $(words $(APPS)) apps boot"; fi

tidy: ## Run go mod tidy and verify.
	GOPROXY=https://proxy.golang.org,direct GOSUMDB=sum.golang.org $(SAFEGO) mod tidy
	$(SAFEGO) mod verify

##@ Image and local VM runtime

# `hanzo cloud up --local` runs this image (hanzo.config.json).
LOCAL_ARCH          ?= $(shell cd / && GOTOOLCHAIN=local $(SAFEGO) env GOHOSTARCH 2>/dev/null)
override LOCAL_DIR  := bin/local
LOCAL_BIN           := $(LOCAL_DIR)/linux-$(LOCAL_ARCH)
LOCAL_IMAGE         := $(LOCAL_DIR)/image
LOCAL_RUNTIME       := $(LOCAL_DIR)/runtime-$(LOCAL_ARCH).oci.tar
LOCAL_RUNTIME_STAMP := $(LOCAL_DIR)/.runtime-$(LOCAL_ARCH).stamp
LOCAL_TREE_STAMP    := $(LOCAL_DIR)/.tree-$(LOCAL_ARCH).stamp
LOCAL_PACK          := $(LOCAL_DIR)/pack
LOCAL_NAME          ?= hanzo.local/hanzoai/cloud
LOCAL_ALPINE_BASE   ?= docker.io/library/alpine:3.22@sha256:14358309a308569c32bdc37e2e0e9694be33a9d99e68afb0f5ff33cc1f695dce
LOCAL_VERSION       ?= v0.0.0-local.g$(shell git rev-parse --short=12 HEAD 2>/dev/null)$(shell git diff --quiet HEAD 2>/dev/null || echo .dirty)
LOCAL_GO             = GOOS=linux GOARCH=$(LOCAL_ARCH) CGO_ENABLED=0 $(SAFEGO) build -trimpath -buildvcs=false -tags "$(TAGS)"

PACK_IMAGE           = ref="$$($(LOCAL_PACK) -base $(LOCAL_RUNTIME) -bin $(LOCAL_BIN) -out $(LOCAL_IMAGE) -name $(LOCAL_NAME) -version $(LOCAL_VERSION) -revision $(REVISION))"; printf '%s\n' "$$ref" > $(LOCAL_IMAGE)/.ref

# Rebuilt only when the Dockerfile's runtime stages change.
$(LOCAL_RUNTIME_STAMP): Dockerfile
	@mkdir -p $(LOCAL_DIR)
	@set -eu; \
	  want="$$( { printf '%s\n' "$(LOCAL_ALPINE_BASE)"; awk '/^FROM .* AS rootfs$$/{p=1} p{print} /^COPY --link --from=shimmed/{exit}' Dockerfile; } | openssl dgst -sha256 | awk '{print $$NF}')-$(LOCAL_ARCH)"; \
	  if [ "$$want" != "$$(cat $@ 2>/dev/null || true)" ] || [ ! -s "$(LOCAL_RUNTIME)" ]; then \
	    echo ">> the runtime image (the Dockerfile's runtime target, once per runtime rootfs)"; \
	    rm -f $(LOCAL_RUNTIME).tmp; \
	    $(NOKEYS) $(HANZO_CLOUD) build --target runtime --platform linux/$(LOCAL_ARCH) --build-arg ALPINE_BASE="$(LOCAL_ALPINE_BASE)" --memory 2048 --disk-size 8192 -o $(LOCAL_RUNTIME).tmp . || { rm -f $(LOCAL_RUNTIME).tmp; exit 1; }; \
	    mv $(LOCAL_RUNTIME).tmp $(LOCAL_RUNTIME); \
	  fi; \
	  printf '%s\n' "$$want" > $@

$(LOCAL_RUNTIME): $(LOCAL_RUNTIME_STAMP)
	@test -s $@ || { rm -f $(LOCAL_RUNTIME_STAMP); $(MAKE) --no-print-directory $(LOCAL_RUNTIME_STAMP); }

$(LOCAL_PACK): cmd/pack/main.go cmd/pack/layout.go go.mod
	@mkdir -p $(LOCAL_DIR)
	@CGO_ENABLED=0 $(SAFEGO) build -trimpath -ldflags="-s -w" -o $@ ./cmd/pack

image: $(LOCAL_RUNTIME) $(LOCAL_PACK) ## Assemble immutable local OCI image from this checkout.
	@mkdir -p $(LOCAL_BIN)
	@set -eu; \
	  if [ -n "$(APP)" ] && [ -f "$(LOCAL_BIN)/.fleet" ]; then \
	    echo "$(APPS)" | tr ' ' '\n' | grep -qx "$(APP)" || { echo "no app named $(APP) — check 'make plugin'" >&2; exit 1; }; \
	    rm -f $(LOCAL_TREE_STAMP); \
	    echo ">> fast local build: cloud + $(APP)"; \
	    $(LOCAL_GO) -ldflags="$(LDFLAGS) $(call stamp,$(LOCAL_VERSION))" -o $(LOCAL_BIN)/cloud ./cmd/cloud; \
	    $(LOCAL_GO) -ldflags="$(LDFLAGS)" -o $(LOCAL_BIN)/ ./cmd/confine; \
	    rm -f "$(LOCAL_BIN)/$(APP)"; \
	    $(LOCAL_GO) -ldflags="$(LDFLAGS)" -o $(LOCAL_BIN)/ ./plugin/$(APP); \
	    $(PACK_IMAGE); \
	    printf '%s\n' "$$ref"; \
	    exit 0; \
	  fi; \
	  sig="$$( { \
	    git rev-parse HEAD 2>/dev/null || echo no-git; \
	    printf 'ver=%s rev=%s tags=%s ld=%s fleet=%s\n' "$(LOCAL_VERSION)" "$(REVISION)" "$(TAGS)" "$(LDFLAGS)" "$(PACK)"; \
	    openssl dgst -sha256 $(LOCAL_PACK) $(LOCAL_RUNTIME_STAMP) 2>/dev/null || true; \
	    git diff HEAD --binary 2>/dev/null | openssl dgst -sha256; \
	    git ls-files --others --exclude-standard 2>/dev/null | LC_ALL=C sort | while IFS= read -r f; do [ -f "$$f" ] && openssl dgst -sha256 "$$f"; done; \
	  } | openssl dgst -sha256 | awk '{print $$NF}' )"; \
	  if [ -z "$(APP)" ] && [ "$$sig" = "$$(cat $(LOCAL_TREE_STAMP) 2>/dev/null || true)" ] && [ -f "$(LOCAL_BIN)/.fleet" ] && [ -f "$(LOCAL_IMAGE)/index.json" ]; then \
	    cat $(LOCAL_IMAGE)/.ref 2>/dev/null || true; \
	    exit 0; \
	  fi; \
	  rm -rf "$(LOCAL_BIN)" && mkdir -p "$(LOCAL_BIN)"; \
	  $(LOCAL_GO) -ldflags="$(LDFLAGS) $(call stamp,$(LOCAL_VERSION))" -o $(LOCAL_BIN)/cloud ./cmd/cloud; \
	  $(LOCAL_GO) -ldflags="$(LDFLAGS)" -o $(LOCAL_BIN)/ ./cmd/kmsfetch ./cmd/confine ./plugin/smoke; \
	  $(SAFEGO) run ./cmd/fleet -group core -goos linux -goarch "$(LOCAL_ARCH)" -cgo 0 -tags "$(TAGS)" -ldflags="$(LDFLAGS)" -o "$(LOCAL_BIN)/core" -links "$(LOCAL_BIN)"; \
	  if [ "$(PACK)" = "full" ]; then \
	    $(SAFEGO) run ./cmd/fleet -group ext -goos linux -goarch "$(LOCAL_ARCH)" -cgo 0 -tags "$(TAGS)" -ldflags="$(LDFLAGS)" -o "$(LOCAL_BIN)/ext" -links "$(LOCAL_BIN)"; \
	  fi; \
	  if [ -s sdk/pin/plugins.lock ]; then cp sdk/pin/plugins.lock "$(LOCAL_BIN)/plugins.lock"; fi; \
	  touch $(LOCAL_BIN)/.fleet; \
	  $(PACK_IMAGE); \
	  printf '%s\n' "$$sig" > $(LOCAL_TREE_STAMP); \
	  printf '%s\n' "$$ref"

host: ## Verify host virtualization prerequisites (KVM, hypervisor binary).
	@./scripts/vm-host.sh check

hypervisor: ## Install pinned hypervisor binary into ~/.local/bin.
	@./scripts/vm-host.sh install

##@ Workspace

env: ## Write local-dev OAuth secrets from KMS to .env.
	@set -eu; \
	  git check-ignore -q .env || { echo "refusing: git does not ignore .env, and this repository is public" >&2; exit 1; }; \
	  umask 077; \
	  tmp=".env.tmp.$$$$"; \
	  err=".env.err.$$$$"; \
	  trap 'rm -f "$$tmp" "$$err"' EXIT; \
	  : > "$$tmp"; \
	  fetched=0; \
	  echo "→ Hanzo KMS: org hanzo, path local-dev/*, env dev then prod"; \
	  echo "  cli: $(HANZO) ($$($(HANZO) --version 2>/dev/null || echo 'version unknown'))"; \
	  for key in GITHUB_CLIENT_ID GITHUB_CLIENT_SECRET GITHUB_APP_ID GOOGLE_CLIENT_ID GOOGLE_CLIENT_SECRET; do \
	    val=""; src=""; why=""; \
	    for kenv in dev prod; do \
	      if raw=$$($(HANZO_CLOUD) kms secrets get "local-dev/$$key" --env "$$kenv" --as hanzo 2>"$$err"); then \
	        val=$$(printf '%s' "$$raw" | python3 -c 'import json,sys; d=json.load(sys.stdin); print((d.get("value") or (d.get("secret") or {}).get("value") or (d.get("data") or {}).get("value") or "").strip())' 2>/dev/null || true); \
	        if [ -n "$$val" ]; then src="$$kenv"; break; fi; \
	        why="$$why$$kenv: answer carried no value; "; \
	      else \
	        reason=$$(python3 -c 'import json,re,sys; s=sys.stdin.read().strip(); m=re.search(r"-> (\d+): (\{.*\})", s); print((m.group(1) + " " + (json.loads(m.group(2)).get("detail") or "")).strip() if m else (s.splitlines() or ["no output"])[0])' < "$$err" 2>/dev/null || head -n1 "$$err"); \
	        why="$$why$$kenv: $$reason; "; \
	      fi; \
	    done; \
	    if [ -n "$$val" ]; then \
	      printf '%s=%s\n' "$$key" "$$val" >> "$$tmp"; \
	      fetched=$$((fetched + 1)); \
	      printf '  ✓ %-22s loaded (env %s)\n' "$$key" "$$src"; \
	    else \
	      printf '  ○ %-22s skipped — %s\n' "$$key" "$${why%; }"; \
	    fi; \
	  done; \
	  if [ "$$fetched" -eq 0 ]; then \
	    echo "✗ no key loaded; .env left unchanged"; \
	    echo "  sign in with '$(HANZO) auth login'; list what exists with '$(HANZO_CLOUD) kms secrets list --as hanzo'"; \
	    exit 1; \
	  fi; \
	  chmod 600 "$$tmp"; \
	  mv "$$tmp" .env; \
	  echo "✓ wrote .env (mode 0600, $$fetched key(s) loaded)"

hooks: ## Turn on the public-repo push guard.
	git config core.hooksPath .githooks
	@echo "pre-push guard active"

clean: ## Remove build artifacts (CONFIRM=data removes .dev state too).
	@if [ "$(CONFIRM)" = data ]; then \
	    if { [ -f .dev/cloud.pid ] && kill -0 "$$(cat .dev/cloud.pid)" 2>/dev/null; }; then echo "refused: .dev/cloud.pid names a running process: make down first" >&2; exit 1; fi; \
	    $(BUSY); for a in "$(UP_LISTEN)" "$(UP_ZAP_LISTEN)" "$(LISTENING)" "$$(cat .dev/cloud.zap 2>/dev/null || echo $(UP_ZAP_LISTEN))"; do \
	      ! busy "$$a" || { echo "refused: something listens on $$a; stop it first" >&2; exit 1; }; done; \
	    [ -z "$$($(HOLDS))" ] || { echo "refused: .dev/data is in use (or this machine cannot tell); stop what holds it" >&2; exit 1; }; \
	    if [ -L .dev ] || { [ -e .dev ] && [ "$$(cd .dev && pwd -P)" != "$$(pwd -P)/.dev" ]; }; then echo "refused: .dev is not a plain folder of this checkout; remove it yourself" >&2; exit 1; fi; \
	  fi
	rm -rf bin dist $(COMPOSE_DIR)
	@if [ "$(CONFIRM)" = data ]; then rm -rf "$$(pwd -P)/.dev"; echo "removed .dev (this copy's data and keys)"; fi

# Compatibility aliases preserved for callers and muscle memory; hidden from `make help`.
gen: derive
test-guards: guards
test-git: credentials
zipdoc-check: prose
closure-check: closure
test-ci: ci
local-image: image
vm-host: host
vm-host-install: hypervisor
