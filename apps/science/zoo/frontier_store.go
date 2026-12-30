package zoo

// frontier_store.go — durable SQL persistence (via injected *sql.DB or
// cloud.OrgStore with graceful in-memory fallback for MemoryOnly/unit tests)
// for per-model 12-gate receipts, status overrides, and update logs.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/namespace"
)

type zooTracker struct {
	orgStores *cloud.OrgStore[*zooTrackerSQL]
	fixedSQL  *zooTrackerSQL
	log       func(msg string, kv ...any)
	logOnce   sync.Once

	mu       sync.RWMutex
	seeds    map[string]ZooModelRecord
	seedOrd  []string
	memState map[string]ZooModelRecord
	memUpds  []ZooUpdateEntry
}

func newZooTracker(b cloud.Base, opt Options) *zooTracker {
	t := &zooTracker{
		log:      func(msg string, kv ...any) { b.Log.Warn(msg, kv...) },
		seeds:    map[string]ZooModelRecord{},
		memState: map[string]ZooModelRecord{},
	}
	for _, m := range seedAllFrontierModels() {
		t.seeds[m.ID] = cloneModelRecord(m)
		t.seedOrd = append(t.seedOrd, m.ID)
	}
	t.memUpds = slices.Clone(seedFrontierInitialUpdates())
	if opt.MemoryOnly {
		return t
	}
	if opt.DB != nil {
		if st, err := initZooTrackerSQL(opt.DB, false); err == nil {
			t.fixedSQL = st
			return t
		}
	}
	dir := strings.TrimSpace(opt.DataDir)
	if dir == "" {
		dir = strings.TrimSpace(b.DataDir)
	}
	if dir != "" {
		bCopy := b
		bCopy.DataDir = dir
		t.orgStores = cloud.NewOrgStore[*zooTrackerSQL](bCopy, "zoo_frontier", openZooTrackerSQL)
	}
	return t
}

func (t *zooTracker) close() error {
	if t == nil {
		return nil
	}
	if t.orgStores != nil {
		return t.orgStores.CloseAll()
	}
	return nil
}

func (t *zooTracker) sqlStore() (*zooTrackerSQL, error) {
	if t.fixedSQL != nil {
		return t.fixedSQL, nil
	}
	if t.orgStores == nil {
		return nil, nil
	}
	st, err := t.orgStores.For(namespace.System())
	if err != nil && t.log != nil {
		t.logOnce.Do(func() {
			t.log("zoo frontier: sql store fallback to memory", "err", err)
		})
	}
	return st, err
}

func (t *zooTracker) getSeed(slug string) (ZooModelRecord, bool) {
	key := strings.ToLower(strings.TrimSpace(slug))
	if m, ok := t.seeds[key]; ok {
		return cloneModelRecord(m), true
	}
	return ZooModelRecord{}, false
}

func (t *zooTracker) listModels(ctx context.Context) ([]ZooModelRecord, error) {
	overrides := map[string]ZooModelRecord{}
	if st, err := t.sqlStore(); err == nil && st != nil {
		rows, lerr := st.loadModels(ctx)
		if lerr != nil {
			return nil, lerr
		}
		for k, v := range rows {
			overrides[k] = v
		}
	} else {
		t.mu.RLock()
		for k, v := range t.memState {
			overrides[k] = cloneModelRecord(v)
		}
		t.mu.RUnlock()
	}

	out := make([]ZooModelRecord, 0, len(t.seedOrd))
	seen := map[string]bool{}
	for _, id := range t.seedOrd {
		seen[id] = true
		if ov, ok := overrides[id]; ok {
			normalizeZen8Record(&ov)
			recomputeModelCertification(&ov)
			out = append(out, ov)
		} else {
			m := cloneModelRecord(t.seeds[id])
			normalizeZen8Record(&m)
			recomputeModelCertification(&m)
			out = append(out, m)
		}
	}
	extra := make([]string, 0)
	for id := range overrides {
		if !seen[id] {
			extra = append(extra, id)
		}
	}
	sort.Strings(extra)
	for _, id := range extra {
		ov := overrides[id]
		normalizeZen8Record(&ov)
		recomputeModelCertification(&ov)
		out = append(out, ov)
	}
	return out, nil
}

