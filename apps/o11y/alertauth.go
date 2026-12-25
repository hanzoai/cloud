package o11y

import (
	"context"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	commoncfg "github.com/prometheus/common/config"
	luxlog "lux.network/log"
	"zap-proto.io/zip"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/internal/host"
	"hanzo.ai/cloud/sdk/iam"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/o11y/pkg/alertmanager"
	o11yrt "hanzo.ai/o11y/pkg/o11y"
	"hanzo.ai/o11y/pkg/types/alertmanagertypes"
)

// alertauth.go says who may read the alert trail and who may deliver to it.
//
// The trail (incidents, the replay of recent deliveries) is the platform's: the one
// SuperAdmin predicate, IAM owner == "admin". The receiver is for the alert manager,
// which presents an IAM access token for its own application: an application
// credential (never a person's), whose owner is the platform org. The alert manager
// is a webhook client that re-reads a credentials file on every delivery, so the
// token is written to one, and kept fresh from the deployment's own IAM identity.

// alertTokenFile is the credentials file the alert manager's webhook configuration
// names (http_config.authorization.credentials_file), in the run directory.
const alertTokenFile = "o11y-alert.token"

// alertTokenPath returns the credentials file path that startAlertToken keeps
// fresh for the embedded alert manager, or "" when no run directory is available.
func alertTokenPath() string {
	dir := runtimeDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, alertTokenFile)
}

// isInternalAlertWebhookURL reports whether rawURL targets this deployment's
// internal Alertmanager receiver route (/v1/o11y/alerts/:receiver) over a
// loopback or cluster-internal host. External domains are always rejected so the
// platform's machine IAM credential is never attached to third-party webhooks.
func isInternalAlertWebhookURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	p := path.Clean(u.Path)
	if !strings.HasPrefix(p, "/v1/o11y/alerts/") {
		return false
	}
	receiver := strings.TrimPrefix(p, "/v1/o11y/alerts/")
	if receiver == "" || receiver == "last" || receiver == "heartbeat" || strings.Contains(receiver, "/") {
		return false
	}
	h := strings.ToLower(u.Hostname())
	if h == "" {
		return false
	}
	if h == "localhost" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	if !strings.Contains(h, ".") {
		return true
	}
	return strings.HasSuffix(h, ".svc") ||
		strings.HasSuffix(h, ".svc.cluster.local") ||
		strings.HasSuffix(h, ".zt")
}

// injectAlertWebhookAuth wires http_config.authorization.credentials_file =
// tokenPath (Bearer) onto every internal /v1/o11y/alerts/:receiver webhook in
// rcv that does not already carry explicit credentials. Returns true when rcv
// was updated.
func injectAlertWebhookAuth(rcv *alertmanagertypes.Receiver, tokenPath string) bool {
	if rcv == nil || rcv.Receiver == nil || strings.TrimSpace(tokenPath) == "" {
		return false
	}
	changed := false
	for _, wc := range rcv.WebhookConfigs {
		if wc == nil || !isInternalAlertWebhookURL(string(wc.URL)) {
			continue
		}
		if wc.HTTPConfig == nil {
			cfg := commoncfg.DefaultHTTPClientConfig
			wc.HTTPConfig = &cfg
		}
		// Never clobber explicit operator-configured auth mechanisms.
		if wc.HTTPConfig.BasicAuth != nil || wc.HTTPConfig.OAuth2 != nil ||
			wc.HTTPConfig.BearerToken != "" || wc.HTTPConfig.BearerTokenFile != "" {
			continue
		}
		if auth := wc.HTTPConfig.Authorization; auth != nil {
			if auth.Credentials != "" || auth.CredentialsRef != "" {
				continue
			}
			if auth.Type == "Bearer" && auth.CredentialsFile == tokenPath {
				continue
			}
		}
		wc.HTTPConfig.Authorization = &commoncfg.Authorization{
			Type:            "Bearer",
			CredentialsFile: tokenPath,
		}
		changed = true
	}
	return changed
}

