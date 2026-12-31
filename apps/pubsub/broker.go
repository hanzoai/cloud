package pubsub

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	neturl "net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	luxlog "lux.network/log"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/bus"
	"hanzo.ai/cloud/sdk/env"
	cloudzt "hanzo.ai/cloud/sdk/zt"
	"hanzo.ai/ha"
	psembed "hanzo.ai/pubsub/embed"
	"hanzo.ai/pubsub/quasarha"
	"hanzo.ai/pubsub/server"
	"zap-proto.io/go/transport"
)

const (
	defaultReadyTimeout              = 15 * time.Second
	defaultTLSHandshakeFirstFallback = 500 * time.Millisecond
	defaultPQTLSPath                 = "/etc/hanzo/pq-zap-tls"
	defaultHanzodRPCTimeout          = 3 * time.Second

	// PubSubZAPOnlyEnv skips binding standalone PubSub TCP side-ports
	// (:4222 client, :6222 cluster routes, :8222 monitor, :8223 HA probe) once
	// all clients speak Pure-PQ ZAP (zap://cloud.zt:9653). The embedded
	// JetStream broker stays reachable in-process via InProcessConn() and over
	// :9653 ZAP event-bus opcodes.
	PubSubZAPOnlyEnv = "PUBSUB_ZAP_ONLY"
)

// pubsubEnv returns the trimmed value of key (e.g. "PUBSUB_EMBED") or its
// CLOUD_-prefixed deployment alias (e.g. "CLOUD_PUBSUB_EMBED"), preferring the
// unprefixed key when both are set and falling back to def.
func pubsubEnv(key, def string) string {
	if v := env.First(key, "CLOUD_"+key); v != "" {
		return v
	}
	return def
}

// pubsubPortEnv resolves PUBSUB_PORT while protecting against Kubernetes
// service-link injection (Service/pubsub injects PUBSUB_PORT=tcp://<ip>:4222
// into every pod in the namespace). Explicit CLOUD_PUBSUB_PORT wins over
// PUBSUB_PORT; K8s tcp:// / udp:// service links are ignored.
func pubsubPortEnv() string {
	if v := env.Or("CLOUD_PUBSUB_PORT", ""); v != "" {
		return v
	}
	v := env.Or("PUBSUB_PORT", "")
	if strings.HasPrefix(v, "tcp://") || strings.HasPrefix(v, "udp://") {
		return ""
	}
	return v
}

// pubsubBool parses key or its CLOUD_-prefixed alias as a boolean.
func pubsubBool(key string, def bool) bool {
	switch strings.ToLower(pubsubEnv(key, "")) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}

func pubsubZAPOnly() bool {
	return pubsubBool(PubSubZAPOnlyEnv, false)
}

// pubsubPQTLSEnabled reports whether the embedded broker must enforce Pure-PQ
// mTLS 1.3 (MLKEM1024 + FIPS 204 ML-DSA-65). Explicit PUBSUB_PQ_TLS /
// CLOUD_PUBSUB_PQ_TLS wins; when unset, Pure-PQ TLS defaults to true whenever
// HANZO_ZAP_REQUIRE_PQ=true or a complete Pure-PQ cert bundle is present.
func pubsubPQTLSEnabled() bool {
	if pubsubEnv("PUBSUB_PQ_TLS", "") != "" {
		return pubsubBool("PUBSUB_PQ_TLS", false)
	}
	if env.Bool("HANZO_ZAP_REQUIRE_PQ", false) {
		return true
	}
	return bus.HasPQTLSFiles()
}

// parsePubSubRoutes parses comma-separated PUBSUB_ROUTES entries, accepting
// canonical zap://, alongside pubsub-route://, pubsub+pq://, pubsub+tls://,
// zap+pq://, zap+native+pq://, zap+purepq://, tls://, pubsub://, and legacy
// nats-route:// so manifests never need to write nats-route://. Each route is
// normalized internally for the cluster broker.
func parsePubSubRoutes(routesStr string) []*neturl.URL {
	var normalized []string
	for _, raw := range strings.Split(routesStr, ",") {
		r := strings.TrimSpace(raw)
		if r == "" {
			continue
		}
		if u, err := neturl.Parse(r); err == nil {
			r = normalizeRouteURL(u).String()
		}
		normalized = append(normalized, r)
	}
	if len(normalized) == 0 {
		return nil
	}
	return server.RoutesFromStr(strings.Join(normalized, ","))
}

