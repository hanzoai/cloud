// Copyright © 2026 Hanzo AI. MIT License.

package iam

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	policy "hanzo.ai/authz"
	"hanzo.ai/iam/pkg/schema"
	iamserver "hanzo.ai/iam/server"
	"hanzo.ai/orm"
)

var (
	errIAMStoreUnavailable = errors.New("iam: identity store not open")
	certKindName           = orm.New[schema.Cert](nil).Kind()
	appKindName            = orm.New[schema.Application](nil).Kind()
)

// verifySigningFast loads certs and reserved-owner applications in 2 parallel
// queries (1 RTT) and runs iamserver.RequireSigning against that in-memory
// snapshot, eliminating the 50+ sequential store queries (5x ListCerts + 2x
// ListApplicationsByOwner + 2*N GetCert) that stalled boot under contention.
func verifySigningFast(ctx context.Context, db orm.DB) error {
	var (
		certs   []*schema.Cert
		apps    []*schema.Application
		certErr error
		appErr  error
		wg      sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		certs, certErr = orm.TypedQuery[schema.Cert](db).Order("Name").GetAll(ctx)
	}()
	go func() {
		defer wg.Done()
		apps, appErr = orm.TypedQuery[schema.Application](db).Filter("Owner=", policy.AdminOrg).GetAll(ctx)
	}()
	wg.Wait()
	if certErr != nil {
		return fmt.Errorf("list signing certs: %w", certErr)
	}
	if appErr != nil {
		return fmt.Errorf("list admin applications: %w", appErr)
	}
	if len(certs) == 0 {
		return errors.New("iam store carries no signing certificate")
	}

	sort.Slice(certs, func(i, j int) bool {
		return certs[i].Name < certs[j].Name
	})
	certByOwnerName := make(map[string]*schema.Cert, len(certs))
	for _, c := range certs {
		if c != nil {
			certByOwnerName[c.Owner+"/"+c.Name] = c
		}
	}
	snap := &signingSnapshotDB{
		DB:              db,
		certs:           certs,
		certByOwnerName: certByOwnerName,
		adminApps:       apps,
	}
	return iamserver.RequireSigning(ctx, snap)
}

// signingSnapshotDB serves the read-only cert and admin-application queries
// executed inside iamserver.RequireSigning from a single pre-fetched snapshot,
// falling through to the underlying orm.DB for any other query shape.
type signingSnapshotDB struct {
	orm.DB
	certs           []*schema.Cert
	certByOwnerName map[string]*schema.Cert
	adminApps       []*schema.Application
}

func (s *signingSnapshotDB) Query(kind string) orm.Query {
	if kind != certKindName && kind != appKindName {
		return s.DB.Query(kind)
	}
	return &signingSnapshotQuery{
		snap: s,
		kind: kind,
	}
}

type signingFilter struct {
	field string
	value any
}

type signingSnapshotQuery struct {
	snap        *signingSnapshotDB
	kind        string
	filters     []signingFilter
	order       string
	limit       *int
	offset      *int
	ancestor    orm.Key
	keysOnly    bool
	unsupported bool
}

func (q *signingSnapshotQuery) clone() *signingSnapshotQuery {
	cp := *q
	cp.filters = append([]signingFilter(nil), q.filters...)
	return &cp
}

func (q *signingSnapshotQuery) fallback() orm.Query {
	iq := q.snap.DB.Query(q.kind)
	for _, f := range q.filters {
		iq = iq.Filter(f.field, f.value)
	}
	if q.order != "" {
		iq = iq.Order(q.order)
	}
	if q.limit != nil {
		iq = iq.Limit(*q.limit)
	}
	if q.offset != nil {
		iq = iq.Offset(*q.offset)
	}
	if q.ancestor != nil {
		iq = iq.Ancestor(q.ancestor)
	}
	if q.keysOnly {
		iq = iq.KeysOnly()
	}
	return iq
}

func (q *signingSnapshotQuery) Filter(filterStr string, value any) orm.Query {
	cp := q.clone()
	cp.filters = append(cp.filters, signingFilter{field: strings.TrimSpace(filterStr), value: value})
	return cp
}

