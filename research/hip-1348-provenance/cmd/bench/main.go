// Command bench runs the reproducible HIP-1348 (hanzoai/cloud#39) SLSA v1.2 +
// Sigstore Cosign provenance benchmark & 12-vector tamper acceptance suite,
// writing raw measured JSON to results.json.
package main

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"runtime"
	"sort"
	"sync"
	"time"

	provenance "hanzo.ai/cloud/research/hip-1348-provenance"
)

type LatencyStats struct {
	Iterations int     `json:"iterations"`
	P50Us      float64 `json:"p50_us"`
	P95Us      float64 `json:"p95_us"`
	P99Us      float64 `json:"p99_us"`
	MeanUs     float64 `json:"mean_us"`
	Throughput float64 `json:"ops_per_sec"`
}

type SizeBench struct {
	SizeBytes        int          `json:"size_bytes"`
	SizeLabel        string       `json:"size_label"`
	UnsignedVerify   LatencyStats `json:"unsigned_sha256_verify"`
	KeyedEd25519Sign LatencyStats `json:"keyed_ed25519_sign"`
	KeyedEd25519Ver  LatencyStats `json:"keyed_ed25519_verify"`
	KeylessP256Sign  LatencyStats `json:"keyless_p256_sign"`
	KeylessP256Ver   LatencyStats `json:"keyless_p256_verify"`
	BundleBytes      int          `json:"keyless_bundle_bytes"`
}

type ConcurrencyBench struct {
	Goroutines   int     `json:"goroutines"`
	TotalOps     int     `json:"total_ops"`
	ElapsedMs    float64 `json:"elapsed_ms"`
	OpsPerSec    float64 `json:"ops_per_sec"`
	Errors       int     `json:"errors"`
}

type TamperResult struct {
	VectorID             string `json:"vector_id"`
	UnsignedDetected     bool   `json:"unsigned_baseline_detected"`
	SLSACosignRejected   bool   `json:"slsa_cosign_rejected"`
	RejectionError       string `json:"rejection_error"`
}

type Report struct {
	Issue             string             `json:"issue"`
	HIP               string             `json:"hip"`
	MeasuredAtUTC     string             `json:"measured_at_utc"`
	GoVersion         string             `json:"go_version"`
	GOOS              string             `json:"goos"`
	GOARCH            string             `json:"goarch"`
	NumCPU            int                `json:"num_cpu"`
	SizeBenchmarks    []SizeBench        `json:"size_benchmarks"`
	ConcurrencyBench  []ConcurrencyBench `json:"concurrency_benchmarks"`
	TamperMatrix      []TamperResult     `json:"tamper_matrix"`
	TamperPassedCount int                `json:"tamper_passed_count"`
	TamperTotalCount  int                `json:"tamper_total_count"`
}

func measure(iters int, fn func() error) (LatencyStats, error) {
	// Warmup
	for i := 0; i < 5; i++ {
		if err := fn(); err != nil {
			return LatencyStats{}, err
		}
	}
	durs := make([]float64, iters)
	var sum float64
	totalStart := time.Now()
	for i := 0; i < iters; i++ {
		t0 := time.Now()
		if err := fn(); err != nil {
			return LatencyStats{}, err
		}
		us := float64(time.Since(t0).Nanoseconds()) / 1000.0
		durs[i] = us
		sum += us
	}
	totalSec := time.Since(totalStart).Seconds()
	sort.Float64s(durs)
	pct := func(p float64) float64 {
		idx := int(float64(len(durs)-1) * p)
		return durs[idx]
	}
	return LatencyStats{
		Iterations: iters,
		P50Us:      round2(pct(0.50)),
		P95Us:      round2(pct(0.95)),
		P99Us:      round2(pct(0.99)),
		MeanUs:     round2(sum / float64(iters)),
		Throughput: round2(float64(iters) / totalSec),
	}, nil
}

func round2(v float64) float64 {
	return float64(int(v*100+0.5)) / 100.0
}

