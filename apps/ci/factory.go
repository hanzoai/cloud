package ci

// factory.go — the Factory surface under /v1/ci beside the runs board: the
// durable event record, dependency declarations, the Genesis ledger of a commit,
// the attestations it is computed from, and the provenance of an image digest.
//
// What already has a home is not repeated here. A repository's runs, one run with
// its jobs and steps, a job's log and the runner inventory are /v1/git/runs and
// /v1/git/runners; where a service is, whether it is pinned, and the rollback
// are /v1/deploy/{live,release,applications}; the bill of materials of a digest
// is /v1/sbom/{ref}. This file adds only the facts none of them keeps.

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/sdk/mint"
	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

var (
	digestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	nameRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
)

// repoLedger authorizes the caller for a repository and opens the ledger of the
// org that owns it. A member reads and writes only the namespaces its org owns; a
// SuperAdmin reaches any, and the ledger is always the OWNING org's, so the same
// repository is one ledger whoever asks.
func (o ops) repoLedger(ctx context.Context, repo string) (org string, l *ledger, err error) {
	acting, err := principal.Acting(ctx)
	if err != nil {
		return "", nil, err
	}
	owner, _, ok := splitRepo(repo)
	if !ok {
		return "", nil, zip.ErrBadRequest("ci: repo is owner/name")
	}
	org, err = forge.Org(owner)
	if err != nil {
		return "", nil, zip.ErrNotFound("ci: no org owns that namespace")
	}
	if org != acting && !principal.SuperFrom(ctx) {
		return "", nil, zip.ErrForbidden("ci: this namespace is not your org's")
	}
	l, err = o.svc.ledger(org)
	return org, l, err
}

// human is a person: a machine, an app or an agent cannot qualify a release by hand.
func human(ctx context.Context) (string, error) {
	who := zip.CallerOf(ctx)
	u := strings.ToLower(strings.TrimSpace(who.User))
	if u == "" {
		return "", principal.RefusedFrom(ctx)
	}
	for _, p := range []string{"app:", "bot:", "agent:", "system:", "service:", "worker:", "machine:"} {
		if strings.HasPrefix(u, p) {
			return "", zip.ErrForbidden("ci: a person must state this, not a machine")
		}
	}
	return who.User, nil
}

// ── events ───────────────────────────────────────────────────────────────────

// eventQuery narrows the events listed.
type eventQuery struct {
	// Repo keeps one repository's events, owner/name. Empty lists the caller's org.
	Repo string `query:"repo" json:"repo,omitempty"`
	// Commit keeps one commit's events; it must be a full sha.
	Commit string `query:"commit" json:"commit,omitempty"`
	// Limit caps the answer; 0 is 50 and 200 is the ceiling.
	Limit int `query:"limit" json:"limit,omitempty"`
}

// eventList is completed runs, newest first.
type eventList struct {
	// Data are the events. Each carries the key repo#run#attempt, how it was
	// authenticated (webhook or reconcile), and whether Auto has accepted it.
	Data []runEvent `json:"data"`
	// Owed is how many events in this ledger Auto has not yet accepted.
	Owed int `json:"owed"`
}

// events lists the completed runs the ledger holds: every event ci.run.completed
// was raised for, with its idempotency key, provenance and delivery state.
//
// Example: {"repo": "hanzo-inc/cloud"}
func (o ops) events(ctx context.Context, in *eventQuery) (*eventList, error) {
	org, l, err := o.eventLedger(ctx, in.Repo)
	if err != nil {
		return nil, err
	}
	if in.Commit != "" && !fullSHA(in.Commit) {
		return nil, zip.ErrBadRequest("ci: commit must be a full 40-character sha")
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 200)
	es, err := l.listEvents(ctx, in.Repo, strings.ToLower(in.Commit), limit)
	if err != nil {
		return nil, zip.Errorf(503, "ci: the ledger could not be read: %v", err)
	}
	owed, err := l.owed(ctx, owedBatch)
	if err != nil {
		return nil, zip.Errorf(503, "ci: the ledger could not be read: %v", err)
	}
	_ = org
	return &eventList{Data: append([]runEvent{}, es...), Owed: len(owed)}, nil
}

func (o ops) eventLedger(ctx context.Context, repo string) (string, *ledger, error) {
	if repo != "" {
		return o.repoLedger(ctx, repo)
	}
	org, err := principal.Acting(ctx)
	if err != nil {
		return "", nil, err
	}
	l, err := o.svc.ledger(org)
	return org, l, err
}

