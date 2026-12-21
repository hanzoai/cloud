package memproof

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// GenesisHash is the 64-zero-hex prev_entry_hash of the first entry in a
// per-memory audit hash chain.
const GenesisHash = "0000000000000000000000000000000000000000000000000000000000000000"

// ChangeType classifies an immutable commit in a memory's content-addressed DAG.
type ChangeType string

const (
	ChangeCreate  ChangeType = "create"
	ChangeUpdate  ChangeType = "update"
	ChangeDelete  ChangeType = "delete"
	ChangeRevert  ChangeType = "revert"
	ChangeCompile ChangeType = "compile"
)

// Valid reports whether c is one of the five canonical DAG change types.
func (c ChangeType) Valid() bool {
	switch c {
	case ChangeCreate, ChangeUpdate, ChangeDelete, ChangeRevert, ChangeCompile:
		return true
	default:
		return false
	}
}

// MemoryCommit is one immutable content-addressed version node in a memory's DAG.
type MemoryCommit struct {
	CommitHash string     `json:"commit_hash"`
	ParentHash string     `json:"parent_hash,omitempty"`
	MemoryID   string     `json:"memory_id"`
	Version    int64      `json:"version"`
	ChangeType ChangeType `json:"change_type"`
	Title      string     `json:"title,omitempty"`
	Content    string     `json:"content"`
	Metadata   string     `json:"metadata,omitempty"`
	Actor      string     `json:"actor,omitempty"`
	Timestamp  string     `json:"timestamp"`
}

// ComputeCommitHash computes the immutable content address:
// SHA256(memory_id | version | content | metadata | ts).
func ComputeCommitHash(memoryID string, version int64, content, metadata, ts string) string {
	h := sha256.New()
	h.Write([]byte(memoryID))
	h.Write([]byte("|"))
	h.Write([]byte(strconv.FormatInt(version, 10)))
	h.Write([]byte("|"))
	h.Write([]byte(content))
	h.Write([]byte("|"))
	h.Write([]byte(metadata))
	h.Write([]byte("|"))
	h.Write([]byte(ts))
	return hex.EncodeToString(h.Sum(nil))
}

// VerifyCommitHash recomputes and checks a commit's immutable content hash.
func VerifyCommitHash(c MemoryCommit) error {
	want := ComputeCommitHash(c.MemoryID, c.Version, c.Content, c.Metadata, c.Timestamp)
	if !strings.EqualFold(c.CommitHash, want) {
		return fmt.Errorf("memproof: commit_hash mismatch: got %s want %s", c.CommitHash, want)
	}
	return nil
}

// DiffLine is one line-level diff operation between two memory commits.
type DiffLine struct {
	Op   string `json:"op"` // "equal" | "add" | "del"
	Line string `json:"line"`
}

// CommitDiff describes the structured difference between two commits of a memory.
type CommitDiff struct {
	MemoryID        string     `json:"memory_id"`
	FromHash        string     `json:"from_hash"`
	ToHash          string     `json:"to_hash"`
	FromVersion     int64      `json:"from_version"`
	ToVersion       int64      `json:"to_version"`
	TitleChanged    bool       `json:"title_changed"`
	OldTitle        string     `json:"old_title,omitempty"`
	NewTitle        string     `json:"new_title,omitempty"`
	MetadataChanged bool       `json:"metadata_changed"`
	OldMetadata     string     `json:"old_metadata,omitempty"`
	NewMetadata     string     `json:"new_metadata,omitempty"`
	Lines           []DiffLine `json:"lines"`
}

