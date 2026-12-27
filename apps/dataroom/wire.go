package dataroom

import (
	"container/list"
	"context"
	"database/sql"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/namespace"
	_ "hanzo.ai/sqlite"
	"zap-proto.io/zip"
)

var tenantEnc = base32.StdEncoding.WithPadding(base32.NoPadding)

// tenantSegment maps a tenant/org key to an injective, traversal-safe single
// object-store key segment: lowercased unpadded base32 of the raw org bytes.
func tenantSegment(tenant string) string {
	if tenant == "" {
		return ""
	}
	return strings.ToLower(tenantEnc.EncodeToString([]byte(tenant)))
}

// ── request/response & typed wire helpers ───────────────────────────────────

type baseRequest struct {
	Route  string
	Method string
	Params map[string]string
	Query  map[string]string
	Body   any
}

type response struct {
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body"`
}

// scalar carries one JSON value verbatim from caller to engine validation.
type scalar string

func (s *scalar) UnmarshalJSON(b []byte) error {
	*s = scalar(b)
	return nil
}

func (s scalar) MarshalJSON() ([]byte, error) {
	if json.Valid([]byte(s)) {
		return []byte(s), nil
	}
	return json.Marshal(string(s))
}

type scalarList []scalar

// rawJSON carries arbitrary JSON unchanged.
type rawJSON []byte

func (r *rawJSON) UnmarshalJSON(b []byte) error {
	*r = append((*r)[:0], b...)
	return nil
}

func (r rawJSON) MarshalJSON() ([]byte, error) {
	if len(r) == 0 {
		return []byte("null"), nil
	}
	return r, nil
}

func (r rawJSON) field() (json.RawMessage, bool) {
	if len(r) == 0 {
		return nil, false
	}
	return json.RawMessage(r), true
}

// bodyField is one field of an assembled engine body.
type bodyField interface {
	field() (json.RawMessage, bool)
}

func (s scalar) field() (json.RawMessage, bool) {
	if s == "" {
		return nil, false
	}
	raw, err := s.MarshalJSON()
	return raw, err == nil
}

func (l scalarList) field() (json.RawMessage, bool) {
	if l == nil {
		return nil, false
	}
	raw, err := json.Marshal([]scalar(l))
	return raw, err == nil
}

