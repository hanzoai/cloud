package trust

import (
	"container/list"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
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
)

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
	onOpen  func(context.Context, string, *sql.DB) error

	stop  context.Context
	halt  context.CancelFunc
	swept chan struct{}

	mu  sync.Mutex
	m   map[namespace.Namespace]*storeEntry
	lru *list.List
}

func newTenantStore(name, dataDir string, migrateFn func(context.Context, *sql.Tx, dialect.Dialect) error, onOpenFn func(context.Context, string, *sql.DB) error) (*tenantStore, error) {
	if name == "" {
		return nil, errors.New("trust: store name required")
	}
	if dataDir == "" {
		return nil, fmt.Errorf("trust[%s]: dataDir required", name)
	}
	stop, halt := context.WithCancel(context.Background())
	s := &tenantStore{
		name:    name,
		dataDir: dataDir,
		migrate: migrateFn,
		onOpen:  onOpenFn,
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
		return fmt.Errorf("trust[%s]: begin: %w", s.name, err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("trust[%s]: commit: %w", s.name, err)
	}
	return nil
}

func (s *tenantStore) acquire(ctx context.Context, tenant string) (*sql.DB, func(), error) {
	if strings.TrimSpace(tenant) == "" {
		return nil, nil, fmt.Errorf("trust[%s]: empty tenant", s.name)
	}
	ns, err := principal.OrgNamespace(tenant, "")
	if err != nil {
		return nil, nil, fmt.Errorf("trust[%s]: %w", s.name, err)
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
	s.open(ctx, e, tenant)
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

func (s *tenantStore) open(ctx context.Context, e *storeEntry, tenant string) {
	octx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeOpenWait)
	defer cancel()
	db, err := s.openDB(octx, e.ns, tenant)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil && s.m[e.ns] != e {
		_ = db.Close()
		db, err = nil, fmt.Errorf("trust[%s]: closed", s.name)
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

func (s *tenantStore) openDB(ctx context.Context, ns namespace.Namespace, tenant string) (*sql.DB, error) {
	initDB := func(db *sql.DB) (*sql.DB, error) {
		if s.migrate != nil {
			if err := dialect.Of(db).Migrate(ctx, db, func(tx *sql.Tx) error {
				return s.migrate(ctx, tx, dialect.Of(db))
			}); err != nil {
				_ = db.Close()
				return nil, fmt.Errorf("trust[%s]: migrate: %w", s.name, err)
			}
		}
		if s.onOpen != nil {
			if err := s.onOpen(ctx, tenant, db); err != nil {
				_ = db.Close()
				return nil, fmt.Errorf("trust[%s]: onOpen(%s): %w", s.name, tenant, err)
			}
		}
		return db, nil
	}
	if locus.DSN() != "" && locus.Ported(s.name) {
		db, err := locus.Use(ctx, nil, ns, s.name, s.dataDir, initDB)
		if err != nil {
			return nil, fmt.Errorf("trust[%s]: open %s: %w", s.name, ns, err)
		}
		return db, nil
	}
	db, err := cloud.OrgDB(s.dataDir, ns, s.name)
	if err != nil {
		return nil, fmt.Errorf("trust[%s]: open %s: %w", s.name, ns, err)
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

func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("trust: crypto/rand unavailable: %w", err)
	}
	return "c" + hex.EncodeToString(b[:]), nil
}
