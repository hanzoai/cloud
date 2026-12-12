package forge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/brand"
	"hanzo.ai/cloud/secret"
)

// credential is the token this process presents. A process with a workload
// identity gets the IAM machine JWT and nothing else: a forge that is not ready
// for it is an error here, on every replica, and never a reason to present the
// static token. A process with none reads the static token from KMS.
func (s *Source) credential(ctx context.Context, kms Secrets, domain string) (string, time.Duration, error) {
	if s.WorkloadToken != nil || secret.Mounted() {
		return s.iamToken(ctx, domain)
	}
	b, err := kms.GetSecret(ctx, TokenRef)
	if err != nil {
		return "", 0, fmt.Errorf("read %s: %w", TokenRef, err)
	}
	token := strings.TrimSpace(string(b))
	if token == "" {
		return "", 0, fmt.Errorf("%s is empty", TokenRef)
	}
	return token, fresh, nil
}

// iamToken exchanges this workload's assertion for a machine JWT and proves the
// forge will honour it before it is lent to a caller: the forge must name the
// IAM that signs it, the account must be an administrator, and carry the machine
// role.
func (s *Source) iamToken(ctx context.Context, domain string) (string, time.Duration, error) {
	issuer := strings.TrimRight(strings.TrimSpace(os.Getenv("HANZO_IAM_ISSUER")), "/")
	if issuer == "" {
		issuer = "https://hanzo.ai"
	}
	if _, err := New(issuer, "validation"); err != nil {
		return "", 0, fmt.Errorf("forge: invalid IAM issuer")
	}
	base, err := New(s.host(domain), "discovery")
	if err != nil {
		return "", 0, err
	}
	h := s.HTTPClient
	if h == nil {
		h = &http.Client{Timeout: 15 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base.base+"/identity-authority", nil)
	if err != nil {
		return "", 0, err
	}
	res, err := h.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("forge: native authority is unreachable")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("forge: native authority answered HTTP %d", res.StatusCode)
	}
	var authority struct {
		Authority  string `json:"authority"`
		Issuer     string `json:"issuer"`
		MachineAPI bool   `json:"machineAPI"`
	}
	if json.NewDecoder(io.LimitReader(res.Body, 65536)).Decode(&authority) != nil || authority.Authority != "hanzo-iam" || !brand.Trusts(issuer, strings.TrimRight(authority.Issuer, "/")) || !authority.MachineAPI {
		return "", 0, fmt.Errorf("forge: native machine authority is not ready or does not match IAM")
	}
	mint := s.WorkloadToken
	if mint == nil {
		mint = secret.WorkloadToken
	}
	token, err := mint(ctx)
	if err != nil {
		// The cause says which half failed: no workload assertion on this host
		// (a process outside a pod has no projected token) or IAM refusing it.
		// Without it the error read the same for both (hanzo-inc/cloud#1232).
		return "", 0, fmt.Errorf("forge: IAM did not issue a machine access token: %w", err)
	}
	if token == nil || !strings.HasPrefix(token.AccessToken, "ey") || strings.Count(token.AccessToken, ".") != 2 || token.Expiry.Before(time.Now().Add(30*time.Second)) {
		return "", 0, fmt.Errorf("forge: IAM returned no usable short-lived JWT")
	}
	// A native token must actually hold the machine API grant before it is lent
	// to a caller. Merely minting a token does not prove the account is linked.
	check, err := http.NewRequestWithContext(ctx, http.MethodGet, base.base+"/user", nil)
	if err != nil {
		return "", 0, err
	}
	check.Header.Set("Authorization", "Bearer "+token.AccessToken)
	admitted, err := h.Do(check)
	if err != nil {
		return "", 0, fmt.Errorf("forge: IAM machine admission is unreachable")
	}
	defer admitted.Body.Close()
	var user struct {
		IsAdmin bool `json:"is_admin"`
	}
	if admitted.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(admitted.Body, 65536)).Decode(&user) != nil || !user.IsAdmin {
		return "", 0, fmt.Errorf("forge: IAM machine identity is not admitted as an administrator")
	}
	roleReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, base.base+"/identity-authority", nil)
	roleReq.Header.Set("Authorization", "Bearer "+token.AccessToken)
	roleRes, err := h.Do(roleReq)
	if err != nil {
		return "", 0, fmt.Errorf("forge: IAM role admission is unreachable")
	}
	defer roleRes.Body.Close()
	var role struct {
		CredentialRole string `json:"credentialRole"`
	}
	if roleRes.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(roleRes.Body, 65536)).Decode(&role) != nil || role.CredentialRole != "machine" {
		return "", 0, fmt.Errorf("forge: IAM identity lacks the machine API grant")
	}
	ttl := min(fresh, time.Until(token.Expiry)-30*time.Second)
	return token.AccessToken, ttl, nil
}

// Native IAM JWTs ride as Bearer. The token scheme is retained solely for the
// explicitly selected pre-cutover client; the IAM-only server accepts none of it.
func authorization(token string) string {
	if strings.HasPrefix(token, "ey") && strings.Count(token, ".") == 2 {
		return "Bearer " + token
	}
	return "token " + token
}