func assembleBody(fields map[string]bodyField) (any, error) {
	obj := make(map[string]json.RawMessage, len(fields))
	for k, v := range fields {
		raw, present := v.field()
		if !present {
			continue
		}
		obj[k] = raw
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	var body any
	if err := json.Unmarshal(b, &body); err != nil {
		return nil, err
	}
	return body, nil
}

// sizedIn records whether the raw request body exceeded a byte cap.
type sizedIn struct{ oversize bool }

func (s *sizedIn) Fill(max int, b []byte, v any) {
	s.oversize = len(b) > max
	_ = json.Unmarshal(b, v)
}

func (s sizedIn) Oversize() bool { return s.oversize }

// bundleErr carries an engine status and verbatim JSON body.
type bundleErr struct {
	Status int
	Body   []byte
	Msg    string
}

func (e *bundleErr) Error() string { return e.Msg }

func (e *bundleErr) Unwrap() error { return &zip.HTTPError{Status: e.Status, Msg: e.Msg} }

// envelope writes a bundleErr back verbatim under application/json.
func envelope() zip.Handler {
	return func(c *zip.Ctx) error {
		err := c.Continue()
		if be, ok := errors.AsType[*bundleErr](err); ok {
			c.SetHeader("Content-Type", "application/json")
			return c.Bytes(be.Status, be.Body)
		}
		return err
	}
}

// ── per-tenant SQL store pool ───────────────────────────────────────────────

const (
	maxOpenStores = 256
	idleStoreTTL  = 5 * time.Minute
	storeOpenWait = time.Minute
)

type storeEntry struct {
	ns       namespace.Namespace
	db       *sql.DB
	err      error
	ready    chan struct{}
	inUse    int
	lastUsed time.Time
	el       *list.Element
}

type tenantStore struct {
	name    string
	dataDir string
	migrate func(context.Context, *sql.Tx, dialect.Dialect) error
	newest  []dialect.Column // the column migrate added last to each table it has grown

	stop  context.Context
	halt  context.CancelFunc
	swept chan struct{}

	mu  sync.Mutex
	m   map[namespace.Namespace]*storeEntry
	lru *list.List
}

func newTenantStore(name, dataDir string, migrateFn func(context.Context, *sql.Tx, dialect.Dialect) error, newest ...dialect.Column) (*tenantStore, error) {
	if name == "" {
		return nil, errors.New("dataroom: store name required")
	}
	if dataDir == "" {
		return nil, fmt.Errorf("dataroom[%s]: dataDir required", name)
	}
	stop, halt := context.WithCancel(context.Background())
	s := &tenantStore{
		name:    name,
		dataDir: dataDir,
		migrate: migrateFn,
		newest:  newest,
		stop:    stop,
		halt:    halt,
		m:       make(map[namespace.Namespace]*storeEntry),
		lru:     list.New(),
	}
	if locus.DSN() != "" && locus.Ported(name) {
		if mode, err := locus.MoveMode(); err == nil && mode == locus.Sweep {
			s.swept = make(chan struct{})
			go func() {
				defer close(s.swept)
				s.sweep()
			}()
		}
	}
	return s, nil
}

func (s *tenantStore) Tx(ctx context.Context, tenant string, fn func(*sql.Tx) error) error {
	db, release, err := s.acquire(ctx, tenant)
	if err != nil {
		return err
	}
	defer release()
	tx, err := dialect.Of(db).BeginWrite(ctx, db)
	if err != nil {
		return fmt.Errorf("dataroom[%s]: begin: %w", s.name, err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("dataroom[%s]: commit: %w", s.name, err)
	}
	return nil
}

func (s *tenantStore) acquire(ctx context.Context, tenant string) (*sql.DB, func(), error) {
	if strings.TrimSpace(tenant) == "" {
		return nil, nil, fmt.Errorf("dataroom[%s]: empty tenant", s.name)
	}
	ns, err := principal.OrgNamespace(tenant, "")
	if err != nil {
		return nil, nil, fmt.Errorf("dataroom[%s]: %w", s.name, err)
	}
	s.mu.Lock()
	s.sweepIdleLocked(time.Now())
	if e, ok := s.m[ns]; ok {
		e.inUse++
		e.lastUsed = time.Now()
		s.lru.MoveToFront(e.el)
		s.mu.Unlock()
		return s.await(ctx, e)
	}
	s.evictToCapLocked()
	e := &storeEntry{ns: ns, inUse: 1, lastUsed: time.Now(), ready: make(chan struct{})}
	e.el = s.lru.PushFront(e)
	s.m[ns] = e
	s.mu.Unlock()
	s.open(ctx, e)
	return s.await(ctx, e)
}

func (s *tenantStore) await(ctx context.Context, e *storeEntry) (*sql.DB, func(), error) {
	select {
	case <-e.ready:
	default:
		select {
		case <-e.ready:
		case <-ctx.Done():
			s.releaser(e)()
			return nil, nil, ctx.Err()
		}
	}
	if e.err != nil {
		s.releaser(e)()
		return nil, nil, e.err
	}
	return e.db, s.releaser(e), nil
}

func (s *tenantStore) releaser(e *storeEntry) func() {
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if e.inUse > 0 {
			e.inUse--
		}
		e.lastUsed = time.Now()
	}
}

func (s *tenantStore) open(ctx context.Context, e *storeEntry) {
	octx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeOpenWait)
	defer cancel()
	db, err := s.openDB(octx, e.ns)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil && s.m[e.ns] != e {
		_ = db.Close()
		db, err = nil, fmt.Errorf("dataroom[%s]: closed", s.name)
	}
	if err != nil {
		e.err = err
		if s.m[e.ns] == e {
			s.lru.Remove(e.el)
			delete(s.m, e.ns)
		}
	} else {
		e.db = db
	}
	close(e.ready)
}