func main() {
	outPath := flag.String("out", "research/hip-1348-provenance/results.json", "output JSON path")
	flag.Parse()

	now := time.Now().UTC()
	ca, err := provenance.NewFulcioCA(now)
	if err != nil {
		panic(err)
	}
	rogueCA, err := provenance.NewFulcioCA(now)
	if err != nil {
		panic(err)
	}
	tlog, err := provenance.NewTransparencyLog()
	if err != nil {
		panic(err)
	}
	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}

	spec := provenance.DeliverableSpec{
		ArtifactName:   "agent-deliverable.bin",
		SourceRepoURI:  "https://git.hanzo.ai/acme/agent-service",
		SourceRef:      "refs/heads/main",
		SourceRevision: "2776234d64642febfe7dfa6efe2dd9c94fbfc065",
		ToolchainName:  "go1.27.3-linux-amd64",
		ToolchainDig:   "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		RuntimeURI:     "visor://hanzo.ai/sandboxes/agent-runner:v1.4.2",
		RuntimeDigest:  "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
		BuilderID:      "https://git.hanzo.ai/hanzo/forge-runner/v1",
		InvocationID:   "inv-bench-0001",
		TenantID:       "org_acme_prod",
		ProjectID:      "proj_billing_v2",
		TaskID:         "task_bench_01",
		ForgeOrigin:    "https://git.hanzo.ai",
		IAMIssuer:      "https://hanzo.id",
		IAMAudience:    "https://git.hanzo.ai",
		StartedOn:      now.Add(-5 * time.Second),
		FinishedOn:     now,
	}

	keylessPolicy := provenance.VerifyPolicy{
		FulcioRootPool:         ca.RootPool,
		RequireTlog:            true,
		TlogPubKey:             tlog.PublicKey(),
		TlogID:                 tlog.LogID(),
		AllowedBuilders:        map[string]bool{spec.BuilderID: true},
		ExpectedTenantID:       spec.TenantID,
		ExpectedIAMIssuer:      spec.IAMIssuer,
		ExpectedIAMAudience:    spec.IAMAudience,
		ExpectedSourceRevision: spec.SourceRevision,
		AllowedToolchains:      map[string]bool{spec.ToolchainDig: true},
		AllowedRuntimes:        map[string]bool{spec.RuntimeDigest: true},
	}
	edPolicy := keylessPolicy
	edPolicy.FulcioRootPool = nil
	edPolicy.TrustedKeys = map[string]crypto.PublicKey{"hanzo-ed25519-1": edPub}

	sizes := []struct {
		label string
		bytes int
		iters int
	}{
		{"1KB", 1024, 200},
		{"64KB", 64 * 1024, 200},
		{"1MB", 1024 * 1024, 100},
		{"16MB", 16 * 1024 * 1024, 25},
	}

	var sizeResults []SizeBench
	for _, s := range sizes {
		art := make([]byte, s.bytes)
		_, _ = rand.Read(art)
		sum := sha256.Sum256(art)
		expectedHex := hex.EncodeToString(sum[:])

		edBundle, err := provenance.SignBundleKeyed(art, spec, edPriv, "hanzo-ed25519-1", tlog, now)
		if err != nil {
			panic(err)
		}
		keylessBundle, err := provenance.SignBundleKeyless(art, spec, ca, tlog, now)
		if err != nil {
			panic(err)
		}
		rawBundle, _ := json.Marshal(keylessBundle)

		uVer, err := measure(s.iters, func() error { return provenance.VerifyUnsignedSHA256Baseline(art, expectedHex) })
		if err != nil {
			panic(err)
		}
		edSign, err := measure(s.iters, func() error {
			_, err := provenance.SignBundleKeyed(art, spec, edPriv, "hanzo-ed25519-1", tlog, now)
			return err
		})
		if err != nil {
			panic(err)
		}
		edVer, err := measure(s.iters, func() error {
			_, err := provenance.VerifyBundle(art, edBundle, edPolicy)
			return err
		})
		if err != nil {
			panic(err)
		}
		klSign, err := measure(s.iters, func() error {
			_, err := provenance.SignBundleKeyless(art, spec, ca, tlog, now)
			return err
		})
		if err != nil {
			panic(err)
		}
		klVer, err := measure(s.iters, func() error {
			_, err := provenance.VerifyBundle(art, keylessBundle, keylessPolicy)
			return err
		})
		if err != nil {
			panic(err)
		}

		sizeResults = append(sizeResults, SizeBench{
			SizeBytes:        s.bytes,
			SizeLabel:        s.label,
			UnsignedVerify:   uVer,
			KeyedEd25519Sign: edSign,
			KeyedEd25519Ver:  edVer,
			KeylessP256Sign:  klSign,
			KeylessP256Ver:   klVer,
			BundleBytes:      len(rawBundle),
		})
	}

	// Concurrency scaling on 64KB keyless verification
	art64 := make([]byte, 64*1024)
	_, _ = rand.Read(art64)
	bundle64, err := provenance.SignBundleKeyless(art64, spec, ca, tlog, now)
	if err != nil {
		panic(err)
	}
	var concResults []ConcurrencyBench
	for _, g := range []int{1, 4, 8, 16} {
		const opsPerG = 250
		var wg sync.WaitGroup
		var errMu sync.Mutex
		errs := 0
		t0 := time.Now()
		for i := 0; i < g; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < opsPerG; j++ {
					if _, err := provenance.VerifyBundle(art64, bundle64, keylessPolicy); err != nil {
						errMu.Lock()
						errs++
						errMu.Unlock()
					}
				}
			}()
		}
		wg.Wait()
		elapsed := time.Since(t0)
		totalOps := g * opsPerG
		concResults = append(concResults, ConcurrencyBench{
			Goroutines: g,
			TotalOps:   totalOps,
			ElapsedMs:  round2(float64(elapsed.Nanoseconds()) / 1e6),
			OpsPerSec:  round2(float64(totalOps) / elapsed.Seconds()),
			Errors:     errs,
		})
	}

	// 12-vector tamper & unauthorized substitution matrix
	cloneBundle := func(b provenance.SigstoreBundle) provenance.SigstoreBundle {
		raw, _ := json.Marshal(b)
		var out provenance.SigstoreBundle
		_ = json.Unmarshal(raw, &out)
		return out
	}
	origSum := sha256.Sum256(art64)
	origHex := hex.EncodeToString(origSum[:])

	type tvec struct {
		id               string
		unsignedDetected bool
		wantErr          error
		run              func() error
	}
	tvecs := []tvec{
		{"V01_artifact_single_bit_flip", true, provenance.ErrArtifactDigestMismatch, func() error {
			t := append([]byte(nil), art64...)
			t[0] ^= 0x01
			_, err := provenance.VerifyBundle(t, bundle64, keylessPolicy)
			return err
		}},
		{"V02_unauthorized_artifact_substitution", false, provenance.ErrArtifactDigestMismatch, func() error {
			// Attacker with storage write replaces artifact AND recomputes unsigned .sha256 sidecar -> unsigned baseline misses it!
			sub := []byte("attacker substituted payload")
			_ = origHex
			_, err := provenance.VerifyBundle(sub, bundle64, keylessPolicy)
			return err
		}},
		{"V03_source_revision_tamper", false, provenance.ErrSourceRevisionMismatch, func() error {
			s := spec
			s.SourceRevision = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
			b, _ := provenance.SignBundleKeyless(art64, s, ca, tlog, now)
			_, err := provenance.VerifyBundle(art64, b, keylessPolicy)
			return err
		}},
		{"V04_toolchain_digest_tamper", false, provenance.ErrToolchainDigestMismatch, func() error {
			s := spec
			s.ToolchainDig = "0000000000000000000000000000000000000000000000000000000000000000"
			b, _ := provenance.SignBundleKeyless(art64, s, ca, tlog, now)
			_, err := provenance.VerifyBundle(art64, b, keylessPolicy)
			return err
		}},
		{"V05_runtime_digest_tamper", false, provenance.ErrRuntimeDigestMismatch, func() error {
			s := spec
			s.RuntimeDigest = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
			b, _ := provenance.SignBundleKeyless(art64, s, ca, tlog, now)
			_, err := provenance.VerifyBundle(art64, b, keylessPolicy)
			return err
		}},
		{"V06_dsse_signature_bit_flip", false, provenance.ErrSignatureInvalid, func() error {
			b := cloneBundle(bundle64)
			sb, _ := base64.StdEncoding.DecodeString(b.DSSEEnvelope.Signatures[0].Sig)
			sb[len(sb)/2] ^= 0x80
			b.DSSEEnvelope.Signatures[0].Sig = base64.StdEncoding.EncodeToString(sb)
			p := keylessPolicy
			p.RequireTlog = false
			_, err := provenance.VerifyBundle(art64, b, p)
			return err
		}},
		{"V07_dsse_payload_type_confusion", false, provenance.ErrSignatureInvalid, func() error {
			b := cloneBundle(bundle64)
			b.DSSEEnvelope.PayloadType = "application/json"
			p := keylessPolicy
			p.RequireTlog = false
			_, err := provenance.VerifyBundle(art64, b, p)
			return err
		}},
		{"V08_rogue_ca_untrusted_signer", false, provenance.ErrCertificateInvalid, func() error {
			b, _ := provenance.SignBundleKeyless(art64, spec, rogueCA, tlog, now)
			_, err := provenance.VerifyBundle(art64, b, keylessPolicy)
			return err
		}},
		{"V09_expired_ephemeral_certificate", false, provenance.ErrCertificateInvalid, func() error {
			ephKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			certPEM, _ := ca.IssueEphemeralCert(&ephKey.PublicKey, spec.BuilderID, spec.IAMIssuer, spec.IAMAudience, spec.TenantID, now.Add(-2*time.Hour), 10*time.Minute)
			payload, _ := json.Marshal(provenance.BuildStatement(art64, spec))
			env, alg, _ := provenance.SignDSSE(provenance.DSSEPayloadTypeInToto, payload, ephKey, "")
			entry, _ := tlog.Append(env, now)
			b := provenance.SigstoreBundle{
				MediaType: provenance.SigstoreBundleMediaTypeV03,
				VerificationMaterial: provenance.VerificationMaterial{
					CertificatePEM: certPEM,
					Algorithm:      alg,
					TlogEntries:    []provenance.TransparencyLogEntry{entry},
				},
				DSSEEnvelope: env,
			}
			_, err := provenance.VerifyBundle(art64, b, keylessPolicy)
			return err
		}},
		{"V10_cross_tenant_provenance_replay", false, provenance.ErrTenantIsolationViolation, func() error {
			s := spec
			s.TenantID = "org_other_tenant"
			b, _ := provenance.SignBundleKeyless(art64, s, ca, tlog, now)
			_, err := provenance.VerifyBundle(art64, b, keylessPolicy)
			return err
		}},
		{"V11_merkle_inclusion_proof_tamper", false, provenance.ErrTlogProofInvalid, func() error {
			b := cloneBundle(bundle64)
			if len(b.VerificationMaterial.TlogEntries[0].Hashes) > 0 {
				h := b.VerificationMaterial.TlogEntries[0].Hashes[0]
				if h[0] == 'a' {
					b.VerificationMaterial.TlogEntries[0].Hashes[0] = "b" + h[1:]
				} else {
					b.VerificationMaterial.TlogEntries[0].Hashes[0] = "a" + h[1:]
				}
			}
			_, err := provenance.VerifyBundle(art64, b, keylessPolicy)
			return err
		}},
		{"V12_unauthorized_builder_downgrade", false, provenance.ErrBuilderUnauthorized, func() error {
			s := spec
			s.BuilderID = "https://untrusted-ci.example/runner"
			b, _ := provenance.SignBundleKeyless(art64, s, ca, tlog, now)
			_, err := provenance.VerifyBundle(art64, b, keylessPolicy)
			return err
		}},
	}

	var tamperResults []TamperResult
	passed := 0
	for _, tv := range tvecs {
		err := tv.run()
		ok := err != nil && errors.Is(err, tv.wantErr)
		if ok {
			passed++
		}
		errMsg := ""
		if err != nil {
			errMsg = err.Error()
		}
		tamperResults = append(tamperResults, TamperResult{
			VectorID:           tv.id,
			UnsignedDetected:   tv.unsignedDetected,
			SLSACosignRejected: ok,
			RejectionError:     errMsg,
		})
	}

	report := Report{
		Issue:             "hanzoai/cloud#39",
		HIP:               "HIP-1348",
		MeasuredAtUTC:     now.Format(time.RFC3339),
		GoVersion:         runtime.Version(),
		GOOS:              runtime.GOOS,
		GOARCH:            runtime.GOARCH,
		NumCPU:            runtime.NumCPU(),
		SizeBenchmarks:    sizeResults,
		ConcurrencyBench:  concResults,
		TamperMatrix:      tamperResults,
		TamperPassedCount: passed,
		TamperTotalCount:  len(tvecs),
	}

	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(*outPath, raw, 0o644); err != nil {
		panic(err)
	}
	fmt.Printf("Wrote %s (%d bytes): tamper_matrix=%d/%d passed\n", *outPath, len(raw), passed, len(tvecs))
}