func (t *zooTracker) getModel(ctx context.Context, slug string) (ZooModelRecord, bool, error) {
	key := strings.ToLower(strings.TrimSpace(slug))
	if key == "" {
		return ZooModelRecord{}, false, nil
	}
	if st, err := t.sqlStore(); err == nil && st != nil {
		if m, ok, gerr := st.loadModel(ctx, key); gerr != nil {
			return ZooModelRecord{}, false, gerr
		} else if ok {
			normalizeZen8Record(&m)
			recomputeModelCertification(&m)
			return m, true, nil
		}
	} else {
		t.mu.RLock()
		m, ok := t.memState[key]
		t.mu.RUnlock()
		if ok {
			cp := cloneModelRecord(m)
			normalizeZen8Record(&cp)
			recomputeModelCertification(&cp)
			return cp, true, nil
		}
	}
	if m, ok := t.getSeed(key); ok {
		normalizeZen8Record(&m)
		recomputeModelCertification(&m)
		return m, true, nil
	}
	return ZooModelRecord{}, false, nil
}

func (t *zooTracker) saveModel(ctx context.Context, m ZooModelRecord) error {
	recomputeModelCertification(&m)
	if st, err := t.sqlStore(); err == nil && st != nil {
		return st.saveModel(ctx, m)
	}
	t.mu.Lock()
	t.memState[m.ID] = cloneModelRecord(m)
	t.mu.Unlock()
	return nil
}

func (t *zooTracker) listUpdates(ctx context.Context, family, modelSlug string, includePrivate bool, limit int) ([]ZooUpdateEntry, error) {
	return t.listUpdatesScoped(ctx, family, modelSlug, includePrivate, includePrivate, limit)
}

func (t *zooTracker) listUpdatesScoped(ctx context.Context, family, modelSlug string, includePrivate, includePrivateResearch bool, limit int) ([]ZooUpdateEntry, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var all []ZooUpdateEntry
	if st, err := t.sqlStore(); err == nil && st != nil {
		rows, lerr := st.loadUpdates(ctx)
		if lerr != nil {
			return nil, lerr
		}
		all = mergeSeedFrontierUpdates(rows)
	} else {
		t.mu.RLock()
		all = slices.Clone(t.memUpds)
		t.mu.RUnlock()
	}

	famF := strings.ToLower(strings.TrimSpace(family))
	modF := strings.ToLower(strings.TrimSpace(modelSlug))
	filtered := make([]ZooUpdateEntry, 0, len(all))
	for _, u := range all {
		if !includePrivateResearch {
			if t.isPrivateModel(u.ModelSlug) || strings.EqualFold(u.Family, "zen8") ||
				isZen8Text(u.ModelSlug) || isZen8Text(u.Family) || isZen8Text(u.Title) || isZen8Text(u.Message) {
				continue
			}
		}
		if !includePrivate {
			if u.Visibility != "public" || !isPublicAnnouncementKind(u.Kind) || t.isPrivateModel(u.ModelSlug) || strings.EqualFold(u.Family, "zen8") {
				continue
			}
			u.Title = sanitizePublicText(u.Title)
			u.Message = sanitizePublicText(u.Message)
			u.ReceiptRef = sanitizePublicText(u.ReceiptRef)
			u.Actor = sanitizePublicCreator(u.Actor, "hanzo-research")
		}
		if famF != "" && !strings.EqualFold(u.Family, famF) {
			continue
		}
		if modF != "" && !strings.EqualFold(u.ModelSlug, modF) {
			continue
		}
		filtered = append(filtered, u)
	}
	sort.Slice(filtered, func(i, j int) bool {
		if filtered[i].CreatedAt != filtered[j].CreatedAt {
			return filtered[i].CreatedAt > filtered[j].CreatedAt
		}
		return filtered[i].ID > filtered[j].ID
	})
	if len(filtered) > limit {
		filtered = filtered[:limit]
	}
	return filtered, nil
}

