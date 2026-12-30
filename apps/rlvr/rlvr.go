// Copyright 2026 Hanzo AI, Inc. All Rights Reserved.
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

package rlvr

import (
	"context"
	"crypto/mldsa"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/spec"
	"zap-proto.io/zip"
)

//go:generate go run zap-proto.io/zip/cmd/zipdoc

func init() {
	spec.Open("/v1/rlvr/health", http.MethodGet)
	spec.Open("/v1/rlvr/status", http.MethodGet)
	spec.Open("/v1/rlvr/epochs", http.MethodGet)
	spec.Open("/v1/rlvr/epochs/{id}/proof", http.MethodGet)
}

// Service exposes the mounted RLVR broker state for lifecycle management and
// deterministic in-process testing.
type Service struct {
	store     *Store
	ledgerKey *mldsa.PrivateKey
}

// Store returns the isolated RLVR backing store.
func (s *Service) Store() *Store { return s.store }

// SealActiveEpoch seals the current open PoAI epoch into a Keccak-256 Merkle
// tree and opens the next epoch.
func (s *Service) SealActiveEpoch(ctx context.Context) (*SealEpochOut, error) {
	return s.store.SealActiveEpoch(ctx)
}

var (
	mountedMu sync.Mutex
	mounted   []*Service
)

// Use mounts the isolated /v1/rlvr subsystem onto app per HIP-0106.
func Use(app cloud.Router, deps cloud.Deps) error {
	_, err := UseWithOptions(app, deps, Options{
		DataDir: cloud.DataDir(),
	})
	return err
}

// UseWithOptions mounts /v1/rlvr with optional custom store/clock/policy overrides.
func UseWithOptions(app cloud.Router, deps cloud.Deps, opt Options) (*Service, error) {
	if app == nil {
		return nil, errors.New("rlvr: nil app")
	}
	store, err := openStore(opt)
	if err != nil {
		return nil, err
	}
	ledgerKey := opt.LedgerKey
	if ledgerKey == nil {
		ledgerKey, err = mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			_ = store.Close()
			return nil, fmt.Errorf("rlvr: generate ML-DSA-65 ledger key: %w", err)
		}
	}
	b := cloud.NewBase(deps, "rlvr")
	svc := &Service{
		store:     store,
		ledgerKey: ledgerKey,
	}
	mountedMu.Lock()
	mounted = append(mounted, svc)
	mountedMu.Unlock()

	routes(app, &cloud.Service[*Service]{Base: b, State: svc})
	b.Log.Info("rlvr public broker mounted", "prefix", "/v1/rlvr", "chain_id", store.chainID)
	return svc, nil
}