// DiffCommits computes a deterministic line diff between two commits (LCS).
func DiffCommits(from, to MemoryCommit) CommitDiff {
	out := CommitDiff{
		MemoryID:        to.MemoryID,
		FromHash:        from.CommitHash,
		ToHash:          to.CommitHash,
		FromVersion:     from.Version,
		ToVersion:       to.Version,
		TitleChanged:    from.Title != to.Title,
		MetadataChanged: from.Metadata != to.Metadata,
	}
	if out.TitleChanged {
		out.OldTitle, out.NewTitle = from.Title, to.Title
	}
	if out.MetadataChanged {
		out.OldMetadata, out.NewMetadata = from.Metadata, to.Metadata
	}
	out.Lines = diffLines(splitLines(from.Content), splitLines(to.Content))
	return out
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func diffLines(a, b []string) []DiffLine {
	m, n := len(a), len(b)
	// Bound DP table for very large memories by falling back to prefix/suffix diff.
	if m*n > 250000 {
		out := make([]DiffLine, 0, m+n)
		for _, l := range a {
			out = append(out, DiffLine{Op: "del", Line: l})
		}
		for _, l := range b {
			out = append(out, DiffLine{Op: "add", Line: l})
		}
		return out
	}
	dp := make([][]int, m+1)
	for i := range dp {
		dp[i] = make([]int, n+1)
	}
	for i := m - 1; i >= 0; i-- {
		for j := n - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}
	var out []DiffLine
	i, j := 0, 0
	for i < m && j < n {
		if a[i] == b[j] {
			out = append(out, DiffLine{Op: "equal", Line: a[i]})
			i++
			j++
		} else if dp[i+1][j] >= dp[i][j+1] {
			out = append(out, DiffLine{Op: "del", Line: a[i]})
			i++
		} else {
			out = append(out, DiffLine{Op: "add", Line: b[j]})
			j++
		}
	}
	for ; i < m; i++ {
		out = append(out, DiffLine{Op: "del", Line: a[i]})
	}
	for ; j < n; j++ {
		out = append(out, DiffLine{Op: "add", Line: b[j]})
	}
	return out
}

// ── Per-Memory Pure-PQ Signed Audit Chain ─────────────────────────────────────

// AuditEntry is one link in a per-memory hash-chained, ML-DSA-65 signed audit log.
type AuditEntry struct {
	ID            string `json:"id"`
	MemoryID      string `json:"memory_id"`
	Seq           int64  `json:"seq"`
	Operation     string `json:"operation"`
	CommitHash    string `json:"commit_hash"`
	Actor         string `json:"actor,omitempty"`
	Timestamp     string `json:"timestamp"`
	PayloadHash   string `json:"payload_hash"`
	PrevEntryHash string `json:"prev_entry_hash"`
	EntryHash     string `json:"entry_hash"`
	SignatureAlg  string `json:"signature_alg"`
	KeyID         string `json:"key_id"`
	PublicKey     string `json:"public_key"`
	Signature     string `json:"signature"`
}

type canonicalAuditPayload struct {
	ID          string `json:"id"`
	MemoryID    string `json:"memory_id"`
	Seq         int64  `json:"seq"`
	Operation   string `json:"operation"`
	CommitHash  string `json:"commit_hash"`
	Actor       string `json:"actor"`
	Timestamp   string `json:"timestamp"`
	PayloadHash string `json:"payload_hash"`
}

// ComputeAuditEntryHash computes SHA256(prev_entry_hash || canonical_payload).
func ComputeAuditEntryHash(prevHash string, e AuditEntry) (string, error) {
	if prevHash == "" {
		prevHash = GenesisHash
	}
	raw, err := json.Marshal(canonicalAuditPayload{
		ID:          e.ID,
		MemoryID:    e.MemoryID,
		Seq:         e.Seq,
		Operation:   e.Operation,
		CommitHash:  e.CommitHash,
		Actor:       e.Actor,
		Timestamp:   e.Timestamp,
		PayloadHash: e.PayloadHash,
	})
	if err != nil {
		return "", err
	}
	h := sha256.New()
	h.Write([]byte(prevHash))
	h.Write([]byte("\n"))
	h.Write(raw)
	return hex.EncodeToString(h.Sum(nil)), nil
}

// SignAuditEntry links e onto prevHash, computes EntryHash, and signs it with ML-DSA-65.
func SignAuditEntry(s *Signer, prevHash string, e *AuditEntry) error {
	if s == nil {
		return ErrNilSigner
	}
	if prevHash == "" {
		prevHash = GenesisHash
	}
	e.PrevEntryHash = prevHash
	hash, err := ComputeAuditEntryHash(prevHash, *e)
	if err != nil {
		return err
	}
	e.EntryHash = hash
	sig, err := s.Sign(ContextAudit, []byte(hash))
	if err != nil {
		return err
	}
	e.SignatureAlg = Algorithm
	e.KeyID = s.KeyID
	e.PublicKey = s.PublicKeyB64
	e.Signature = sig
	return nil
}

// VerifyAuditChain verifies sequence continuity, hash linkage from GenesisHash,
// entry hashes, and ML-DSA-65 signatures across a memory's full audit chain.
func VerifyAuditChain(entries []AuditEntry) error {
	prev := GenesisHash
	for i, e := range entries {
		wantSeq := int64(i + 1)
		if e.Seq != wantSeq {
			return fmt.Errorf("memproof: audit seq mismatch at index %d: got %d want %d", i, e.Seq, wantSeq)
		}
		if e.PrevEntryHash != prev {
			return fmt.Errorf("memproof: audit chain broken at seq %d: prev_entry_hash=%s want %s", e.Seq, e.PrevEntryHash, prev)
		}
		if e.SignatureAlg != Algorithm {
			return fmt.Errorf("memproof: audit seq %d unsupported alg %q", e.Seq, e.SignatureAlg)
		}
		wantHash, err := ComputeAuditEntryHash(prev, e)
		if err != nil {
			return err
		}
		if e.EntryHash != wantHash {
			return fmt.Errorf("memproof: audit entry_hash mismatch at seq %d", e.Seq)
		}
		if err := Verify(e.PublicKey, ContextAudit, []byte(e.EntryHash), e.Signature); err != nil {
			return fmt.Errorf("memproof: audit seq %d signature invalid: %w", e.Seq, err)
		}
		prev = e.EntryHash
	}
	return nil
}

// ── Signed Recall Receipts ────────────────────────────────────────────────────

// RecallHit is one ranked memory commit included in a Signed Recall Receipt.
type RecallHit struct {
	MemoryID   string  `json:"memory_id"`
	CommitHash string  `json:"commit_hash"`
	Rank       int     `json:"rank"`
	Score      float64 `json:"score"`
}

// RecallReceipt cryptographically binds a query, exact returned memory commit
// list & order, timestamp, tenant, and session under a FIPS 204 ML-DSA-65 signature.
type RecallReceipt struct {
	ReceiptID    string      `json:"receipt_id"`
	Tenant       string      `json:"tenant"`
	SessionID    string      `json:"session_id,omitempty"`
	QueryHash    string      `json:"query_hash"`
	Hits         []RecallHit `json:"hits"`
	Timestamp    string      `json:"timestamp"`
	Digest       string      `json:"digest"`
	SignatureAlg string      `json:"signature_alg"`
	KeyID        string      `json:"key_id"`
	PublicKey    string      `json:"public_key"`
	Signature    string      `json:"signature"`
}

type canonicalRecallHit struct {
	MemoryID   string `json:"memory_id"`
	CommitHash string `json:"commit_hash"`
	Rank       int    `json:"rank"`
	Score      string `json:"score"`
}

type canonicalRecallPayload struct {
	QueryHash string               `json:"query_hash"`
	Hits      []canonicalRecallHit `json:"hits"`
	Timestamp string               `json:"timestamp"`
	Tenant    string               `json:"tenant"`
	SessionID string               `json:"session_id"`
}

// HashQuery returns the canonical lowercase SHA-256 hex digest of a trimmed query.
func HashQuery(query string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(query)))
	return hex.EncodeToString(sum[:])
}