func (q *signingSnapshotQuery) Order(fieldPath string) orm.Query {
	cp := q.clone()
	cp.order = strings.TrimSpace(fieldPath)
	return cp
}

func (q *signingSnapshotQuery) Limit(limit int) orm.Query {
	cp := q.clone()
	cp.limit = &limit
	cp.unsupported = true
	return cp
}

func (q *signingSnapshotQuery) Offset(offset int) orm.Query {
	cp := q.clone()
	cp.offset = &offset
	cp.unsupported = true
	return cp
}

func (q *signingSnapshotQuery) Ancestor(ancestor orm.Key) orm.Query {
	cp := q.clone()
	cp.ancestor = ancestor
	cp.unsupported = true
	return cp
}

func (q *signingSnapshotQuery) KeysOnly() orm.Query {
	cp := q.clone()
	cp.keysOnly = true
	cp.unsupported = true
	return cp
}

func (q *signingSnapshotQuery) GetAll(ctx context.Context, dst any) ([]orm.Key, error) {
	if q.unsupported {
		return q.fallback().GetAll(ctx, dst)
	}
	if q.kind == certKindName && len(q.filters) == 0 && (q.order == "" || strings.EqualFold(q.order, "Name")) {
		if out, ok := dst.(*[]*schema.Cert); ok {
			res := make([]*schema.Cert, len(q.snap.certs))
			keys := make([]orm.Key, len(q.snap.certs))
			for i, c := range q.snap.certs {
				cp := *c
				res[i] = &cp
				keys[i] = c.Key()
			}
			*out = res
			return keys, nil
		}
	}
	if q.kind == appKindName && len(q.filters) == 1 && strings.EqualFold(q.filters[0].field, "Owner=") && q.filters[0].value == policy.AdminOrg && q.order == "" {
		if out, ok := dst.(*[]*schema.Application); ok {
			res := make([]*schema.Application, len(q.snap.adminApps))
			keys := make([]orm.Key, len(q.snap.adminApps))
			for i, a := range q.snap.adminApps {
				cp := *a
				res[i] = &cp
				keys[i] = a.Key()
			}
			*out = res
			return keys, nil
		}
	}
	return q.fallback().GetAll(ctx, dst)
}

func (q *signingSnapshotQuery) First(dst any) (orm.Key, bool, error) {
	if q.unsupported || q.kind != certKindName || len(q.filters) != 2 {
		return q.fallback().First(dst)
	}
	var owner, name string
	for _, f := range q.filters {
		s, ok := f.value.(string)
		if !ok {
			return q.fallback().First(dst)
		}
		switch {
		case strings.EqualFold(f.field, "Owner="):
			owner = s
		case strings.EqualFold(f.field, "Name="):
			name = s
		default:
			return q.fallback().First(dst)
		}
	}
	if out, ok := dst.(*schema.Cert); ok {
		c := q.snap.certByOwnerName[owner+"/"+name]
		if c == nil {
			return nil, false, nil
		}
		*out = *c
		return c.Key(), true, nil
	}
	return q.fallback().First(dst)
}

func (q *signingSnapshotQuery) Count(ctx context.Context) (int, error) {
	return q.fallback().Count(ctx)
}

func (q *signingSnapshotQuery) ById(id string, dst any) (orm.Key, bool, error) {
	return q.fallback().ById(id, dst)
}

func (q *signingSnapshotQuery) IdExists(id string) (orm.Key, bool, error) {
	return q.fallback().IdExists(id)
}

func (q *signingSnapshotQuery) KeyExists(key orm.Key) (bool, error) {
	return q.fallback().KeyExists(key)
}

// dbBox wraps an orm.DB interface so atomic.Pointer can swap implementations
// cleanly without boxing races.
type dbBox struct {
	db orm.DB
}

// swappableDB delegates every orm.DB operation to the currently active live
// identity store. Mounted once into iamserver.NewApp so IAM preserves its full
// 94-op route/OpenAPI/MCP table while automatically promoting from degraded 503
// to live 200 the moment background/on-demand recovery succeeds.
type swappableDB struct {
	live atomic.Pointer[dbBox]
}

func (s *swappableDB) load() orm.DB {
	if b := s.live.Load(); b != nil {
		return b.db
	}
	return nil
}

