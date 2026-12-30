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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"strconv"
	"strings"
)

// VerifierMode selects the deterministic server-side grading strategy for a task.
type VerifierMode string

const (
	VerifyNumeric       VerifierMode = "numeric"
	VerifyCanonicalJSON VerifierMode = "canonical_json"
	VerifyExactText     VerifierMode = "exact_text"

	maxNumericLiteralLen = 64
	maxScientificExp     = 308
	maxJSONDepth         = 32
	maxJSONNodes         = 4096
)

// TaskSpec defines one curated verifiable RLVR task held server-side.
// ExpectedAnswer and WitnessPolicy are NEVER returned in lease responses.
type TaskSpec struct {
	TaskID             string
	Domain             string
	Prompt             string
	Mode               VerifierMode
	ExpectedAnswer     string
	NumericTolerance   float64
	RequiredWitnessKey string
	MinTraceLen        int
	BaseRewardMicroAI  uint64
}

// DefaultTaskBank returns the deterministic, curated public RLVR tasks across
// math, code, tool, and reasoning domains.
func DefaultTaskBank() []TaskSpec {
	return []TaskSpec{
		{
			TaskID:             "rlvr-math-001",
			Domain:             DomainMath,
			Prompt:             "Compute the exact sum of the first 25 positive odd integers (1 + 3 + 5 + ... + 49). Return the integer value.",
			Mode:               VerifyNumeric,
			ExpectedAnswer:     "625",
			NumericTolerance:   1e-9,
			RequiredWitnessKey: "steps_checked",
			MinTraceLen:        8,
			BaseRewardMicroAI:  DefaultBaseRewardMicroAI,
		},
		{
			TaskID:             "rlvr-math-002",
			Domain:             DomainMath,
			Prompt:             "Solve for x: 7x + 19 = 110. Return the exact rational or integer value.",
			Mode:               VerifyNumeric,
			ExpectedAnswer:     "13",
			NumericTolerance:   1e-9,
			RequiredWitnessKey: "steps_checked",
			MinTraceLen:        8,
			BaseRewardMicroAI:  DefaultBaseRewardMicroAI,
		},
		{
			TaskID:             "rlvr-math-003",
			Domain:             DomainMath,
			Prompt:             "Evaluate the definite integral of 3*x^2 from x=0 to x=4. Return the exact numeric value.",
			Mode:               VerifyNumeric,
			ExpectedAnswer:     "64",
			NumericTolerance:   1e-6,
			RequiredWitnessKey: "steps_checked",
			MinTraceLen:        8,
			BaseRewardMicroAI:  DefaultBaseRewardMicroAI,
		},
		{
			TaskID:             "rlvr-code-001",
			Domain:             DomainCode,
			Prompt:             "Given the Go slice [5, 2, 9, 1, 5, 6], return the JSON array produced by stable ascending sort with duplicates removed.",
			Mode:               VerifyCanonicalJSON,
			ExpectedAnswer:     `[1,2,5,6,9]`,
			RequiredWitnessKey: "tests_passed",
			MinTraceLen:        8,
			BaseRewardMicroAI:  DefaultBaseRewardMicroAI,
		},
		{
			TaskID:             "rlvr-code-002",
			Domain:             DomainCode,
			Prompt:             "Compute the 10th Fibonacci number F(10) where F(0)=0, F(1)=1. Return the integer value.",
			Mode:               VerifyNumeric,
			ExpectedAnswer:     "55",
			NumericTolerance:   1e-9,
			RequiredWitnessKey: "tests_passed",
			MinTraceLen:        8,
			BaseRewardMicroAI:  DefaultBaseRewardMicroAI,
		},
		{
			TaskID:             "rlvr-tool-001",
			Domain:             DomainTool,
			Prompt:             "Emit the canonical JSON tool call for querying Hanzo chain status: {\"tool\":\"chain_status\",\"args\":{\"chain_id\":36963,\"finalized\":true}}.",
			Mode:               VerifyCanonicalJSON,
			ExpectedAnswer:     `{"tool":"chain_status","args":{"chain_id":36963,"finalized":true}}`,
			RequiredWitnessKey: "schema_valid",
			MinTraceLen:        8,
			BaseRewardMicroAI:  DefaultBaseRewardMicroAI,
		},
		{
			TaskID:             "rlvr-tool-002",
			Domain:             DomainTool,
			Prompt:             "Emit the canonical JSON tool call for verifying an epoch proof: {\"tool\":\"verify_epoch\",\"args\":{\"epoch_id\":1,\"alg\":\"keccak256\"}}.",
			Mode:               VerifyCanonicalJSON,
			ExpectedAnswer:     `{"tool":"verify_epoch","args":{"epoch_id":1,"alg":"keccak256"}}`,
			RequiredWitnessKey: "schema_valid",
			MinTraceLen:        8,
			BaseRewardMicroAI:  DefaultBaseRewardMicroAI,
		},
		{
			TaskID:             "rlvr-reasoning-001",
			Domain:             DomainReasoning,
			Prompt:             "All Zen 8 rollouts are quarantined before gating. Rollout R is a Zen 8 rollout. Is R auto-merged into weights? Answer YES or NO.",
			Mode:               VerifyExactText,
			ExpectedAnswer:     "no",
			RequiredWitnessKey: "logic_digest",
			MinTraceLen:        8,
			BaseRewardMicroAI:  DefaultBaseRewardMicroAI,
		},
		{
			TaskID:             "rlvr-reasoning-002",
			Domain:             DomainReasoning,
			Prompt:             "A graph has 6 vertices and is a tree. How many edges does it have? Return the integer value.",
			Mode:               VerifyNumeric,
			ExpectedAnswer:     "5",
			NumericTolerance:   1e-9,
			RequiredWitnessKey: "logic_digest",
			MinTraceLen:        8,
			BaseRewardMicroAI:  DefaultBaseRewardMicroAI,
		},
	}
}