// ── dependencies ─────────────────────────────────────────────────────────────

// dependencyIn declares that one repository's qualification waits for another.
type dependencyIn struct {
	// Upstream is the repository whose completed runs are watched, owner/name.
	Upstream string `json:"upstream"`
	// Downstream is the repository whose qualification is triggered, owner/name.
	Downstream string `json:"downstream"`
	// Qualification names the downstream qualification to start, such as "integration".
	Qualification string `json:"qualification"`
	// Ref keeps only upstream runs started on this branch; empty keeps all.
	Ref string `json:"ref,omitempty"`
}

// declareDependency records that Downstream's Qualification starts when Upstream
// qualifies a commit: every workflow's latest attempt on it succeeded. Each
// upstream commit that does so raises ci.dependency.satisfied once, with the key
// dep/<id>/<commit>, to the Auto flows subscribed to it.
//
// Example: {"upstream": "hanzo-inc/cloud", "downstream": "hanzo-inc/universe", "qualification": "integration", "ref": "main"}
func (o ops) declareDependency(ctx context.Context, in *dependencyIn) (*dependency, error) {
	org, l, err := o.repoLedger(ctx, in.Upstream)
	if err != nil {
		return nil, err
	}
	downOwner, _, ok := splitRepo(in.Downstream)
	if !ok {
		return nil, zip.ErrBadRequest("ci: downstream is owner/name")
	}
	if want, err := forge.Org(downOwner); err != nil || want != org {
		return nil, zip.ErrForbidden("ci: a dependency stays inside one org; the downstream is another's")
	}
	if !nameRE.MatchString(in.Qualification) {
		return nil, zip.ErrBadRequest("ci: a qualification is a lowercase name of at most 64 characters")
	}
	if in.Upstream == in.Downstream {
		return nil, zip.ErrBadRequest("ci: a repository cannot wait for itself")
	}
	who, err := human(ctx)
	if err != nil {
		who = zip.CallerOf(ctx).User
	}
	d := dependency{ID: mint.ID("dep"), Org: org, Upstream: in.Upstream, Downstream: in.Downstream,
		Qualification: in.Qualification, Ref: in.Ref, CreatedBy: who, CreatedAt: time.Now().Unix()}
	if err := l.declare(ctx, d); err != nil {
		if errors.Is(err, errExists) {
			return nil, zip.ErrConflict(err.Error())
		}
		return nil, zip.Errorf(503, "ci: the ledger could not be written: %v", err)
	}
	o.svc.settle(ctx, l, in.Upstream) // commits that already qualified satisfy it now
	return &d, nil
}

type dependencyQuery struct {
	// Upstream keeps the dependencies on one repository; empty lists the org's.
	Upstream string `query:"upstream" json:"upstream,omitempty"`
}

type dependencyList struct {
	// Data are the declared dependencies, oldest first.
	Data []dependency `json:"data"`
}

// dependencies lists the declared dependencies.
func (o ops) dependencies(ctx context.Context, in *dependencyQuery) (*dependencyList, error) {
	_, l, err := o.eventLedger(ctx, in.Upstream)
	if err != nil {
		return nil, err
	}
	ds, err := l.deps(ctx, in.Upstream)
	if err != nil {
		return nil, zip.Errorf(503, "ci: the ledger could not be read: %v", err)
	}
	return &dependencyList{Data: append([]dependency{}, ds...)}, nil
}

// ── reconcile ────────────────────────────────────────────────────────────────

type reconcileIn struct {
	// Repo reconciles the org that owns this repository; empty reconciles the caller's org.
	Repo string `json:"repo,omitempty"`
}

type reconciled struct {
	// Recorded is how many completed runs the forge held that the ledger did not.
	Recorded int `json:"recorded"`
	// Delivered is how many owed events Auto accepted in this pass.
	Delivered int `json:"delivered"`
}