func (s *swappableDB) store(db orm.DB) {
	if db == nil {
		s.live.Store(nil)
		return
	}
	s.live.Store(&dbBox{db: db})
}

func (s *swappableDB) Get(ctx context.Context, key orm.Key, dst any) error {
	db := s.load()
	if db == nil {
		return errIAMStoreUnavailable
	}
	return db.Get(ctx, key, dst)
}

func (s *swappableDB) Put(ctx context.Context, key orm.Key, src any) (orm.Key, error) {
	db := s.load()
	if db == nil {
		return nil, errIAMStoreUnavailable
	}
	return db.Put(ctx, key, src)
}

func (s *swappableDB) CreateIfAbsent(ctx context.Context, key orm.Key, src any) (bool, error) {
	db := s.load()
	if db == nil {
		return false, errIAMStoreUnavailable
	}
	return db.CreateIfAbsent(ctx, key, src)
}

func (s *swappableDB) Delete(ctx context.Context, key orm.Key) error {
	db := s.load()
	if db == nil {
		return errIAMStoreUnavailable
	}
	return db.Delete(ctx, key)
}

func (s *swappableDB) Query(kind string) orm.Query {
	db := s.load()
	if db == nil {
		return unavailableQuery{}
	}
	return db.Query(kind)
}

func (s *swappableDB) NewKey(kind string, stringID string, intID int64, parent orm.Key) orm.Key {
	db := s.load()
	if db == nil {
		return nil
	}
	return db.NewKey(kind, stringID, intID, parent)
}

func (s *swappableDB) NewIncompleteKey(kind string, parent orm.Key) orm.Key {
	db := s.load()
	if db == nil {
		return nil
	}
	return db.NewIncompleteKey(kind, parent)
}

func (s *swappableDB) AllocateIDs(kind string, parent orm.Key, n int) ([]orm.Key, error) {
	db := s.load()
	if db == nil {
		return nil, errIAMStoreUnavailable
	}
	return db.AllocateIDs(kind, parent, n)
}

func (s *swappableDB) RunInTransaction(ctx context.Context, fn func(tx orm.DB) error) error {
	db := s.load()
	if db == nil {
		return errIAMStoreUnavailable
	}
	return db.RunInTransaction(ctx, fn)
}

func (s *swappableDB) RunInTransactionWith(ctx context.Context, opts *orm.TxOptions, fn func(tx orm.DB) error) error {
	db := s.load()
	if db == nil {
		return errIAMStoreUnavailable
	}
	return db.RunInTransactionWith(ctx, opts, fn)
}

func (s *swappableDB) GetForUpdate(ctx context.Context, key orm.Key, dst any) error {
	db := s.load()
	if db == nil {
		return errIAMStoreUnavailable
	}
	return db.GetForUpdate(ctx, key, dst)
}

func (s *swappableDB) Close() error {
	db := s.load()
	if db == nil {
		return nil
	}
	return db.Close()
}

type unavailableQuery struct{}

func (u unavailableQuery) Filter(string, any) orm.Query                 { return u }
func (u unavailableQuery) Order(string) orm.Query                       { return u }
func (u unavailableQuery) Limit(int) orm.Query                          { return u }
func (u unavailableQuery) Offset(int) orm.Query                         { return u }
func (u unavailableQuery) Ancestor(orm.Key) orm.Query                   { return u }
func (u unavailableQuery) KeysOnly() orm.Query                          { return u }
func (u unavailableQuery) GetAll(context.Context, any) ([]orm.Key, error) { return nil, errIAMStoreUnavailable }
func (u unavailableQuery) First(any) (orm.Key, bool, error)             { return nil, false, errIAMStoreUnavailable }
func (u unavailableQuery) Count(context.Context) (int, error)           { return 0, errIAMStoreUnavailable }
func (u unavailableQuery) ById(string, any) (orm.Key, bool, error)      { return nil, false, errIAMStoreUnavailable }
func (u unavailableQuery) IdExists(string) (orm.Key, bool, error)       { return nil, false, errIAMStoreUnavailable }
func (u unavailableQuery) KeyExists(orm.Key) (bool, error)              { return false, errIAMStoreUnavailable }