// Shutdown cleanly closes all mounted RLVR SQL stores. Idempotent.
func Shutdown() error {
	mountedMu.Lock()
	list := mounted
	mounted = nil
	mountedMu.Unlock()

	var firstErr error
	for _, svc := range list {
		if svc.store != nil {
			if err := svc.store.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func routes(app cloud.Router, s *cloud.Service[*Service]) {
	o := ops{s: s}
	g := app.Group("/v1/rlvr")

	// Public status, health, and sealed epoch Merkle proof endpoints.
	g.Get("/health", o.health, zip.WithOperationID("getRLVRHealth"), zip.WithTags("rlvr"))
	g.Get("/status", o.status, zip.WithOperationID("getRLVRStatus"), zip.WithTags("rlvr"))
	g.Get("/epochs", o.listEpochs, zip.WithOperationID("listRLVREpochs"), zip.WithTags("rlvr"))
	g.Get("/epochs/:id/proof", o.epochProof, zip.WithOperationID("getRLVREpochProof"), zip.WithTags("rlvr"))

	// Authenticated contributor endpoints — fail closed before decoding request bodies.
	auth := app.Group("/v1/rlvr").With(requireContributor)
	auth.Post("/tasks/lease", o.leaseTask, zip.WithOperationID("leaseRLVRTask"), zip.WithTags("rlvr"))
	auth.Post("/tasks/submit", o.submitRollout, zip.WithOperationID("submitRLVRRollout"), zip.WithTags("rlvr"))
	auth.Get("/credits", o.credits, zip.WithOperationID("getRLVRCredits"), zip.WithTags("rlvr"))

	// Operator-only epoch sealing endpoint (SuperAdmin required).
	admin := app.Group("/v1/rlvr").With(requireSuper)
	admin.Post("/epochs/seal", o.sealEpoch, zip.WithOperationID("sealRLVREpoch"), zip.WithTags("rlvr"))
}

func requireContributor(next zip.Handler) zip.Handler {
	return func(c *zip.Ctx) error {
		if _, ok := principal.Org(c); !ok || strings.TrimSpace(c.User()) == "" {
			return principal.Refused(c)
		}
		return next(c)
	}
}

func requireSuper(next zip.Handler) zip.Handler {
	return func(c *zip.Ctx) error {
		if !principal.Super(c) {
			return principal.Refused(c)
		}
		return next(c)
	}
}

func contributorFromContext(ctx context.Context) (contributorID, orgID string, err error) {
	if c, ok := cloud.Request(ctx); ok {
		org, valid := principal.Org(c)
		user := strings.TrimSpace(c.User())
		if !valid || user == "" {
			return "", "", principal.Refused(c)
		}
		return user, org, nil
	}
	org, err := principal.Acting(ctx)
	if err != nil {
		return "", "", err
	}
	sub, ok := principal.SubjectFrom(ctx)
	if !ok || strings.TrimSpace(sub) == "" {
		return "", "", principal.RefusedFrom(ctx)
	}
	return strings.TrimSpace(sub), org, nil
}

func optionalContributorFromContext(ctx context.Context) string {
	if c, ok := cloud.Request(ctx); ok {
		if _, valid := principal.Org(c); valid {
			return strings.TrimSpace(c.User())
		}
		return ""
	}
	if sub, ok := principal.SubjectFrom(ctx); ok {
		return strings.TrimSpace(sub)
	}
	return ""
}

func mapStoreError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errBadInput):
		return zip.ErrBadRequest(err.Error())
	case errors.Is(err, errNotFound):
		return zip.ErrNotFound(err.Error())
	case errors.Is(err, errForbidden):
		return zip.ErrForbidden(err.Error())
	case errors.Is(err, errInvalidSignature):
		return zip.ErrUnauthorized(err.Error())
	case errors.Is(err, errRateLimited), errors.Is(err, errConcurrencyCap):
		return zip.Errorf(http.StatusTooManyRequests, "%s", err.Error())
	case errors.Is(err, errLeaseExpired):
		return zip.Errorf(http.StatusGone, "%s", err.Error())
	case errors.Is(err, errLeaseConsumed), errors.Is(err, errDuplicateSubmit), errors.Is(err, errEpochNotSealed), errors.Is(err, errNoAvailableTasks):
		return zip.Errorf(http.StatusConflict, "%s", err.Error())
	case errors.Is(err, errModelSHAMismatch), errors.Is(err, errVerificationFail):
		return zip.Errorf(http.StatusUnprocessableEntity, "%s", err.Error())
	default:
		return zip.Errorf(http.StatusInternalServerError, "rlvr internal error")
	}
}

type ops struct{ s *cloud.Service[*Service] }

// health reports liveness of the isolated /v1/rlvr task broker subsystem.
func (o ops) health(_ context.Context, _ *noIn) (*HealthOut, error) {
	return &HealthOut{
		OK:        true,
		Subsystem: "rlvr",
		Status:    "ok",
	}, nil
}

// status returns public broker health, active epoch ID, pinned Zen 8
// checkpoints, deterministic verifier policy, and verified rollout counts.
func (o ops) status(ctx context.Context, _ *noIn) (*StatusOut, error) {
	out, err := o.s.State.store.Status(ctx)
	if err != nil {
		return nil, mapStoreError(err)
	}
	return out, nil
}

