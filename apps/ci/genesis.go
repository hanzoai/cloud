package ci

// genesis.go — the six-state Genesis ledger of one commit.
//
// A state is not a flag somebody sets. Each is computed, at read time, from the
// evidence that is authoritative for it, and the answer carries that evidence:
//
//	source_merged            the forge: the commit is reachable from the default branch
//	manual_qualification     a human's attestation (a machine cannot qualify by hand)
//	native_ci_qualified      the run events: the latest attempt of every workflow succeeded
//	release_authorization    a SuperAdmin's attestation, given only over a qualified commit
//	deployed                 the deployer's report of an image digest, checked against the
//	                         forge's smoked/sha256-<digest> record naming THIS commit
//	live_acceptance_verified an acceptance report of that same verified digest
//
// A forge that cannot be read is an error of the read, never an unmet state: "not
// merged" and "could not find out" are different answers and only one of them is
// evidence.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"hanzo.ai/cloud/forge"
	"zap-proto.io/zip"
)

// The state names, in the order a commit passes through them.
const (
	stateMerged     = "source_merged"
	stateManual     = "manual_qualification"
	stateNativeCI   = "native_ci_qualified"
	stateAuthorized = "release_authorization"
	stateDeployed   = "deployed"
	stateLive       = "live_acceptance_verified"
)

var titles = map[string]string{
	stateMerged:     "Source Merged",
	stateManual:     "Manual Qualification",
	stateNativeCI:   "Native CI Qualified",
	stateAuthorized: "Release Authorization",
	stateDeployed:   "Deployed",
	stateLive:       "Live Acceptance Verified",
}

// evidence is one fact a state rests on.
type evidence struct {
	// Kind says what the fact is: forge, run, attestation.
	Kind string `json:"kind"`
	// Ref names it: a run's key, an attestation id, a branch.
	Ref string `json:"ref"`
	// By is who or what stated it.
	By string `json:"by,omitempty"`
	// At is when, in unix seconds; 0 when the fact has no time.
	At int64 `json:"at,omitempty"`
	// Detail is the one sentence that makes it checkable.
	Detail string `json:"detail,omitempty"`
}

// stateView is one state of one commit.
type stateView struct {
	// State is the machine name; Title is the name people use.
	State string `json:"state"`
	Title string `json:"title"`
	// Met is whether the evidence for this state holds right now.
	Met bool `json:"met"`
	// Evidence is what it rests on; empty when nothing was found.
	Evidence []evidence `json:"evidence"`
	// Why says what is missing, when Met is false.
	Why string `json:"why,omitempty"`
}

// genesis is the ledger of one commit of one repository.
type genesis struct {
	Repo   string `json:"repo"`
	Commit string `json:"commit"`
	// States are the six, in order.
	States []stateView `json:"states"`
	// Reached is the last state met without a gap from the first; empty when
	// the commit has not reached source_merged.
	Reached string `json:"reached"`
	// ReadAt is when the evidence was read, in unix seconds.
	ReadAt int64 `json:"readAt"`
}