func (t *zooTracker) appendUpdate(ctx context.Context, u ZooUpdateEntry) (ZooUpdateEntry, error) {
	if u.ID == "" {
		u.ID = mintFrontierUpdateID()
	}
	if u.CreatedAt == "" {
		u.CreatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if u.Visibility == "" {
		if isPublicAnnouncementKind(u.Kind) {
			u.Visibility = "public"
		} else {
			u.Visibility = "private"
		}
	}
	if !isPublicAnnouncementKind(u.Kind) || t.isPrivateModel(u.ModelSlug) || strings.EqualFold(u.Family, "zen8") {
		u.Visibility = "private"
	}
	if u.Visibility != "private" {
		u.Title = sanitizePublicText(u.Title)
		u.Message = sanitizePublicText(u.Message)
		u.ReceiptRef = sanitizePublicText(u.ReceiptRef)
	}
	if st, err := t.sqlStore(); err == nil && st != nil {
		if err := st.insertUpdate(ctx, u); err != nil {
			return ZooUpdateEntry{}, err
		}
		return u, nil
	}
	t.mu.Lock()
	t.memUpds = append([]ZooUpdateEntry{u}, t.memUpds...)
	t.mu.Unlock()
	return u, nil
}

func (t *zooTracker) isPrivateModel(slug string) bool {
	if slug == "" {
		return false
	}
	low := strings.ToLower(strings.TrimSpace(slug))
	if strings.HasPrefix(low, "zen8") {
		return true
	}
	if m, ok := t.seeds[low]; ok {
		return m.Visibility == "private"
	}
	return false
}

func mergeSeedFrontierUpdates(persisted []ZooUpdateEntry) []ZooUpdateEntry {
	seen := map[string]bool{}
	out := make([]ZooUpdateEntry, 0, len(persisted)+5)
	for _, u := range persisted {
		if !seen[u.ID] {
			seen[u.ID] = true
			out = append(out, u)
		}
	}
	for _, u := range seedFrontierInitialUpdates() {
		if !seen[u.ID] {
			seen[u.ID] = true
			out = append(out, u)
		}
	}
	return out
}

func mintFrontierUpdateID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "upd-" + time.Now().UTC().Format("20060102150405") + "-" + hex.EncodeToString(b[:])
}

func cloneModelRecord(m ZooModelRecord) ZooModelRecord {
	cp := m
	cp.Capabilities = slices.Clone(m.Capabilities)
	cp.HFRepos = slices.Clone(m.HFRepos)
	cp.Blockers = slices.Clone(m.Blockers)
	cp.Publication.PublishedClaims = slices.Clone(m.Publication.PublishedClaims)
	if len(m.Formats) > 0 {
		cp.Formats = make([]ZooModelFormat, len(m.Formats))
		for i, f := range m.Formats {
			fc := f
			fc.Gates = slices.Clone(f.Gates)
			cp.Formats[i] = fc
		}
	}
	if m.GatesSummary != nil {
		gs := *m.GatesSummary
		cp.GatesSummary = &gs
	}
	return cp
}

// ── SQL Store ────────────────────────────────────────────────────────────────

type zooTrackerSQL struct {
	db    *sql.DB
	owned bool
}

func openZooTrackerSQL(db *sql.DB) (*zooTrackerSQL, error) {
	return initZooTrackerSQL(db, true)
}

func initZooTrackerSQL(db *sql.DB, owned bool) (*zooTrackerSQL, error) {
	s := &zooTrackerSQL{db: db, owned: owned}
	if err := s.migrate(); err != nil {
		if owned {
			_ = db.Close()
		}
		return nil, err
	}
	return s, nil
}

func (s *zooTrackerSQL) Close() error {
	if s.owned && s.db != nil {
		return s.db.Close()
	}
	return nil
}

