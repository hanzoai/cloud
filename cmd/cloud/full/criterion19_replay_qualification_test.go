// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package full_test

// Qualification Criterion #19:
// "The entire Cloud control plane can be reconstructed from independently
// recoverable authoritative state."
//
// This cross-domain qualification suite exercises the real hanzo.receipt/v1
// FIPS 204 ML-DSA-65 envelopes emitted by apps/compute (Quasar-fenced job
// leases/completions) and apps/network (monotonic mesh placements/failovers)
// through apps/billing (offline verification, ReceiptLog deduplication,
// deterministic ReplayVerifiedReceiptsWithKeys, and live SQLite-backed
// POST /v1/billing/usage settlement) with ZERO cross-app imports.

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hanzo.ai/account"
	"hanzo.ai/authz"
	"hanzo.ai/cek"
	csrfkey "hanzo.ai/cloud/apps/account"
	"hanzo.ai/cloud/apps/billing"
	"hanzo.ai/cloud/apps/compute"
	"hanzo.ai/cloud/apps/network"
	"hanzo.ai/cloud/finance"
	_ "hanzo.ai/cloud/internal/driver/ledger"
	credit "hanzo.ai/cloud/money"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/meter"
	"hanzo.ai/cloud/sdk/oidctest"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

const c19Issuer = "https://c19.replay.test.iam"

var c19MasterKey = []byte("0123456789abcdef0123456789abcdef")

// c19OIDCIssuer mints real ML-DSA-65 JWS access tokens verified by cloud.IdentityMiddleware.
type c19OIDCIssuer struct {
	t   *testing.T
	key *mldsa.PrivateKey
	url string
}