func normalizeRouteURL(u *neturl.URL) *neturl.URL {
	if u == nil {
		return nil
	}
	cp := *u
	switch strings.ToLower(cp.Scheme) {
	case "zap", "zaps", "pubsub-route", "pubsub+pq", "pubsub+tls", "zap+pq", "zap+native+pq", "zap+purepq", "tls", "pubsub":
		cp.Scheme = "nats-route"
	}
	return &cp
}

// embeddedBroker wraps a running in-process hanzoai/pubsub server (either via
// embed.Open for simple single-node boots, or hanzo.ai/pubsub/server +
// hanzo.ai/pubsub/quasarha for clustered Pure-PQ mTLS 1.3 + Quasar HA boots).
type embeddedBroker struct {
	embedSrv *psembed.Server
	natsSrv  *server.Server
	haSup    *quasarha.Supervisor
	stopHA   func()
	// login is how a clustered broker gives up its seat (seat.go).
	login   *server.User
	zapOnly bool
}

func (b *embeddedBroker) NATS() *server.Server {
	if b == nil {
		return nil
	}
	if b.embedSrv != nil {
		return b.embedSrv.NATS()
	}
	return b.natsSrv
}

func (b *embeddedBroker) ClientURL() string {
	if b == nil || b.zapOnly {
		return ""
	}
	if b.embedSrv != nil {
		return b.embedSrv.ClientURL()
	}
	if b.natsSrv != nil {
		return b.natsSrv.ClientURL()
	}
	return ""
}

func (b *embeddedBroker) Shutdown() {
	if b == nil {
		return
	}
	if b.stopHA != nil {
		b.stopHA()
		b.stopHA = nil
	}
	b.haSup = nil
	if b.embedSrv != nil {
		b.embedSrv.Shutdown()
		b.embedSrv = nil
		return
	}
	if b.natsSrv != nil {
		b.natsSrv.Shutdown()
		b.natsSrv.WaitForShutdown()
		b.natsSrv = nil
	}
}

// shouldEmbed reports whether this cloud process must start an in-process
// hanzoai/pubsub broker.
//
// Precedence:
//  1. Explicit PUBSUB_EMBED / CLOUD_PUBSUB_EMBED ("true"/"false") always wins — so
//     PUBSUB_EMBED=false guarantees no local broker or JetStream store dir
//     even if PUBSUB_CONFIG is present in the pod environment, while
//     CLOUD_PUBSUB_EMBED=true embeds the clustered broker even under
//     CLOUD_STATELESS=true.
//  2. CLOUD_STATELESS=true disables embedding by default (stateless pods ride
//     the remote PubSub cluster and never touch /var/lib/cloud/pubsub).
//  3. Single-node / laptop boots (no PUBSUB_URL) embed by default.
//  4. Multi-pod deployments with PUBSUB_URL opt in via PUBSUB_CONFIG / CLOUD_PUBSUB_CONFIG.
func shouldEmbed() bool {
	if zapdbStreamsBackend() {
		return false
	}
	if pubsubEnv("PUBSUB_EMBED", "") != "" {
		return pubsubBool("PUBSUB_EMBED", false)
	}
	if env.Stateless() {
		return false
	}
	if !bus.Remote() {
		return true
	}
	return pubsubEnv("PUBSUB_CONFIG", "") != ""
}

// needsClusterBroker reports whether advanced production features (config file,
// 3-node JetStream route mesh, Pure-PQ mTLS 1.3, HTTP monitor, or native hanzod
// Quasar HA) are enabled and require configuring hanzo.ai/pubsub/server directly.
func needsClusterBroker() bool {
	if pubsubZAPOnly() {
		return true
	}
	if pubsubEnv("PUBSUB_CONFIG", "") != "" {
		return true
	}
	if pubsubEnv("PUBSUB_CLUSTER_PORT", "") != "" {
		return true
	}
	if pubsubEnv("PUBSUB_ROUTES", "") != "" {
		return true
	}
	if pubsubPQTLSEnabled() {
		return true
	}
	if !env.ZAPOnly() && !env.DisabledValue(pubsubEnv("PUBSUB_HTTP_PORT", "")) {
		return true
	}
	if pubsubBool("PUBSUB_HA_ENABLED", false) {
		return true
	}
	return false
}

