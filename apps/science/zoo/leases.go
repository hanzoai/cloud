package zoo

// leases.go — Database-enforced atomic generation leases (claim / renew / release)
// with lazy TTL expiration, monotonically increasing fencing tokens, and optional
// parallel experiment branch tracks.
//
// ZERO background sweepers or polling loops: expiration (expires_unix_ns <= now)
// is evaluated lazily and atomically at every read, claim, renew, release, and
// generation PUT write.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/principal"
	"zap-proto.io/zip"
)

const (
	defaultLeaseTTLSeconds = 1800  // 30 minutes
	minLeaseTTLSeconds     = 60    // 1 minute
	maxLeaseTTLSeconds     = 86400 // 24 hours

	LeaseModeExclusive = "exclusive"
	LeaseModeBranch    = "branch"
)

var validTrackPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]{0,63}$`)

// GenerationLease is the public/private projection of one generation lease.
// Expiration is evaluated lazily at read/write time: Active is false whenever
// released or expires_at <= now.
type GenerationLease struct {
	Family       string `json:"family"`
	Species      string `json:"species,omitempty"`
	Generation   string `json:"generation"`
	Track        string `json:"track"`
	Mode         string `json:"mode"`
	Active       bool   `json:"active"`
	Holder       string `json:"holder,omitempty"`
	Work         string `json:"work,omitempty"`
	Node         string `json:"node,omitempty"`
	JobID        string `json:"job_id,omitempty"`
	FencingToken int64  `json:"fencing_token"`
	ClaimedAt    string `json:"claimed_at,omitempty"`
	RenewedAt    string `json:"renewed_at,omitempty"`
	ExpiresAt    string `json:"expires_at,omitempty"`
	TTLSeconds   int    `json:"ttl_seconds,omitempty"`
}

// ClaimLeaseIn is the request payload for POST /v1/zoo/families/:family/generations/:gen/claim.
type ClaimLeaseIn struct {
	// Family is the canonical AI species slug (e.g. zen, kai, jin).
	Family string `json:"family" path:"family"`
	// Gen is the canonical generation slug (e.g. zen6, zen7, zen8).
	Gen string `json:"gen" path:"gen"`
	// Org optionally targets an organization (defaults to caller org).
	Org string `json:"org,omitempty"`
	// Holder identifies the agent or operator claiming the lease (defaulted from authenticated principal).
	Holder string `json:"holder,omitempty"`
	// AgentID optionally suffixes an automatically derived principal holder.
	AgentID string `json:"agent_id,omitempty"`
	// Work describes the active workstream (e.g. distill-v4, hanzo-gate-12/12, ptq1-qat).
	Work string `json:"work,omitempty"`
	// Node optionally records the executing lab node (strictly stripped on public reads and public SSE).
	Node string `json:"node,omitempty"`
	// JobID optionally correlates this lease with a Science gpu-jobs ID.
	JobID string `json:"job_id,omitempty"`
	// Track selects an optional parallel experiment branch track (empty = exclusive release/closure track).
	Track string `json:"track,omitempty"`
	// Mode is "exclusive" (when track is empty) or "branch" (when track is non-empty).
	Mode string `json:"mode,omitempty"`
	// TTLSeconds is the requested lease duration (default 1800, clamped 60..86400).
	TTLSeconds int `json:"ttl_seconds,omitempty"`
	// Force breaks another holder's live lease; strictly SuperAdmin-only (403 otherwise).
	Force bool `json:"force,omitempty"`
}

// RenewLeaseIn is the request payload for POST /v1/zoo/families/:family/generations/:gen/renew.
type RenewLeaseIn struct {
	Family       string `json:"family" path:"family"`
	Gen          string `json:"gen" path:"gen"`
	Org          string `json:"org,omitempty"`
	Holder       string `json:"holder,omitempty"`
	AgentID      string `json:"agent_id,omitempty"`
	Track        string `json:"track,omitempty"`
	FencingToken int64  `json:"fencing_token"`
	TTLSeconds   int    `json:"ttl_seconds,omitempty"`
	Work         string `json:"work,omitempty"`
	Node         string `json:"node,omitempty"`
	JobID        string `json:"job_id,omitempty"`
}

// ReleaseLeaseIn is the request payload for POST /v1/zoo/families/:family/generations/:gen/release.
type ReleaseLeaseIn struct {
	Family       string `json:"family" path:"family"`
	Gen          string `json:"gen" path:"gen"`
	Org          string `json:"org,omitempty"`
	Holder       string `json:"holder,omitempty"`
	AgentID      string `json:"agent_id,omitempty"`
	Track        string `json:"track,omitempty"`
	FencingToken int64  `json:"fencing_token,omitempty"`
	Force        bool   `json:"force,omitempty"`
}

// LeaseOut is returned by claim, renew, and release endpoints.
type LeaseOut struct {
	Visibility string          `json:"visibility"`
	Lease      GenerationLease `json:"lease"`
}

// leaseRow is the internal durable storage row for one (org, family, generation, track).
type leaseRow struct {
	Org           string
	Family        string
	Species       string
	Generation    string
	Track         string
	Mode          string
	Holder        string
	Work          string
	Node          string
	JobID         string
	FencingToken  int64
	ClaimedAt     string
	RenewedAt     string
	ExpiresAt     string
	ExpiresUnixNs int64
	Active        bool
}

func (r leaseRow) toPublicView(now time.Time) GenerationLease {
	live := r.Active && r.ExpiresUnixNs > now.UnixNano()
	ttl := 0
	if live {
		rem := int(time.Duration(r.ExpiresUnixNs-now.UnixNano()) / time.Second)
		if rem < 0 {
			rem = 0
		}
		ttl = rem
	}
	mode := r.Mode
	if mode == "" {
		if r.Track == "" {
			mode = LeaseModeExclusive
		} else {
			mode = LeaseModeBranch
		}
	}
	return GenerationLease{
		Family:       r.Family,
		Species:      r.Species,
		Generation:   r.Generation,
		Track:        r.Track,
		Mode:         mode,
		Active:       live,
		Holder:       r.Holder,
		Work:         r.Work,
		Node:         r.Node,
		JobID:        r.JobID,
		FencingToken: r.FencingToken,
		ClaimedAt:    r.ClaimedAt,
		RenewedAt:    r.RenewedAt,
		ExpiresAt:    r.ExpiresAt,
		TTLSeconds:   ttl,
	}
}

func leaseMemKey(family, gen, track string) string {
	return strings.ToLower(strings.TrimSpace(family)) + "/" +
		strings.ToLower(strings.TrimSpace(gen)) + "/" +
		strings.ToLower(strings.TrimSpace(track))
}

func clampLeaseTTL(sec int) int {
	if sec <= 0 {
		return defaultLeaseTTLSeconds
	}
	if sec < minLeaseTTLSeconds {
		return minLeaseTTLSeconds
	}
	if sec > maxLeaseTTLSeconds {
		return maxLeaseTTLSeconds
	}
	return sec
}

func normalizeLeaseTrackAndMode(trackIn, modeIn string) (track string, mode string, err error) {
	track = strings.ToLower(strings.TrimSpace(trackIn))
	mode = strings.ToLower(strings.TrimSpace(modeIn))
	if track != "" && !validTrackPattern.MatchString(track) {
		return "", "", zip.Errorf(http.StatusUnprocessableEntity, "invalid lease track %q (use 1..64 chars matching [a-z0-9._/-])", trackIn)
	}
	if mode == "" {
		if track == "" {
			mode = LeaseModeExclusive
		} else {
			mode = LeaseModeBranch
		}
	}
	switch mode {
	case LeaseModeExclusive:
		if track != "" {
			return "", "", zip.Errorf(http.StatusUnprocessableEntity, "exclusive mode requires an empty track")
		}
	case LeaseModeBranch:
		if track == "" {
			return "", "", zip.Errorf(http.StatusUnprocessableEntity, "branch mode requires a non-empty track")
		}
	default:
		return "", "", zip.Errorf(http.StatusUnprocessableEntity, "mode must be exclusive or branch")
	}
	return track, mode, nil
}

func resolveLeaseHolder(holderIn, agentIDIn, actor string) string {
	if h := strings.TrimSpace(holderIn); h != "" {
		return h
	}
	if a := strings.TrimSpace(agentIDIn); a != "" {
		if actor != "" {
			return actor + ":" + a
		}
		return a
	}
	return strings.TrimSpace(actor)
}

func sanitizePublicLease(l GenerationLease) GenerationLease {
	// Never expose internal cluster node hostnames on public reads or public SSE.
	l.Node = ""
	l.Work = sanitizePublicText(l.Work)
	if l.Holder != "" {
		// Preserve non-PII agent/org labels while stripping IPs, lab hostnames, and emails.
		clean := sanitizePublicText(l.Holder)
		if idx := strings.Index(clean, "@"); idx > 0 {
			// Strip "@<node>" hostname suffix from agent:session@isis style holders on public reads.
			clean = strings.TrimSpace(clean[:idx])
		}
		l.Holder = clean
	}
	return l
}

func leaseConflictError(code, msg string, cur GenerationLease) *zip.HTTPError {
	return (&zip.HTTPError{
		Status: http.StatusConflict,
		Code:   code,
		Msg:    msg,
	}).With(map[string]any{
		"holder":        cur.Holder,
		"fencing_token": cur.FencingToken,
		"expires_at":    cur.ExpiresAt,
		"work":          cur.Work,
		"job_id":        cur.JobID,
		"track":         cur.Track,
		"mode":          cur.Mode,
		"active":        cur.Active,
	})
}

// ── HTTP Handlers ────────────────────────────────────────────────────────────

// claimGenerationLease atomically claims or idempotently renews a generation
// lease (exclusive when track=="", or parallel branch track when track!="")
// with TTL and a monotonically increasing fencing token.
func (o ops) claimGenerationLease(ctx context.Context, in *ClaimLeaseIn) (*LeaseOut, error) {
	if in == nil || strings.TrimSpace(in.Family) == "" || strings.TrimSpace(in.Gen) == "" {
		return nil, zip.ErrBadRequest("family and generation are required")
	}
	org, actor, err := authorizeWrite(ctx, in.Org)
	if err != nil {
		return nil, err
	}
	isSuper := principal.SuperFrom(ctx)
	if in.Force && !isSuper {
		return nil, zip.ErrForbidden("force lease takeover requires SuperAdmin privileges")
	}
	baseFam, baseGen, ok := findCanonicalGeneration(in.Family, in.Gen)
	if !ok {
		return nil, zip.ErrNotFound("generation not found")
	}
	if isAdminRestrictedCanonicalGeneration(baseFam, baseGen) && !canViewPrivateResearchCatalog(ctx) {
		return nil, zip.ErrForbidden("SuperAdmin or " + defaultPublicOrg() + " organization admin required to claim leases on private or live_research canonical generations")
	}
	track, mode, err := normalizeLeaseTrackAndMode(in.Track, in.Mode)
	if err != nil {
		return nil, err
	}
	holder := resolveLeaseHolder(in.Holder, in.AgentID, actor)
	if holder == "" {
		return nil, zip.ErrBadRequest("holder is required")
	}
	ttl := clampLeaseTTL(in.TTLSeconds)

	lease, httpErr := o.s.State.store.claimLease(ctx, claimLeaseParams{
		org:        org,
		family:     baseFam.ID,
		species:    baseFam.Species,
		generation: baseGen.ID,
		track:      track,
		mode:       mode,
		holder:     holder,
		work:       strings.TrimSpace(in.Work),
		node:       strings.TrimSpace(in.Node),
		jobID:      strings.TrimSpace(in.JobID),
		ttlSeconds: ttl,
		force:      in.Force && isSuper,
	})
	if httpErr != nil {
		return nil, httpErr
	}

	o.publishLeaseEvent("lease_claimed", org, baseFam, baseGen, lease)
	return &LeaseOut{
		Visibility: "private_included",
		Lease:      lease,
	}, nil
}

// renewGenerationLease atomically extends an active lease if and only if the
// caller matches both holder and current fencing_token and the lease is live.
func (o ops) renewGenerationLease(ctx context.Context, in *RenewLeaseIn) (*LeaseOut, error) {
	if in == nil || strings.TrimSpace(in.Family) == "" || strings.TrimSpace(in.Gen) == "" {
		return nil, zip.ErrBadRequest("family and generation are required")
	}
	org, actor, err := authorizeWrite(ctx, in.Org)
	if err != nil {
		return nil, err
	}
	baseFam, baseGen, ok := findCanonicalGeneration(in.Family, in.Gen)
	if !ok {
		return nil, zip.ErrNotFound("generation not found")
	}
	if isAdminRestrictedCanonicalGeneration(baseFam, baseGen) && !canViewPrivateResearchCatalog(ctx) {
		return nil, zip.ErrForbidden("SuperAdmin or " + defaultPublicOrg() + " organization admin required to renew leases on private or live_research canonical generations")
	}
	if in.FencingToken <= 0 {
		return nil, zip.ErrBadRequest("fencing_token is required")
	}
	track, _, err := normalizeLeaseTrackAndMode(in.Track, "")
	if err != nil {
		return nil, err
	}
	holder := resolveLeaseHolder(in.Holder, in.AgentID, actor)
	if holder == "" {
		return nil, zip.ErrBadRequest("holder is required")
	}
	ttl := clampLeaseTTL(in.TTLSeconds)

	lease, httpErr := o.s.State.store.renewLease(ctx, renewLeaseParams{
		org:          org,
		family:       baseFam.ID,
		species:      baseFam.Species,
		generation:   baseGen.ID,
		track:        track,
		holder:       holder,
		fencingToken: in.FencingToken,
		work:         strings.TrimSpace(in.Work),
		node:         strings.TrimSpace(in.Node),
		jobID:        strings.TrimSpace(in.JobID),
		ttlSeconds:   ttl,
	})
	if httpErr != nil {
		return nil, httpErr
	}

	o.publishLeaseEvent("lease_renewed", org, baseFam, baseGen, lease)
	return &LeaseOut{
		Visibility: "private_included",
		Lease:      lease,
	}, nil
}

// releaseGenerationLease atomically releases an active generation lease when
// holder and fencing_token match (or SuperAdmin sets force: true).
func (o ops) releaseGenerationLease(ctx context.Context, in *ReleaseLeaseIn) (*LeaseOut, error) {
	if in == nil || strings.TrimSpace(in.Family) == "" || strings.TrimSpace(in.Gen) == "" {
		return nil, zip.ErrBadRequest("family and generation are required")
	}
	org, actor, err := authorizeWrite(ctx, in.Org)
	if err != nil {
		return nil, err
	}
	isSuper := principal.SuperFrom(ctx)
	if in.Force && !isSuper {
		return nil, zip.ErrForbidden("force lease release requires SuperAdmin privileges")
	}
	baseFam, baseGen, ok := findCanonicalGeneration(in.Family, in.Gen)
	if !ok {
		return nil, zip.ErrNotFound("generation not found")
	}
	if isAdminRestrictedCanonicalGeneration(baseFam, baseGen) && !canViewPrivateResearchCatalog(ctx) {
		return nil, zip.ErrForbidden("SuperAdmin or " + defaultPublicOrg() + " organization admin required to release leases on private or live_research canonical generations")
	}
	track, _, err := normalizeLeaseTrackAndMode(in.Track, "")
	if err != nil {
		return nil, err
	}
	holder := resolveLeaseHolder(in.Holder, in.AgentID, actor)
	if !in.Force && in.FencingToken <= 0 {
		return nil, zip.ErrBadRequest("fencing_token is required unless force is set by SuperAdmin")
	}

	lease, httpErr := o.s.State.store.releaseLease(ctx, releaseLeaseParams{
		org:          org,
		family:       baseFam.ID,
		species:      baseFam.Species,
		generation:   baseGen.ID,
		track:        track,
		holder:       holder,
		fencingToken: in.FencingToken,
		force:        in.Force && isSuper,
	})
	if httpErr != nil {
		return nil, httpErr
	}

	o.publishLeaseEvent("lease_released", org, baseFam, baseGen, lease)
	return &LeaseOut{
		Visibility: "private_included",
		Lease:      lease,
	}, nil
}

func (o ops) publishLeaseEvent(eventName, org string, fam FamilyCatalogEntry, gen GenerationRecord, lease GenerationLease) {
	vis := gen.Visibility
	if isPrivateVisibility(fam.Visibility) || isPrivateVisibility(gen.Visibility) {
		vis = "private"
	}
	if data, err := json.Marshal(lease); err == nil {
		o.publishEvent(ZooEvent{
			Event:      eventName,
			Org:        org,
			Family:     fam.ID,
			Species:    fam.Species,
			Generation: gen.ID,
			Visibility: vis,
			Data:       data,
		})
	}
}

// ── Atomic Store Operations ──────────────────────────────────────────────────

type claimLeaseParams struct {
	org        string
	family     string
	species    string
	generation string
	track      string
	mode       string
	holder     string
	work       string
	node       string
	jobID      string
	ttlSeconds int
	force      bool
}

type renewLeaseParams struct {
	org          string
	family       string
	species      string
	generation   string
	track        string
	holder       string
	fencingToken int64
	work         string
	node         string
	jobID        string
	ttlSeconds   int
}

type releaseLeaseParams struct {
	org          string
	family       string
	species      string
	generation   string
	track        string
	holder       string
	fencingToken int64
	force        bool
}

func (s *zooStore) claimLease(ctx context.Context, p claimLeaseParams) (GenerationLease, *zip.HTTPError) {
	now := s.nowUTC()
	nowNs := now.UnixNano()
	nowStr := now.Format(time.RFC3339Nano)
	exp := now.Add(time.Duration(p.ttlSeconds) * time.Second)
	expNs := exp.UnixNano()
	expStr := exp.Format(time.RFC3339)

	if db := s.dbFor(p.org); db != nil {
		s.leaseMu.Lock()
		lease, httpErr := sqlClaimLease(ctx, db, p, now, nowNs, nowStr, expNs, expStr)
		s.leaseMu.Unlock()
		if httpErr == nil {
			s.syncOrg(p.org)
		}
		return lease, httpErr
	}

	s.memMu.Lock()
	defer s.memMu.Unlock()
	if s.memLeases[p.org] == nil {
		s.memLeases[p.org] = map[string]leaseRow{}
	}
	k := leaseMemKey(p.family, p.generation, p.track)
	cur, exists := s.memLeases[p.org][k]
	live := exists && cur.Active && cur.ExpiresUnixNs > nowNs

	if live && cur.Holder != p.holder && !p.force {
		return GenerationLease{}, leaseConflictError(
			"lease_conflict",
			fmt.Sprintf("generation %s/%s track %q is already leased by %s until %s", p.family, p.generation, p.track, cur.Holder, cur.ExpiresAt),
			cur.toPublicView(now),
		)
	}

	sameHolderLive := live && cur.Holder == p.holder && !p.force
	nextToken := cur.FencingToken + 1
	claimedAt := nowStr
	work := p.work
	node := p.node
	jobID := p.jobID
	if sameHolderLive {
		nextToken = cur.FencingToken
		claimedAt = cur.ClaimedAt
		if work == "" {
			work = cur.Work
		}
		if node == "" {
			node = cur.Node
		}
		if jobID == "" {
			jobID = cur.JobID
		}
	}

	updated := leaseRow{
		Org:           p.org,
		Family:        strings.ToLower(p.family),
		Species:       strings.ToLower(p.species),
		Generation:    strings.ToLower(p.generation),
		Track:         p.track,
		Mode:          p.mode,
		Holder:        p.holder,
		Work:          work,
		Node:          node,
		JobID:         jobID,
		FencingToken:  nextToken,
		ClaimedAt:     claimedAt,
		RenewedAt:     nowStr,
		ExpiresAt:     expStr,
		ExpiresUnixNs: expNs,
		Active:        true,
	}
	s.memLeases[p.org][k] = updated
	return updated.toPublicView(now), nil
}

func (s *zooStore) renewLease(ctx context.Context, p renewLeaseParams) (GenerationLease, *zip.HTTPError) {
	now := s.nowUTC()
	nowNs := now.UnixNano()
	nowStr := now.Format(time.RFC3339Nano)
	exp := now.Add(time.Duration(p.ttlSeconds) * time.Second)
	expNs := exp.UnixNano()
	expStr := exp.Format(time.RFC3339)

	if db := s.dbFor(p.org); db != nil {
		s.leaseMu.Lock()
		lease, httpErr := sqlRenewLease(ctx, db, p, now, nowNs, nowStr, expNs, expStr)
		s.leaseMu.Unlock()
		if httpErr == nil {
			s.syncOrg(p.org)
		}
		return lease, httpErr
	}

	s.memMu.Lock()
	defer s.memMu.Unlock()
	k := leaseMemKey(p.family, p.generation, p.track)
	cur, exists := s.memLeases[p.org][k]
	if !exists || !cur.Active || cur.ExpiresUnixNs <= nowNs {
		return GenerationLease{}, leaseConflictError("lease_expired", "lease is expired or not active", cur.toPublicView(now))
	}
	if cur.Holder != p.holder || cur.FencingToken != p.fencingToken {
		return GenerationLease{}, leaseConflictError("stale_fencing_token", "stale fencing token or holder mismatch", cur.toPublicView(now))
	}
	if p.work != "" {
		cur.Work = p.work
	}
	if p.node != "" {
		cur.Node = p.node
	}
	if p.jobID != "" {
		cur.JobID = p.jobID
	}
	cur.RenewedAt = nowStr
	cur.ExpiresAt = expStr
	cur.ExpiresUnixNs = expNs
	s.memLeases[p.org][k] = cur
	return cur.toPublicView(now), nil
}

func (s *zooStore) releaseLease(ctx context.Context, p releaseLeaseParams) (GenerationLease, *zip.HTTPError) {
	now := s.nowUTC()
	nowNs := now.UnixNano()
	nowStr := now.Format(time.RFC3339Nano)

	if db := s.dbFor(p.org); db != nil {
		s.leaseMu.Lock()
		lease, httpErr := sqlReleaseLease(ctx, db, p, now, nowNs, nowStr)
		s.leaseMu.Unlock()
		if httpErr == nil {
			s.syncOrg(p.org)
		}
		return lease, httpErr
	}

	s.memMu.Lock()
	defer s.memMu.Unlock()
	k := leaseMemKey(p.family, p.generation, p.track)
	cur, exists := s.memLeases[p.org][k]
	if !exists || !cur.Active || cur.ExpiresUnixNs <= nowNs {
		return GenerationLease{}, leaseConflictError("lease_not_active", "no active lease to release", cur.toPublicView(now))
	}
	if !p.force && (cur.Holder != p.holder || cur.FencingToken != p.fencingToken) {
		return GenerationLease{}, leaseConflictError("stale_fencing_token", "stale fencing token or holder mismatch on release", cur.toPublicView(now))
	}
	cur.Active = false
	cur.RenewedAt = nowStr
	cur.ExpiresAt = now.Format(time.RFC3339)
	cur.ExpiresUnixNs = nowNs
	s.memLeases[p.org][k] = cur
	return cur.toPublicView(now), nil
}

// listLeases returns all lease rows for an org, evaluated lazily against now.
func (s *zooStore) listLeases(ctx context.Context, org string) ([]GenerationLease, error) {
	now := s.nowUTC()
	if db := s.dbFor(org); db != nil {
		return sqlListLeases(ctx, db, org, now)
	}
	s.memMu.RLock()
	defer s.memMu.RUnlock()
	out := make([]GenerationLease, 0, len(s.memLeases[org]))
	for _, r := range s.memLeases[org] {
		out = append(out, r.toPublicView(now))
	}
	sortLeases(out)
	return out, nil
}

// checkWriteFencing enforces fencing-token safety on PUT /v1/zoo/families/:family/generations/:gen.
func (s *zooStore) checkWriteFencing(ctx context.Context, org, family, gen, track, holder string, fencingToken int64, isSuper bool) *zip.HTTPError {
	leases, err := s.listLeases(ctx, org)
	if err != nil {
		return zip.Errorf(http.StatusInternalServerError, "check generation lease: %v", err)
	}
	wantTrack := strings.ToLower(strings.TrimSpace(track))
	var current *GenerationLease
	for i := range leases {
		l := &leases[i]
		if strings.EqualFold(l.Family, family) && strings.EqualFold(l.Generation, gen) && strings.EqualFold(l.Track, wantTrack) {
			current = l
			break
		}
	}
	if current != nil && current.Active {
		if fencingToken > 0 {
			if fencingToken != current.FencingToken {
				return leaseConflictError("stale_fencing_token", fmt.Sprintf("stale fencing token %d (active token is %d held by %s)", fencingToken, current.FencingToken, current.Holder), *current)
			}
			return nil
		}
		if isSuper || strings.EqualFold(strings.TrimSpace(holder), current.Holder) {
			return nil
		}
		return leaseConflictError("generation_leased", fmt.Sprintf("generation is currently leased by %s until %s", current.Holder, current.ExpiresAt), *current)
	}
	if fencingToken > 0 {
		cur := GenerationLease{Family: strings.ToLower(family), Generation: strings.ToLower(gen), Track: wantTrack}
		if current != nil {
			cur = *current
		}
		return leaseConflictError("stale_fencing_token", fmt.Sprintf("stale fencing token %d: no active lease matches", fencingToken), cur)
	}
	return nil
}

// attachGenerationLeases attaches the convenience exclusive Lease (including
// active: false if expired) and all currently active exclusive + branch Leases.
func attachGenerationLeases(family, gen string, all []GenerationLease, publicOnly bool) (*GenerationLease, []GenerationLease) {
	var excl *GenerationLease
	var active []GenerationLease
	for _, l := range all {
		if !strings.EqualFold(l.Family, family) || !strings.EqualFold(l.Generation, gen) {
			continue
		}
		if publicOnly {
			l = sanitizePublicLease(l)
		}
		if l.Track == "" {
			cp := l
			excl = &cp
		}
		if l.Active {
			active = append(active, l)
		}
	}
	sortLeases(active)
	return excl, active
}

func sortLeases(list []GenerationLease) {
	sort.Slice(list, func(i, j int) bool {
		if list[i].Family != list[j].Family {
			return list[i].Family < list[j].Family
		}
		if list[i].Generation != list[j].Generation {
			return list[i].Generation < list[j].Generation
		}
		if (list[i].Track == "") != (list[j].Track == "") {
			return list[i].Track == ""
		}
		return list[i].Track < list[j].Track
	})
}

// ── SQLite Atomic CAS Helpers ────────────────────────────────────────────────

func sqlClaimLease(ctx context.Context, db *sql.DB, p claimLeaseParams, now time.Time, nowNs int64, nowStr string, expNs int64, expStr string) (GenerationLease, *zip.HTTPError) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return GenerationLease{}, zip.Errorf(http.StatusInternalServerError, "begin lease tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	fam := strings.ToLower(p.family)
	sp := strings.ToLower(p.species)
	gen := strings.ToLower(p.generation)
	forceInt := 0
	if p.force {
		forceInt = 1
	}

	// Ensure row exists with fencing_token=0, active=0 without disturbing existing state.
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO zoo_generation_leases (
			org, family, species, generation, track, mode, fencing_token, active
		) VALUES (?, ?, ?, ?, ?, ?, 0, 0)`,
		p.org, fam, sp, gen, p.track, p.mode,
	); err != nil {
		return GenerationLease{}, zip.Errorf(http.StatusInternalServerError, "seed lease row: %v", err)
	}

	// Database-enforced atomic CAS update.
	res, err := tx.ExecContext(ctx, `
		UPDATE zoo_generation_leases
		SET species = ?,
		    mode = ?,
		    holder = ?,
		    work = CASE
		        WHEN active = 1 AND expires_unix_ns > ? AND holder = ? AND ? = 0 AND ? = '' THEN work
		        ELSE ?
		    END,
		    node = CASE
		        WHEN active = 1 AND expires_unix_ns > ? AND holder = ? AND ? = 0 AND ? = '' THEN node
		        ELSE ?
		    END,
		    job_id = CASE
		        WHEN active = 1 AND expires_unix_ns > ? AND holder = ? AND ? = 0 AND ? = '' THEN job_id
		        ELSE ?
		    END,
		    fencing_token = CASE
		        WHEN active = 1 AND expires_unix_ns > ? AND holder = ? AND ? = 0 THEN fencing_token
		        ELSE fencing_token + 1
		    END,
		    claimed_at = CASE
		        WHEN active = 1 AND expires_unix_ns > ? AND holder = ? AND ? = 0 THEN claimed_at
		        ELSE ?
		    END,
		    renewed_at = ?,
		    expires_at = ?,
		    expires_unix_ns = ?,
		    active = 1
		WHERE org = ? AND family = ? AND generation = ? AND track = ?
		  AND (active = 0 OR expires_unix_ns <= ? OR holder = ? OR ? = 1)`,
		sp, p.mode, p.holder,
		nowNs, p.holder, forceInt, p.work, p.work,
		nowNs, p.holder, forceInt, p.node, p.node,
		nowNs, p.holder, forceInt, p.jobID, p.jobID,
		nowNs, p.holder, forceInt,
		nowNs, p.holder, forceInt, nowStr,
		nowStr, expStr, expNs,
		p.org, fam, gen, p.track,
		nowNs, p.holder, forceInt,
	)
	if err != nil {
		return GenerationLease{}, zip.Errorf(http.StatusInternalServerError, "atomic lease claim: %v", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return GenerationLease{}, zip.Errorf(http.StatusInternalServerError, "lease rows affected: %v", err)
	}

	row, err := sqlScanLeaseRow(ctx, tx, p.org, fam, gen, p.track)
	if err != nil {
		return GenerationLease{}, zip.Errorf(http.StatusInternalServerError, "read lease row: %v", err)
	}
	if affected == 0 {
		cur := row.toPublicView(now)
		return GenerationLease{}, leaseConflictError(
			"lease_conflict",
			fmt.Sprintf("generation %s/%s track %q is already leased by %s until %s", fam, gen, p.track, cur.Holder, cur.ExpiresAt),
			cur,
		)
	}
	if err := tx.Commit(); err != nil {
		return GenerationLease{}, zip.Errorf(http.StatusInternalServerError, "commit lease claim: %v", err)
	}
	return row.toPublicView(now), nil
}

