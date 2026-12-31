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

package manifest

import (
	"strings"
	"testing"
)

// serving is the model-serving surface, KServe InferenceServices, which the ml
// app alone answers.
var serving = []string{"/v1/ai/models", "/v1/ai/serving"}

// servingOwner is the ONE app those prefixes belong to.
const servingOwner = "ml"

// TestOnlyOneAppAnswersTheServingPrefixes refuses a second app under the
// serving prefixes.
func TestOnlyOneAppAnswersTheServingPrefixes(t *testing.T) {
	granted := 0
	for _, a := range Apps {
		for _, pre := range a.Prefixes {
			for _, s := range serving {
				if !under(pre, s) {
					continue
				}
				granted++
				if a.Name == servingOwner {
					continue
				}
				t.Errorf("app %q claims %q under %s, which only %q serves", a.Name, pre, s, servingOwner)
			}
		}
	}

	// A gate that examined nothing passes. Every way this could see zero grants —
	// a renamed row, a narrowed prefix, a manifest that no longer carries the
	// serving plane at all — is a defect that would otherwise arrive here as a
	// green tick. It is not hypothetical for this fleet: narrowing ai's row to
	// "/v1/ai" took the whole inference surface off the wire with every probe green
	// (see TestInferenceSurfaceIsRoutable).
	if granted == 0 {
		t.Fatalf("no app claims anything under %v — either the serving plane lost its routing "+
			"grant (nothing answers /v1/ai/models) or the prefix was renamed and this gate now "+
			"proves nothing", serving)
	}
	t.Logf("%d grants under %v, all held by %q", granted, serving, servingOwner)
}

// TestTheServingOwnerStillClaimsItsOwnLeaves is the other half, and it is the
// half the ai incident argues for: a gate that only refuses INTRUDERS stays green
// when the owner itself disappears.
//
// The leaves are named individually rather than asserted as a count, because the
// failure that matters is one address going unserved — GET /v1/ai/models
// answering 404 with the pod Ready — and a count cannot say which one.
func TestTheServingOwnerStillClaimsItsOwnLeaves(t *testing.T) {
	for _, p := range []string{
		"/v1/ai/models",
		"/v1/ai/models/x",
		"/v1/ai/models/x/predict",
		"/v1/ai/serving/health",
	} {
		if !claims(servingOwner, p) {
			t.Errorf("app %q does not claim %s — the address is published in the fleet document and "+
				"nothing routes it, which is a 404 on a live surface with every probe green",
				servingOwner, p)
		}
	}
}

// under reports whether prefix falls under the product prefix root: the root
// itself, or a path segment beneath it. It is segment-aware on purpose —
// "/v1/mlops" is a different product from "/v1/ml" and a string-prefix test
// would charge it with squatting one it never touched.
func under(prefix, root string) bool {
	if prefix == root {
		return true
	}
	return strings.HasPrefix(prefix, root+"/")
}