func newC19OIDCIssuer(t *testing.T) *c19OIDCIssuer {
	t.Helper()
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa65 generate: %v", err)
	}
	body, err := json.Marshal(map[string]any{
		"keys": []map[string]any{{
			"kty": authz.KtyAKP,
			"kid": "c19-iam-key",
			"use": "sig",
			"alg": authz.AlgMLDSA65,
			"pub": base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
		}},
	})
	if err != nil {
		t.Fatalf("marshal jwks: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return &c19OIDCIssuer{t: t, key: key, url: srv.URL}
}

func (is *c19OIDCIssuer) appToken(name, org string) string {
	is.t.Helper()
	now := time.Now().UTC()
	hdrBytes, err := json.Marshal(map[string]string{
		"alg": authz.AlgMLDSA65,
		"kid": "c19-iam-key",
		"typ": "JWT",
	})
	if err != nil {
		is.t.Fatalf("marshal jwt header: %v", err)
	}
	claimsBytes, err := json.Marshal(map[string]any{
		"iss":                c19Issuer,
		"sub":                "admin/" + org + "-" + name,
		"aud":                []string{org + "-" + name},
		"iat":                now.Unix(),
		"exp":                now.Add(time.Hour).Unix(),
		"owner":              org,
		"organization":       org,
		"azp":                org + "-" + name,
		"preferred_username": org + "-" + name,
		"type":               authz.Program,
		"billing_account":    account.Org(org).String(),
	})
	if err != nil {
		is.t.Fatalf("marshal jwt claims: %v", err)
	}
	signingInput := base64.RawURLEncoding.EncodeToString(hdrBytes) + "." +
		base64.RawURLEncoding.EncodeToString(claimsBytes)
	sig, err := is.key.Sign(nil, []byte(signingInput), nil)
	if err != nil {
		is.t.Fatalf("mldsa65 sign jwt: %v", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func mountC19BillingApp(t *testing.T, is *c19OIDCIssuer, trustedPub *mldsa.PublicKey) *zip.App {
	t.Helper()
	t.Setenv(csrfkey.KeyEnv, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	t.Setenv("CLOUD_BRAND", "hanzo")
	t.Setenv("HANZO_COMPUTE_RECEIPT_KEY_SEED", "")
	if trustedPub != nil {
		t.Setenv("HANZO_BILLING_RECEIPT_TRUSTED_PUBKEY", hex.EncodeToString(trustedPub.Bytes()))
	} else {
		t.Setenv("HANZO_BILLING_RECEIPT_TRUSTED_PUBKEY", "")
	}
	m, err := meter.New(meter.Config{})
	if err != nil {
		t.Fatalf("meter.New: %v", err)
	}
	app := zip.New(zip.Config{ReadBufferSize: 32 << 10, Logger: luxlog.New("c19-billing")})
	app.Use(cloud.IdentityMiddleware(&cloud.Config{
		IAMIssuer:       c19Issuer,
		Discovery:       oidctest.Discovery(c19Issuer),
		DiscoveryClient: oidctest.Client(c19Issuer, is.url),
	}))
	app.Use(cloud.Bridge())
	if err := billing.Use(app, cloud.Deps{Metering: m}); err != nil {
		t.Fatalf("billing.Use: %v", err)
	}
	return app
}

func postC19Usage(t *testing.T, app *zip.App, token, org, actID, amountUSD string, env billing.ReceiptEnvelopeV1) (int, map[string]any) {
	t.Helper()
	rawBody, err := json.Marshal(map[string]any{
		"id":      actID,
		"org":     org,
		"amount":  map[string]any{"currency": "usd", "decimal": amountUSD},
		"service": "compute",
		"model":   "nvidia-gb10",
		"receipt": env,
	})
	if err != nil {
		t.Fatalf("marshal usage payload: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/billing/usage", bytes.NewReader(rawBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Org-Id", org)
	resp, err := app.Test(req, zip.TestConfig{Timeout: 15 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("POST /v1/billing/usage: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	return resp.StatusCode, out
}

func decodeWireBillingReceipt(t *testing.T, wireJSON []byte) billing.ReceiptEnvelopeV1 {
	t.Helper()
	var env billing.ReceiptEnvelopeV1
	if err := json.Unmarshal(wireJSON, &env); err != nil {
		t.Fatalf("unmarshal hanzo.receipt/v1 into billing.ReceiptEnvelopeV1: %v", err)
	}
	return env
}

// emitPricedComputeLifecycle drives real compute.QuasarLeaseAuthority (claim -> complete)
// and signs the resulting hanzo.receipt/v1 ComputeReceiptEnvelopes with computeSigner.
func emitPricedComputeLifecycle(
	t *testing.T,
	auth *compute.QuasarLeaseAuthority,
	signer *compute.ComputeReceiptSigner,
	org, jobID, workerID, deviceID, amountUSD string,
	issuedAt time.Time,
) (claimEnv, completeEnv compute.ComputeReceiptEnvelope) {
	t.Helper()
	ctx := context.Background()

	jlClaim, _, err := auth.ClaimJobLease(ctx, compute.JobClaimRequest{
		Org:            org,
		JobID:          jobID,
		RunID:          "run-" + jobID,
		WorkerID:       workerID,
		DeviceID:       deviceID,
		TTL:            2 * time.Minute,
		IdempotencyKey: "claim-" + jobID,
	})
	if err != nil {
		t.Fatalf("ClaimJobLease(%s/%s): %v", org, jobID, err)
	}

	claimRaw := compute.ComputeReceiptEnvelope{
		ProtocolVersion:    compute.ComputeReceiptProtocolVersionV1,
		ServiceKind:        compute.ReceiptKindCompute,
		NetworkID:          "hanzo-compute",
		OrgID:              org,
		ProviderID:         "hanzo-cloud-compute",
		WorkerID:           workerID,
		DeviceID:           deviceID,
		JobID:              jobID,
		AttemptID:          fmt.Sprintf("claim:%d:%d", jlClaim.Attempt, jlClaim.FencingToken),
		LeaseID:            jobID,
		LeaseKey:           jlClaim.LeaseKey,
		FencingToken:       jlClaim.FencingToken,
		InputCommitment:    compute.ComputeSHA3Commitment([]byte("claim-in:" + org + ":" + jobID)),
		OutputCommitment:   compute.ComputeSHA3Commitment([]byte("claim-out:" + org + ":" + jobID)),
		WorkloadCommitment: compute.ComputeSHA3Commitment([]byte("work:" + org + ":" + jobID)),
		Consumption: compute.ComputeReceiptConsumption{
			DurationMS: 120000,
			Units:      1,
			UnitName:   "job_claim",
		},
		Outcome: compute.ReceiptOutcomePlaced,
		Pricing: compute.ComputeReceiptPricing{
			PayerAccount: org,
			PayeeAccount: "provider:" + workerID,
		},
		Verification: compute.ComputeReceiptVerification{
			Method:         "quasar-fenced-mldsa65",
			QuasarEpoch:    jlClaim.FencingToken,
			VerifierID:     "compute-authority-c19",
			EvidenceDigest: compute.ComputeSHA3Commitment([]byte("ev-claim:" + org + ":" + jobID)),
		},
		Finality: compute.ReceiptFinalityRecorded,
		IssuedAt: issuedAt.UTC(),
	}
	claimEnv, _, err = signer.Emit(ctx, claimRaw)
	if err != nil {
		t.Fatalf("computeSigner.Emit(claim %s/%s): %v", org, jobID, err)
	}

	jlDone, _, err := auth.CompleteJobLease(ctx, compute.JobCompleteRequest{
		Org:            org,
		JobID:          jobID,
		WorkerID:       workerID,
		PresentedToken: jlClaim.FencingToken,
		ResultDigest:   compute.ComputeSHA3Commitment([]byte("result:" + org + ":" + jobID)),
		IdempotencyKey: "done-" + jobID,
	})
	if err != nil {
		t.Fatalf("CompleteJobLease(%s/%s): %v", org, jobID, err)
	}

	doneRaw := compute.ComputeReceiptEnvelope{
		ProtocolVersion:    compute.ComputeReceiptProtocolVersionV1,
		ServiceKind:        compute.ReceiptKindCompute,
		NetworkID:          "hanzo-compute",
		OrgID:              org,
		ProviderID:         "hanzo-cloud-compute",
		WorkerID:           workerID,
		DeviceID:           deviceID,
		JobID:              jobID,
		AttemptID:          fmt.Sprintf("complete:%d:%d", jlDone.Attempt, jlDone.FencingToken),
		LeaseID:            jobID,
		LeaseKey:           jlDone.LeaseKey,
		FencingToken:       jlDone.FencingToken,
		InputCommitment:    compute.ComputeSHA3Commitment([]byte("done-in:" + org + ":" + jobID)),
		OutputCommitment:   jlDone.ResultDigest,
		WorkloadCommitment: compute.ComputeSHA3Commitment([]byte("work:" + org + ":" + jobID)),
		Consumption: compute.ComputeReceiptConsumption{
			DurationMS: 9500,
			GPUSeconds: 9.5,
			Units:      1,
			UnitName:   "job_execution",
		},
		Outcome: compute.ReceiptOutcomeSucceeded,
		Pricing: compute.ComputeReceiptPricing{
			Currency:      "usd",
			AmountDecimal: amountUSD,
			PayerAccount:  org,
			PayeeAccount:  "provider:" + workerID,
		},
		Verification: compute.ComputeReceiptVerification{
			Method:         "quasar-fenced-mldsa65",
			QuasarEpoch:    jlDone.FencingToken,
			VerifierID:     "compute-authority-c19",
			EvidenceDigest: compute.ComputeSHA3Commitment([]byte("ev-done:" + org + ":" + jobID)),
		},
		Finality: compute.ReceiptFinalityRecorded,
		IssuedAt: issuedAt.Add(10 * time.Second).UTC(),
	}
	completeEnv, _, err = signer.Emit(ctx, doneRaw)
	if err != nil {
		t.Fatalf("computeSigner.Emit(complete %s/%s): %v", org, jobID, err)
	}
	return claimEnv, completeEnv
}

// emitMeshPlacementAndFailoverLifecycle reserves monotonic epochs through real
// network.MeshFencingAuthority and signs hanzo.receipt/v1 placement + failover
// envelopes with networkSigner.
func emitMeshPlacementAndFailoverLifecycle(
	t *testing.T,
	fencing *network.MeshFencingAuthority,
	signer *network.MeshReceiptSigner,
	org, appName, nodeA, domA, nodeB, domB, nodeC, domC string,
	issuedAt time.Time,
) []network.MeshReceiptEnvelope {
	t.Helper()
	ctx := context.Background()
	leaseKey, err := network.MeshAppLeaseKey(org, appName)
	if err != nil {
		t.Fatalf("MeshAppLeaseKey(%s/%s): %v", org, appName, err)
	}

	grant1, err := fencing.AcquirePlacementEpoch(ctx, org, appName, "c19-placer", 0, nil, 0, 2, time.Minute)
	if err != nil {
		t.Fatalf("AcquirePlacementEpoch initial(%s/%s): %v", org, appName, err)
	}
	manifestDigest := network.MeshSHA3Commitment([]byte("manifest:" + org + ":" + appName + ":v1"))

	p1 := network.MeshReceiptEnvelope{
		ProtocolVersion:    network.MeshReceiptProtocolVersionV1,
		ServiceKind:        network.MeshReceiptKindPlacement,
		NetworkID:          "hanzo-mesh",
		OrgID:              org,
		ProviderID:         "hanzo-network-mesh",
		WorkerID:           nodeA,
		JobID:              appName + ":rev-1:seq-1",
		AttemptID:          "1",
		LeaseKey:           leaseKey,
		FencingToken:       grant1.Base,
		InputCommitment:    network.MeshSHA3Commitment([]byte("place-in-1:" + org + ":" + appName)),
		OutputCommitment:   network.MeshSHA3Commitment([]byte("place-out-1:" + nodeA)),
		WorkloadCommitment: manifestDigest,
		Outcome:            network.MeshReceiptOutcomePlaced,
		Verification: network.MeshReceiptVerification{
			Method:         "mesh-fenced-mldsa65",
			QuasarEpoch:    grant1.Base,
			VerifierID:     "network-mesh-c19",
			EvidenceDigest: manifestDigest,
			Placement: &network.MeshPlacementEvidence{
				App:            appName,
				Revision:       1,
				ManifestDigest: manifestDigest,
				NodeID:         nodeA,
				FailureDomain:  domA,
				ExecutionClass: "server",
				TrustTier:      "org",
				Seq:            1,
			},
		},
		Finality: network.MeshReceiptFinalityRecorded,
		IssuedAt: issuedAt.UTC(),
	}
	if err := signer.Sign(&p1); err != nil {
		t.Fatalf("networkSigner.Sign(p1): %v", err)
	}

	p2 := network.MeshReceiptEnvelope{
		ProtocolVersion:    network.MeshReceiptProtocolVersionV1,
		ServiceKind:        network.MeshReceiptKindPlacement,
		NetworkID:          "hanzo-mesh",
		OrgID:              org,
		ProviderID:         "hanzo-network-mesh",
		WorkerID:           nodeB,
		JobID:              appName + ":rev-1:seq-2",
		AttemptID:          "2",
		LeaseKey:           leaseKey,
		FencingToken:       grant1.Top,
		InputCommitment:    network.MeshSHA3Commitment([]byte("place-in-2:" + org + ":" + appName)),
		OutputCommitment:   network.MeshSHA3Commitment([]byte("place-out-2:" + nodeB)),
		WorkloadCommitment: manifestDigest,
		Outcome:            network.MeshReceiptOutcomePlaced,
		Verification: network.MeshReceiptVerification{
			Method:         "mesh-fenced-mldsa65",
			QuasarEpoch:    grant1.Top,
			VerifierID:     "network-mesh-c19",
			EvidenceDigest: manifestDigest,
			Placement: &network.MeshPlacementEvidence{
				App:            appName,
				Revision:       1,
				ManifestDigest: manifestDigest,
				NodeID:         nodeB,
				FailureDomain:  domB,
				ExecutionClass: "server",
				TrustTier:      "org",
				Seq:            2,
			},
		},
		Finality: network.MeshReceiptFinalityRecorded,
		IssuedAt: issuedAt.Add(time.Second).UTC(),
	}
	if err := signer.Sign(&p2); err != nil {
		t.Fatalf("networkSigner.Sign(p2): %v", err)
	}

	// Primary nodeB fails -> reserve monotonic failover epoch > grant1.Top and emit failover receipt.
	expectedTop := grant1.Top
	grant2, err := fencing.AcquirePlacementEpoch(ctx, org, appName, "c19-reconciler", 0, &expectedTop, 0, 1, time.Minute)
	if err != nil {
		t.Fatalf("AcquirePlacementEpoch failover(%s/%s): %v", org, appName, err)
	}
	f1 := network.MeshReceiptEnvelope{
		ProtocolVersion:    network.MeshReceiptProtocolVersionV1,
		ServiceKind:        network.MeshReceiptKindFailover,
		NetworkID:          "hanzo-mesh",
		OrgID:              org,
		ProviderID:         "hanzo-network-mesh",
		WorkerID:           nodeC,
		JobID:              appName + ":failover-1",
		AttemptID:          "3",
		LeaseKey:           leaseKey,
		FencingToken:       grant2.Top,
		InputCommitment:    network.MeshSHA3Commitment([]byte("failover-in:" + nodeB + "->" + nodeC)),
		OutputCommitment:   network.MeshSHA3Commitment([]byte("failover-out:" + nodeC)),
		WorkloadCommitment: manifestDigest,
		Outcome:            network.MeshReceiptOutcomeReplaced,
		Verification: network.MeshReceiptVerification{
			Method:         "mesh-failover-fenced-mldsa65",
			QuasarEpoch:    grant2.Top,
			VerifierID:     "network-mesh-c19",
			EvidenceDigest: manifestDigest,
			Placement: &network.MeshPlacementEvidence{
				App:             appName,
				Revision:        1,
				ManifestDigest:  manifestDigest,
				EvictedNode:     nodeB,
				EvictedDomain:   domB,
				ReplacementNode: nodeC,
				FailureDomain:   domC,
				ExecutionClass:  "server",
				TrustTier:       "org",
				Reason:          "heartbeat_expired",
				Seq:             3,
			},
		},
		Finality: network.MeshReceiptFinalityRecorded,
		IssuedAt: issuedAt.Add(30 * time.Second).UTC(),
	}
	if err := signer.Sign(&f1); err != nil {
		t.Fatalf("networkSigner.Sign(f1): %v", err)
	}
	return []network.MeshReceiptEnvelope{p1, p2, f1}
}

// TestCriterion19WireEnvelopeCrossDomainMLDSA65Verification proves that real
// FIPS 204 ML-DSA-65 signed hanzo.receipt/v1 envelopes emitted by apps/compute
// and apps/network are byte-for-byte wire-compatible with apps/billing, verify
// completely offline against explicit trusted expectedPub keys, and fail closed
// on nil/untrusted keys, tampered Finality, tampered ReceiptID, or wrong org.
func TestCriterion19WireEnvelopeCrossDomainMLDSA65Verification(t *testing.T) {
	now := time.Date(2026, 12, 31, 4, 0, 0, 0, time.UTC)
	clk := func() time.Time { return now }

	computeSigner, err := compute.NewComputeReceiptSigner(nil, "c19-compute-key")
	if err != nil {
		t.Fatalf("NewComputeReceiptSigner: %v", err)
	}
	networkSigner, err := network.NewMeshReceiptSigner(nil, "c19-network-key")
	if err != nil {
		t.Fatalf("NewMeshReceiptSigner: %v", err)
	}
	untrustedSK, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("GenerateKey untrusted: %v", err)
	}

	computeAuth := compute.NewQuasarLeaseAuthority(nil, "c19-compute-node", clk)
	meshFencing := network.NewMeshFencingAuthority(nil, "c19-network-node", clk)

	_, compEnv := emitPricedComputeLifecycle(
		t, computeAuth, computeSigner,
		"hanzo", "job-wire-1", "worker-dgx-1", "dev-gb10-1", "3.25", now,
	)
	meshEnvs := emitMeshPlacementAndFailoverLifecycle(
		t, meshFencing, networkSigner,
		"hanzo", "gateway", "n-west", "us-west-1", "n-east", "us-east-1", "n-eu", "eu-west-1", now,
	)
	failoverEnv := meshEnvs[2]

	// 1. Marshal native compute & network envelopes to raw JSON and verify exact
	//    hanzo.receipt/v1 wire parity inside apps/billing.ReceiptEnvelopeV1.
	compJSON, err := json.Marshal(compEnv)
	if err != nil {
		t.Fatalf("marshal ComputeReceiptEnvelope: %v", err)
	}
	meshJSON, err := json.Marshal(failoverEnv)
	if err != nil {
		t.Fatalf("marshal MeshReceiptEnvelope: %v", err)
	}

	wireCompute := decodeWireBillingReceipt(t, compJSON)
	wireNetwork := decodeWireBillingReceipt(t, meshJSON)

	if wireCompute.ProtocolVersion != billing.ReceiptProtocolVersionV1 || wireCompute.ReceiptID != compEnv.ReceiptID {
		t.Fatalf("compute wire parity mismatch: version=%q id=%q want=%q", wireCompute.ProtocolVersion, wireCompute.ReceiptID, compEnv.ReceiptID)
	}
	if wireNetwork.ProtocolVersion != billing.ReceiptProtocolVersionV1 || wireNetwork.ReceiptID != failoverEnv.ReceiptID {
		t.Fatalf("network wire parity mismatch: version=%q id=%q want=%q", wireNetwork.ProtocolVersion, wireNetwork.ReceiptID, failoverEnv.ReceiptID)
	}

	// Offline ML-DSA-65 verification with explicit trusted public keys MUST succeed.
	if err := compEnv.VerifyMLDSA65(computeSigner.PublicKey()); err != nil {
		t.Fatalf("native compute VerifyMLDSA65: %v", err)
	}
	if err := wireCompute.VerifyMLDSA65(computeSigner.PublicKey()); err != nil {
		t.Fatalf("billing VerifyMLDSA65(compute wire envelope): %v", err)
	}
	if err := failoverEnv.VerifyMLDSA65(networkSigner.PublicKey()); err != nil {
		t.Fatalf("native network VerifyMLDSA65: %v", err)
	}
	if err := wireNetwork.VerifyMLDSA65(networkSigner.PublicKey()); err != nil {
		t.Fatalf("billing VerifyMLDSA65(network wire envelope): %v", err)
	}

	// 2. Fail-closed verification checks across BOTH domains on wire envelopes.
	for _, tc := range []struct {
		name string
		env  billing.ReceiptEnvelopeV1
		pub  *mldsa.PublicKey
	}{
		{"compute", wireCompute, computeSigner.PublicKey()},
		{"network", wireNetwork, networkSigner.PublicKey()},
	} {
		t.Run(tc.name+"_fail_closed", func(t *testing.T) {
			// (a) nil expectedPub -> fail closed
			if err := tc.env.VerifyMLDSA65(nil); !errors.Is(err, billing.ErrReceiptSignatureInvalid) {
				t.Fatalf("VerifyMLDSA65(nil) = %v, want ErrReceiptSignatureInvalid", err)
			}
			// (b) untrusted expectedPub -> fail closed
			if err := tc.env.VerifyMLDSA65(untrustedSK.PublicKey()); !errors.Is(err, billing.ErrReceiptSignatureInvalid) {
				t.Fatalf("VerifyMLDSA65(untrusted) = %v, want ErrReceiptSignatureInvalid", err)
			}
			// (c) tampered Finality (raw mutation) -> ErrInvalidReceipt
			badFin := tc.env
			badFin.Finality = billing.FinalitySettled
			if err := badFin.VerifyMLDSA65(tc.pub); !errors.Is(err, billing.ErrInvalidReceipt) {
				t.Fatalf("tampered Finality (raw) = %v, want ErrInvalidReceipt", err)
			}
			// (d) tampered Finality + attacker-recomputed ReceiptID -> ErrReceiptSignatureInvalid
			reID, err := badFin.ComputeReceiptID()
			if err != nil {
				t.Fatalf("ComputeReceiptID(badFin): %v", err)
			}
			badFin.ReceiptID = reID
			if err := badFin.VerifyMLDSA65(tc.pub); !errors.Is(err, billing.ErrReceiptSignatureInvalid) {
				t.Fatalf("tampered Finality (recomputed ID) = %v, want ErrReceiptSignatureInvalid", err)
			}
			// (e) tampered ReceiptID -> ErrInvalidReceipt
			badID := tc.env
			badID.ReceiptID = "rcpt-deadbeefdeadbeefdeadbeefdeadbeef"
			if err := badID.VerifyMLDSA65(tc.pub); !errors.Is(err, billing.ErrInvalidReceipt) {
				t.Fatalf("tampered ReceiptID = %v, want ErrInvalidReceipt", err)
			}
			// (f) tampered OrgID (both raw and with recomputed ReceiptID) -> fail closed
			badOrg := tc.env
			badOrg.OrgID = "acme"
			if err := badOrg.VerifyMLDSA65(tc.pub); !errors.Is(err, billing.ErrInvalidReceipt) {
				t.Fatalf("tampered OrgID (raw) = %v, want ErrInvalidReceipt", err)
			}
			badOrg.ReceiptID, _ = badOrg.ComputeReceiptID()
			if err := badOrg.VerifyMLDSA65(tc.pub); !errors.Is(err, billing.ErrReceiptSignatureInvalid) {
				t.Fatalf("tampered OrgID (recomputed ID) = %v, want ErrReceiptSignatureInvalid", err)
			}
			// (g) bit-flipped ML-DSA-65 signature -> ErrReceiptSignatureInvalid
			badSig := tc.env
			badSig.Signature = bytes.Clone(tc.env.Signature)
			badSig.Signature[0] ^= 0xff
			if err := badSig.VerifyMLDSA65(tc.pub); !errors.Is(err, billing.ErrReceiptSignatureInvalid) {
				t.Fatalf("bit-flipped signature = %v, want ErrReceiptSignatureInvalid", err)
			}
		})
	}
}

// TestCriterion19EmptyClusterColdReconstructionAndDeterminism proves full
// empty-cluster cold control-plane reconstruction from signed hanzo.receipt/v1
// wire envelopes across multi-org (hanzo, acme) compute + network + billing:
//   - Two independent cold SQLite DB wipes & reconstructions produce bit-for-bit
//     identical authoritative state hashes, account ledgers, placements, and
//     high-water fencing tokens;
//   - Out-of-order delivery (failovers before placements), duplicate retries,
//     concurrent N=16 -race replay storms, and cold billing process restarts
//     produce strictly ONE debit per ReceiptID with zero double-charges.
func TestCriterion19EmptyClusterColdReconstructionAndDeterminism(t *testing.T) {
	now := time.Date(2026, 12, 31, 4, 30, 0, 0, time.UTC)
	clk := func() time.Time { return now }

	// Deterministic domain ML-DSA-65 signers (as anchored in KMS/env across cluster rebuilds).
	computeSeed := bytes.Repeat([]byte{0x19}, 32)
	computeSK, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), computeSeed)
	if err != nil {
		t.Fatalf("compute NewPrivateKey: %v", err)
	}
	networkSeed := bytes.Repeat([]byte{0x91}, 32)
	networkSK, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), networkSeed)
	if err != nil {
		t.Fatalf("network NewPrivateKey: %v", err)
	}

	computeSigner, err := compute.NewComputeReceiptSigner(computeSK, "prod-compute-mldsa65")
	if err != nil {
		t.Fatalf("NewComputeReceiptSigner: %v", err)
	}
	networkSigner, err := network.NewMeshReceiptSigner(networkSK, "prod-network-mldsa65")
	if err != nil {
		t.Fatalf("NewMeshReceiptSigner: %v", err)
	}
	keyring := map[string]*mldsa.PublicKey{
		computeSigner.KeyID(): computeSigner.PublicKey(),
		networkSigner.KeyID(): networkSigner.PublicKey(),
	}

	// Build authoritative multi-org (hanzo, acme) signed receipt archive from real
	// Quasar compute and mesh fencing authorities.
	computeAuth := compute.NewQuasarLeaseAuthority(nil, "origin-compute", clk)
	meshFencing := network.NewMeshFencingAuthority(nil, "origin-network", clk)

	hClaim1, hDone1 := emitPricedComputeLifecycle(t, computeAuth, computeSigner, "hanzo", "job-h-1", "dgx-01", "dev-h1", "3.25", now)
	hClaim2, hDone2 := emitPricedComputeLifecycle(t, computeAuth, computeSigner, "hanzo", "job-h-2", "dgx-02", "dev-h2", "1.75", now.Add(time.Minute))
	aClaim1, aDone1 := emitPricedComputeLifecycle(t, computeAuth, computeSigner, "acme", "job-a-1", "gpu-01", "dev-a1", "2.50", now.Add(2*time.Minute))
	aClaim2, aDone2 := emitPricedComputeLifecycle(t, computeAuth, computeSigner, "acme", "job-a-2", "gpu-02", "dev-a2", "4.00", now.Add(3*time.Minute))

	hanzoMesh := emitMeshPlacementAndFailoverLifecycle(
		t, meshFencing, networkSigner,
		"hanzo", "inference-gw", "hz-west", "us-west-1", "hz-east", "us-east-1", "hz-eu", "eu-west-1", now.Add(4*time.Minute),
	)
	acmeMesh := emitMeshPlacementAndFailoverLifecycle(
		t, meshFencing, networkSigner,
		"acme", "ledger-ui", "ac-west", "us-west-1", "ac-east", "us-east-1", "ac-ap", "ap-south-1", now.Add(5*time.Minute),
	)

	// Archive ONLY raw hanzo.receipt/v1 JSON bytes (simulating total loss of all
	// control-plane SQLite DBs and in-memory Quasar/lease state).
	allCompute := []compute.ComputeReceiptEnvelope{hClaim1, hDone1, hClaim2, hDone2, aClaim1, aDone1, aClaim2, aDone2}
	pricedCompute := []compute.ComputeReceiptEnvelope{hDone1, hDone2, aDone1, aDone2}
	allMesh := append(slices.Clone(hanzoMesh), acmeMesh...)

	var rawArchive [][]byte
	for _, r := range allCompute {
		b, merr := json.Marshal(r)
		if merr != nil {
			t.Fatalf("marshal compute archive: %v", merr)
		}
		rawArchive = append(rawArchive, b)
	}
	for _, r := range allMesh {
		b, merr := json.Marshal(r)
		if merr != nil {
			t.Fatalf("marshal mesh archive: %v", merr)
		}
		rawArchive = append(rawArchive, b)
	}

	decodeArchive := func(raws [][]byte) []billing.ReceiptEnvelopeV1 {
		out := make([]billing.ReceiptEnvelopeV1, len(raws))
		for i, b := range raws {
			out[i] = decodeWireBillingReceipt(t, b)
		}
		return out
	}

	is := newC19OIDCIssuer(t)
	tokHanzo := is.appToken("compute-replayer", "hanzo")
	tokAcme := is.appToken("compute-replayer", "acme")
	walletFor := func(org string) string {
		// Token carries signed billing_account = account.Org(org), so billing resolves
		// each org's pooled ledger account directly.
		return account.Org(org).Subject()
	}
	tokenFor := func(org string) string {
		if org == "hanzo" {
			return tokHanzo
		}
		return tokAcme
	}

	type clusterSnapshot struct {
		billingHash  string
		billingJSON  []byte
		computeHash  string
		hanzoNetHash string
		acmeNetHash  string
		hanzoCents   int64
		acmeCents    int64
	}

	reconstructEmptyCluster := func(label string, dbDir string, outOfOrder bool, concurrentStorm bool, coldRestartAfter bool) clusterSnapshot {
		if err := cek.SetMaster(c19MasterKey); err != nil {
			t.Fatalf("%s: cek.SetMaster: %v", label, err)
		}
		// Guarantee completely empty SQLite state on entry.
		if err := os.RemoveAll(dbDir); err != nil {
			t.Fatalf("%s: wipe dbDir: %v", label, err)
		}
		if err := os.MkdirAll(dbDir, 0o700); err != nil {
			t.Fatalf("%s: mkdir dbDir: %v", label, err)
		}

		ledgers := finance.Local(dbDir, c19MasterKey)
		fin := finance.New(ledgers)
		finance.Publish(fin)
		defer func() {
			finance.Publish(nil)
			if closer, ok := ledgers.(io.Closer); ok {
				_ = closer.Close()
			}
		}()

		// Seed identical pre-replay funded customer balances ($100.00 each).
		for _, org := range []string{"hanzo", "acme"} {
			if _, err := fin.Deposit(context.Background(), credit.DepositInput{
				Org:      org,
				Subject:  walletFor(org),
				Amount:   credit.FromCents(10000),
				Currency: "usd",
				Ref:      "genesis-fund-" + org,
			}); err != nil {
				t.Fatalf("%s: fund %s: %v", label, org, err)
			}
		}

		// 1. Reconstruct unified billing + placement authoritative state from raw wire archive.
		stream := decodeArchive(rawArchive)
		if outOfOrder {
			// Reverse entire archive (putting failovers BEFORE initial placements,
			// completions BEFORE claims, acme BEFORE hanzo) and inject 3x duplicates!
			rev := slices.Clone(stream)
			slices.Reverse(rev)
			stream = append(append(rev, stream...), rev...)
		}
		billingState, err := billing.ReplayVerifiedReceiptsWithKeys(stream, keyring, "")
		if err != nil {
			t.Fatalf("%s: ReplayVerifiedReceiptsWithKeys: %v", label, err)
		}
		if billingState.UniqueReceipts != len(rawArchive) {
			t.Fatalf("%s: UniqueReceipts = %d, want %d", label, billingState.UniqueReceipts, len(rawArchive))
		}
		if outOfOrder && billingState.DuplicatesSkipped != 2*len(rawArchive) {
			t.Fatalf("%s: DuplicatesSkipped = %d, want %d", label, billingState.DuplicatesSkipped, 2*len(rawArchive))
		}

		// 2. Reconstruct compute & per-org network domain states offline.
		compState, err := compute.ReplayComputeReceipts(allCompute, computeSigner.PublicKey())
		if err != nil {
			t.Fatalf("%s: ReplayComputeReceipts: %v", label, err)
		}
		hzNetState, err := network.ReplayMeshReceipts(hanzoMesh, networkSigner.PublicKey(), "hanzo")
		if err != nil {
			t.Fatalf("%s: ReplayMeshReceipts(hanzo): %v", label, err)
		}
		acNetState, err := network.ReplayMeshReceipts(acmeMesh, networkSigner.PublicKey(), "acme")
		if err != nil {
			t.Fatalf("%s: ReplayMeshReceipts(acme): %v", label, err)
		}

		// 3. Replay priced compute receipts into fresh billing.ReceiptLog + live HTTP
		//    POST /v1/billing/usage backed by the empty SQLite finance DB.
		app := mountC19BillingApp(t, is, computeSigner.PublicKey())
		var logWrites atomic.Int64
		rlog := billing.NewReceiptLog(billing.ReceiptLedgerWriterFunc(func(_ context.Context, env billing.ReceiptEnvelopeV1) (string, error) {
			n := logWrites.Add(1)
			return fmt.Sprintf("settle-%s-%d", env.OrgID, n), nil
		}))

		pricedWire := make([]billing.ReceiptEnvelopeV1, len(pricedCompute))
		for i, cEnv := range pricedCompute {
			b, _ := json.Marshal(cEnv)
			pricedWire[i] = decodeWireBillingReceipt(t, b)
		}

		if concurrentStorm {
			const workers = 16
			var (
				wg        sync.WaitGroup
				errCount  atomic.Int32
				httpFails atomic.Int32
			)
			start := make(chan struct{})
			for w := range workers {
				wg.Add(1)
				go func(workerIdx int) {
					defer wg.Done()
					<-start
					for idx, env := range pricedWire {
						// Alternate order across goroutines to amplify race coverage.
						e := pricedWire[(idx+workerIdx)%len(pricedWire)]
						_ = env
						res, serr := rlog.SettleVerifiedReceipt(context.Background(), e.OrgID, e, computeSigner.PublicKey(), nil)
						if serr != nil || res.ReceiptID != e.ReceiptID {
							errCount.Add(1)
							return
						}
						code, resp := postC19Usage(
							t, app, tokenFor(e.OrgID), e.OrgID,
							fmt.Sprintf("storm-w%d-%s", workerIdx, e.JobID),
							e.Pricing.AmountDecimal, e,
						)
						if code != http.StatusOK || resp["receipt_id"] != e.ReceiptID {
							httpFails.Add(1)
							return
						}
					}
				}(w)
			}
			close(start)
			wg.Wait()
			if errCount.Load() != 0 || httpFails.Load() != 0 {
				t.Fatalf("%s: concurrent N=16 replay storm failed: logErrs=%d httpFails=%d", label, errCount.Load(), httpFails.Load())
			}
		} else {
			for _, e := range pricedWire {
				if _, err := rlog.SettleVerifiedReceipt(context.Background(), e.OrgID, e, computeSigner.PublicKey(), nil); err != nil {
					t.Fatalf("%s: SettleVerifiedReceipt(%s): %v", label, e.ReceiptID, err)
				}
				code, resp := postC19Usage(t, app, tokenFor(e.OrgID), e.OrgID, e.JobID, e.Pricing.AmountDecimal, e)
				if code != http.StatusOK || resp["receipt_id"] != e.ReceiptID {
					t.Fatalf("%s: POST /v1/billing/usage(%s) = %d %v", label, e.ReceiptID, code, resp)
				}
			}
		}

		// Strictly ONE ReceiptLog write per unique priced receipt!
		if got := logWrites.Load(); got != int64(len(pricedWire)) {
			t.Fatalf("%s: ReceiptLog writes = %d, want strictly %d", label, got, len(pricedWire))
		}

		if coldRestartAfter {
			// Simulate cold billing process restart (brand-new empty in-memory ReceiptLog
			// attached to the persisted SQLite DB) and re-replay EVERY priced receipt with
			// new local act IDs -> SQLite ledger keyed on "receipt:<ReceiptID>" MUST charge 0 extra cents!
			appRestarted := mountC19BillingApp(t, is, computeSigner.PublicKey())
			for _, e := range pricedWire {
				code, resp := postC19Usage(
					t, appRestarted, tokenFor(e.OrgID), e.OrgID,
					"post-cold-restart-"+e.JobID,
					e.Pricing.AmountDecimal, e,
				)
				if code != http.StatusOK || resp["receipt_id"] != e.ReceiptID {
					t.Fatalf("%s: post-restart replay(%s) = %d %v", label, e.ReceiptID, code, resp)
				}
			}
		}

		balHanzo, err := fin.Balance(context.Background(), "hanzo", walletFor("hanzo"), "usd", false)
		if err != nil {
			t.Fatalf("%s: balance hanzo: %v", label, err)
		}
		balAcme, err := fin.Balance(context.Background(), "acme", walletFor("acme"), "usd", false)
		if err != nil {
			t.Fatalf("%s: balance acme: %v", label, err)
		}

		// Canonical JSON of reconstructed authoritative state (excluding TotalReceipts /
		// DuplicatesSkipped counters which reflect input delivery count, not final state).
		canonicalView, err := json.Marshal(struct {
			UniqueReceipts int                                     `json:"unique_receipts"`
			Accounts       map[string]*billing.ReplayAccountLedger `json:"accounts"`
			Placements     map[string]*billing.ReplayedPlacement   `json:"placements"`
			HighWaterFence map[string]uint64                       `json:"high_water_fence"`
			StateHash      string                                  `json:"state_hash"`
		}{
			UniqueReceipts: billingState.UniqueReceipts,
			Accounts:       billingState.Accounts,
			Placements:     billingState.Placements,
			HighWaterFence: billingState.HighWaterFence,
			StateHash:      billingState.StateHash,
		})
		if err != nil {
			t.Fatalf("%s: marshal canonicalView: %v", label, err)
		}

		return clusterSnapshot{
			billingHash:  billingState.StateHash,
			billingJSON:  canonicalView,
			computeHash:  compState.StateHash,
			hanzoNetHash: hzNetState.StateHash,
			acmeNetHash:  acNetState.StateHash,
			hanzoCents:   balHanzo.Cents(),
			acmeCents:    balAcme.Cents(),
		}
	}

	rootDir := t.TempDir()
	dbDir1 := rootDir + "/cluster-1"
	dbDir2 := rootDir + "/cluster-2"
	dbDir3 := rootDir + "/cluster-3"

	// Cluster #1: Clean in-order empty-cluster reconstruction.
	snap1 := reconstructEmptyCluster("cluster-1-inorder", dbDir1, false, false, false)

	// Wipe Cluster #1 SQLite completely -> Cluster #2: Out-of-order + 3x duplicates +
	// N=16 concurrent -race replay storm + cold process restart.
	if err := os.RemoveAll(dbDir1); err != nil {
		t.Fatalf("wipe dbDir1: %v", err)
	}
	snap2 := reconstructEmptyCluster("cluster-2-chaos-storm", dbDir2, true, true, true)

	// Second cold SQLite DB wipe -> Cluster #3: Independent clean re-replay from empty DB.
	if err := os.RemoveAll(dbDir2); err != nil {
		t.Fatalf("wipe dbDir2: %v", err)
	}
	snap3 := reconstructEmptyCluster("cluster-3-second-wipe", dbDir3, true, false, false)

	// Assert BIT-FOR-BIT IDENTICAL reconstructed authoritative state across all 3 clusters!
	if snap1.billingHash == "" || snap1.billingHash != snap2.billingHash || snap1.billingHash != snap3.billingHash {
		t.Fatalf("billing StateHash diverged: c1=%q c2=%q c3=%q", snap1.billingHash, snap2.billingHash, snap3.billingHash)
	}
	if !bytes.Equal(snap1.billingJSON, snap2.billingJSON) || !bytes.Equal(snap1.billingJSON, snap3.billingJSON) {
		t.Fatalf("canonical reconstructed state bytes diverged:\nc1=%s\nc2=%s\nc3=%s", snap1.billingJSON, snap2.billingJSON, snap3.billingJSON)
	}
	if snap1.computeHash != snap2.computeHash || snap1.computeHash != snap3.computeHash {
		t.Fatalf("compute StateHash diverged: c1=%q c2=%q c3=%q", snap1.computeHash, snap2.computeHash, snap3.computeHash)
	}
	if snap1.hanzoNetHash != snap2.hanzoNetHash || snap1.acmeNetHash != snap2.acmeNetHash {
		t.Fatalf("network StateHash diverged across clusters")
	}

	// Verify exact-once economic settlement balances:
	//   hanzo: $100.00 - ($3.25 + $1.75) = $95.00 (9500 cents)
	//   acme:  $100.00 - ($2.50 + $4.00) = $93.50 (9350 cents)
	if snap1.hanzoCents != 9500 || snap2.hanzoCents != 9500 || snap3.hanzoCents != 9500 {
		t.Fatalf("hanzo balances = (%d, %d, %d) cents, want strictly 9500 (zero double-charges)",
			snap1.hanzoCents, snap2.hanzoCents, snap3.hanzoCents)
	}
	if snap1.acmeCents != 9350 || snap2.acmeCents != 9350 || snap3.acmeCents != 9350 {
		t.Fatalf("acme balances = (%d, %d, %d) cents, want strictly 9350 (zero double-charges)",
			snap1.acmeCents, snap2.acmeCents, snap3.acmeCents)
	}

	// Verify exact reconstructed multi-org mesh placements (evicted nodeB absent, nodeC active).
	finalState, err := billing.ReplayVerifiedReceiptsWithKeys(decodeArchive(rawArchive), keyring, "")
	if err != nil {
		t.Fatalf("final verify: %v", err)
	}
	for _, want := range []struct {
		key     string
		kept    string
		evicted string
		added   string
	}{
		{"hanzo/inference-gw", "hz-west", "hz-east", "hz-eu"},
		{"acme/ledger-ui", "ac-west", "ac-east", "ac-ap"},
	} {
		pl := finalState.Placements[want.key]
		if pl == nil || pl.Evictions != 1 || len(pl.ActiveNodes) != 2 {
			t.Fatalf("placement %s = %+v, want 2 active nodes and 1 eviction", want.key, pl)
		}
		if _, ok := pl.ActiveNodes[want.kept]; !ok {
			t.Fatalf("placement %s missing kept node %s", want.key, want.kept)
		}
		if _, ok := pl.ActiveNodes[want.added]; !ok {
			t.Fatalf("placement %s missing replacement node %s", want.key, want.added)
		}
		if _, stillThere := pl.ActiveNodes[want.evicted]; stillThere {
			t.Fatalf("placement %s resurrected evicted node %s", want.key, want.evicted)
		}
	}
}

// TestCriterion19MonotonicFencingAndCrossTenantIsolationReplay proves:
//  1. Monotonic fencing preservation during and after cold replay (stale lower
//     fencing token receipts rejected fail-closed across billing, compute, and
//     network with zero state or ledger mutation);
//  2. Strict cross-tenant isolation (acme cannot replay/claim hanzo receipts
//     via ReceiptLog, ReplayVerifiedReceiptsWithKeys, ReplayMeshReceipts, or
//     live HTTP POST /v1/billing/usage);
//  3. Forged/untrusted/tampered receipts fail closed everywhere.
func TestCriterion19MonotonicFencingAndCrossTenantIsolationReplay(t *testing.T) {
	now := time.Date(2026, 12, 31, 4, 45, 0, 0, time.UTC)
	clk := func() time.Time { return now }

	computeSigner, err := compute.NewComputeReceiptSigner(nil, "c19-fence-compute")
	if err != nil {
		t.Fatalf("NewComputeReceiptSigner: %v", err)
	}
	networkSigner, err := network.NewMeshReceiptSigner(nil, "c19-fence-network")
	if err != nil {
		t.Fatalf("NewMeshReceiptSigner: %v", err)
	}
	attackerSigner, err := compute.NewComputeReceiptSigner(nil, "c19-attacker")
	if err != nil {
		t.Fatalf("NewComputeReceiptSigner attacker: %v", err)
	}
	keyring := map[string]*mldsa.PublicKey{
		computeSigner.KeyID(): computeSigner.PublicKey(),
		networkSigner.KeyID(): networkSigner.PublicKey(),
	}

	computeAuth := compute.NewQuasarLeaseAuthority(nil, "c19-fence-node", clk)
	meshFencing := network.NewMeshFencingAuthority(nil, "c19-mesh-node", clk)

	// Claim -> renew -> complete on hanzo/job-fence-1 so completion holds a high fencing token (>= 3).
	jlClaim, _, err := computeAuth.ClaimJobLease(context.Background(), compute.JobClaimRequest{
		Org:      "hanzo",
		JobID:    "job-fence-1",
		WorkerID: "worker-a",
		DeviceID: "dev-h1",
		TTL:      2 * time.Minute,
	})
	if err != nil {
		t.Fatalf("ClaimJobLease: %v", err)
	}
	jlRenew, err := computeAuth.RenewJobLease(context.Background(), compute.JobRenewRequest{
		Org:            "hanzo",
		JobID:          "job-fence-1",
		WorkerID:       "worker-a",
		PresentedToken: jlClaim.FencingToken,
		TTL:            2 * time.Minute,
	})
	if err != nil {
		t.Fatalf("RenewJobLease: %v", err)
	}
	jlDone, _, err := computeAuth.CompleteJobLease(context.Background(), compute.JobCompleteRequest{
		Org:            "hanzo",
		JobID:          "job-fence-1",
		WorkerID:       "worker-a",
		PresentedToken: jlRenew.FencingToken,
		ResultDigest:   compute.ComputeSHA3Commitment([]byte("done-fence-1")),
	})
	if err != nil {
		t.Fatalf("CompleteJobLease: %v", err)
	}
	if jlDone.FencingToken < 3 {
		t.Fatalf("expected completion fencing token >= 3, got %d", jlDone.FencingToken)
	}

	signCompute := func(signer *compute.ComputeReceiptSigner, org, jobID, leaseKey string, token uint64, amount string) compute.ComputeReceiptEnvelope {
		t.Helper()
		raw := compute.ComputeReceiptEnvelope{
			ProtocolVersion:    compute.ComputeReceiptProtocolVersionV1,
			ServiceKind:        compute.ReceiptKindCompute,
			NetworkID:          "hanzo-compute",
			OrgID:              org,
			ProviderID:         "hanzo-cloud-compute",
			WorkerID:           "worker-a",
			DeviceID:           "dev-h1",
			JobID:              jobID,
			AttemptID:          fmt.Sprintf("attempt-tok-%d", token),
			LeaseID:            jobID,
			LeaseKey:           leaseKey,
			FencingToken:       token,
			InputCommitment:    compute.ComputeSHA3Commitment([]byte(fmt.Sprintf("in:%s:%s:%d", org, jobID, token))),
			OutputCommitment:   compute.ComputeSHA3Commitment([]byte(fmt.Sprintf("out:%s:%s:%d", org, jobID, token))),
			WorkloadCommitment: compute.ComputeSHA3Commitment([]byte("work:" + org + ":" + jobID)),
			Outcome:            compute.ReceiptOutcomeSucceeded,
			Pricing: compute.ComputeReceiptPricing{
				Currency:      "usd",
				AmountDecimal: amount,
				PayerAccount:  org,
				PayeeAccount:  "provider:worker-a",
			},
			Verification: compute.ComputeReceiptVerification{
				Method:      "quasar-fenced-mldsa65",
				QuasarEpoch: token,
				VerifierID:  "compute-authority-c19",
			},
			Finality: compute.ReceiptFinalityRecorded,
			IssuedAt: now.Add(time.Duration(token) * time.Second).UTC(),
		}
		env, _, serr := signer.Emit(context.Background(), raw)
		if serr != nil {
			t.Fatalf("Emit(%s/%s tok=%d): %v", org, jobID, token, serr)
		}
		return env
	}

	highComp := signCompute(computeSigner, "hanzo", "job-fence-1", jlDone.LeaseKey, jlDone.FencingToken, "5.00")
	staleComp := signCompute(computeSigner, "hanzo", "job-fence-1", jlDone.LeaseKey, jlDone.FencingToken-1, "1.00")
	forgedComp := signCompute(attackerSigner, "hanzo", "job-fence-1", jlDone.LeaseKey, jlDone.FencingToken+1, "9.00")

	highBytes, _ := json.Marshal(highComp)
	staleBytes, _ := json.Marshal(staleComp)
	forgedBytes, _ := json.Marshal(forgedComp)

	highWire := decodeWireBillingReceipt(t, highBytes)
	staleWire := decodeWireBillingReceipt(t, staleBytes)
	forgedWire := decodeWireBillingReceipt(t, forgedBytes)

	// 1. Cold billing SQLite DB + ReceiptLog replay -> high-water token established.
	if err := cek.SetMaster(c19MasterKey); err != nil {
		t.Fatalf("cek.SetMaster: %v", err)
	}
	dbDir := t.TempDir()
	ledgers := finance.Local(dbDir, c19MasterKey)
	fin := finance.New(ledgers)
	finance.Publish(fin)
	t.Cleanup(func() {
		finance.Publish(nil)
		if closer, ok := ledgers.(io.Closer); ok {
			_ = closer.Close()
		}
	})

	walletFor := func(org string) string {
		return account.Org(org).Subject()
	}
	for _, org := range []string{"hanzo", "acme"} {
		if _, err := fin.Deposit(context.Background(), credit.DepositInput{
			Org:      org,
			Subject:  walletFor(org),
			Amount:   credit.FromCents(5000), // $50.00 each
			Currency: "usd",
			Ref:      "fund-" + org,
		}); err != nil {
			t.Fatalf("fund %s: %v", org, err)
		}
	}

	is := newC19OIDCIssuer(t)
	app := mountC19BillingApp(t, is, computeSigner.PublicKey())
	tokHanzo := is.appToken("replayer", "hanzo")
	tokAcme := is.appToken("replayer", "acme")

	var writes atomic.Int64
	rlog := billing.NewReceiptLog(billing.ReceiptLedgerWriterFunc(func(_ context.Context, _ billing.ReceiptEnvelopeV1) (string, error) {
		return fmt.Sprintf("ref-%d", writes.Add(1)), nil
	}))

	// Replay high-water receipt first into ReceiptLog and live HTTP billing ledger.
	if _, err := rlog.SettleVerifiedReceipt(context.Background(), "hanzo", highWire, computeSigner.PublicKey(), nil); err != nil {
		t.Fatalf("settle highWire: %v", err)
	}
	if got := rlog.HighWaterFence("hanzo", jlDone.LeaseKey); got != jlDone.FencingToken {
		t.Fatalf("HighWaterFence = %d, want %d", got, jlDone.FencingToken)
	}
	if code, resp := postC19Usage(t, app, tokHanzo, "hanzo", "job-fence-1", "5.00", highWire); code != http.StatusOK {
		t.Fatalf("POST highWire = %d %v, want 200", code, resp)
	}

	// 2. Monotonic fencing preservation: stale lower-fencing-token receipt REJECTED fail-closed!
	if _, err := rlog.SettleVerifiedReceipt(context.Background(), "hanzo", staleWire, computeSigner.PublicKey(), nil); !errors.Is(err, billing.ErrStaleReceiptFence) {
		t.Fatalf("stale ReceiptLog err = %v, want ErrStaleReceiptFence", err)
	}
	if code, resp := postC19Usage(t, app, tokHanzo, "hanzo", "job-fence-stale", "1.00", staleWire); code != http.StatusConflict {
		t.Fatalf("stale HTTP POST = %d %v, want 409 Conflict", code, resp)
	}
	if _, err := compute.ReplayComputeReceipts([]compute.ComputeReceiptEnvelope{highComp, staleComp}, computeSigner.PublicKey()); !errors.Is(err, compute.ErrStaleFencingToken) {
		t.Fatalf("compute.ReplayComputeReceipts regressive err = %v, want ErrStaleFencingToken", err)
	}

	// Network mesh monotonic fencing: both lower (<) and equal (==) distinct tokens rejected fail-closed!
	hanzoMesh := emitMeshPlacementAndFailoverLifecycle(
		t, meshFencing, networkSigner,
		"hanzo", "mesh-fence-app", "n1", "us-west-1", "n2", "us-east-1", "n3", "eu-west-1", now,
	)
	staleMesh := hanzoMesh[2]
	staleMesh.JobID = "mesh-fence-app:stale-failover"
	staleMesh.AttemptID = "stale-99"
	staleMesh.FencingToken = hanzoMesh[2].FencingToken - 1
	staleMesh.Verification.QuasarEpoch = staleMesh.FencingToken
	if err := networkSigner.Sign(&staleMesh); err != nil {
		t.Fatalf("sign staleMesh: %v", err)
	}
	if _, err := network.ReplayMeshReceipts(append(slices.Clone(hanzoMesh), staleMesh), networkSigner.PublicKey(), "hanzo"); !errors.Is(err, network.ErrMeshStaleFencingToken) {
		t.Fatalf("network.ReplayMeshReceipts lower token err = %v, want ErrMeshStaleFencingToken", err)
	}
	equalMesh := staleMesh
	equalMesh.JobID = "mesh-fence-app:dup-token-failover"
	equalMesh.AttemptID = "dup-100"
	equalMesh.FencingToken = hanzoMesh[2].FencingToken
	equalMesh.Verification.QuasarEpoch = equalMesh.FencingToken
	if err := networkSigner.Sign(&equalMesh); err != nil {
		t.Fatalf("sign equalMesh: %v", err)
	}
	if _, err := network.ReplayMeshReceipts(append(slices.Clone(hanzoMesh), equalMesh), networkSigner.PublicKey(), "hanzo"); !errors.Is(err, network.ErrMeshStaleFencingToken) {
		t.Fatalf("network.ReplayMeshReceipts equal token err = %v, want ErrMeshStaleFencingToken", err)
	}

	// 3. Strict cross-tenant isolation: acme CANNOT replay or claim hanzo receipts!
	if _, err := rlog.SettleVerifiedReceipt(context.Background(), "acme", highWire, computeSigner.PublicKey(), nil); !errors.Is(err, billing.ErrReceiptOrgMismatch) {
		t.Fatalf("cross-tenant ReceiptLog err = %v, want ErrReceiptOrgMismatch", err)
	}
	if code, resp := postC19Usage(t, app, tokAcme, "acme", "steal-hanzo", "5.00", highWire); code != http.StatusForbidden {
		t.Fatalf("cross-tenant HTTP POST = %d %v, want 403 Forbidden", code, resp)
	}
	// acme attempts to rewrite OrgID = "acme" and recompute ReceiptID -> ML-DSA-65 rejects!
	rewrittenOrg := highWire
	rewrittenOrg.OrgID = "acme"
	rewrittenOrg.ReceiptID, _ = rewrittenOrg.ComputeReceiptID()
	if code, resp := postC19Usage(t, app, tokAcme, "acme", "rewrite-hanzo", "5.00", rewrittenOrg); code != http.StatusBadRequest {
		t.Fatalf("rewritten OrgID HTTP POST = %d %v, want 400 Bad Request", code, resp)
	}
	if _, err := billing.ReplayVerifiedReceiptsWithKeys([]billing.ReceiptEnvelopeV1{highWire}, keyring, "acme"); !errors.Is(err, billing.ErrReceiptOrgMismatch) {
		t.Fatalf("ReplayVerifiedReceiptsWithKeys cross-org err = %v, want ErrReceiptOrgMismatch", err)
	}
	if _, err := network.ReplayMeshReceipts(hanzoMesh, networkSigner.PublicKey(), "acme"); !errors.Is(err, network.ErrMeshOrgMismatch) {
		t.Fatalf("ReplayMeshReceipts cross-org err = %v, want ErrMeshOrgMismatch", err)
	}

	// 4. Forged receipt signed by untrusted attacker key -> rejected everywhere!
	if _, err := rlog.SettleVerifiedReceipt(context.Background(), "hanzo", forgedWire, computeSigner.PublicKey(), nil); !errors.Is(err, billing.ErrReceiptSignatureInvalid) {
		t.Fatalf("forged ReceiptLog err = %v, want ErrReceiptSignatureInvalid", err)
	}
	if code, resp := postC19Usage(t, app, tokHanzo, "hanzo", "forged-1", "9.00", forgedWire); code != http.StatusBadRequest {
		t.Fatalf("forged HTTP POST = %d %v, want 400 Bad Request", code, resp)
	}
	if _, err := billing.ReplayVerifiedReceiptsWithKeys([]billing.ReceiptEnvelopeV1{forgedWire}, keyring, "hanzo"); !errors.Is(err, billing.ErrReceiptSignatureInvalid) {
		t.Fatalf("forged ReplayVerifiedReceiptsWithKeys err = %v, want ErrReceiptSignatureInvalid", err)
	}

	// Confirm ZERO extra ledger mutations across all rejected stale/cross-tenant/forged attempts!
	if writes.Load() != 1 {
		t.Fatalf("ReceiptLog writes = %d, want strictly 1", writes.Load())
	}
	balHanzo, err := fin.Balance(context.Background(), "hanzo", walletFor("hanzo"), "usd", false)
	if err != nil {
		t.Fatalf("balance hanzo: %v", err)
	}
	balAcme, err := fin.Balance(context.Background(), "acme", walletFor("acme"), "usd", false)
	if err != nil {
		t.Fatalf("balance acme: %v", err)
	}
	if balHanzo.Cents() != 4500 {
		t.Fatalf("hanzo balance = %d cents, want 4500 ($50 - $5)", balHanzo.Cents())
	}
	if balAcme.Cents() != 5000 {
		t.Fatalf("acme balance = %d cents, want 5000 (untouched)", balAcme.Cents())
	}
}