// IsValidDomain returns true when d is one of the four supported RLVR domains.
func IsValidDomain(d string) bool {
	switch d {
	case DomainMath, DomainCode, DomainTool, DomainReasoning:
		return true
	default:
		return false
	}
}

// VerificationResult summarizes the deterministic server-side grading outcome.
type VerificationResult struct {
	Passed        bool
	Reason        string
	WitnessSHA256 string
}

// VerifyRollout deterministically evaluates reasoning trace, witness integrity,
// and final answer against the server's ground-truth TaskSpec.
func VerifyRollout(task TaskSpec, reasoningTrace, finalAnswer, witness string) VerificationResult {
	trace := strings.TrimSpace(reasoningTrace)
	minTrace := task.MinTraceLen
	if minTrace <= 0 {
		minTrace = 8
	}
	if len(trace) < minTrace {
		return VerificationResult{Passed: false, Reason: "reasoning_trace too short"}
	}
	wit := strings.TrimSpace(witness)
	if wit == "" {
		return VerificationResult{Passed: false, Reason: "verifier_witness is required"}
	}
	witSum := sha256.Sum256([]byte(witness))
	witHex := hex.EncodeToString(witSum[:])

	if err := verifyWitnessStructure(task.RequiredWitnessKey, wit); err != nil {
		return VerificationResult{Passed: false, Reason: err.Error(), WitnessSHA256: witHex}
	}

	ans := strings.TrimSpace(finalAnswer)
	if ans == "" {
		return VerificationResult{Passed: false, Reason: "final_answer is required", WitnessSHA256: witHex}
	}

	switch task.Mode {
	case VerifyNumeric:
		if !matchNumericAnswer(ans, task.ExpectedAnswer, task.NumericTolerance) {
			return VerificationResult{Passed: false, Reason: "numeric answer mismatch", WitnessSHA256: witHex}
		}
	case VerifyCanonicalJSON:
		if !matchCanonicalJSON(ans, task.ExpectedAnswer) {
			return VerificationResult{Passed: false, Reason: "canonical JSON answer mismatch", WitnessSHA256: witHex}
		}
	case VerifyExactText:
		if normalizeText(ans) != normalizeText(task.ExpectedAnswer) {
			return VerificationResult{Passed: false, Reason: "normalized text answer mismatch", WitnessSHA256: witHex}
		}
	default:
		return VerificationResult{Passed: false, Reason: fmt.Sprintf("unsupported verifier mode %q", task.Mode), WitnessSHA256: witHex}
	}

	return VerificationResult{
		Passed:        true,
		Reason:        "verified",
		WitnessSHA256: witHex,
	}
}

func verifyWitnessStructure(requiredKey, witness string) error {
	// Always accept canonical "sha256:<64-hex>" witness digest commitments
	// across all task domains (aligned with Blue RLVR-Node hanzod).
	if strings.HasPrefix(witness, "sha256:") {
		h := strings.TrimPrefix(witness, "sha256:")
		if len(h) == 64 {
			if _, err := hex.DecodeString(h); err == nil {
				return nil
			}
		}
		return errors.New("invalid sha256 verifier_witness digest")
	}
	if requiredKey == "" {
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(witness), &obj); err != nil {
		return fmt.Errorf("verifier_witness must be a sha256:<64-hex> digest or a JSON object containing %q", requiredKey)
	}
	val, ok := obj[requiredKey]
	if !ok || val == nil {
		return fmt.Errorf("verifier_witness missing required key %q", requiredKey)
	}
	if b, isBool := val.(bool); isBool && !b {
		return fmt.Errorf("verifier_witness key %q must not be false", requiredKey)
	}
	if s, isStr := val.(string); isStr && strings.TrimSpace(s) == "" {
		return fmt.Errorf("verifier_witness key %q must not be empty", requiredKey)
	}
	return nil
}