func sqlRenewLease(ctx context.Context, db *sql.DB, p renewLeaseParams, now time.Time, nowNs int64, nowStr string, expNs int64, expStr string) (GenerationLease, *zip.HTTPError) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return GenerationLease{}, zip.Errorf(http.StatusInternalServerError, "begin renew tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	fam := strings.ToLower(p.family)
	gen := strings.ToLower(p.generation)
	res, err := tx.ExecContext(ctx, `
		UPDATE zoo_generation_leases
		SET work = CASE WHEN ? != '' THEN ? ELSE work END,
		    node = CASE WHEN ? != '' THEN ? ELSE node END,
		    job_id = CASE WHEN ? != '' THEN ? ELSE job_id END,
		    renewed_at = ?,
		    expires_at = ?,
		    expires_unix_ns = ?
		WHERE org = ? AND family = ? AND generation = ? AND track = ?
		  AND active = 1 AND expires_unix_ns > ? AND holder = ? AND fencing_token = ?`,
		p.work, p.work, p.node, p.node, p.jobID, p.jobID,
		nowStr, expStr, expNs,
		p.org, fam, gen, p.track,
		nowNs, p.holder, p.fencingToken,
	)
	if err != nil {
		return GenerationLease{}, zip.Errorf(http.StatusInternalServerError, "atomic lease renew: %v", err)
	}
	affected, _ := res.RowsAffected()
	row, scanErr := sqlScanLeaseRow(ctx, tx, p.org, fam, gen, p.track)
	if affected == 0 {
		var cur GenerationLease
		if scanErr == nil {
			cur = row.toPublicView(now)
		}
		if !cur.Active {
			return GenerationLease{}, leaseConflictError("lease_expired", "lease is expired or not active", cur)
		}
		return GenerationLease{}, leaseConflictError("stale_fencing_token", "stale fencing token or holder mismatch", cur)
	}
	if scanErr != nil {
		return GenerationLease{}, zip.Errorf(http.StatusInternalServerError, "read renewed lease: %v", scanErr)
	}
	if err := tx.Commit(); err != nil {
		return GenerationLease{}, zip.Errorf(http.StatusInternalServerError, "commit lease renew: %v", err)
	}
	return row.toPublicView(now), nil
}