// reconcile reads the forge now for every repository this org's ledger knows,
// records the completed runs it missed, and pays what is owed to Auto. It is what
// the sweep does on a timer, on demand. A forge that cannot be read is an error
// naming the repositories, with everything readable already recorded.
func (o ops) reconcile(ctx context.Context, in *reconcileIn) (*reconciled, error) {
	org, l, err := o.eventLedger(ctx, in.Repo)
	if err != nil {
		return nil, err
	}
	if org == "" || o.svc.forge == nil {
		return nil, forgeErr(errNoForge)
	}
	n, err := o.svc.reconcile(ctx, l, org)
	paid := 0
	if serr := o.svc.fire(ctx, l, ""); serr == nil {
		paid = o.svc.pay(ctx, l)
	}
	if err != nil {
		return nil, zip.Errorf(502, "ci: %v (recorded %d)", err, n)
	}
	return &reconciled{Recorded: n, Delivered: paid}, nil
}

// ── the Genesis ledger ───────────────────────────────────────────────────────

type ledgerQuery struct {
	// Repo is the repository, owner/name.
	Repo string `query:"repo" json:"repo"`
	// Commit is the full 40-character commit.
	Commit string `query:"commit" json:"commit"`
}

// genesisLedger answers where one commit stands among the six Genesis states —
// Source Merged, Manual Qualification, Native CI Qualified, Release
// Authorization, Deployed, Live Acceptance Verified — each computed now from its
// own authoritative evidence, with the evidence attached. A forge that cannot be
// read is an error, never an unmet state.
//
// Example: {"repo": "hanzo-inc/cloud", "commit": "3af69f9d853f22b4c0a1e7d9d1d4a5c8b7e6f5a4"}
func (o ops) genesisLedger(ctx context.Context, in *ledgerQuery) (*genesis, error) {
	_, l, err := o.repoLedger(ctx, in.Repo)
	if err != nil {
		return nil, err
	}
	return o.svc.compute(ctx, l, in.Repo, in.Commit)
}

// ── attestations ─────────────────────────────────────────────────────────────

type attestIn struct {
	// Repo is the repository, owner/name.
	Repo string `json:"repo"`
	// Commit is the full 40-character commit the statement is about.
	Commit string `json:"commit"`
	// Kind is manual_qualification, release_authorization, deployed or live_acceptance.
	Kind string `json:"kind"`
	// Digest is the image digest (sha256:...) a deployed or live_acceptance statement is about.
	Digest string `json:"digest,omitempty"`
	// Service is the service the digest was deployed as; required for deployed.
	Service string `json:"service,omitempty"`
	// Note is what the statement rests on, in one sentence.
	Note string `json:"note,omitempty"`
}

// attest records one statement a principal makes about a commit, once: a second
// statement of the same kind and digest returns the first. A person states
// manual_qualification. A SuperAdmin states release_authorization, only over a
// commit whose native CI qualified. The deploying identity, as SuperAdmin, states
// deployed — only for a digest the forge records as built from that commit — and
// live_acceptance, only for a digest already reported deployed.
//
// Example: {"repo": "hanzo-inc/cloud", "commit": "3af69f9d853f22b4c0a1e7d9d1d4a5c8b7e6f5a4", "kind": "manual_qualification", "note": "reviewed the diff and the run"}
func (o ops) attest(ctx context.Context, in *attestIn) (*attestation, error) {
	_, l, err := o.repoLedger(ctx, in.Repo)
	if err != nil {
		return nil, err
	}
	if !fullSHA(in.Commit) {
		return nil, zip.ErrBadRequest("ci: commit must be a full 40-character sha")
	}
	commit := strings.ToLower(in.Commit)
	owner, name, _ := splitRepo(in.Repo)
	by := zip.CallerOf(ctx).User
	switch in.Kind {
	case attestManual:
		if by, err = human(ctx); err != nil {
			return nil, err
		}
	case attestAuthorized:
		if !principal.SuperFrom(ctx) {
			return nil, zip.ErrForbidden("ci: only a SuperAdmin authorizes a release")
		}
		events, err := l.onCommit(ctx, in.Repo, commit)
		if err != nil {
			return nil, zip.Errorf(503, "ci: the ledger could not be read: %v", err)
		}
		if ok, _ := qualified(events); !ok {
			return nil, zip.ErrConflict("ci: the commit is not natively qualified; nothing to authorize")
		}
	case attestDeployed, attestLive:
		if !principal.SuperFrom(ctx) {
			return nil, zip.ErrForbidden("ci: only the deploying identity, as SuperAdmin, reports a deployment")
		}
		if !digestRE.MatchString(in.Digest) {
			return nil, zip.ErrBadRequest("ci: digest is sha256: and 64 hex characters")
		}
		if in.Kind == attestDeployed {
			if !nameRE.MatchString(in.Service) {
				return nil, zip.ErrBadRequest("ci: a deployment names its service")
			}
			built, found, err := o.svc.forge.Smoked(ctx, owner, name, in.Digest)
			if err != nil {
				return nil, forgeErr(err)
			}
			if !found || !strings.EqualFold(built, commit) {
				return nil, zip.ErrConflict("ci: the forge does not record that digest as built from this commit")
			}
		} else {
			prior, err := l.attestations(ctx, in.Repo, commit, attestDeployed)
			if err != nil {
				return nil, zip.Errorf(503, "ci: the ledger could not be read: %v", err)
			}
			if !strings.Contains(subjects(prior), in.Digest) {
				return nil, zip.ErrConflict("ci: that digest has not been reported deployed for this commit")
			}
		}
	default:
		return nil, zip.ErrBadRequest("ci: kind is manual_qualification, release_authorization, deployed or live_acceptance")
	}
	org, _ := forge.Org(owner)
	got, _, err := l.attest(ctx, attestation{ID: mint.ID("att"), Org: org, Repo: in.Repo, Commit: commit, Kind: in.Kind,
		Subject: in.Digest, Service: in.Service, Note: in.Note, By: by, At: time.Now().Unix()})
	if err != nil {
		return nil, zip.Errorf(503, "ci: the ledger could not be written: %v", err)
	}
	return &got, nil
}

