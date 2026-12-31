package factory

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/brand"
	"hanzo.ai/cloud/secret"
)

// Scope is what this deployment's Factory client asks IAM for, in Hanzo Factory's own
// scope vocabulary (RFC 9068 `scope` claim), and nothing it does not use:
// runners and jobs across Hanzo Factory, account provisioning and Sudo (admin);
// repositories, keys, branch protection, runs and git transport (repository);
// organizations, teams and members (organization); issue comments and labels
// (issue); and account lookups (user).
//
// IAM grants a scope only when the application declares it (the application's
// `scopes` in IAM provisioning) and strips the rest. Hanzo Factory makes an
// application token a site administrator only when its scope holds write:admin
// (read:admin is read-only and never Sudo), and only for a token whose `aud` is
// Hanzo Factory. Every other token, a build's included, is held to its scope and its
// bot account's team grants.
const Scope = "write:admin write:repository write:organization write:issue read:user"

// ErrNoIdentity means this process holds no workload identity to present to IAM:
// no projected assertion, as on a local or dev Cloud. It is a permanent condition
// of the host, not a failure of Hanzo Factory, and callers say so once.
var ErrNoIdentity = errors.New("factory: this process has no workload identity")

// iamToken mints the deployment's Factory credential at IAM for Hanzo Factory that
// will be presented it.
//
// Hanzo Factory is asked first, anonymously, who it trusts and what it answers to
// ([Discover]); nothing is minted for Hanzo Factory that does not name this IAM. The
// pod's projected assertion is then exchanged (RFC 7523) for a short-lived JWT
// carrying [Scope] whose `aud` is the audience Hanzo Factory named (RFC 8707
// resource); [secret.WorkloadToken] refuses one IAM did not grant every scope of.
// There is no other credential to fall back to. Hanzo Factory's answer is returned
// with the credential minted under it.
func (s *Source) iamToken(ctx context.Context, domain string, hc *http.Client) (string, Authority, time.Duration, error) {
	issuer := strings.TrimRight(strings.TrimSpace(os.Getenv("HANZO_IAM_ISSUER")), "/")
	if issuer == "" {
		issuer = brand.IssuerFor(brand.Default)
	}
	if _, err := origin(issuer); err != nil {
		return "", Authority{}, 0, fmt.Errorf("factory: invalid IAM issuer")
	}
	mint := s.WorkloadToken
	if mint == nil {
		// A process with no workload assertion has no identity to bind, and says
		// so before Hanzo Factory is dialed.
		if err := secret.Projected(); errors.Is(err, fs.ErrNotExist) {
			return "", Authority{}, 0, fmt.Errorf("%w: %w", ErrNoIdentity, err)
		}
		mint = secret.WorkloadToken
	}
	authority, err := Discover(ctx, hc, s.host(domain), issuer)
	if err != nil {
		return "", Authority{}, 0, err
	}
	token, err := mint(ctx, Scope, authority.Audience)
	if err != nil {
		// The cause says which half failed: no workload assertion on this host
		// (a process outside a pod has no projected token) or IAM refusing it.
		if errors.Is(err, fs.ErrNotExist) {
			return "", Authority{}, 0, fmt.Errorf("%w: %w", ErrNoIdentity, err)
		}
		return "", Authority{}, 0, fmt.Errorf("factory: IAM did not issue a machine access token: %w", err)
	}
	if token == nil || !jwt(token.AccessToken) || token.Expiry.Before(time.Now().Add(30*time.Second)) {
		return "", Authority{}, 0, fmt.Errorf("factory: IAM returned no usable short-lived JWT")
	}
	ttl := min(fresh, time.Until(token.Expiry)-30*time.Second)
	return token.AccessToken, authority, ttl, nil
}

// jwt reports whether token has the shape of a compact JWS, the only credential
// this client presents.
func jwt(token string) bool {
	return strings.HasPrefix(token, "ey") && strings.Count(token, ".") == 2
}