func (s *tenantStore) openDB(ctx context.Context, ns namespace.Namespace) (*sql.DB, error) {
	initDB := func(db *sql.DB) (*sql.DB, error) {
		if s.migrate != nil {
			if err := dialect.Of(db).Migrate(ctx, db, func(tx *sql.Tx) error {
				return s.migrate(ctx, tx, dialect.Of(db))
			}, s.newest...); err != nil {
				_ = db.Close()
				return nil, fmt.Errorf("dataroom[%s]: migrate: %w", s.name, err)
			}
		}
		return db, nil
	}
	if locus.DSN() != "" && locus.Ported(s.name) {
		db, err := locus.Use(ctx, nil, ns, s.name, s.dataDir, initDB)
		if err != nil {
			return nil, fmt.Errorf("dataroom[%s]: open %s: %w", s.name, ns, err)
		}
		return db, nil
	}
	db, err := cloud.OrgDB(s.dataDir, ns, s.name)
	if err != nil {
		return nil, fmt.Errorf("dataroom[%s]: open %s: %w", s.name, ns, err)
	}
	return initDB(db)
}

func (s *tenantStore) sweep() {
	root := filepath.Join(s.dataDir, "orgs")
	ents, err := os.ReadDir(root)
	if err != nil {
		return
	}
	type diskOrg struct {
		ns   namespace.Namespace
		slug string
		size int64
	}
	var todo []diskOrg
	for _, e := range ents {
		if s.stop.Err() != nil {
			return
		}
		if !e.IsDir() || strings.HasPrefix(e.Name(), "_") {
			continue
		}
		slug := e.Name()
		ns, err := principal.OrgOnDisk(slug)
		if err != nil {
			continue
		}
		path, err := namespace.Path(s.dataDir, ns, s.name)
		if err != nil {
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		if place, err := locus.Where(ns, s.name, s.dataDir); err == nil && place == locus.OnFile {
			todo = append(todo, diskOrg{ns: ns, slug: slug, size: info.Size()})
		}
	}
	if len(todo) == 0 {
		return
	}
	sort.Slice(todo, func(i, j int) bool {
		if todo[i].size != todo[j].size {
			return todo[i].size < todo[j].size
		}
		return todo[i].slug < todo[j].slug
	})
	releaseSlot, err := locus.Slot(s.stop)
	if err != nil {
		return
	}
	defer releaseSlot()
	for _, f := range todo {
		if s.stop.Err() != nil {
			return
		}
		_, rel, err := s.acquire(s.stop, f.slug)
		if err == nil {
			rel()
			s.mu.Lock()
			if e, ok := s.m[f.ns]; ok && e.inUse == 0 {
				s.closeEntryLocked(e)
			}
			s.mu.Unlock()
		}
	}
}

func (s *tenantStore) evictToCapLocked() {
	for len(s.m) >= maxOpenStores {
		e := s.oldestClosableLocked()
		if e == nil {
			return
		}
		s.closeEntryLocked(e)
	}
}

func (s *tenantStore) sweepIdleLocked(now time.Time) {
	for el := s.lru.Back(); el != nil; {
		prev := el.Prev()
		e := el.Value.(*storeEntry)
		if e.inUse == 0 && now.Sub(e.lastUsed) >= idleStoreTTL {
			s.closeEntryLocked(e)
		}
		el = prev
	}
}

func (s *tenantStore) oldestClosableLocked() *storeEntry {
	for el := s.lru.Back(); el != nil; el = el.Prev() {
		if e := el.Value.(*storeEntry); e.inUse == 0 {
			return e
		}
	}
	return nil
}

func (s *tenantStore) closeEntryLocked(e *storeEntry) {
	if e.db != nil {
		_ = e.db.Close()
	}
	s.lru.Remove(e.el)
	delete(s.m, e.ns)
}

func (s *tenantStore) Close() error {
	if s.halt != nil {
		s.halt()
	}
	if s.swept != nil {
		<-s.swept
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var firstErr error
	for _, e := range s.m {
		if e.db == nil {
			continue
		}
		if err := e.db.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	s.m = make(map[namespace.Namespace]*storeEntry)
	s.lru.Init()
	return firstErr
}