type brokerParams struct {
	Host       string
	Port       int
	ServerName string
	StoreDir   string
	MaxPayload int32
}

func openBroker(p brokerParams, log luxlog.Logger) (*embeddedBroker, error) {
	if !needsClusterBroker() {
		if p.Port > 0 {
			if err := claimable(p.Host, p.Port); err != nil {
				return nil, fmt.Errorf("cannot bind %s (fail-closed): %w", net.JoinHostPort(p.Host, strconv.Itoa(p.Port)), err)
			}
		}
		s, err := psembed.Open(psembed.Options{
			Host:       p.Host,
			Port:       p.Port,
			ServerName: p.ServerName,
			StoreDir:   p.StoreDir,
			MaxPayload: p.MaxPayload,
		})
		if err != nil {
			return nil, fmt.Errorf("open embedded server (fail-closed): %w", err)
		}
		return &embeddedBroker{embedSrv: s}, nil
	}
	return openClusterBroker(p, log)
}

func openClusterBroker(p brokerParams, log luxlog.Logger) (*embeddedBroker, error) {
	// Start from a clean server.Options before ProcessConfigFile so directives
	// inside server.conf (such as jetstream.store_dir) never trigger duplicate
	// configuration errors; defaults and explicit env overrides apply afterwards.
	opts := &server.Options{
		NoSigs: true,
	}

	if cfgPath := pubsubEnv("PUBSUB_CONFIG", ""); cfgPath != "" {
		if err := opts.ProcessConfigFile(cfgPath); err != nil {
			return nil, fmt.Errorf("process config %s: %w", cfgPath, err)
		}
	}
	opts.NoSigs = true
	opts.JetStream = true

	// Explicit env overrides win over config file defaults so each pod can bind
	// its own identity, store path, and ports cleanly.
	if v := pubsubEnv("PUBSUB_HOST", ""); v != "" {
		opts.Host = v
	} else if opts.Host == "" {
		opts.Host = cmp.Or(p.Host, "0.0.0.0")
	}
	if pubsubPortEnv() != "" || opts.Port == 0 {
		opts.Port = p.Port
	}
	if v := pubsubEnv("PUBSUB_SERVER_NAME", ""); v != "" {
		opts.ServerName = v
	} else if opts.ServerName == "" || strings.HasPrefix(opts.ServerName, "$") {
		opts.ServerName = p.ServerName
	}
	if pubsubEnv("PUBSUB_STORE_DIR", "") != "" || opts.StoreDir == "" {
		opts.StoreDir = p.StoreDir
	}
	if err := os.MkdirAll(opts.StoreDir, 0o755); err != nil {
		return nil, fmt.Errorf("store dir %s: %w", opts.StoreDir, err)
	}
	if p.MaxPayload > 0 {
		opts.MaxPayload = p.MaxPayload
	} else if opts.MaxPayload == 0 {
		opts.MaxPayload = psembed.DefaultMaxPayload
	}

	zapOnly := pubsubZAPOnly()
	pqEnabled := pubsubPQTLSEnabled()

	// Folded into cloud's unified :9653 ZAP /readyz + /v1/events/health handler.
	// Standalone HTTP monitor (:8222) defaults OFF (port 0) even if configured in
	// server.conf, and is unconditionally disabled whenever CLOUD_ZAP_ONLY /
	// HANZO_ZAP_ONLY, PUBSUB_ZAP_ONLY, or Pure-PQ TLS (PUBSUB_PQ_TLS) is active
	// (zero plaintext JSON HTTP monitoring).
	opts.HTTPPort = 0
	opts.HTTPSPort = 0
	opts.HTTPHost = ""
	if !env.ZAPOnly() && !zapOnly && !pqEnabled {
		if v := pubsubEnv("PUBSUB_HTTP_PORT", ""); !env.DisabledValue(v) {
			hp, err := strconv.Atoi(v)
			if err != nil {
				return nil, fmt.Errorf("bad PUBSUB_HTTP_PORT %q: %w", v, err)
			}
			if hp > 0 {
				opts.HTTPPort = hp
				opts.HTTPHost = pubsubEnv("PUBSUB_HTTP_HOST", "0.0.0.0")
			}
		}
	}

	// 3-node JetStream cluster mesh (:6222).
	if v := pubsubEnv("PUBSUB_CLUSTER_PORT", ""); v != "" {
		cp, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("bad PUBSUB_CLUSTER_PORT %q: %w", v, err)
		}
		opts.Cluster.Port = cp
	}
	for i, r := range opts.Routes {
		opts.Routes[i] = normalizeRouteURL(r)
	}
	if routesStr := pubsubEnv("PUBSUB_ROUTES", ""); routesStr != "" {
		opts.Routes = parsePubSubRoutes(routesStr)
	}

	if zapOnly {
		// Single-port Pure-PQ ZAP mode: skip binding standalone PubSub client (:4222)
		// and cluster route (:6222) listeners; in-process apps use InProcessConn()
		// and external callers speak zap://cloud.zt:9653.
		opts.DontListen = true
		opts.Port = 0
		opts.Host = ""
		opts.Cluster.Port = 0
		opts.Cluster.Host = ""
		opts.Cluster.ListenStr = ""
		opts.Cluster.Advertise = ""
		opts.Routes = nil
		opts.RoutesStr = ""
		opts.TLSConfig = nil
		opts.Cluster.TLSConfig = nil
	}

	clustered := !zapOnly && (opts.Cluster.Port != 0 || opts.Cluster.ListenStr != "" || len(opts.Routes) > 0)
	if clustered {
		if opts.Cluster.Host == "" {
			opts.Cluster.Host = pubsubEnv("PUBSUB_CLUSTER_HOST", "0.0.0.0")
		}
		if opts.Cluster.Name == "" {
			opts.Cluster.Name = pubsubEnv("PUBSUB_CLUSTER_NAME", "hanzo-pubsub")
		}
		if adv := pubsubEnv("PUBSUB_CLUSTER_ADVERTISE", ""); adv != "" {
			opts.Cluster.Advertise = adv
		}
		if opts.Cluster.ConnectRetries <= 0 {
			opts.Cluster.ConnectRetries = 60
		}
	}

	// Pure-PQ mTLS 1.3 (MLKEM1024 + FIPS 204 ML-DSA-65) on client and cluster ports.
	if !zapOnly && (pqEnabled || opts.TLSConfig != nil) {
		if err := configureBrokerPurePQTLS(opts, clustered); err != nil {
			return nil, fmt.Errorf("configure Pure-PQ mTLS 1.3 (fail-closed): %w", err)
		}
	}

	// Standalone non-clustered Quasar HA enables R3->R1 stream compatibility.
	haEnabled := pubsubBool("PUBSUB_HA_ENABLED", false)
	if haEnabled && !clustered {
		opts.QuasarHA = true
	}

	if !opts.DontListen && opts.Port > 0 {
		if err := claimable(opts.Host, opts.Port); err != nil {
			return nil, fmt.Errorf("cannot bind client %s (fail-closed): %w", net.JoinHostPort(opts.Host, strconv.Itoa(opts.Port)), err)
		}
	}
	if opts.Cluster.Port > 0 {
		if err := claimable(opts.Cluster.Host, opts.Cluster.Port); err != nil {
			return nil, fmt.Errorf("cannot bind cluster %s (fail-closed): %w", net.JoinHostPort(opts.Cluster.Host, strconv.Itoa(opts.Cluster.Port)), err)
		}
	}

	var login *server.User
	if clustered && !listedPeer(opts) {
		var err error
		if login, err = seatLogin(opts); err != nil {
			log.Warn("pubsub will keep its seat in the meta group when it stops", "err", err)
		}
	}

	ns, err := server.NewServer(opts)
	if err != nil {
		return nil, fmt.Errorf("new pubsub server (fail-closed): %w", err)
	}
	ns.ConfigureLogger()
	ns.Start()
	if !ns.ReadyForConnections(defaultReadyTimeout) {
		ns.Shutdown()
		return nil, fmt.Errorf("pubsub server not ready within %s (fail-closed)", defaultReadyTimeout)
	}

	var (
		haSup  *quasarha.Supervisor
		stopHA func()
	)
	if haEnabled {
		haSup, stopHA, err = startEmbeddedQuasarHA(ns, opts, clustered, log)
		if err != nil {
			ns.Shutdown()
			ns.WaitForShutdown()
			return nil, fmt.Errorf("start Quasar HA supervisor (fail-closed): %w", err)
		}
	}

	clientURL := ""
	if !zapOnly {
		clientURL = ns.ClientURL()
	}
	log.Info("pubsub clustered broker ready",
		"server_name", opts.ServerName,
		"client_url", clientURL,
		"zap_only", zapOnly,
		"cluster", opts.Cluster.Name,
		"cluster_port", opts.Cluster.Port,
		"routes", len(opts.Routes),
		"pq_tls", opts.TLSConfig != nil,
		"quasar_ha", haEnabled,
		"store_dir", opts.StoreDir)

	return &embeddedBroker{natsSrv: ns, haSup: haSup, stopHA: stopHA, login: login, zapOnly: zapOnly}, nil
}

