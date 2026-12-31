package iam

// zipdoc lifts the doc comment off each typed op and its In/Out fields into
// zipdoc_gen.go, which is the ONLY way that prose reaches a consumer — Go drops
// comments at compile time. The composed surface carries its own prose from
// github.com/hanzoai/iam (each op's WithSummary/WithTags, which composing copies
// verbatim); the ops THIS package owns are the internal-plane reads of the store
// it holds — the roster (roster_rpc.go), an org's projects (projects_rpc.go) and
// a caller's waitlist state (approval_rpc.go).
//
//go:generate go run zap-proto.io/zip/cmd/zipdoc

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"hanzo.ai/cloud/internal/driver/sqlzap"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/readiness"
	"hanzo.ai/cloud/sdk/spec"
	"zap-proto.io/zip"

	luxlog "lux.network/log"

	"hanzo.ai/cek"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/brand"
	"hanzo.ai/cloud/sdk/locus"
	cloudzt "hanzo.ai/cloud/sdk/zt"
	iamstore "hanzo.ai/iam/pkg/store"
	iamserver "hanzo.ai/iam/server"
	"hanzo.ai/namespace"
	"hanzo.ai/orm"
	ormdb "hanzo.ai/orm/db"
)

func init() {
	spec.Open("/v1/iam/health", http.MethodGet)
	ormdb.RegisterZTDialer(cloudzt.DialContext)
}

// Prefixes are the canonical absolute prefixes the IAM identity surface owns — this
// subsystem's own list, and what the light host's router is told to hand over.
// Everything outside them belongs to cloud, so the console catch-all keeps serving the
// SPA. The registration itself does not read this list: composing IAM's App registers
// exactly the patterns IAM declares, which is narrower and cannot drift from them.
//
// The host has a SECOND list and that is deliberate, the same split apps/commerce
// documents: manifest.Apps' iam row states what the light host's ROUTER may hand this
// binary (manifest/apps.go), while this states what the binary itself serves and
// fail-closes. Importing one into the other would re-fatten the host, which links
// manifest and zip and nothing else. They are not required to be equal, and today are
// not: the router does not name /.well-known, which manifest/router_test.go records in
// its `unreachable` ledger.
//
// The bare /healthz is deliberately excluded — it is a shared-liveness path, not an
// auth surface, so 503-ing it would mask the binary's own health rather than an
// identity outage. It is also why iam2 must not be co-mingled: iam2 serves its OWN
// /healthz, which silently took over the shared binary's.
var Prefixes = []string{
	"/v1/iam",      // OIDC/OAuth2 + entity CRUD + the legacy verb-alias compat layer
	"/login/oauth", // browser authorize surface (the /v1/iam/oauth/authorize 302 target)
}

// embeddedDB is the orm.DB Mount opens for the embedded IAM store, published to
// sibling subsystems via DB(). nil until a successful Mount (or background
// recovery) — the same lifecycle the retired iam-v1 object store's package-global
// ormer had, so in-process readers guard a nil DB the way they used to guard a
// nil ormer.
var (
	liveDB         swappableDB
	embeddedMu     sync.Mutex
	embeddedConn   *sql.DB
	pendingDB      orm.DB
	pendingConn    *sql.DB
	embeddedErrMu  sync.RWMutex
	embeddedErrMsg string

	recoveryMu      sync.Mutex
	recoveryCancel  context.CancelFunc
	recoveryDone    chan struct{}
	recoveryWake    chan struct{}
	recoveryInitial = time.Second
	recoveryMax     = 15 * time.Second

	// signingVerify is the boot signing verification hook; tests may wrap it to
	// simulate transient timeouts and verify automatic self-healing.
	signingVerify = verifySigningFast
)

// iamHealthOut is the live readiness payload of GET /v1/iam/health.
type iamHealthOut struct {
	// Service names the subsystem answering, `iam`.
	Service string `json:"service"`
	// Status is `ok` when the identity store is live and `degraded` otherwise.
	Status string `json:"status"`
	// Ready is whether identity requests will be served rather than refused 503.
	Ready bool `json:"ready"`
	// Code is `iam_no_store` when no identity store is open.
	Code string `json:"code,omitempty"`
	// Error states why the identity store is unavailable; absent when ready.
	Error string `json:"error,omitempty"`
}

func (h *iamHealthOut) StatusCode() int {
	if h.Ready {
		return http.StatusOK
	}
	return http.StatusServiceUnavailable
}