// leaseTask issues a time-bounded, pull-only verifiable RLVR task lease for an
// authenticated contributor node, enforcing per-node concurrency caps and rate
// limits.
func (o ops) leaseTask(ctx context.Context, in *LeaseTaskIn) (*LeaseTaskOut, error) {
	contributorID, orgID, err := contributorFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil {
		return nil, zip.ErrBadRequest("request body is required")
	}
	out, err := o.s.State.store.LeaseTask(ctx, contributorID, orgID, *in)
	if err != nil {
		return nil, mapStoreError(err)
	}
	return out, nil
}

// submitRollout verifies a contributor's ML-DSA-65 signed rollout receipt,
// checks lease validity, pinned checkpoint SHA, replay protection, and
// deterministic answer correctness, quarantines the rollout for offline
// hanzo-gate review, and awards concave Stake-for-SI PoAI credit.
func (o ops) submitRollout(ctx context.Context, in *SubmitRolloutIn) (*SubmitRolloutOut, error) {
	contributorID, orgID, err := contributorFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil {
		return nil, zip.ErrBadRequest("request body is required")
	}
	out, err := o.s.State.store.SubmitRollout(ctx, contributorID, orgID, *in)
	if err != nil {
		return nil, mapStoreError(err)
	}
	return out, nil
}

// credits returns the authenticated contributor's ML-DSA-65 signed PoAI credit
// balance, verified rollout count, and pending vs finalized epoch breakdown.
func (o ops) credits(ctx context.Context, _ *noIn) (*CreditsOut, error) {
	contributorID, orgID, err := contributorFromContext(ctx)
	if err != nil {
		return nil, err
	}
	out, err := o.s.State.store.Credits(ctx, contributorID, orgID)
	if err != nil {
		return nil, mapStoreError(err)
	}
	payload := CanonicalCreditPayload(out)
	sig, err := o.s.State.ledgerKey.Sign(nil, payload, &mldsa.Options{Context: CreditAttestationDomain})
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "sign credit ledger balance")
	}
	out.LedgerPublicKeyB64 = base64.StdEncoding.EncodeToString(o.s.State.ledgerKey.PublicKey().Bytes())
	out.LedgerSignatureB64 = base64.StdEncoding.EncodeToString(sig)
	return out, nil
}

// listEpochs returns all sealed and active PoAI settlement epochs.
func (o ops) listEpochs(ctx context.Context, _ *noIn) (*EpochsOut, error) {
	out, err := o.s.State.store.ListEpochs(ctx)
	if err != nil {
		return nil, mapStoreError(err)
	}
	return out, nil
}

// epochProof returns the Solidity-compatible Keccak-256 Merkle inclusion proof
// for a sealed PoAI epoch and recipient address.
func (o ops) epochProof(ctx context.Context, in *EpochProofIn) (*EpochProofOut, error) {
	if in == nil || strings.TrimSpace(in.ID) == "" {
		return nil, zip.ErrBadRequest("epoch id is required")
	}
	epID, err := strconv.ParseUint(strings.TrimSpace(in.ID), 10, 64)
	if err != nil || epID == 0 {
		return nil, zip.ErrBadRequest("epoch id must be a positive integer")
	}
	contrib := optionalContributorFromContext(ctx)
	out, err := o.s.State.store.EpochProof(ctx, epID, in.Recipient, contrib)
	if err != nil {
		return nil, mapStoreError(err)
	}
	return out, nil
}

// sealEpoch seals the active PoAI epoch into a Keccak-256 Merkle root and opens
// the next epoch (SuperAdmin only).
func (o ops) sealEpoch(ctx context.Context, _ *noIn) (*SealEpochOut, error) {
	if c, ok := cloud.Request(ctx); ok {
		if !principal.Super(c) {
			return nil, principal.Refused(c)
		}
	} else if !principal.SuperFrom(ctx) {
		return nil, principal.RefusedFrom(ctx)
	}
	out, err := o.s.State.store.SealActiveEpoch(ctx)
	if err != nil {
		return nil, mapStoreError(err)
	}
	return out, nil
}