func resolveBrokerTLSFiles() quasarha.TLSFiles {
	if resolved, err := cloudzt.ResolvePQTLSFiles(cloudzt.PQTLSFiles{}); err == nil &&
		resolved.CertFile != "" && resolved.KeyFile != "" && resolved.CAFile != "" {
		return quasarha.TLSFiles{
			CertFile:          resolved.CertFile,
			KeyFile:           resolved.KeyFile,
			CAFile:            resolved.CAFile,
			RequireClientCert: true,
			StrictPurePQ:      true,
		}
	}
	dir := strings.TrimSpace(os.Getenv("HANZO_PQ_TLS_DIR"))
	if dir == "" {
		dir = defaultPQTLSPath
	}
	certFile := cmp.Or(strings.TrimSpace(os.Getenv("HANZO_ZAP_TLS_CERT")), filepath.Join(dir, "tls.crt"))
	keyFile := cmp.Or(strings.TrimSpace(os.Getenv("HANZO_ZAP_TLS_KEY")), filepath.Join(dir, "tls.key"))
	caFile := cmp.Or(strings.TrimSpace(os.Getenv("HANZO_ZAP_TLS_CA")), filepath.Join(dir, "ca.crt"))
	return quasarha.TLSFiles{
		CertFile:          certFile,
		KeyFile:           keyFile,
		CAFile:            caFile,
		RequireClientCert: true,
		StrictPurePQ:      true,
	}
}

