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

// Package grants implements the direct scoped-grant mint, listing, revocation,
// scope-enforcement, and budget-metering API (/v1/grants) for autonomous
// research writes and gpu-jobs workflow submissions.
//
// Authenticated org admins (principal.IsOrgAdmin or principal.Super) can mint
// scoped bearer grants directly without starting a coding run, specifying a
// closed set of scopes (such as research:write and workflow:gpu-jobs:submit),
// a strict budget cap, and an explicit expiry. Each grant's raw bearer token
// is returned once at mint time and stored only as a SHA-256 digest.
//
// Grants are revocable, listable per org, and enforced with atomic budget
// metering so requests are denied whenever a grant is revoked, expired,
// out of scope, or out of budget.
package grants
