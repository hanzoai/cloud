package memproof

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// CompiledStatus models the strict lifecycle of a compiled knowledge record:
// draft -> verified -> published (manual edit demotes back to draft).
type CompiledStatus string

const (
	StatusDraft     CompiledStatus = "draft"
	StatusVerified  CompiledStatus = "verified"
	StatusPublished CompiledStatus = "published"
)

// Valid reports whether s is one of the canonical compiled lifecycle statuses.
func (s CompiledStatus) Valid() bool {
	switch s {
	case StatusDraft, StatusVerified, StatusPublished:
		return true
	default:
		return false
	}
}

// EdgeRelation names a typed directed edge between knowledge/memory records.
type EdgeRelation string

const (
	EdgeLinksTo    EdgeRelation = "links_to"
	EdgeCites      EdgeRelation = "cites"
	EdgeSupersedes EdgeRelation = "supersedes"
)

// Valid reports whether r is a supported compiled edge relation.
func (r EdgeRelation) Valid() bool {
	switch r {
	case EdgeLinksTo, EdgeCites, EdgeSupersedes:
		return true
	default:
		return false
	}
}

// CompiledClaim grounds one statement in a verbatim byte-exact substring quote
// from a cited source memory in the compilation input set.
type CompiledClaim struct {
	Statement      string `json:"statement"`
	SourceMemoryID string `json:"source_memory_id"`
	SourceCommit   string `json:"source_commit,omitempty"`
	Quote          string `json:"quote"`
	StartOffset    int    `json:"start_offset,omitempty"`
	EndOffset      int    `json:"end_offset,omitempty"`
}

// CompiledEdge is an explicit outgoing semantic edge authored on a compiled record.
type CompiledEdge struct {
	Relation   EdgeRelation `json:"relation"`
	TargetID   string       `json:"target_id"`
	TargetType string       `json:"target_type,omitempty"` // "compiled" | "memory"
}

// Backlink is a query-time derived incoming edge pointing to a target record.
type Backlink struct {
	SourceID   string       `json:"source_id"`
	SourceType string       `json:"source_type"`
	Relation   EdgeRelation `json:"relation"`
	TargetID   string       `json:"target_id"`
}

// CompiledRecord is a synthesized knowledge artifact with verbatim-span grounding,
// optimistic content_hash locking, and draft->verified->published lifecycle.
type CompiledRecord struct {
	ID              string          `json:"id"`
	Title           string          `json:"title"`
	Body            string          `json:"body"`
	Claims          []CompiledClaim `json:"claims"`
	Edges           []CompiledEdge  `json:"edges,omitempty"`
	Status          CompiledStatus  `json:"status"`
	ContentHash     string          `json:"content_hash"`
	Version         int64           `json:"version"`
	SourceMemoryIDs []string        `json:"source_memory_ids"`
	CreatedBy       string          `json:"created_by,omitempty"`
	UpdatedBy       string          `json:"updated_by,omitempty"`
	CreatedAt       string          `json:"created_at,omitempty"`
	UpdatedAt       string          `json:"updated_at,omitempty"`
}

// SourceMemory supplies the authoritative byte content of one input memory
// against which ValidateCompiledDrafts checks verbatim quote spans.
type SourceMemory struct {
	MemoryID   string `json:"memory_id"`
	CommitHash string `json:"commit_hash,omitempty"`
	Content    string `json:"content"`
}

var (
	ErrNoClaims             = errors.New("memproof: compiled draft must include at least one grounded claim")
	ErrUnknownSourceMemory  = errors.New("memproof: claim cites source_memory_id absent from input set")
	ErrEmptyQuote           = errors.New("memproof: claim quote must be non-empty")
	ErrQuoteNotVerbatim     = errors.New("memproof: claim quote is not a byte-exact substring of cited source memory")
	ErrInvalidQuoteOffsets  = errors.New("memproof: claim quote byte offsets do not match cited source memory")
	ErrInvalidEdgeRelation  = errors.New("memproof: invalid edge relation (allowed: links_to, cites, supersedes)")
	ErrInvalidMIFBundle     = errors.New("memproof: invalid MIF 1.0 JSON-LD bundle")
)