func configureBrokerPurePQTLS(opts *server.Options, clustered bool) error {
	files := resolveBrokerTLSFiles()
	cfg, err := quasarha.LoadPQTLSConfig(files)
	if err != nil {
		return err
	}
	opts.TLSConfig = quasarha.PurePQTLSConfig(cfg)
	opts.TLSVerify = true
	opts.AllowNonTLS = false
	opts.TLSHandshakeFirst = true
	opts.TLSHandshakeFirstFallback = defaultTLSHandshakeFirstFallback
	if opts.TLSTimeout <= 0 {
		opts.TLSTimeout = 5
	}
	if clustered {
		clusterCfg, err := quasarha.LoadPQTLSConfig(files)
		if err != nil {
			return fmt.Errorf("cluster TLS: %w", err)
		}
		// Route peers connect to pod IPs resolved from headless DNS; verify the
		// shared mesh internal SAN on hanzo-pq-zap-tls.
		clusterCfg.ServerName = pubsubEnv("PUBSUB_TLS_SERVER_NAME", cloudzt.MeshInternalSNI)
		opts.Cluster.TLSConfig = quasarha.PurePQTLSConfig(clusterCfg)
		opts.Cluster.TLSTimeout = 5
	}
	return opts.SetTLSPolicy(enforcePurePQTLS)
}

