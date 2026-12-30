# Go settings shared by the root Makefile, mk/fleet.mk and mk/plugin.mk.

GO          ?= go

# Build steps get no credential: recipes call SAFEGO, not GO.
override SECRET_NAMES := $(shell env | sed -n 's/^\([A-Za-z_][A-Za-z0-9_]*\)=.*/\1/p' | grep -E 'KEY|SECRET|TOKEN|PASSWORD|PASSWD|CREDENTIAL|DSN' | grep -v -e '^GIT_CONFIG_' -e '^CLOUD_TEST_SQL_DSN$$')
override NOKEYS = env $(addprefix -u ,$(SECRET_NAMES))
override SAFEGO = $(NOKEYS) $(GO)
CGO_ENABLED ?= 0
LDFLAGS     ?= -s -w

# Standalone module: a parent go.work would shadow its replace directives.
export GOWORK := off

# No target reaches a cluster: the platform app acts on any kubeconfig it finds.
override KUBECONFIG := /dev/null
export KUBECONFIG
override KUBERNETES_SERVICE_HOST :=
override KUBERNETES_SERVICE_PORT :=
unexport KUBERNETES_SERVICE_HOST KUBERNETES_SERVICE_PORT

# cgo links through clang, which on some Macs finds no SDK by itself.
ifeq ($(shell uname),Darwin)
export SDKROOT ?= $(shell xcrun --show-sdk-path 2>/dev/null)
endif

# The linker writes gigabytes to TMPDIR; keep it on disk, and make it exist.
export TMPDIR ?= $(HOME)/.cache/go-tmp
TMPDIR_READY := $(shell mkdir -p $(TMPDIR) && echo ok)

# Compilers per build. CI sets GOMAXPROCS to its CPU limit; nproc reports the node's.
NPROC := $(or $(NPROC),$(GOMAXPROCS),$(shell nproc 2>/dev/null || echo 4))
export GOFLAGS ?= -p=$(NPROC)

# Public test keys: stores open only with a master key.
DEV_KMS_KEY := AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=
DEV_CSRF_KEY := ZGV2LWNzcmYta2V5LWZvci10ZXN0cy1vbmx5LTAwMDA=
TEST_ENV     = CLOUD_KMS_MASTER_KEY_REF="$(DEV_KMS_KEY)" CONSOLE_CSRF_KEY="$(DEV_CSRF_KEY)"

# The tags of the shipped build (Dockerfile). Without fts5 and the math
# functions, stores that use them fail to open.
TEST_TAGS ?= sqlite_fts5 sqlite_math_functions