// compute reads the evidence for one commit.
func (s *service) compute(ctx context.Context, l *ledger, repo, commit string) (*genesis, error) {
	owner, name, ok := splitRepo(repo)
	if !ok || !fullSHA(commit) {
		return nil, zip.ErrBadRequest("ci: a ledger is read for owner/name and a full 40-character commit")
	}
	commit = strings.ToLower(commit)
	g := &genesis{Repo: repo, Commit: commit, ReadAt: time.Now().Unix()}
	add := func(st string, met bool, why string, ev ...evidence) {
		v := stateView{State: st, Title: titles[st], Met: met, Evidence: append([]evidence{}, ev...)}
		if !met {
			v.Why = why
		}
		g.States = append(g.States, v)
	}

	// 1. Source Merged — the forge.
	merged, err := s.forge.Merged(ctx, owner, name, commit)
	if err != nil {
		return nil, forgeErr(err)
	}
	if merged {
		add(stateMerged, true, "", evidence{Kind: "forge", Ref: repo, Detail: "the commit is reachable from the default branch"})
	} else {
		add(stateMerged, false, "the forge does not hold this commit on the default branch")
	}

	// 2. Manual Qualification — a human's attestation.
	manual, err := l.attestations(ctx, repo, commit, attestManual)
	if err != nil {
		return nil, zip.Errorf(503, "ci: the ledger could not be read: %v", err)
	}
	add(stateManual, len(manual) > 0, "no one has qualified this commit by hand", attestEvidence(manual)...)

	// 3. Native CI Qualified — the run events.
	events, err := l.onCommit(ctx, repo, commit)
	if err != nil {
		return nil, zip.Errorf(503, "ci: the ledger could not be read: %v", err)
	}
	passed, latest := qualified(events)
	switch {
	case passed:
		add(stateNativeCI, true, "", runEvidence(latest)...)
	case len(latest) == 0:
		add(stateNativeCI, false, "no completed run is recorded for this commit")
	default:
		add(stateNativeCI, false, "a workflow's latest attempt did not succeed: "+failing(latest), runEvidence(latest)...)
	}

	// 4. Release Authorization — a SuperAdmin's attestation over a qualified commit.
	auth, err := l.attestations(ctx, repo, commit, attestAuthorized)
	if err != nil {
		return nil, zip.Errorf(503, "ci: the ledger could not be read: %v", err)
	}
	switch {
	case len(auth) == 0:
		add(stateAuthorized, false, "the release has not been authorized")
	case !passed:
		add(stateAuthorized, false, "an authorization exists but the commit is no longer natively qualified", attestEvidence(auth)...)
	default:
		add(stateAuthorized, true, "", attestEvidence(auth)...)
	}

	// 5. Deployed — a report whose digest the forge says was built from this commit.
	deployed, err := l.attestations(ctx, repo, commit, attestDeployed)
	if err != nil {
		return nil, zip.Errorf(503, "ci: the ledger could not be read: %v", err)
	}
	verified := map[string]bool{}
	var deployEv []evidence
	var unproven []string
	for _, d := range deployed {
		built, found, err := s.forge.Smoked(ctx, owner, name, d.Subject)
		if err != nil {
			return nil, forgeErr(err)
		}
		if found && strings.EqualFold(built, commit) {
			verified[d.Subject] = true
			deployEv = append(deployEv, attestEvidence([]attestation{d})...)
			deployEv[len(deployEv)-1].Detail = fmt.Sprintf("%s deployed as %s; the forge records that digest as built from this commit", d.Subject, d.Service)
		} else {
			unproven = append(unproven, d.Subject)
		}
	}
	switch {
	case len(verified) > 0:
		add(stateDeployed, true, "", deployEv...)
	case len(unproven) > 0:
		add(stateDeployed, false, "the forge does not record "+strings.Join(unproven, ", ")+" as built from this commit")
	default:
		add(stateDeployed, false, "no deployment of this commit has been reported")
	}

	// 6. Live Acceptance Verified — acceptance of a digest that is verifiably this commit's.
	live, err := l.attestations(ctx, repo, commit, attestLive)
	if err != nil {
		return nil, zip.Errorf(503, "ci: the ledger could not be read: %v", err)
	}
	var liveEv []evidence
	for _, a := range live {
		if verified[a.Subject] {
			liveEv = append(liveEv, attestEvidence([]attestation{a})...)
		}
	}
	switch {
	case len(liveEv) > 0:
		add(stateLive, true, "", liveEv...)
	case len(live) > 0:
		add(stateLive, false, "an acceptance was reported for a digest that is not a verified deployment of this commit")
	default:
		add(stateLive, false, "live acceptance has not been verified")
	}

	for _, v := range g.States {
		if !v.Met {
			break
		}
		g.Reached = v.State
	}
	return g, nil
}

func attestEvidence(as []attestation) []evidence {
	out := make([]evidence, 0, len(as))
	for _, a := range as {
		out = append(out, evidence{Kind: "attestation", Ref: a.ID, By: a.By, At: a.At, Detail: a.Note})
	}
	return out
}

func runEvidence(es []runEvent) []evidence {
	out := make([]evidence, 0, len(es))
	for _, e := range es {
		out = append(out, evidence{Kind: "run", Ref: e.Key, By: e.Provenance, At: e.CompletedAt,
			Detail: fmt.Sprintf("%s on %s concluded %s", e.Workflow, e.Event, e.Conclusion)})
	}
	return out
}

func failing(es []runEvent) string {
	var names []string
	for _, e := range es {
		if !strings.EqualFold(e.Conclusion, "success") {
			names = append(names, e.Workflow+" ("+e.Conclusion+")")
		}
	}
	return strings.Join(names, ", ")
}

// forgeErr turns a failed read of the forge into the explicit error it is.
func forgeErr(err error) error {
	switch {
	case errors.Is(err, errNoForge):
		return zip.Errorf(503, "%v", err)
	case errors.Is(err, forge.ErrNotFound), errors.Is(err, forge.ErrUnknownActor):
		return zip.ErrNotFound("ci: the forge has no such repository")
	}
	return zip.Errorf(502, "ci: the forge could not be read: %v", err)
}