func setDegradedReason(err error) {
	embeddedErrMu.Lock()
	if err == nil {
		embeddedErrMsg = ""
	} else {
		embeddedErrMsg = err.Error()
	}
	embeddedErrMu.Unlock()
	if err != nil {
		readiness.Degraded("iam", err)
	} else {
		readiness.Clear("iam")
	}
}

// iamHealthOp reports whether this replica holds a live identity store and can
// answer IAM requests. Returns 200 when ready and 503 iam_no_store otherwise so
// probes never route live auth traffic to a storeless replica.
func iamHealthOp(ctx context.Context, _ *cloud.Unit) (*iamHealthOut, error) {
	if DB() != nil {
		if reason := readiness.CheckVitalProbe(ctx, "iam"); reason != "" {
			return &iamHealthOut{
				Service: "iam",
				Status:  "degraded",
				Ready:   false,
				Code:    "iam_store_unhealthy",
				Error:   reason,
			}, nil
		}
		return &iamHealthOut{Service: "iam", Status: "ok", Ready: true}, nil
	}
	embeddedErrMu.RLock()
	reason := embeddedErrMsg
	embeddedErrMu.RUnlock()
	if reason == "" {
		reason = "iam has no identity store open"
	}
	return &iamHealthOut{
		Service: "iam",
		Status:  "degraded",
		Ready:   false,
		Code:    "iam_no_store",
		Error:   reason,
	}, nil
}

// probeIAMStore executes a cheap bounded primary-key read against the IAM
// store to verify live end-to-end DB connectivity across both SQLite and
// hanzoai/sql (ZAP) backends. Not-found proves the query reached the store.
func probeIAMStore(ctx context.Context, db orm.DB) error {
	if db == nil {
		return errors.New("iam store not open")
	}
	var probe struct{}
	err := db.Get(sqlzap.WithReadOnlyProbe(ctx), db.NewKey("cert", "__readyz_probe__", 0, nil), &probe)
	if err == nil || orm.IsNotFound(err) {
		return nil
	}
	return fmt.Errorf("iam store probe: %w", err)
}

// DB returns the embedded IAM store's orm.DB for in-process readers (clients/platform,
// clients/deploy) that reflect the IAM-owned Project resource via
// github.com/hanzoai/iam/pkg/store. It is nil until Mount has run (IAM not enabled, or
// a boot failure that fail-closed the subsystem); callers MUST nil-guard and degrade to
// 503 rather than dereference it.
func DB() orm.DB { return liveDB.load() }

func setEmbeddedDB(db orm.DB) { liveDB.store(db) }