func enforcePurePQTLS(o *server.Options) error {
	if o.AllowNonTLS || o.Websocket.NoTLS {
		return fmt.Errorf("strict PubSub TLS forbids plaintext")
	}
	clustered := o.Cluster.Port != 0 || o.Cluster.ListenStr != "" || len(o.Routes) != 0 || o.RoutesStr != ""
	for _, ep := range []struct {
		name   string
		active bool
		cfg    *tls.Config
	}{
		{"client", true, o.TLSConfig},
		{"cluster", clustered, o.Cluster.TLSConfig},
	} {
		if ep.cfg == nil && !ep.active {
			continue
		}
		if ep.cfg == nil || len(ep.cfg.Certificates) == 0 || ep.cfg.ClientCAs == nil || ep.cfg.InsecureSkipVerify {
			return fmt.Errorf("strict %s TLS requires static Pure-PQ certificates, client CA and peer verification", ep.name)
		}
		if ep.name == "cluster" && ep.cfg.RootCAs == nil {
			return fmt.Errorf("strict cluster TLS requires route trust roots")
		}
		for _, pair := range ep.cfg.Certificates {
			if len(pair.Certificate) == 0 || pair.PrivateKey == nil {
				return fmt.Errorf("strict %s TLS requires a key pair", ep.name)
			}
			for i, der := range pair.Certificate {
				cert, err := x509.ParseCertificate(der)
				if err != nil {
					return fmt.Errorf("strict %s TLS: %w", ep.name, err)
				}
				if err := quasarha.VerifyPurePQChainEntry(cert, i); err != nil {
					return fmt.Errorf("strict %s TLS: %w", ep.name, err)
				}
			}
		}
	}
	o.TLSHandshakeFirst = true
	if o.TLSHandshakeFirstFallback <= 0 {
		o.TLSHandshakeFirstFallback = defaultTLSHandshakeFirstFallback
	}
	if o.TLSConfig != nil {
		o.TLSConfig = quasarha.PurePQTLSConfig(o.TLSConfig)
	}
	if o.Cluster.TLSConfig != nil {
		o.Cluster.TLSConfig = quasarha.PurePQTLSConfig(o.Cluster.TLSConfig)
	}
	return nil
}