func sqlReleaseLease(ctx context.Context, db *sql.DB, p releaseLeaseParams, now time.Time, nowNs int64, nowStr string) (GenerationLease, *zip.HTTPError) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return GenerationLease{}, zip.Errorf(http.StatusInternalServerError, "begin release tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	fam := strings.ToLower(p.family)
	gen := strings.ToLower(p.generation)
	forceInt := 0
	if p.force {
		forceInt = 1
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE zoo_generation_leases
		SET active = 0,
		    renewed_at = ?,
		    expires_at = ?,
		    expires_unix_ns = ?
		WHERE org = ? AND family = ? AND generation = ? AND track = ?
		  AND active = 1 AND expires_unix_ns > ?
		  AND ((holder = ? AND fencing_token = ?) OR ? = 1)`,
		nowStr, now.Format(time.RFC3339), nowNs,
		p.org, fam, gen, p.track,
		nowNs, p.holder, p.fencingToken, forceInt,
	)
	if err != nil {
		return GenerationLease{}, zip.Errorf(http.StatusInternalServerError, "atomic lease release: %v", err)
	}
	affected, _ := res.RowsAffected()
	row, scanErr := sqlScanLeaseRow(ctx, tx, p.org, fam, gen, p.track)
	if affected == 0 {
		var cur GenerationLease
		if scanErr == nil {
			cur = row.toPublicView(now)
		}
		if !cur.Active {
			return GenerationLease{}, leaseConflictError("lease_not_active", "no active lease to release", cur)
		}
		return GenerationLease{}, leaseConflictError("stale_fencing_token", "stale fencing token or holder mismatch on release", cur)
	}
	if scanErr != nil {
		return GenerationLease{}, zip.Errorf(http.StatusInternalServerError, "read released lease: %v", scanErr)
	}
	if err := tx.Commit(); err != nil {
		return GenerationLease{}, zip.Errorf(http.StatusInternalServerError, "commit lease release: %v", err)
	}
	return row.toPublicView(now), nil
}

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func sqlScanLeaseRow(ctx context.Context, q rowQuerier, org, fam, gen, track string) (leaseRow, error) {
	var r leaseRow
	var activeInt int
	err := q.QueryRowContext(ctx, `
		SELECT org, family, species, generation, track, mode, holder, work, node, job_id,
		       fencing_token, claimed_at, renewed_at, expires_at, expires_unix_ns, active
		FROM zoo_generation_leases
		WHERE org = ? AND family = ? AND generation = ? AND track = ?`,
		org, fam, gen, track,
	).Scan(
		&r.Org, &r.Family, &r.Species, &r.Generation, &r.Track, &r.Mode, &r.Holder,
		&r.Work, &r.Node, &r.JobID, &r.FencingToken, &r.ClaimedAt, &r.RenewedAt,
		&r.ExpiresAt, &r.ExpiresUnixNs, &activeInt,
	)
	r.Active = activeInt != 0
	return r, err
}

func sqlListLeases(ctx context.Context, db *sql.DB, org string, now time.Time) ([]GenerationLease, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT org, family, species, generation, track, mode, holder, work, node, job_id,
		       fencing_token, claimed_at, renewed_at, expires_at, expires_unix_ns, active
		FROM zoo_generation_leases
		WHERE org = ?`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []GenerationLease{}
	for rows.Next() {
		var r leaseRow
		var activeInt int
		if err := rows.Scan(
			&r.Org, &r.Family, &r.Species, &r.Generation, &r.Track, &r.Mode, &r.Holder,
			&r.Work, &r.Node, &r.JobID, &r.FencingToken, &r.ClaimedAt, &r.RenewedAt,
			&r.ExpiresAt, &r.ExpiresUnixNs, &activeInt,
		); err != nil {
			return nil, err
		}
		r.Active = activeInt != 0
		out = append(out, r.toPublicView(now))
	}
	sortLeases(out)
	return out, rows.Err()
}
