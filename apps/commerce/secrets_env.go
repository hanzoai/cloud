// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package commerce

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	commercesecrets "hanzo.ai/commerce/secrets"

	"hanzo.ai/cloud/sdk/network"
	"hanzo.ai/cloud/sdk/secret"
)

// envSecrets is the secret plane commerce reads through, with this network's KMS environment put
// on the absolute paths commerce names.
//
// Commerce names a processor's secret by the KMS path it lives at and reads it through the host:
// "/orgs/hanzo/commerce-secrets/STRIPE_SECRET_KEY" on mainnet, "/orgs/hanzo/cloud/STRIPE_TEST_SECRET_KEY"
// on the testnet. The host's store keys a secret on (path, name, environment), and a ref that names no
// environment is read in "default", where this deployment's secrets are not: mainnet seals them under
// "prod", the test networks under their own name. So an absolute path that names no environment is
// read in the environment of the network this deployment is.
//
// Refs that already name one ("…@prod") and the host's own addresses ("orgs/<org>/…", bare names)
// pass through untouched.
type envSecrets struct {
	inner interface {
		GetSecret(ctx context.Context, ref string) ([]byte, error)
	}
	env string
}

// kmsEnv is the KMS environment slug of a network.
func kmsEnv(n network.Network) string {
	switch n {
	case network.Testnet:
		return "testnet"
	case network.Devnet:
		return "devnet"
	default:
		return "prod"
	}
}

// GetSecret reads ref in the deployment's environment when ref is an absolute path naming none.
func (e envSecrets) GetSecret(ctx context.Context, ref string) ([]byte, error) {
	if strings.HasPrefix(ref, "/") && !strings.Contains(ref, "@") {
		ref += "@" + e.env
	}
	b, err := e.inner.GetSecret(ctx, ref)
	if (err != nil || len(b) == 0) && strings.HasPrefix(ref, "orgs/hanzo/wire/") {
		name := strings.TrimPrefix(ref, "orgs/hanzo/wire/")
		if b2, err2 := e.inner.GetSecret(ctx, "/orgs/hanzo/commerce-secrets/"+name+"@"+e.env); err2 == nil && len(b2) > 0 {
			return b2, nil
		}
		if b2, err2 := e.inner.GetSecret(ctx, "/commerce-secrets/"+name+"@"+e.env); err2 == nil && len(b2) > 0 {
			return b2, nil
		}
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			return []byte(v), nil
		}
	}
	return b, err
}

// hostSecrets is the host's secret plane as commerce reads it, in this network's KMS environment.
// nil stays nil: a build with no KMS reads nothing. A short TTL cache deduplicates
// repeated identical KMS lookups during InstallRuntime's boot validation passes
// while still picking up rotations within seconds.
func hostSecrets(k secret.Store) commercesecrets.Reader {
	if k == nil {
		return nil
	}
	return &cachedSecrets{
		inner: envSecrets{inner: k, env: kmsEnv(network.NetworkOf())},
		ttl:   10 * time.Second,
		items: map[string]secretCacheItem{},
	}
}

type secretCacheItem struct {
	val []byte
	err error
	exp time.Time
}

type cachedSecrets struct {
	inner commercesecrets.Reader
	ttl   time.Duration
	mu    sync.RWMutex
	items map[string]secretCacheItem
}

func (c *cachedSecrets) GetSecret(ctx context.Context, ref string) ([]byte, error) {
	now := time.Now()
	c.mu.RLock()
	item, ok := c.items[ref]
	c.mu.RUnlock()
	if ok && now.Before(item.exp) {
		if len(item.val) > 0 {
			cp := make([]byte, len(item.val))
			copy(cp, item.val)
			return cp, item.err
		}
		return nil, item.err
	}
	val, err := c.inner.GetSecret(ctx, ref)
	// Cache hits and authoritative ErrNone (missing key) briefly to collapse
	// InstallRuntime's repeated checks, but never cache transient KMS/RPC errors.
	if err == nil || errors.Is(err, secret.ErrNone) {
		ttl := c.ttl
		if err != nil {
			ttl = min(ttl, 5*time.Second)
		}
		var stored []byte
		if len(val) > 0 {
			stored = make([]byte, len(val))
			copy(stored, val)
		}
		c.mu.Lock()
		c.items[ref] = secretCacheItem{val: stored, err: err, exp: now.Add(ttl)}
		c.mu.Unlock()
	}
	return val, err
}