func startEmbeddedQuasarHA(ns *server.Server, opts *server.Options, clustered bool, log luxlog.Logger) (*quasarha.Supervisor, func(), error) {
	endpointsCSV := cmp.Or(
		pubsubEnv("PUBSUB_HA_ENDPOINTS", ""),
		strings.TrimSpace(os.Getenv("HA_ENDPOINTS")),
	)
	var endpoints []string
	for _, ep := range strings.Split(endpointsCSV, ",") {
		if ep = strings.TrimSpace(ep); ep != "" {
			endpoints = append(endpoints, ep)
		}
	}
	if len(endpoints) == 0 {
		return nil, nil, fmt.Errorf("HA_ENDPOINTS or PUBSUB_HA_ENDPOINTS is required when Quasar HA is enabled")
	}

	token := cmp.Or(pubsubEnv("PUBSUB_HA_TOKEN", ""), strings.TrimSpace(os.Getenv("HA_TOKEN")))
	tokenFile := cmp.Or(pubsubEnv("PUBSUB_HA_TOKEN_FILE", ""), strings.TrimSpace(os.Getenv("HA_TOKEN_FILE")))
	leaseKey := cmp.Or(
		pubsubEnv("PUBSUB_HA_LEASE_KEY", ""),
		quasarha.DefaultLeaseKey,
	)
	nodeID := cmp.Or(
		pubsubEnv("PUBSUB_HA_NODE_ID", ""),
		strings.TrimSpace(os.Getenv("CLOUD_POD_NAME")),
		strings.TrimSpace(os.Getenv("POD_NAME")),
		opts.ServerName,
	)
	nodeAddr := pubsubEnv("PUBSUB_HA_NODE_ADDR", "")
	if nodeAddr == "" {
		if ip := strings.TrimSpace(os.Getenv("POD_IP")); ip != "" && opts.Port > 0 {
			nodeAddr = net.JoinHostPort(ip, strconv.Itoa(opts.Port))
		} else {
			nodeAddr = ns.ClientURL()
		}
	}

	slogger := slog.Default().With("subsystem", "pubsub-quasarha")

	useZAP := false
	for _, ep := range endpoints {
		lep := strings.ToLower(strings.TrimSpace(ep))
		if strings.HasPrefix(lep, "zap+pq://") || strings.HasPrefix(lep, "zap+purepq://") || strings.HasPrefix(lep, "zap://") || strings.HasSuffix(lep, ":9182") {
			useZAP = true
			break
		}
	}

	var (
		httpClient *http.Client
		storeTLS   *tls.Config
	)
	if useZAP {
		cfg, err := quasarha.LoadPQTLSConfig(resolveBrokerTLSFiles())
		if err != nil {
			return nil, nil, fmt.Errorf("pubsub quasarha Pure-PQ ZAP TLS: %w", err)
		}
		cfg.ServerName = cmp.Or(
			strings.TrimSpace(os.Getenv("HANZO_ZAP_TLS_SERVER_NAME")),
			strings.TrimSpace(os.Getenv("ZAP_TLS_SERVER_NAME")),
			strings.TrimSpace(os.Getenv("HANZO_HA_TLS_SERVER_NAME")),
			cloudzt.MeshInternalSNI,
		)
		storeTLS = quasarha.PurePQTLSConfig(cfg)
	} else {
		for _, ep := range endpoints {
			if _, isZT := cloudzt.ServiceName(ep); isZT || strings.Contains(ep, cloudzt.Suffix) {
				httpClient = cloudzt.HTTPClient(defaultHanzodRPCTimeout)
				base := httpClient.Transport
				if base == nil {
					base = http.DefaultTransport
				}
				httpClient.Transport = &ztLoopbackHostTransport{base: base}
				break
			}
		}
	}

	store, err := quasarha.NewHanzodStore(quasarha.HanzodStoreConfig{
		Endpoints:    endpoints,
		Service:      quasarha.DefaultService,
		Token:        token,
		TokenFile:    tokenFile,
		TLSConfig:    storeTLS,
		RequirePQ:    useZAP,
		StrictPurePQ: useZAP,
		RPCTimeout:   defaultHanzodRPCTimeout,
		HTTPClient:   httpClient,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("hanzod store: %w", err)
	}

	podName := cmp.Or(strings.TrimSpace(os.Getenv("POD_NAME")), strings.TrimSpace(os.Getenv("CLOUD_POD_NAME")))
	podNS := cmp.Or(pubsubEnv("PUBSUB_HA_POD_NAMESPACE", ""), strings.TrimSpace(os.Getenv("POD_NAMESPACE")))
	labelKey := cmp.Or(pubsubEnv("PUBSUB_HA_K8S_LABEL_KEY", ""), quasarha.DefaultK8sLabelKey)
	var labeler *quasarha.PodRoleLabeler
	if podName != "" && podNS != "" {
		if l, lerr := quasarha.NewPodRoleLabeler(quasarha.PodRoleLabelerConfig{
			Namespace: podNS,
			PodName:   podName,
			LabelKey:  labelKey,
			Logger:    slogger,
		}); lerr != nil {
			log.Warn("pubsub quasarha pod labeler disabled", "error", lerr)
		} else {
			labeler = l
		}
	}

	setPodRole := func(role string) {
		if labeler == nil {
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := labeler.SetRole(ctx, role); err != nil {
				log.Warn("pubsub quasarha pod role label failed", "role", role, "error", err)
			}
		}()
	}

	sup, err := quasarha.NewSupervisor(quasarha.SupervisorConfig{
		Store:    store,
		LeaseKey: leaseKey,
		Self:     ha.Member{ID: nodeID, Addr: nodeAddr},
		Logger:   slogger,
		OnPromote: func(l ha.Lease) {
			log.Info("pubsub quasarha promoted to primary", "node", nodeID, "epoch", uint64(l.Round), "lease", leaseKey)
			setPodRole("primary")
		},
		OnDemote: func(reason string) {
			log.Warn("pubsub quasarha demoted to standby", "node", nodeID, "reason", reason, "clustered", clustered)
			setPodRole("standby")
		},
	})
	if err != nil {
		store.Close()
		return nil, nil, err
	}

	haCtx, haCancel := context.WithCancel(context.Background())
	setPodRole("standby")
	go sup.Run(haCtx)

	// Folded into cloud's unified :9653 ZAP /readyz + /v1/events/health handler.
	// Standalone :8223 probe listener defaults OFF unless PUBSUB_HA_PROBE_ADDR
	// is explicitly set (and disabled under PUBSUB_ZAP_ONLY=true or plaintext
	// CLOUD_ZAP_ONLY/HANZO_ZAP_ONLY=true).
	if probeAddr := pubsubEnv("PUBSUB_HA_PROBE_ADDR", ""); !env.DisabledValue(probeAddr) {
		lowerProbe := strings.ToLower(probeAddr)
		isPQProbe := strings.HasPrefix(lowerProbe, "zap://") || strings.HasPrefix(lowerProbe, "zap+pq://") || strings.HasPrefix(lowerProbe, "zap+purepq://")
		switch {
		case pubsubZAPOnly():
			log.Info("pubsub quasarha standalone probe disabled under PUBSUB_ZAP_ONLY=true (served via :9653 /readyz + /v1/events/health)", "disabled_addr", probeAddr)
		case isPQProbe:
			bindAddr := probeAddr[strings.Index(probeAddr, "://")+3:]
			pqCfg := opts.TLSConfig
			if pqCfg == nil {
				loaded, err := quasarha.LoadPQTLSConfig(resolveBrokerTLSFiles())
				if err != nil {
					haCancel()
					sup.Close()
					store.Close()
					return nil, nil, fmt.Errorf("load Pure-PQ TLS for Quasar HA probe %s: %w", probeAddr, err)
				}
				pqCfg = quasarha.PurePQTLSConfig(loaded)
			}
			rawLn, err := net.Listen("tcp", bindAddr)
			if err != nil {
				haCancel()
				sup.Close()
				store.Close()
				return nil, nil, fmt.Errorf("bind Pure-PQ Quasar HA probe %s: %w", bindAddr, err)
			}
			pqLn := transport.WrapPurePQListener(rawLn, pqCfg)
			go func() {
				if err := sup.ServeProbes(haCtx, pqLn, nil); err != nil {
					log.Warn("pubsub quasarha PQ probe server stopped", "error", err)
				}
			}()
		case env.ZAPOnly():
			log.Info("pubsub quasarha plaintext HTTP probe disabled under ZAP-only mode", "disabled_addr", probeAddr)
		default:
			ln, err := net.Listen("tcp", probeAddr)
			if err != nil {
				haCancel()
				sup.Close()
				store.Close()
				return nil, nil, fmt.Errorf("bind Quasar HA probe %s: %w", probeAddr, err)
			}
			go func() {
				if err := sup.ServeProbes(haCtx, ln, nil); err != nil {
					log.Warn("pubsub quasarha probe server stopped", "error", err)
				}
			}()
		}
	}

	return sup, func() {
		if sup.IsPrimary() {
			sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = sup.StepDown(sctx, 15*time.Second)
			cancel()
		}
		haCancel()
		sup.Close()
		store.Close()
	}, nil
}

// ztLoopbackHostTransport rewrites the HTTP Host header to loopback for *.zt
// requests tunneled to hanzod's loopback-only HTTP listener (:3690), while
// keeping req.URL.Host intact so sdk/zt.HTTPTransport dials the ZT service.
type ztLoopbackHostTransport struct {
	base http.RoundTripper
}

func (t *ztLoopbackHostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL != nil && strings.HasSuffix(strings.ToLower(req.URL.Hostname()), cloudzt.Suffix) {
		clone := req.Clone(req.Context())
		if port := req.URL.Port(); port != "" {
			clone.Host = net.JoinHostPort("127.0.0.1", port)
		} else {
			clone.Host = "127.0.0.1"
		}
		return t.base.RoundTrip(clone)
	}
	return t.base.RoundTrip(req)
}

// defaultServerName derives a unique PubSub server name per pod or brand.
func defaultServerName() string {
	if v := pubsubEnv("PUBSUB_SERVER_NAME", ""); v != "" {
		return v
	}
	if pod := cmp.Or(strings.TrimSpace(os.Getenv("CLOUD_POD_NAME")), strings.TrimSpace(os.Getenv("POD_NAME"))); pod != "" {
		return "cloud-pubsub-" + pod
	}
	return "cloud-pubsub-" + cmp.Or(strings.TrimSpace(cloud.Brand()), "hanzo")
}
