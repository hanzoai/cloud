package content

// lifecycle.go is the ONE marketing-content state machine — a pure value, defined
// once, read by two separated concerns:
//
//   - the framework before_save HOOK (hooks.go) enforces edge legality on EVERY
//     write to a publishable DocType, including a raw PUT /v1/framework/:doctype —
//     so an illegal status jump is impossible at the storage boundary; and
//   - the /v1/content transition ENDPOINT (content.go) composes the same table with
//     the orchestration side effects (fan-out to distribution on queued/published).
//
// Decomplected (values, not places): the RULE lives here as data; ENFORCEMENT (the
// hook) and ORCHESTRATION (the endpoint) are distinct consumers that both read it.
// Neither owns the rule; changing an edge is a one-line change in one map.
//
// The states subsume the bespoke karma lifecycle (catalog draft→approved→published,
// marketing draft→queued→published) and add the missing editorial gate `in_review`:
//
//	draft ──▶ in_review ──▶ approved ──▶ queued ──▶ published
//	  ▲          │             │           │            │
//	  └──────────┴─────────────┘           │            ▼
//	                (send back)            └────────▶ archived ──▶ draft (reopen)
const (
	StatusDraft     = "draft"     // authored / generated, not yet submitted
	StatusInReview  = "in_review" // submitted for editorial/agent review
	StatusApproved  = "approved"  // signed off, ready to schedule or publish
	StatusQueued    = "queued"    // handed to distribution (scheduled / in-flight)
	StatusPublished = "published" // live on site + confirmed on channels
	StatusArchived  = "archived"  // retired / unpublished
)

// StatusField is the DocField name every publishable content DocType carries. It is
// the SINGLE lifecycle column; framework's own docstatus (0/1/2) is deliberately
// left unused (IsSubmittable=false) so there is exactly one lifecycle, here.
const StatusField = "status"

// statuses is the canonical ordering (board columns, UI). The zero value of a fresh
// document is StatusDraft (the Select field's Default).
var statuses = []string{
	StatusDraft, StatusInReview, StatusApproved, StatusQueued, StatusPublished, StatusArchived,
}

// transitions is the legal directed graph: transitions[from][to] == true iff a
// document may move from `from` to `to`. It is the whole rule — nothing else decides
// legality. A missing edge is illegal (fail closed).
var transitions = map[string]map[string]bool{
	StatusDraft:     {StatusInReview: true, StatusArchived: true},
	StatusInReview:  {StatusApproved: true, StatusDraft: true, StatusArchived: true},
	StatusApproved:  {StatusQueued: true, StatusPublished: true, StatusDraft: true, StatusArchived: true},
	StatusQueued:    {StatusPublished: true, StatusApproved: true, StatusArchived: true},
	StatusPublished: {StatusArchived: true, StatusDraft: true},
	StatusArchived:  {StatusDraft: true},
}

// IsStatus reports whether s is a defined lifecycle state.
func IsStatus(s string) bool {
	_, ok := transitions[s]
	return ok
}

// CanTransition reports whether from→to is a legal edge. A no-op (from==to) is
// legal (an idempotent write that does not change status). An unknown from/to is
// illegal.
func CanTransition(from, to string) bool {
	if from == to {
		return true
	}
	return transitions[from][to]
}

// entersDistribution reports whether moving to `to` should trigger the channel
// fan-out. Distribution happens on EXACTLY ONE edge — the move to `published` — so a
// legal walk (approved → queued → published) can never fan the same item out twice.
//
// The two states are decomplected:
//   - `queued` = approved + scheduled/ready, NOT yet posted. The move to queued records
//     `scheduled_at` (the intended go-live), a pure CMS staging column; it makes NO
//     external call. A scheduler/automation promotes a queued item to `published` when
//     its `scheduled_at` arrives (mirroring the site's PULL model: the platform owns
//     timing, not the channel edge).
//   - `published` = live/distributed. This is the ONE edge that fans out — `published_at`
//     is stamped now and the item is posted to its channels now (a caller may still pass
//     an explicit scheduleAt to hand a future time to the channel's own scheduler).
//
// The transition endpoint fires the Distributor only on this edge; the hook never does
// (side effects are orchestration, never engine-internal). Publish is ALSO idempotent
// per-channel (publish.go), so even a re-transition or retry cannot double-post.
func entersDistribution(to string) bool {
	return to == StatusPublished
}

// IsLive reports whether a document in state s is publicly readable (the site reads
// only live content). Exactly StatusPublished today; kept a predicate so a future
// "live" state is a one-line change, not a scattered string compare.
func IsLive(s string) bool { return s == StatusPublished }

// Transitions returns the legal successors of `from` (nil for an unknown state), a
// copy so a caller cannot mutate the rule. The console renders per-item action
// buttons from this.
func Transitions(from string) []string {
	edges := transitions[from]
	out := make([]string, 0, len(edges))
	for _, s := range statuses { // canonical order, not map order
		if edges[s] {
			out = append(out, s)
		}
	}
	return out
}

