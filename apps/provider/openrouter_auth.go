// Copyright 2023-2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// openrouter_auth.go — who may write through the OpenRouter webhook.
//
// Broadcast signs nothing; what it offers is a Headers map sent verbatim. So the
// proof that a delivery is OpenRouter's is a secret only the destination holds: one
// per organization, minted here, sealed in KMS, pasted into the destination's
// Headers. It is not an API key, names no user and opens nothing else.

package provider

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"strings"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

const (
	// openrouterHeader carries the webhook secret on a delivery.
	openrouterHeader = "X-Webhook-Secret"
	// openrouterSecretPrefix marks the secret, so it is recognisable in a leak scan
	// and is never mistaken for an API key.
	openrouterSecretPrefix = "orwh_"
	openrouterSecretName   = "webhook_secret"
)

// openrouterSecretOut is a freshly minted webhook secret, shown once.
type openrouterSecretOut struct {
	// Header is the header the destination must send.
	Header string `json:"header"`
	// Secret is its value. It is not shown again; minting again replaces it.
	Secret string `json:"secret"`
}

// Mints the secret OpenRouter's Broadcast destination must send in the
// X-Webhook-Secret header. It is shown once and replaces any earlier one. An
// owner or admin of the organization only.
func (o ops) openrouterWebhookSecret(ctx context.Context, _ *cloud.Unit) (*openrouterSecretOut, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	if !orgAdmin(ctx) {
		return nil, zip.ErrForbidden("only an owner or admin of the organization may mint its webhook secret")
	}
	if !kmsReady(o.s) {
		return nil, zip.ErrInternal("secret store unavailable")
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, zip.ErrInternal("could not mint a secret")
	}
	// The organization rides inside the value, because a delivery carries nothing
	// else that names one.
	secret := openrouterSecretPrefix + hex.EncodeToString([]byte(org)) + "_" + hex.EncodeToString(b)
	if err := kmsPut(o.s, kmsPath(org, openrouter), openrouterSecretName, []byte(secret)); err != nil {
		o.s.Log.Warn("openrouter: webhook secret not sealed", "org", org, "err", err)
		return nil, zip.ErrInternal("could not store the secret")
	}
	return &openrouterSecretOut{Header: openrouterHeader, Secret: secret}, nil
}

// openrouterSender is the organization whose sealed webhook secret is presented.
// The whole value is compared, so the organization it names is the one it was
// minted for. Anything else, every API key included, is nobody.
func openrouterSender(s *cloud.Service[state], presented string) (string, bool) {
	presented = strings.TrimSpace(presented)
	rest, ok := strings.CutPrefix(presented, openrouterSecretPrefix)
	if !ok || !kmsReady(s) {
		return "", false
	}
	name, _, ok := strings.Cut(rest, "_")
	if !ok {
		return "", false
	}
	raw, err := hex.DecodeString(name)
	if err != nil || len(raw) == 0 || kmsPath(string(raw), openrouter) == "" {
		return "", false
	}
	org := string(raw)
	want, err := kmsGet(s, kmsPath(org, openrouter), openrouterSecretName)
	if err != nil || len(want) == 0 || subtle.ConstantTimeCompare([]byte(presented), want) != 1 {
		return "", false
	}
	return org, true
}