// ComputeRecallDigest computes the canonical SHA-256 hex digest over
// (query_hash, returned [(memory_id, commit_hash, rank, score)], timestamp, tenant, session_id).
func ComputeRecallDigest(r RecallReceipt) (string, error) {
	hits := make([]canonicalRecallHit, len(r.Hits))
	for i, h := range r.Hits {
		hits[i] = canonicalRecallHit{
			MemoryID:   h.MemoryID,
			CommitHash: h.CommitHash,
			Rank:       h.Rank,
			Score:      strconv.FormatFloat(h.Score, 'g', -1, 64),
		}
	}
	raw, err := json.Marshal(canonicalRecallPayload{
		QueryHash: r.QueryHash,
		Hits:      hits,
		Timestamp: r.Timestamp,
		Tenant:    r.Tenant,
		SessionID: r.SessionID,
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// SignRecallReceipt populates Digest and ML-DSA-65 signature metadata on r.
func SignRecallReceipt(s *Signer, r *RecallReceipt) error {
	if s == nil {
		return ErrNilSigner
	}
	if r == nil {
		return errors.New("memproof: nil recall receipt")
	}
	if r.Hits == nil {
		r.Hits = []RecallHit{}
	}
	digest, err := ComputeRecallDigest(*r)
	if err != nil {
		return err
	}
	sig, err := s.Sign(ContextRecall, []byte(digest))
	if err != nil {
		return err
	}
	r.Digest = digest
	r.SignatureAlg = Algorithm
	r.KeyID = s.KeyID
	r.PublicKey = s.PublicKeyB64
	r.Signature = sig
	return nil
}

// VerifyRecallReceipt recomputes the canonical digest and verifies the ML-DSA-65
// signature. When expectedPubKeyB64 is non-empty, r.PublicKey must match it.
func VerifyRecallReceipt(r RecallReceipt, expectedPubKeyB64 string) error {
	if r.SignatureAlg != Algorithm {
		return fmt.Errorf("memproof: unsupported recall signature alg %q", r.SignatureAlg)
	}
	if strings.TrimSpace(expectedPubKeyB64) != "" && strings.TrimSpace(r.PublicKey) != strings.TrimSpace(expectedPubKeyB64) {
		return ErrKeyMismatch
	}
	wantDigest, err := ComputeRecallDigest(r)
	if err != nil {
		return err
	}
	if r.Digest != wantDigest {
		return fmt.Errorf("memproof: recall receipt digest mismatch: got %s want %s", r.Digest, wantDigest)
	}
	if err := Verify(r.PublicKey, ContextRecall, []byte(r.Digest), r.Signature); err != nil {
		return err
	}
	if r.KeyID != "" {
		kid, err := KeyIDOf(r.PublicKey)
		if err != nil {
			return err
		}
		if r.KeyID != kid {
			return fmt.Errorf("memproof: recall receipt key_id mismatch: got %s want %s", r.KeyID, kid)
		}
	}
	return nil
}

// CommitOrder formats the ordered slice of "memory_id@commit_hash" refs from a receipt.
func CommitOrder(r RecallReceipt) []string {
	out := make([]string, 0, len(r.Hits))
	for _, h := range r.Hits {
		if h.CommitHash != "" {
			out = append(out, h.MemoryID+"@"+h.CommitHash)
		} else {
			out = append(out, h.MemoryID)
		}
	}
	return out
}