// stateGraph is the JSON shape served at GET /v1/content/lifecycle: the ordered
// states and, per state, its legal successors. The console builds the board columns
// and the allowed per-item actions from this ONE source, so UI and enforcement can
// never drift.
type stateGraph struct {
	// States is every lifecycle state in canonical order: draft, in_review,
	// approved, queued, published, archived. The console lays its board columns
	// out in exactly this order, so the order is part of the answer.
	States []string `json:"states"`
	// Initial is the state a fresh document starts in — "draft". A stored document
	// with no status at all is read as this too.
	Initial string `json:"initial"`
	// Live is the ONE state that is publicly readable — "published". The site
	// pulls only documents in it, so reaching Live IS site-publish; every other
	// state is invisible to a reader.
	Live string `json:"live"`
	// Transitions maps each state to the states it may move to. A target absent
	// from a state's list is REFUSED, at the endpoint and again at the storage
	// boundary — this is the whole rule, not a hint for the UI. A state never
	// lists itself; a move that changes nothing is always legal.
	Transitions map[string][]string `json:"transitions"`
	// Paper is the four-stage editorial lifecycle for native LaTeX cms.Paper
	// manuscripts (Draft → In Review → Approved → Published), returned alongside
	// the marketing graph so consoles render both boards from one contract.
	Paper *paperStateGraph `json:"paper,omitempty"`
}

// paperStateGraph is the editorial state machine for cms.Paper documents.
type paperStateGraph struct {
	// States is every Paper lifecycle state in canonical order: Draft, In Review,
	// Approved, Published.
	States []string `json:"states"`
	// Initial is the state every new Paper starts in — "Draft".
	Initial string `json:"initial"`
	// Live is the ONE state that makes a Paper publicly readable and eligible for
	// /v1/zoo research claim dispatch — "Published".
	Live string `json:"live"`
	// Transitions maps each Paper state to its legal successor states.
	Transitions map[string][]string `json:"transitions"`
}

// Paper editorial lifecycle constants matching cms.Paper's Select field options:
// Draft → In Review → Approved → Published (with send-back to Draft).
const (
	PaperStatusDraft     = "Draft"
	PaperStatusInReview  = "In Review"
	PaperStatusApproved  = "Approved"
	PaperStatusPublished = "Published"
)

var paperStatuses = []string{
	PaperStatusDraft, PaperStatusInReview, PaperStatusApproved, PaperStatusPublished,
}

var paperTransitions = map[string]map[string]bool{
	PaperStatusDraft:     {PaperStatusInReview: true},
	PaperStatusInReview:  {PaperStatusApproved: true, PaperStatusDraft: true},
	PaperStatusApproved:  {PaperStatusPublished: true, PaperStatusDraft: true},
	PaperStatusPublished: {PaperStatusDraft: true},
}

// IsPaperStatus reports whether s is a defined Paper editorial state.
func IsPaperStatus(s string) bool {
	_, ok := paperTransitions[s]
	return ok
}

// NormalizePaperStatus maps either canonical Title Case ("In Review") or snake_case
// ("in_review") into cms.Paper's canonical Select value.
func NormalizePaperStatus(s string) (string, bool) {
	switch s {
	case PaperStatusDraft, StatusDraft:
		return PaperStatusDraft, true
	case PaperStatusInReview, StatusInReview:
		return PaperStatusInReview, true
	case PaperStatusApproved, StatusApproved:
		return PaperStatusApproved, true
	case PaperStatusPublished, StatusPublished:
		return PaperStatusPublished, true
	default:
		return "", false
	}
}

// CanPaperTransition reports whether from→to is a legal cms.Paper edge.
func CanPaperTransition(from, to string) bool {
	if from == to {
		return IsPaperStatus(from)
	}
	return paperTransitions[from][to]
}

// PaperTransitions returns the legal successor states of a Paper state.
func PaperTransitions(from string) []string {
	edges := paperTransitions[from]
	out := make([]string, 0, len(edges))
	for _, s := range paperStatuses {
		if edges[s] {
			out = append(out, s)
		}
	}
	return out
}

// NormalizePostStatus maps either Title Case ("Published") or lowercase ("published")
// into cms.Post's canonical two-state Select value (Draft | Published).
func NormalizePostStatus(s string) (string, bool) {
	switch s {
	case PaperStatusDraft, StatusDraft:
		return PaperStatusDraft, true
	case PaperStatusPublished, StatusPublished:
		return PaperStatusPublished, true
	default:
		return "", false
	}
}

// CanPostTransition reports whether from→to is a legal cms.Post edge.
func CanPostTransition(from, to string) bool {
	if _, ok := NormalizePostStatus(from); !ok {
		return false
	}
	_, ok := NormalizePostStatus(to)
	return ok
}

func lifecycleGraph() stateGraph {
	tx := make(map[string][]string, len(statuses))
	for _, s := range statuses {
		tx[s] = Transitions(s)
	}
	ptx := make(map[string][]string, len(paperStatuses))
	for _, s := range paperStatuses {
		ptx[s] = PaperTransitions(s)
	}
	return stateGraph{
		States:      statuses,
		Initial:     StatusDraft,
		Live:        StatusPublished,
		Transitions: tx,
		Paper: &paperStateGraph{
			States:      paperStatuses,
			Initial:     PaperStatusDraft,
			Live:        PaperStatusPublished,
			Transitions: ptx,
		},
	}
}