func (s *zooTrackerSQL) migrate() error {
	const ddl = `
CREATE TABLE IF NOT EXISTS zoo_frontier_model_state (
  id         TEXT NOT NULL PRIMARY KEY,
  payload    TEXT NOT NULL DEFAULT '{}',
  updated_at TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS zoo_frontier_update_log (
  id          TEXT NOT NULL PRIMARY KEY,
  family      TEXT NOT NULL DEFAULT '',
  model_slug  TEXT NOT NULL DEFAULT '',
  kind        TEXT NOT NULL DEFAULT 'note',
  title       TEXT NOT NULL DEFAULT '',
  message     TEXT NOT NULL DEFAULT '',
  actor       TEXT NOT NULL DEFAULT '',
  receipt_ref TEXT NOT NULL DEFAULT '',
  visibility  TEXT NOT NULL DEFAULT 'public',
  created_at  TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_zoo_fupd_created ON zoo_frontier_update_log (created_at DESC);
CREATE INDEX IF NOT EXISTS idx_zoo_fupd_model ON zoo_frontier_update_log (model_slug, created_at DESC);`

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	d := dialect.Of(s.db)
	if err := d.Migrate(ctx, s.db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, ddl)
		return err
	}); err != nil {
		return fmt.Errorf("zoo frontier migrate: %w", err)
	}
	return nil
}

func (s *zooTrackerSQL) loadModels(ctx context.Context) (map[string]ZooModelRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, payload FROM zoo_frontier_model_state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]ZooModelRecord{}
	for rows.Next() {
		var id, payload string
		if err := rows.Scan(&id, &payload); err != nil {
			return nil, err
		}
		var rec ZooModelRecord
		if err := json.Unmarshal([]byte(payload), &rec); err != nil {
			continue
		}
		if rec.ID == "" {
			rec.ID = id
		}
		out[rec.ID] = rec
	}
	return out, rows.Err()
}

func (s *zooTrackerSQL) loadModel(ctx context.Context, id string) (ZooModelRecord, bool, error) {
	var payload string
	err := s.db.QueryRowContext(ctx, `SELECT payload FROM zoo_frontier_model_state WHERE id = $1`, id).Scan(&payload)
	if err == sql.ErrNoRows {
		return ZooModelRecord{}, false, nil
	}
	if err != nil {
		return ZooModelRecord{}, false, err
	}
	var rec ZooModelRecord
	if err := json.Unmarshal([]byte(payload), &rec); err != nil {
		return ZooModelRecord{}, false, err
	}
	return rec, true, nil
}

func (s *zooTrackerSQL) saveModel(ctx context.Context, m ZooModelRecord) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := dialect.Text(m.ID, string(raw), m.UpdatedAt); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
INSERT INTO zoo_frontier_model_state (id, payload, updated_at)
VALUES ($1, $2, $3)
ON CONFLICT (id) DO UPDATE SET
  payload = EXCLUDED.payload,
  updated_at = EXCLUDED.updated_at`,
		m.ID, string(raw), m.UpdatedAt)
	return err
}

func (s *zooTrackerSQL) loadUpdates(ctx context.Context) ([]ZooUpdateEntry, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, family, model_slug, kind, title, message, actor, receipt_ref, visibility, created_at
FROM zoo_frontier_update_log
ORDER BY created_at DESC
LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ZooUpdateEntry, 0)
	for rows.Next() {
		var u ZooUpdateEntry
		if err := rows.Scan(&u.ID, &u.Family, &u.ModelSlug, &u.Kind, &u.Title, &u.Message, &u.Actor, &u.ReceiptRef, &u.Visibility, &u.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *zooTrackerSQL) insertUpdate(ctx context.Context, u ZooUpdateEntry) error {
	if err := dialect.Text(u.ID, u.Family, u.ModelSlug, u.Kind, u.Title, u.Message, u.Actor, u.ReceiptRef, u.Visibility, u.CreatedAt); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO zoo_frontier_update_log (id, family, model_slug, kind, title, message, actor, receipt_ref, visibility, created_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
ON CONFLICT (id) DO NOTHING`,
		u.ID, u.Family, u.ModelSlug, u.Kind, u.Title, u.Message, u.Actor, u.ReceiptRef, u.Visibility, u.CreatedAt)
	return err
}