func stopRecovery() {
	recoveryMu.Lock()
	cancel := recoveryCancel
	done := recoveryDone
	recoveryCancel = nil
	recoveryDone = nil
	recoveryWake = nil
	recoveryMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func triggerRecovery() {
	recoveryMu.Lock()
	wake := recoveryWake
	recoveryMu.Unlock()
	if wake != nil {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

func iamGateMiddleware(dyn *swappableDB) zip.Handler {
	return func(c *zip.Ctx) error {
		if p := c.Path(); p == "/v1/iam/health" || p == setupPath {
			return c.Continue()
		}
		if dyn.load() != nil {
			return c.Continue()
		}
		triggerRecovery()
		c.SetHeader("Retry-After", "5")
		return c.JSON(http.StatusServiceUnavailable, map[string]any{
			"status": http.StatusServiceUnavailable,
			"code":   "iam_no_store",
			"error":  "iam has no identity store open, so no identity request can be answered",
		})
	}
}

// Shutdown releases the embedded IAM store. Idempotent.
//
// WHICHEVER HANDLE THIS PACKAGE OPENED is the one it has to close. On the file backend
// that is the CONNECTION, not the orm.DB: the ORM borrows a handle it did not open, so
// its Close is a no-op and closing it would leave the file open with the process gone —
// which on a keyed store is how a WAL is left behind unmerged. On a server backend there
// is no connection here at all and the ORM owns the pool, so the orm.DB closes it.
func Shutdown() error {
	stopRecovery()
	readiness.UnregisterVitalProbe("iam")
	closeAllGroupStores()
	embeddedMu.Lock()
	db := liveDB.load()
	liveDB.store(nil)
	conn := embeddedConn
	embeddedConn = nil
	pDB, pConn := pendingDB, pendingConn
	pendingDB, pendingConn = nil, nil
	embeddedMu.Unlock()

	var firstErr error
	closePair := func(d orm.DB, c *sql.DB) {
		if c != nil {
			if err := c.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
			return
		}
		if d != nil {
			if err := d.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	closePair(db, conn)
	if pDB != db || pConn != conn {
		closePair(pDB, pConn)
	}
	return firstErr
}

// Mount opens IAM's embedded store, seeds config from the same init_data.json the
// deployment provides (non-fatal), and registers the whole IAM v2 surface at the
// prefixes identity owns (Prefixes). Called once by cloud.UseAll when "iam" is
// enabled.
func Use(app cloud.Router, deps cloud.Deps) error {
	// The identity store lives here, so every read of it is published here.
	exposeRoster()
	exposeProjects()
	exposeRoles()
	exposeMembers()
	exposeApproval()
	exposeEmail()
	exposeDirectory()
	exposeSubject()
	exposeOrg()
	exposeOrigins()
	exposeStanding()
	exposeGitHub()
	exposeSelf()
	exposeVoided()
	exposeRunner()

	log := luxlog.Default().New("subsystem", "iam")

	// The brand map is derived from the registry rather than written down: it was a
	// thirteen-entry blob duplicated in two deployment files, so a new brand was
	// three edits away from minting under another brand's issuer. An operator who
	// pins one still wins.
	//
	// Only beside a pinned default. IAM refuses a map with no IAM_ISSUER (an unknown
	// host would have no issuer to fall back to), so deriving one where none is
	// pinned turned a boot that had opted into host-relative issuers
	// (IAM_DEV_HOST_RELATIVE, the loopback `make up`) into 503 on every identity
	// address. With no default and no opt-in IAM still refuses, map or not.
	if env.Or("IAM_ISSUER_MAP", "") == "" && env.Or("IAM_ISSUER", "") != "" {
		if b, err := json.Marshal(brand.IssuerByHost()); err == nil {
			_ = os.Setenv("IAM_ISSUER_MAP", string(b))
		}
	}

	dir, initDataPath := paths(deps)

	// A store that will not open is LOUD and does not change the route table. IAM's
	// own App refuses every request 503 when it is handed no store (iamserver.NewApp),
	// so the addresses this process serves are the ones IAM declares either way —
	// which is what keeps the published document, the MCP tool list, the SDKs and the
	// CLI from depending on whether a volume happened to be mounted.
	stopRecovery()
	setDegradedReason(nil)
	// Keep serving liveness while excluding this replica from traffic.
	// Successful activation replaces this probe and its cached result.
	readiness.RegisterVitalProbe("iam", readiness.DefaultVitalProbeTTL, func(context.Context) error {
		return errors.New("IAM activation pending")
	})
	liveDB.store(nil)
	embeddedMu.Lock()
	embeddedConn = nil
	pendingDB = nil
	pendingConn = nil
	embeddedMu.Unlock()

	// Bind the transport that carries a verification code to a person (sender.go).
	bindDelivery(log)
	// The beta site gate: bind the flag source IAM cannot import. With no flags
	// app reachable the gate still answers, and IAM takes the error as a refusal.
	bindBetaGate()
	// The books IAM cannot read: a stranded account is founded its org only once the
	// ledger holds nothing for it.
	bindLedger()
	iamserver.SetIdentifierAdmit(admitIdentifier)

	// Per-mount swappableDB gives each Use() its own orm.DB identity so
	// hanzoai/iam's per-DB store cache never cross-contaminates across mounts
	// while still supporting atomic promotion from degraded 503 to live 200.
	dynDB := &swappableDB{}

	activate := func(ctx context.Context) error {
		embeddedMu.Lock()
		db, conn := pendingDB, pendingConn
		embeddedMu.Unlock()

		if db == nil {
			var err error
			db, conn, err = openStore(dir)
			if err != nil {
				return err
			}
			if conn != nil && !locus.BootMigrateDisabled() {
				if took, ierr := ensureIndexes(ctx, conn); ierr != nil {
					log.Warn("iam store indexes not built; lookups scan", "err", ierr, "took", took)
				} else if took > 0 {
					log.Info("iam store indexes ready", "took", took)
				}
			}
			db = WrapDirectoryTracker(db)
			embeddedMu.Lock()
			pendingDB, pendingConn = db, conn
			embeddedMu.Unlock()
		}

		// Seed is skipped when CLOUD_SKIP_BOOT_MIGRATE is set (stateless serving
		// replicas perform zero boot mutations; `/cloud migrate` handles seeding).
		if !locus.BootMigrateDisabled() {
			if sum, serr := iamserver.Seed(ctx, db, initDataPath); serr != nil {
				log.Warn("iam seed skipped (non-fatal)", "err", serr, "init_data", initDataPath)
			} else if sum != nil {
				log.Info("iam seed applied", "created", sum.Created, "skipped", sum.Skipped, "init_data", initDataPath)
			}
		}

		// Verify signing certs and private key material in 2 parallel queries
		// (1 RTT) instead of 50+ sequential store round-trips.
		if serr := signingVerify(ctx, db); serr != nil {
			return serr
		}
		if ierr := iamserver.RequireIssuer(); ierr != nil {
			return ierr
		}
		if err := ensureSetupToken(ctx, db, dir); err != nil {
			log.Warn("iam first-boot setup token check failed", "err", err)
		}

		embeddedMu.Lock()
		embeddedConn = conn
		pendingDB, pendingConn = nil, nil
		dynDB.store(db)
		liveDB.store(db)
		embeddedMu.Unlock()
		probeDB := db
		readiness.RegisterVitalProbe("iam", readiness.DefaultVitalProbeTTL, func(pctx context.Context) error {
			return probeIAMStore(pctx, probeDB)
		})

		setDegradedReason(nil)
		return nil
	}

	bootCtx, bootCancel := context.WithTimeout(context.Background(), 15*time.Second)
	bootErr := activate(bootCtx)
	bootCancel()
	if bootErr != nil {
		log.Error("iam degraded at boot — identity answers 503 and will self-heal in background (cloud stays up)",
			"err", bootErr, "store", StorePath(dir))
		setDegradedReason(bootErr)
		startRecovery(log, activate)
	}

	// Real fail-closed health probe (OwnsHealth: true in plugin/iam/main.go).
	app.Get("/v1/iam/health", iamHealthOp, zip.WithStatus(http.StatusOK, http.StatusServiceUnavailable))

	// ONE registration. On a healthy boot, mount iamserver.NewApp(db) directly
	// with zero wrapper overhead. On a degraded boot (e.g. transient signing-key
	// or SQL timeout), mount behind iamGateMiddleware + swappableDB so IAM keeps
	// its full typed route table, answers 503 while degraded, and self-heals to
	// live 200 the instant background or on-demand recovery succeeds.
	host := app
	// An organization's signing keys are kept in KMS (vault.go); without it an
	// organization's cert can be neither created nor used to sign.
	iamserver.UseVault(vault{})
	host.Use(web3Middleware())
	exposeStats(host)
	mountSetup(host, dir)
	mountGroups(host, dir)
	if live := dynDB.load(); live != nil {
		host.Use(iamserver.NewApp(live))
	} else {
		host.Use(zip.H(iamGateMiddleware(dynDB)))
		host.Use(iamserver.NewApp(dynDB))
	}

	log.Info("iam embedded in-process (clean iam-v2, zip-native + hanzoai/orm — iam-v1 retired)", "store", StorePath(dir), "prefixes", Prefixes)
	return nil
}

// startRecovery retries IAM store/signing activation in the background (and on
// demand via triggerRecovery) so a transient boot timeout never wedges a pod
// permanently in 503 on /v1/iam/.well-known/jwks.
func startRecovery(log luxlog.Logger, activate func(context.Context) error) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	wake := make(chan struct{}, 1)
	recoveryMu.Lock()
	recoveryCancel = cancel
	recoveryDone = done
	recoveryWake = wake
	recoveryMu.Unlock()

	initial, maximum := recoveryInitial, recoveryMax
	go func() {
		defer close(done)
		delay := initial
		if delay <= 0 {
			delay = time.Second
		}
		maxDelay := maximum
		if maxDelay < delay {
			maxDelay = delay
		}
		var lastAttempt atomic.Int64
		lastAttempt.Store(time.Now().UnixNano())
		for {
			t := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-wake:
				t.Stop()
				// Rate-limit request-driven wakes so a burst of 503 traffic
				// triggers at most one probe per recoveryInitial interval.
				if since := time.Since(time.Unix(0, lastAttempt.Load())); since < delay {
					rem := delay - since
					rt := time.NewTimer(rem)
					select {
					case <-ctx.Done():
						rt.Stop()
						return
					case <-rt.C:
					}
				}
			case <-t.C:
			}
			lastAttempt.Store(time.Now().UnixNano())
			attemptCtx, attemptCancel := context.WithTimeout(ctx, 15*time.Second)
			err := activate(attemptCtx)
			attemptCancel()
			if err == nil {
				log.Info("iam recovered — signing keys and identity store live")
				return
			}
			setDegradedReason(err)
			if delay < maxDelay {
				delay = min(delay*2, maxDelay)
			}
		}
	}()
}

// dbPath resolves the identity database within a data directory: {dir}/iam/iam.db.
//
// It is IAM's own name for its own file — the standalone iam binary is pointed at
// exactly this with --db. That is the point: ONE file, opened by whichever process is
// serving identity, never copied and never mirrored. Mounting the identity volume at
// {dir}/iam is therefore the whole of what a deployment has to say, and this function
// is the one place the name is spelled.
// StorePath is WHERE THE IDENTITY STORE LIVES under a data directory, named once
// so nobody spells it a second time.
//
// Exported because this process refuses to CREATE the store (see openStore), which
// makes its location something a caller has to be able to ask for rather than
// guess: anything standing a real embedded IAM up — the migrator, a sibling app
// proving it reads the real store and not a stand-in — needs IAM's own opener
// pointed here first. A second copy of this path is the mounting fault openStore
// exists to refuse, written by hand.
func StorePath(dir string) string { return filepath.Join(dir, "iam", "iam.db") }

// storeNamespace and storeSubsystem name the identity store's KEY. The platform
// owns it, under a subsystem nothing else uses, so no other store in the estate
// derives the same key and a volume lifted from this one opens nothing else.
var storeNamespace = namespace.System()

const storeSubsystem = "iam"

// openStore opens THE identity store, encrypted at rest.
//
// IT USED TO OPEN THROUGH cek AND THEN STOPPED, and the reason is the whole shape of
// this function. cek gives a keyed handle, and the argument for one was always sound:
// an identity graph and every credential record readable from a lifted volume is
// exactly the exposure encryption exists to remove. What went wrong was never the
// encryption — it was the ADDRESS. cek.Open derives its own path from the namespace,
// so it opened {DataDir}/orgs/_platform/global.db while every identity in production
// lived in the plain SQLite file at {DataDir}/iam/iam.db. The encrypted store held four
// kilobytes and no users, and asking it for the signing keys returned {"keys":[]}. A
// fully-mounted, completely empty identity service is not a security posture, so the
// keyed open was reverted and the store went back to plaintext at rest.
//
// Both halves are available now, and neither costs the other. cek.OpenAt is cek.Open
// for a store whose LOCATION is settled by a mounted volume rather than by the
// namespace — the same derivation, the same keyed open, at the file that actually
// holds the identities. And cek.Convert makes an existing plaintext database encrypted
// under that key without losing a row: the plaintext stays the source of truth until
// an atomic rename commits, and the rename happens only after the copy reproduces the
// source's schema, per-table row count and per-table content hash, passes
// integrity_check, and re-opens under this exact keyed path. A key that could not open
// the result is caught while the original is still there.
//
// CONVERT RUNS ON EVERY BOOT and is a stat once the store is encrypted. That is
// deliberate: it is not a migration somebody has to remember to run, so a store
// restored from an old backup, or a volume mounted from before this change, is
// encrypted by the act of serving it rather than by a runbook.
//
// ALL OF THAT IS THE FILE BACKEND'S. Point IAM_STORE_BACKEND at a server and there is
// no file here to key: iamstore.Open takes it, the same call IAM's serving binary and
// its migrator make, so the two processes reach one database rather than two formats
// of it. Encryption at rest is then the server's, over the rows it holds.
//
// The ORM is layered over the keyed connection rather than opening its own
// (orm.AdaptSQL): the file's lifecycle — its key, its pragmas, its pool — belongs
// to whoever opened it, and the ORM only manages records inside it. The engine and its
// pragmas are the driver's either way, so this is the same database iam's own opener
// produces, with a key.
//
// The store is still not cloud's to CREATE — see below — and it is now cloud's to
// unlock, because cloud is what holds the master key.
func openStore(dir string) (orm.DB, *sql.DB, error) {
	// REFUSE TO CREATE ONE. This process is pointed at an identity store that
	// already exists — that is the whole shape: one store, pointed at, never
	// converted. iamstore.Open creates the file when it is absent, which is right
	// for the standalone iam (it OWNS the store and must be able to make one) and
	// catastrophic here: if the volume holding it is not mounted, or is mounted
	// somewhere else, or is shadowed by an emptyDir, this would mint a fresh empty
	// database and serve it. Identity would simply be gone — every account absent,
	// /v1/iam/.well-known/jwks answering {"keys":[]} so every token in the fleet
	// fails to verify — and nothing would have failed to say so, because from the
	// code's point of view opening an empty database is a success.
	//
	// An absent store is therefore a FAULT, and the honest answer to a fault is to
	// say so. Mount's caller already knows what to do with that: it hands IAM no
	// store, and IAM answers 503 on every identity address it declares rather than
	// letting one fall through to a catch-all that would answer HTML on an auth
	// path. A loud 503 is recoverable in a minute; a silently empty identity
	// service is not recoverable at all, because by then clients have been told
	// their accounts do not exist.

	// WHICH BACKEND HOLDS IDENTITY. Empty or "sqlite" is the embedded file this
	// has always been; "sql" is hanzoai/sql over ZAP, which is what production
	// should run and what makes the paragraph above stop being true.
	//
	// It is a knob because there is no other way to say it — the backend cannot be
	// derived from anything the process already knows — and it defaults to the
	// behaviour that exists today, so a deployment that sets nothing is unchanged.
	//
	// On "sql" the identity store is not a file on a volume at all: no path and no
	// per-file key, reached identically from every replica.
	//
	// The name and the "is it shared?" question both come from cloud, because
	// Config.Validate asks the SAME question of the SAME variable when it decides
	// whether this deployment may run more than one replica. Spelling the test
	// twice is how the boot check and the opener come to disagree about which
	// backends are local.
	backend := env.Or(cloud.IAMStoreEnv, "")

	if cloud.IAMStoreShared(backend) {
		db, err := openShared(context.Background(), backend, dir)
		if errors.Is(err, errStayed) {
			// The move did not prove the two stores equal, so the file still holds
			// this deployment's identities and is what serves: identity rolled back,
			// and nothing else is to move on while it says so.
			luxlog.Default().Error("iam: the identities STAYED in the file store; "+cloud.IAMStoreEnv+" asks for "+backend+" and is not served", "err", err)
			return openFile(dir)
		}
		if err != nil {
			return nil, nil, err
		}
		// No connection to hand back: there is no local file, so nothing here holds a
		// keyed handle and the ORM owns the pool it opened.
		return db, nil, nil
	}

	if m, ok := movedMark(dir); ok {
		return nil, nil, fmt.Errorf("iam: the identities moved to hanzoai/sql at %s and %s is the copy they left, frozen — serve them from there (%s=sql) or move them back with `/iam copy --reverse`", m.At, StorePath(dir), cloud.IAMStoreEnv)
	}
	return openFile(dir)
}

// SQLAddrEnv names the hanzoai/sql server a shared identity store lives on, as
// sql://host:port or host:port. It is the variable the standalone iam binary reads
// (--sql-addr defaults to it), so the embedded and standalone IAM name one server
// one way. Empty is iam's own default, localhost:9651.
const SQLAddrEnv = "IAM_SQL_ADDR"

// openShared opens the identity store on a shared backend, and MOVES the
// identities there first when this host's file store still holds them.
//
// The cutover is this boot. A file with no mark beside it is the authority, and
// nothing else writes it now: the deployment runs one replica with strategy
// Recreate, and this process has not opened it. So every identity record is copied
// to the backend, records the file does not hold are removed from it (iamstore.Copy
// with prune), and the two are compared record by record (iamstore.Verify). Equal,
// the file is marked moved and the backend serves; it stays on the volume, frozen,
// and openStore refuses to serve it again. Anything else is errStayed: the file is
// still the authority and serves, and the log says why.
//
// A host with no file is a new deployment or one past its move, and the backend
// serves what it holds; init_data seeds an empty one.
func openShared(ctx context.Context, backend, dir string) (orm.DB, error) {
	// The boot that moves the identities reads whole kinds, so it opens the
	// backend without the limit a served store puts on a read.
	_, done := movedMark(dir)
	open := openSQL
	if !done && exists(StorePath(dir)) {
		open = openCopy
	}
	db, err := openSQLWithRetry(ctx, open, backend, env.Or(SQLAddrEnv, ""))
	if err != nil {
		if _, ok := movedMark(dir); !ok && exists(StorePath(dir)) {
			return nil, fmt.Errorf("%w: the %s identity store did not open: %v", errStayed, backend, err)
		}
		return nil, fmt.Errorf("iam: open the %s identity store: %w", backend, err)
	}
	if !exists(StorePath(dir)) {
		return db, nil
	}
	if _, ok := movedMark(dir); ok {
		return db, nil
	}
	if err := moveIn(ctx, dir, db, backend); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// openSQLRetryDelays bounds boot retries when dialing IAM_SQL_ADDR so a replica
// starting alongside a rolling hanzo-sql server recovers instead of permanently
// mounting with db == nil (503 iam_no_store). Package var so unit tests stay fast.
var openSQLRetryDelays = []time.Duration{
	250 * time.Millisecond,
	500 * time.Millisecond,
	1 * time.Second,
	2 * time.Second,
	4 * time.Second,
	5 * time.Second,
	5 * time.Second,
	5 * time.Second,
}

func openSQLWithRetry(ctx context.Context, open func(string, string) (orm.DB, error), backend, addr string) (orm.DB, error) {
	db, err := open(backend, addr)
	if err == nil {
		return db, nil
	}
	for i, delay := range openSQLRetryDelays {
		luxlog.Default().Warn("iam: shared sql store dial failed, retrying",
			"subsystem", "iam", "attempt", i+1, "delay", delay, "err", err)
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, fmt.Errorf("%w (cancelled after %d retries: %v)", err, i+1, ctx.Err())
		case <-t.C:
		}
		db, err = open(backend, addr)
		if err == nil {
			return db, nil
		}
	}
	return nil, err
}

// openSQL opens the shared identity store to serve from, where a read gives up
// after iamstore.ReadTimeout; a test stands in for the server. Stateless serving
// replicas with CLOUD_SKIP_BOOT_MIGRATE set connect directly, without running
// DDL/nameKey Prepare scans on every boot.
//
// When backend == "sql" and IAM_SQL_ADDR uses a Pure-PQ binary ZAP scheme
// (sql+pq://, sql+purepq://, sql+pq+zt://, zap+pq://), this opens directly over
// native binary SQL ZAP opcodes (0x10..0x15 -> 0x1F, zero JSON) instead of
// legacy JSON-in-ZAP frames.
var openSQL = func(backend, addr string) (orm.DB, error) {
	if backend == "sql" && sqlzap.IsZAPDSN(addr) {
		return openBinarySQLZAP(addr, iamstore.ReadTimeout, !locus.BootMigrateDisabled())
	}
	if locus.BootMigrateDisabled() {
		return iamstore.ConnectServing(backend, "", addr)
	}
	return iamstore.Serve(backend, "", addr)
}

// openCopy opens the shared identity store to move the identities into it.
var openCopy = func(backend, addr string) (orm.DB, error) {
	if backend == "sql" && sqlzap.IsZAPDSN(addr) {
		return openBinarySQLZAP(addr, 0, true)
	}
	return iamstore.Open(backend, "", addr)
}

// errStayed is a move that did not happen: the file store still holds the
// identities, and serves them.
var errStayed = errors.New("iam: the identities stayed in the file store")

// movedSuffix names the mark a move leaves beside the file store.
const movedSuffix = ".moved"

// moved is the mark: when the identities moved, and what the comparison found.
type moved struct {
	At      string         `json:"at"`
	Backend string         `json:"backend"`
	Records map[string]int `json:"records"`
}

// movedMark is the mark beside the file store, if there is one.
func movedMark(dir string) (moved, bool) {
	var m moved
	b, err := os.ReadFile(StorePath(dir) + movedSuffix)
	if err != nil {
		return m, false
	}
	if json.Unmarshal(b, &m) != nil || m.At == "" {
		m.At = "an unrecorded time"
	}
	return m, true
}

// moveIn copies every identity record from the file store to shared, proves the
// two equal, and marks the file moved. Any failure before the mark is errStayed.
func moveIn(ctx context.Context, dir string, shared orm.DB, backend string) error {
	file, conn, err := openFile(dir)
	if err != nil {
		return fmt.Errorf("%w: %v", errStayed, err)
	}
	defer conn.Close()
	reports, err := iamstore.Copy(ctx, file, shared, true)
	if err != nil {
		return fmt.Errorf("%w: copy to %s: %v", errStayed, backend, err)
	}
	diffs, err := iamstore.Verify(ctx, file, shared)
	if err != nil {
		return fmt.Errorf("%w: compare with %s: %v", errStayed, backend, err)
	}
	if len(diffs) > 0 {
		d := diffs[0]
		return fmt.Errorf("%w: %d records differ from %s after the copy, first %s %s/%s", errStayed, len(diffs), backend, d.What, d.Kind, d.ID)
	}
	m := moved{At: time.Now().UTC().Format(time.RFC3339), Backend: backend, Records: map[string]int{}}
	for _, r := range reports {
		m.Records[r.Kind] = r.Source
	}
	b, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("%w: %v", errStayed, err)
	}
	if err := writeSynced(StorePath(dir)+movedSuffix, b); err != nil {
		return fmt.Errorf("%w: mark the file store moved: %v", errStayed, err)
	}
	luxlog.Default().Info("iam: the identities moved to "+backend+" and compare equal; the file store is frozen", "records", m.Records)
	return nil
}

// writeSynced writes b to path and makes it durable before returning.
func writeSynced(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// exists reports whether path is there.
func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// present is the identity store's path on this host's volume, or why it is not there.
func present(dir string) (string, error) {
	path := StorePath(dir)
	if _, err := os.Stat(path); err != nil {
		return "", fmt.Errorf("iam: the identity store is not at %s, so this process has nothing to serve — check that the volume holding it is mounted there: %w", path, err)
	}
	return path, nil
}

// openFile opens THE identity store on this host's volume, encrypted at rest, and
// prepares it to serve.
func openFile(dir string) (orm.DB, *sql.DB, error) {
	path, err := present(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && devBootstrapAllowed() {
			if berr := bootstrapDevStore(dir); berr != nil {
				return nil, nil, berr
			}
			path, err = present(dir)
		}
		if err != nil {
			return nil, nil, err
		}
	} else {
		ensureDevSigningKeysEnv(dir)
	}

	// Encrypt it if it is not already. Refusing here rather than opening anyway is
	// the point: a missing or wrong master key must never be the reason the
	// identity graph is served from a plaintext file.
	if err := cek.Convert(storeNamespace, storeSubsystem, path); err != nil {
		return nil, nil, fmt.Errorf("iam: encrypt the identity store at %s: %w", path, err)
	}

	db, conn, err := sealed(dir)
	if err != nil {
		return nil, nil, err
	}
	// Prepared before it serves, as iamstore.Open prepares the stores it opens: a
	// row a case-insensitive lookup cannot see is a name that can be registered
	// twice. Skip on stateless serving replicas with CLOUD_SKIP_BOOT_MIGRATE set.
	if !locus.BootMigrateDisabled() {
		p, err := iamstore.Prepare(context.Background(), db)
		if err != nil {
			_ = conn.Close()
			return nil, nil, fmt.Errorf("iam: prepare the identity store at %s: %w", path, err)
		}
		if p.Keyed > 0 || len(p.Skipped) > 0 {
			luxlog.Default().Info("iam store prepared", "path", path, "keyed", p.Keyed, "skipped", len(p.Skipped))
		}
	}
	if devBootstrapAllowed() {
		if rerr := repairDevStore(context.Background(), db, dir); rerr != nil {
			_ = conn.Close()
			return nil, nil, rerr
		}
	}
	return db, conn, nil
}

// sealed opens the identity store on this host's volume, encrypted at rest, as it
// is: nothing is converted, prepared or otherwise written. A comparison reads it
// this way (iam copy --check); a store that will serve is opened with openFile.
// A missing store is an error here too: opening one creates an empty file, which
// the next boot would serve as an identity store with no one in it.
func sealed(dir string) (orm.DB, *sql.DB, error) {
	path, err := present(dir)
	if err != nil {
		return nil, nil, err
	}
	conn, err := cek.OpenAt(storeNamespace, storeSubsystem, path)
	if err != nil {
		return nil, nil, fmt.Errorf("iam: open store: %w", err)
	}
	db, err := orm.AdaptSQL(conn)
	if err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("iam: layer the ORM over the identity store: %w", err)
	}
	return wrapTxSafe(db), conn, nil
}

// paths derives the data directory IAM's store lives under and its init_data.json
// path from cloud.Deps. DataDir empty falls back to CWD, exactly as the standalone
// iam default does; namespace renders the file's place within it. init_data.json is
// CWD-relative "init_data.json" (the standalone iam conf default), honoring the same
// `initDataFile` env override so a deployment points BOTH the embedded and standalone
// iam at one file (DRY, one source of seed truth).
func paths(deps cloud.Deps) (dir, initDataPath string) {
	dir = cloud.DataDir()
	if dir == "" {
		dir = "."
	}

	initDataPath = env.Or("initDataFile", "")
	if initDataPath == "" {
		initDataPath = "init_data.json"
	}
	return dir, initDataPath
}