func unwrapBoxed(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, `\boxed{`) && strings.HasSuffix(s, "}") {
		s = strings.TrimSuffix(strings.TrimPrefix(s, `\boxed{`), "}")
	}
	s = strings.Trim(s, "$ \t\r\n")
	return s
}

// isSafeNumericLiteral bounds numeric string length and scientific-notation
// exponents BEFORE passing input to big.Rat.SetString, defeating exponent-bomb
// CPU/OOM DoS (e.g. "1e100000000").
func isSafeNumericLiteral(s string) bool {
	if len(s) == 0 || len(s) > maxNumericLiteralLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.' || c == '/' || c == 'e' || c == 'E') {
			return false
		}
	}
	if strings.Count(s, "/") > 1 {
		return false
	}
	if num, den, hasSlash := strings.Cut(s, "/"); hasSlash {
		if len(num) == 0 || len(den) == 0 || len(num) > 32 || len(den) > 32 {
			return false
		}
		if strings.ContainsAny(s, "eE") {
			return false
		}
		return true
	}
	if idx := strings.IndexAny(s, "eE"); idx >= 0 {
		expStr := s[idx+1:]
		if len(expStr) == 0 || len(expStr) > 5 {
			return false
		}
		expVal, err := strconv.Atoi(expStr)
		if err != nil || expVal < -maxScientificExp || expVal > maxScientificExp {
			return false
		}
	}
	return true
}

func parseRationalOrFloat(s string) (*big.Rat, float64, error) {
	s = unwrapBoxed(s)
	s = strings.ReplaceAll(s, ",", "")
	if !isSafeNumericLiteral(s) {
		return nil, 0, errors.New("numeric literal exceeds safe length or exponent bounds")
	}
	if r, ok := new(big.Rat).SetString(s); ok {
		f, _ := r.Float64()
		return r, f, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, 0, errors.New("not a valid number")
	}
	return nil, f, nil
}

func matchNumericAnswer(gotStr, wantStr string, tol float64) bool {
	gotRat, gotF, err := parseRationalOrFloat(gotStr)
	if err != nil {
		return false
	}
	wantRat, wantF, err := parseRationalOrFloat(wantStr)
	if err != nil {
		return false
	}
	if gotRat != nil && wantRat != nil && gotRat.Cmp(wantRat) == 0 {
		return true
	}
	if tol <= 0 {
		tol = 1e-9
	}
	return math.Abs(gotF-wantF) <= tol
}

func matchCanonicalJSON(gotStr, wantStr string) bool {
	var gotVal, wantVal any
	decGot := json.NewDecoder(strings.NewReader(gotStr))
	decGot.UseNumber()
	if err := decGot.Decode(&gotVal); err != nil {
		return false
	}
	if decGot.More() {
		return false
	}
	var trailing any
	if err := decGot.Decode(&trailing); err == nil {
		return false
	}

	decWant := json.NewDecoder(strings.NewReader(wantStr))
	decWant.UseNumber()
	if err := decWant.Decode(&wantVal); err != nil {
		return false
	}
	gotNodes := 0
	canonGot, ok := canonicalizeJSONNumbers(gotVal, 0, &gotNodes)
	if !ok {
		return false
	}
	wantNodes := 0
	canonWant, ok := canonicalizeJSONNumbers(wantVal, 0, &wantNodes)
	if !ok {
		return false
	}
	return reflect.DeepEqual(canonGot, canonWant)
}

func canonicalizeJSONNumbers(v any, depth int, nodes *int) (any, bool) {
	if depth > maxJSONDepth {
		return nil, false
	}
	*nodes++
	if *nodes > maxJSONNodes {
		return nil, false
	}
	switch x := v.(type) {
	case json.Number:
		raw := x.String()
		if !isSafeNumericLiteral(raw) {
			return nil, false
		}
		if r, ok := new(big.Rat).SetString(raw); ok {
			return r.RatString(), true
		}
		return raw, true
	case []any:
		out := make([]any, len(x))
		for i := range x {
			c, ok := canonicalizeJSONNumbers(x[i], depth+1, nodes)
			if !ok {
				return nil, false
			}
			out[i] = c
		}
		return out, true
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			c, ok := canonicalizeJSONNumbers(val, depth+1, nodes)
			if !ok {
				return nil, false
			}
			out[k] = c
		}
		return out, true
	default:
		return v, true
	}
}

func normalizeText(s string) string {
	s = unwrapBoxed(s)
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.Trim(s, ".,!?;:\"'`")
	fields := strings.Fields(s)
	return strings.Join(fields, " ")
}