// reconcileInternalAlertWebhooks ensures every embedded Alertmanager channel
// and stored config targeting an internal /v1/o11y/alerts/:receiver URL sends
// the deployment's auto-refreshed IAM credentials file (o11y-alert.token).
func reconcileInternalAlertWebhooks(ctx context.Context, am alertmanager.Alertmanager, orgIDs []string, tokenPath string, log luxlog.Logger) int {
	if am == nil || strings.TrimSpace(tokenPath) == "" {
		return 0
	}
	updated := 0
	for _, orgID := range orgIDs {
		channels, err := am.ListChannels(ctx, orgID)
		if err != nil {
			log.Warn("o11y alert webhook auth reconcile: list channels failed", "org_id", orgID, "err", err)
		} else {
			for _, ch := range channels {
				rcv, err := alertmanagertypes.NewReceiver(ch.Data)
				if err != nil {
					log.Warn("o11y alert webhook auth reconcile: parse channel failed", "org_id", orgID, "channel", ch.Name, "err", err)
					continue
				}
				if !injectAlertWebhookAuth(rcv, tokenPath) {
					continue
				}
				if err := am.UpdateChannelByReceiverAndID(ctx, orgID, rcv, ch.ID); err != nil {
					log.Warn("o11y alert webhook auth reconcile: update channel failed", "org_id", orgID, "channel", ch.Name, "err", err)
					continue
				}
				updated++
				log.Info("o11y alert webhook auth reconciled on channel", "org_id", orgID, "channel", ch.Name, "credentials_file", tokenPath)
			}
		}

		cfg, err := am.GetConfig(ctx, orgID)
		if err != nil || cfg == nil || cfg.AlertmanagerConfig() == nil {
			continue
		}
		cfgDirty := false
		for _, r := range cfg.AlertmanagerConfig().Receivers {
			rcv, err := cfg.GetReceiver(r.Name)
			if err != nil {
				continue
			}
			if !injectAlertWebhookAuth(rcv, tokenPath) {
				continue
			}
			if err := cfg.UpdateReceiver(rcv); err != nil {
				log.Warn("o11y alert webhook auth reconcile: update receiver failed", "org_id", orgID, "receiver", r.Name, "err", err)
				continue
			}
			cfgDirty = true
		}
		if cfgDirty {
			if err := am.SetConfig(ctx, cfg); err != nil {
				log.Warn("o11y alert webhook auth reconcile: set config failed", "org_id", orgID, "err", err)
			} else {
				updated++
				log.Info("o11y alert webhook auth reconciled on alertmanager config", "org_id", orgID, "credentials_file", tokenPath)
			}
		}
	}
	return updated
}

func reconcileEmbeddedAlertWebhooks(ctx context.Context, rt *o11yrt.O11y, log luxlog.Logger) {
	if rt == nil || rt.Alertmanager == nil || rt.Modules.OrgGetter == nil {
		return
	}
	tokenPath := alertTokenPath()
	if tokenPath == "" {
		return
	}
	orgs, err := rt.Modules.OrgGetter.ListByOwnedKeyRange(ctx)
	if err != nil {
		log.Warn("o11y alert webhook auth reconcile: list orgs failed", "err", err)
		return
	}
	orgIDs := make([]string, 0, len(orgs))
	for _, org := range orgs {
		orgIDs = append(orgIDs, org.ID.StringValue())
	}
	reconcileInternalAlertWebhooks(ctx, rt.Alertmanager, orgIDs, tokenPath, log)
}

// platformOnly refuses an op that is not a validated SuperAdmin's.
func platformOnly(ctx context.Context) error {
	if !principal.ValidatedFrom(ctx) {
		return principal.RefusedFrom(ctx)
	}
	if !principal.SuperFrom(ctx) {
		return zip.ErrForbidden("alerts: a platform administrator's")
	}
	return nil
}

// alertSender reports whether the request is the alert manager's: a validated
// application credential owned by the platform org.
func alertSender(c *zip.Ctx) bool {
	return principal.Validated(c) && principal.IsApp(c) && principal.Owner(c) == authz.AdminOrg
}

// anonymousAlerts counts deliveries refused for carrying no such credential.
var anonymousAlerts atomic.Uint64

var tokenLoop struct {
	mu   sync.Mutex
	stop context.CancelFunc
}

// startAlertToken keeps the alert manager's credentials file holding a current IAM
// access token for this deployment's machine identity, rewritten before it lapses.
// A deployment with no machine identity, or no run directory, writes nothing.
func startAlertToken(log luxlog.Logger) {
	src := iam.Machine()
	path := alertTokenPath()
	if src == nil || path == "" {
		host.ObserveAlertDelivery("receiver", "failed")
		log.Warn("alert manager token not kept: no machine identity or run directory")
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	tokenLoop.mu.Lock()
	tokenLoop.stop = cancel
	tokenLoop.mu.Unlock()
	go func() {
		var last string
		for {
			wait := time.Minute
			if t, err := src.Token(); err != nil {
				host.ObserveAlertDelivery("receiver", "failed")
				log.Warn("alert manager token not refreshed", "err", err)
				wait = 10 * time.Second
			} else if t.AccessToken != last {
				if err := writeFileAtomic(path, t.AccessToken); err != nil {
					host.ObserveAlertDelivery("receiver", "failed")
					log.Warn("alert manager token not written", "err", err)
				} else {
					last = t.AccessToken
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		}
	}()
}

func stopAlertToken() {
	tokenLoop.mu.Lock()
	defer tokenLoop.mu.Unlock()
	if tokenLoop.stop != nil {
		tokenLoop.stop()
		tokenLoop.stop = nil
	}
}

// writeFileAtomic replaces path with s, mode 0600, so a reader sees the old token or
// the new one and never a part of either.
func writeFileAtomic(path, s string) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(s), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