func subjects(as []attestation) string {
	var b strings.Builder
	for _, a := range as {
		b.WriteString(a.Subject + " ")
	}
	return b.String()
}

// ── provenance ───────────────────────────────────────────────────────────────

type provenanceQuery struct {
	// Repo is the repository the image was built from, owner/name.
	Repo string `query:"repo" json:"repo"`
	// Digest is the image digest, sha256: and 64 hex characters.
	Digest string `query:"digest" json:"digest"`
}

// provenance says where an image digest came from.
type provenance struct {
	Repo   string `json:"repo"`
	Digest string `json:"digest"`
	// Commit is the commit the pipeline recorded the digest as built from.
	Commit string `json:"commit"`
	// Qualified is whether that commit's native CI succeeded.
	Qualified bool `json:"qualified"`
	// Runs are the latest run of each workflow on that commit.
	Runs []runEvent `json:"runs"`
	// Deployments are the reports that this digest was deployed.
	Deployments []attestation `json:"deployments"`
}

// imageProvenance resolves an image digest to the commit the pipeline recorded it
// was built from (refs/tags/smoked/sha256-<digest>), the runs that qualified that
// commit, and the deployments reported for it. A digest the forge has no record of
// is 404: an image nothing proved was built here has no provenance to give.
//
// Example: {"repo": "hanzo-inc/cloud", "digest": "sha256:0a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f9"}
func (o ops) imageProvenance(ctx context.Context, in *provenanceQuery) (*provenance, error) {
	_, l, err := o.repoLedger(ctx, in.Repo)
	if err != nil {
		return nil, err
	}
	if !digestRE.MatchString(in.Digest) {
		return nil, zip.ErrBadRequest("ci: digest is sha256: and 64 hex characters")
	}
	owner, name, _ := splitRepo(in.Repo)
	commit, found, err := o.svc.forge.Smoked(ctx, owner, name, in.Digest)
	if err != nil {
		return nil, forgeErr(err)
	}
	if !found {
		return nil, zip.ErrNotFound("ci: the forge records no build of that digest in this repository")
	}
	events, err := l.onCommit(ctx, in.Repo, commit)
	if err != nil {
		return nil, zip.Errorf(503, "ci: the ledger could not be read: %v", err)
	}
	ok, latest := qualified(events)
	deps, err := l.attestations(ctx, in.Repo, commit, attestDeployed)
	if err != nil {
		return nil, zip.Errorf(503, "ci: the ledger could not be read: %v", err)
	}
	out := &provenance{Repo: in.Repo, Digest: in.Digest, Commit: commit, Qualified: ok,
		Runs: append([]runEvent{}, latest...), Deployments: []attestation{}}
	for _, d := range deps {
		if d.Subject == in.Digest {
			out.Deployments = append(out.Deployments, d)
		}
	}
	return out, nil
}