// ComputeCompiledContentHash computes the deterministic SHA-256 content hash
// used for optimistic concurrency locking on compiled knowledge records.
func ComputeCompiledContentHash(title, body string, claims []CompiledClaim, edges []CompiledEdge) string {
	raw, _ := json.Marshal(struct {
		Title  string          `json:"title"`
		Body   string          `json:"body"`
		Claims []CompiledClaim `json:"claims"`
		Edges  []CompiledEdge  `json:"edges"`
	}{
		Title:  title,
		Body:   body,
		Claims: claims,
		Edges:  edges,
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ValidateCompiledDrafts mechanically enforces the verbatim-span quote gate
// across a batch of compiled knowledge drafts (anti-hallucination + prompt-injection
// firewall): every draft must carry >=1 claim, every claim must cite a valid
// source_memory_id from sources, and its quote must be a byte-exact substring
// of that source memory's content (and match [StartOffset:EndOffset] if set).
func ValidateCompiledDrafts(drafts []CompiledRecord, sources map[string]SourceMemory) error {
	for i, d := range drafts {
		if err := ValidateCompiledDraft(d, sources); err != nil {
			return fmt.Errorf("draft[%d] (%s): %w", i, d.ID, err)
		}
	}
	return nil
}

// ValidateCompiledDraft enforces the hard verbatim-span quote gate on one draft.
func ValidateCompiledDraft(draft CompiledRecord, sources map[string]SourceMemory) error {
	if len(draft.Claims) == 0 {
		return ErrNoClaims
	}
	for i, c := range draft.Claims {
		memID := strings.TrimSpace(c.SourceMemoryID)
		if memID == "" {
			return fmt.Errorf("claim[%d]: %w", i, ErrUnknownSourceMemory)
		}
		src, ok := sources[memID]
		if !ok {
			return fmt.Errorf("claim[%d] (%s): %w", i, memID, ErrUnknownSourceMemory)
		}
		if c.Quote == "" {
			return fmt.Errorf("claim[%d] (%s): %w", i, memID, ErrEmptyQuote)
		}
		// Exact byte-substring firewall: zero fuzzy/whitespace normalization.
		if !strings.Contains(src.Content, c.Quote) {
			return fmt.Errorf("claim[%d] (%s): %w", i, memID, ErrQuoteNotVerbatim)
		}
		if c.StartOffset != 0 || c.EndOffset != 0 {
			if c.StartOffset < 0 || c.EndOffset <= c.StartOffset || c.EndOffset > len(src.Content) {
				return fmt.Errorf("claim[%d] (%s): %w", i, memID, ErrInvalidQuoteOffsets)
			}
			if src.Content[c.StartOffset:c.EndOffset] != c.Quote {
				return fmt.Errorf("claim[%d] (%s): %w", i, memID, ErrInvalidQuoteOffsets)
			}
		}
	}
	for i, e := range draft.Edges {
		if !e.Relation.Valid() {
			return fmt.Errorf("edge[%d]: %w (%q)", i, ErrInvalidEdgeRelation, e.Relation)
		}
		if strings.TrimSpace(e.TargetID) == "" {
			return fmt.Errorf("edge[%d]: target_id is required", i)
		}
	}
	return nil
}

// UniqueSourceIDs collects the sorted deduplicated source_memory_ids cited by claims.
func UniqueSourceIDs(claims []CompiledClaim) []string {
	seen := make(map[string]bool, len(claims))
	out := make([]string, 0, len(claims))
	for _, c := range claims {
		id := strings.TrimSpace(c.SourceMemoryID)
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// DeriveBacklinks computes incoming links_to, cites, and supersedes edges for
// targetID dynamically at query time from the current set of compiled records.
func DeriveBacklinks(targetID string, records []CompiledRecord) []Backlink {
	targetID = strings.TrimSpace(targetID)
	if targetID == "" {
		return []Backlink{}
	}
	seen := map[string]bool{}
	var out []Backlink
	add := func(b Backlink) {
		key := b.SourceID + "\x00" + string(b.Relation) + "\x00" + b.TargetID
		if b.SourceID == targetID || seen[key] {
			return
		}
		seen[key] = true
		out = append(out, b)
	}
	for _, r := range records {
		for _, e := range r.Edges {
			if strings.TrimSpace(e.TargetID) == targetID && e.Relation.Valid() {
				add(Backlink{
					SourceID:   r.ID,
					SourceType: "compiled",
					Relation:   e.Relation,
					TargetID:   targetID,
				})
			}
		}
		for _, c := range r.Claims {
			if strings.TrimSpace(c.SourceMemoryID) == targetID {
				add(Backlink{
					SourceID:   r.ID,
					SourceType: "compiled",
					Relation:   EdgeCites,
					TargetID:   targetID,
				})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SourceID != out[j].SourceID {
			return out[i].SourceID < out[j].SourceID
		}
		return out[i].Relation < out[j].Relation
	})
	return out
}

// ── MIF 1.0 JSON-LD Interop (NCZ MNEMOS & zoo.network memory banks) ──────────

const (
	MIFContext = "https://hanzo.ai/ns/mif/1.0"
	MIFVersion = "1.0"
	MIFType    = "MIFMemoryBank"
)

// MIFEdge is a JSON-LD directed semantic edge in a MIF 1.0 bundle.
type MIFEdge struct {
	Type     string       `json:"@type"`
	From     string       `json:"from"`
	To       string       `json:"to"`
	Relation EdgeRelation `json:"relation"`
}

// MIFBundle is a MIF 1.0 JSON-LD portable memory bank archive for interop with
// NCZ MNEMOS and zoo.network memory banks.
type MIFBundle struct {
	Context    string           `json:"@context"`
	Type       string           `json:"@type"`
	Version    string           `json:"version"`
	Tenant     string           `json:"tenant"`
	ExportedAt string           `json:"exported_at"`
	Memories   []MemoryCommit   `json:"memories"`
	Compiled   []CompiledRecord `json:"compiled,omitempty"`
	Edges      []MIFEdge        `json:"edges,omitempty"`
	Receipts   []RecallReceipt  `json:"receipts,omitempty"`
}

// ExportMIF serializes memory commits, compiled records, derived semantic edges,
// and signed recall receipts into a canonical MIF 1.0 JSON-LD bundle.
func ExportMIF(tenant, exportedAt string, memories []MemoryCommit, compiled []CompiledRecord, receipts []RecallReceipt) ([]byte, error) {
	if memories == nil {
		memories = []MemoryCommit{}
	}
	var edges []MIFEdge
	edgeSeen := map[string]bool{}
	addEdge := func(from, to string, rel EdgeRelation) {
		if from == "" || to == "" || !rel.Valid() {
			return
		}
		k := from + "\x00" + to + "\x00" + string(rel)
		if edgeSeen[k] {
			return
		}
		edgeSeen[k] = true
		edges = append(edges, MIFEdge{Type: "MIFEdge", From: from, To: to, Relation: rel})
	}
	for _, r := range compiled {
		for _, e := range r.Edges {
			addEdge(r.ID, e.TargetID, e.Relation)
		}
		for _, c := range r.Claims {
			addEdge(r.ID, c.SourceMemoryID, EdgeCites)
		}
	}
	bundle := MIFBundle{
		Context:    MIFContext,
		Type:       MIFType,
		Version:    MIFVersion,
		Tenant:     tenant,
		ExportedAt: exportedAt,
		Memories:   memories,
		Compiled:   compiled,
		Edges:      edges,
		Receipts:   receipts,
	}
	return json.MarshalIndent(bundle, "", "  ")
}

// ImportMIF parses and validates a MIF 1.0 JSON-LD bundle, verifying commit
// hashes, recall receipt signatures (when present), and verbatim quote grounding
// on compiled records against included source memories.
func ImportMIF(raw []byte) (*MIFBundle, error) {
	var b MIFBundle
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidMIFBundle, err)
	}
	if strings.TrimSpace(b.Context) != MIFContext {
		return nil, fmt.Errorf("%w: @context=%q want %q", ErrInvalidMIFBundle, b.Context, MIFContext)
	}
	if strings.TrimSpace(b.Version) != MIFVersion {
		return nil, fmt.Errorf("%w: version=%q want %q", ErrInvalidMIFBundle, b.Version, MIFVersion)
	}
	if strings.TrimSpace(b.Type) != MIFType {
		return nil, fmt.Errorf("%w: @type=%q want %q", ErrInvalidMIFBundle, b.Type, MIFType)
	}
	sources := make(map[string]SourceMemory, len(b.Memories))
	for i, m := range b.Memories {
		if strings.TrimSpace(m.MemoryID) == "" {
			return nil, fmt.Errorf("%w: memories[%d] missing memory_id", ErrInvalidMIFBundle, i)
		}
		if m.CommitHash != "" {
			if err := VerifyCommitHash(m); err != nil {
				return nil, fmt.Errorf("%w: memories[%d]: %v", ErrInvalidMIFBundle, i, err)
			}
		}
		// Keep latest version per memory_id for quote validation.
		sources[m.MemoryID] = SourceMemory{
			MemoryID:   m.MemoryID,
			CommitHash: m.CommitHash,
			Content:    m.Content,
		}
	}
	if len(b.Compiled) > 0 {
		if err := ValidateCompiledDrafts(b.Compiled, sources); err != nil {
			return nil, fmt.Errorf("%w: compiled validation failed: %v", ErrInvalidMIFBundle, err)
		}
	}
	for i, r := range b.Receipts {
		if err := VerifyRecallReceipt(r, ""); err != nil {
			return nil, fmt.Errorf("%w: receipts[%d] invalid: %v", ErrInvalidMIFBundle, i, err)
		}
	}
	return &b, nil
}
