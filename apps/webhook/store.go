package webhook

// store.go — shared locus.Tenants database holding every org's webhook endpoint
// registry and delivery log: one schema on hanzo-sql with leading org_id and
// forced PostgreSQL RLS, or one encrypted SQLite file off-cluster. Every
// statement is scoped to the validated org parked on its context via scoped().
//
// THE SIGNING SECRET AND THE URL ARE KMS VALUES (internal/escrow), not columns. The secret is
// the HMAC key a subscriber verifies deliveries with. The URL is where the deliveries go,
// and for a hosted receiver (Slack, Discord, Zapier, a CI trigger) the address IS the
// credential: whoever reads it can post as the org's endpoint. Each is kept in Hanzo KMS at
//
//	orgs/<org>/webhooks/<endpoint id>/{secret,url}@default
//
// and endpoint.secret and endpoint.url hold only "kms:" and that path. A read asks KMS, a
// delete asks KMS to forget, and the signer and the deliverer are the only readers. Left
// plain: ids, the event patterns, the status, the description, the timestamps and the
// delivery log.

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"hanzo.ai/cloud/internal/escrow"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/cloud/sdk/tenure"
	"hanzo.ai/orm/tenant"
)

// orgKey parks the org a statement acts for. Unexported: only scoped sets it.
type orgKey struct{}

// scoped binds ctx to org for every statement made with it.
func scoped(ctx context.Context, org string) context.Context {
	return context.WithValue(ctx, orgKey{}, org)
}

// tenantOf is the resolver orm/tenant asks.
func tenantOf(ctx context.Context) (string, bool) {
	org, ok := ctx.Value(orgKey{}).(string)
	return org, ok && org != ""
}

// errNotFound is the store's one "no such row" sentinel; the API layer maps it to 404.
var errNotFound = errors.New("webhooks: endpoint not found")

const (
	// maxDeliveryRowsPerEndpoint caps the delivery log per endpoint: recordDelivery
	// prunes everything older than the newest N rows on every insert, so the log is
	// self-bounding without a background sweep.
	maxDeliveryRowsPerEndpoint = 500

	// maxDeliveryError bounds the stored (truncated) attempt error text.
	maxDeliveryError = 512
)

var tables = []tenant.Table{
	{
		Name: "endpoint",
		Fields: []tenant.Field{
			{Name: "id", Type: tenant.Text},
			{Name: "url", Type: tenant.Text},
			{Name: "events", Type: tenant.Text, Default: "[]"},
			{Name: "secret", Type: tenant.Text},
			{Name: "status", Type: tenant.Text, Default: "active"},
			{Name: "description", Type: tenant.Text, Default: ""},
			{Name: "created_at", Type: tenant.Text},
			{Name: "updated_at", Type: tenant.Text},
		},
		Key:   []string{"id"},
		Index: [][]string{{"status"}, {"created_at"}},
	},
	{
		Name: "delivery",
		Fields: []tenant.Field{
			{Name: "id", Type: tenant.Int},
			{Name: "endpoint_id", Type: tenant.Text},
			{Name: "delivery_id", Type: tenant.Text},
			{Name: "subject", Type: tenant.Text},
			{Name: "attempt", Type: tenant.Int},
			{Name: "status", Type: tenant.Text},
			{Name: "http_status", Type: tenant.Int, Default: 0},
			{Name: "error", Type: tenant.Text, Default: ""},
			{Name: "duration_ms", Type: tenant.Int, Default: 0},
			{Name: "created", Type: tenant.Text},
		},
		Key:   []string{"id"},
		Index: [][]string{{"endpoint_id", "id"}, {"created"}},
	},
}

type endpointRow struct {
	Org         string `db:"org_id"`
	ID          string `db:"id"`
	URL         string `db:"url"`
	Events      string `db:"events"`
	Secret      string `db:"secret"`
	Status      string `db:"status"`
	Description string `db:"description"`
	CreatedAt   string `db:"created_at"`
	UpdatedAt   string `db:"updated_at"`
}

func (r endpointRow) toEndpoint() Endpoint {
	return Endpoint{
		ID:          r.ID,
		Org:         r.Org,
		Events:      decodeEvents(r.Events),
		Status:      r.Status,
		Description: r.Description,
		CreatedAt:   r.CreatedAt,
		UpdatedAt:   r.UpdatedAt,
		urlRef:      r.URL,
		secretRef:   r.Secret,
	}
}

type deliveryDBRow struct {
	ID         int64  `db:"id"`
	EndpointID string `db:"endpoint_id"`
	DeliveryID string `db:"delivery_id"`
	Subject    string `db:"subject"`
	Attempt    int64  `db:"attempt"`
	Status     string `db:"status"`
	HTTPStatus int64  `db:"http_status"`
	Error      string `db:"error"`
	DurationMs int64  `db:"duration_ms"`
	Created    string `db:"created"`
}

func (r deliveryDBRow) toDeliveryRow() DeliveryRow {
	return DeliveryRow{
		EndpointID: r.EndpointID,
		DeliveryID: r.DeliveryID,
		Subject:    r.Subject,
		Attempt:    int(r.Attempt),
		Status:     r.Status,
		HTTPStatus: int(r.HTTPStatus),
		Error:      r.Error,
		DurationMs: r.DurationMs,
		Created:    r.Created,
	}
}

type maxIDRow struct {
	MaxID sql.NullInt64 `db:"max_id"`
}

type idRow struct {
	ID int64 `db:"id"`
}

type usageRow struct {
	EndpointID string `db:"endpoint_id"`
	Status     string `db:"status"`
	Count      int64  `db:"cnt"`
}

// usageCounts is a per-endpoint delivery tally over a time window: Deliveries is the
// number of COMPLETED deliveries (each attempt-group contributes exactly one terminal
// row — status 'ok' or 'failed'), Failures the subset that ultimately failed.
type usageCounts struct {
	Deliveries int
	Failures   int
}

// store wraps the shared locus.Tenants *tenant.DB for all organizations.
type store struct {
	db      *tenant.DB
	closeFn func() error
	cipher  *tenure.Cipher // opens a value held before KMS; nil on a process with no data-plane master
	esc     *escrow.Escrow // keeps the URL and the signing secret
	byOrg   sync.Map       // org -> *tenure.Fields, made once each
}

// subsystem names the store: the database and the sealed columns' keys are made from
// it, so a column's key and its schema cannot name two things.
const subsystem = "webhooks"

// legacySecretSubsystem and legacySecretPrefix are what a secret from before the field
// format is concealed under. Only the migration reads them.
const (
	legacySecretSubsystem = "webhooks.secret"
	legacySecretPrefix    = "sealed."
)

// errNoMaster is the open of a value held before KMS, on a process with no data-plane
// master: only that open needs one.
var errNoMaster = errors.New("webhooks: no data-plane master on this process, so a value the file held before KMS cannot be opened")

// cipherOf is the cipher a master keys, or none when the process holds no usable one.
func cipherOf(master []byte) *tenure.Cipher {
	c, err := tenure.NewCipher(master)
	if err != nil {
		return nil
	}
	return c
}

// openStore opens the shared locus.Tenants webhook store and moves any legacy
// pre-KMS endpoint values into KMS. With no KMS an endpoint is neither kept nor
// read, so nothing is written anywhere else because KMS was missing.
func openStore(ctx context.Context, dataDir string, c *tenure.Cipher, k escrow.KMS) (*store, error) {
	db, closeFn, err := locus.Tenants(ctx, locus.Tenancy{
		Name:    subsystem,
		DataDir: dataDir,
		Tables:  tables,
		Tenant:  tenantOf,
	})
	if err != nil {
		return nil, fmt.Errorf("webhooks: open store: %w", err)
	}
	s := &store{db: db, closeFn: closeFn, cipher: c, esc: escrow.New(k, subsystem)}
	if !locus.BootMigrateDisabled() {
		if err := s.moveToKMS(ctx); err != nil {
			_ = closeFn()
			return nil, err
		}
	}
	return s, nil
}

// fields is the sealer for one org's legacy rows: its namespace is the one the
// org's legacy database opened under.
func (s *store) fields(orgID string) (*tenure.Fields, error) {
	if s.cipher == nil {
		return nil, errNoMaster
	}
	if f, ok := s.byOrg.Load(orgID); ok {
		return f.(*tenure.Fields), nil
	}
	ns, err := principal.OrgNamespace(orgID, "")
	if err != nil {
		return nil, err
	}
	f, err := s.cipher.Fields(ns, subsystem)
	if err != nil {
		return nil, fmt.Errorf("webhooks: %w", err)
	}
	s.byOrg.Store(orgID, f)
	return f, nil
}

// row names an endpoint's row for sealing.
func (s *store) row(orgID, id string) (*tenure.Row, error) {
	f, err := s.fields(orgID)
	if err != nil {
		return nil, err
	}
	return f.Row("endpoint", orgID, id), nil
}

func (s *store) Close() error {
	if s == nil || s.closeFn == nil {
		return nil
	}
	return s.closeFn()
}

// moveToKMS moves, once, any endpoints held from before KMS: a URL that is plain or a
// sealed field, and a secret that is plain, concealed or a sealed field. Each is written to
// KMS and the column replaced by its path; a column that holds a path is not touched, so a
// second open reads and writes nothing.
func (s *store) moveToKMS(ctx context.Context) error {
	p, err := s.db.Platform(ctx, "webhooks: move pre-KMS endpoint values to KMS")
	if err != nil {
		return fmt.Errorf("webhooks migrate: %w", err)
	}
	rows, err := p.Select[endpointRow]("endpoint").All(ctx)
	if err != nil {
		return fmt.Errorf("webhooks migrate: %w", err)
	}
	for _, h := range rows {
		if (h.URL == "" || escrow.Held(h.URL)) && (h.Secret == "" || escrow.Held(h.Secret)) {
			continue
		}
		url, secret := h.URL, h.Secret
		if h.URL != "" && !escrow.Held(h.URL) {
			if url, err = s.moved(ctx, h.Org, h.ID, "url", h.URL); err != nil {
				return err
			}
		}
		if h.Secret != "" && !escrow.Held(h.Secret) {
			if secret, err = s.moved(ctx, h.Org, h.ID, "secret", h.Secret); err != nil {
				return err
			}
		}
		// Compare-and-set on what was read: another replica that moved the row first
		// leaves nothing here to change.
		if _, err := p.Update(ctx, "endpoint", tenant.Row{"url": url, "secret": secret}, tenant.And(
			tenant.Eq("org_id", h.Org),
			tenant.Eq("id", h.ID),
			tenant.Eq("url", h.URL),
			tenant.Eq("secret", h.Secret),
		)); err != nil {
			return fmt.Errorf("webhooks migrate: %w", err)
		}
	}
	return nil
}

// moved writes one value held before KMS to KMS, and answers what the column holds
// instead. An empty value is kept nowhere.
func (s *store) moved(ctx context.Context, orgID, id, field, stored string) (string, error) {
	value, err := s.old(orgID, id, field, stored)
	if err != nil {
		return "", fmt.Errorf("webhooks migrate: endpoint %s: %w", id, err)
	}
	ref, err := s.esc.Put(ctx, orgID, id, field, value)
	if err != nil {
		return "", fmt.Errorf("webhooks migrate: endpoint %s: %w", id, err)
	}
	return ref, nil
}

// old is the plaintext of a value held before KMS: the plain value, a secret
// concealed under the org's key, or a sealed field.
func (s *store) old(orgID, id, field, stored string) (string, error) {
	if strings.HasPrefix(stored, "seal:") {
		r, err := s.row(orgID, id)
		if err != nil {
			return "", err
		}
		v := r.Open(field, stored)
		return v, r.Err()
	}
	return s.unconceal(orgID, stored)
}

// unconceal is the plaintext of a secret held before the field format: the
// plain value, or one concealed under the org's key.
func (s *store) unconceal(orgID, stored string) (string, error) {
	enc, ok := strings.CutPrefix(stored, legacySecretPrefix)
	if !ok {
		return stored, nil
	}
	if s.cipher == nil {
		return "", errNoMaster
	}
	ns, err := principal.OrgNamespace(orgID, "")
	if err != nil {
		return "", err
	}
	b, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return "", fmt.Errorf("the concealed secret is not a concealed secret: %w", err)
	}
	pt, err := s.cipher.Open(ns, legacySecretSubsystem, b)
	if err != nil {
		return "", fmt.Errorf("open the concealed secret: %w", err)
	}
	return string(pt), nil
}

// create inserts a new endpoint row. The caller has already minted id + secret and
// stamped created/updated. The URL and the secret are kept in KMS first, and the row names
// them; a row that cannot be written forgets them again.
func (s *store) create(ctx context.Context, e Endpoint) error {
	if err := dialect.Text(e.ID, e.Org, e.URL, encodeEvents(e.Events), e.Status, e.Description, e.CreatedAt, e.UpdatedAt); err != nil {
		return fmt.Errorf("webhooks create: %w", err)
	}
	url, err := s.esc.Put(ctx, e.Org, e.ID, "url", e.URL)
	if err != nil {
		return fmt.Errorf("webhooks create: %w", err)
	}
	secret, err := s.esc.Put(ctx, e.Org, e.ID, "secret", e.Secret)
	if err != nil {
		_ = s.esc.Drop(ctx, e.Org, url)
		return fmt.Errorf("webhooks create: %w", err)
	}
	if err = s.db.Insert(ctx, "endpoint", endpointRow{
		Org:         e.Org,
		ID:          e.ID,
		URL:         url,
		Events:      encodeEvents(e.Events),
		Secret:      secret,
		Status:      e.Status,
		Description: e.Description,
		CreatedAt:   e.CreatedAt,
		UpdatedAt:   e.UpdatedAt,
	}); err != nil {
		_ = s.esc.Drop(ctx, e.Org, url)
		_ = s.esc.Drop(ctx, e.Org, secret)
		return fmt.Errorf("webhooks create: %w", err)
	}
	return nil
}

// reveal fills in what e's row names in KMS: its URL, its signing secret, or both. A
// read of the registry never asks KMS; only a delivery, a test and a listing that shows
// the address do.
func (s *store) reveal(ctx context.Context, e *Endpoint, url, secret bool) error {
	var err error
	if url {
		if e.URL, err = s.esc.Get(ctx, e.Org, e.urlRef); err != nil {
			return fmt.Errorf("webhooks: endpoint %s: %w", e.ID, err)
		}
	}
	if secret {
		if e.Secret, err = s.esc.Get(ctx, e.Org, e.secretRef); err != nil {
			return fmt.Errorf("webhooks: endpoint %s: %w", e.ID, err)
		}
	}
	return nil
}

// list returns every endpoint in the scoped org (newest first).
// Each carries its URL; the signing secret is not read.
func (s *store) list(ctx context.Context) ([]Endpoint, error) {
	rows, err := s.db.Select[endpointRow]("endpoint").OrderBy("created_at DESC", "id DESC").All(ctx)
	if err != nil {
		return nil, fmt.Errorf("webhooks query: %w", err)
	}
	eps := make([]Endpoint, 0, len(rows))
	for _, r := range rows {
		e := r.toEndpoint()
		if err := s.reveal(ctx, &e, true, false); err != nil {
			return nil, err
		}
		eps = append(eps, e)
	}
	return eps, nil
}

// listActive returns only the scoped org's ACTIVE endpoints — the set the dispatcher
// matches an event against. A disabled endpoint is never returned here, so it is never
// delivered. They name their URL and secret and carry neither: the dispatcher reveals
// the ones an event matches.
func (s *store) listActive(ctx context.Context) ([]Endpoint, error) {
	rows, err := s.db.Select[endpointRow]("endpoint").Where(tenant.Eq("status", "active")).OrderBy("id ASC").All(ctx)
	if err != nil {
		return nil, fmt.Errorf("webhooks query: %w", err)
	}
	out := make([]Endpoint, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.toEndpoint())
	}
	return out, nil
}

// get returns one endpoint by id, or errNotFound. It names its URL and secret and carries
// neither; reveal fills them in.
func (s *store) get(ctx context.Context, id string) (Endpoint, error) {
	r, ok, err := s.db.Select[endpointRow]("endpoint").Where(tenant.Eq("id", id)).First(ctx)
	if err != nil {
		return Endpoint{}, fmt.Errorf("webhooks get: %w", err)
	}
	if !ok {
		return Endpoint{}, errNotFound
	}
	return r.toEndpoint(), nil
}

// update mutates the caller-editable fields (url, events, status, description) of an
// existing endpoint of orgID, stamping updated_at. The secret and created_at are immutable. It
// returns the stored row with its URL, or errNotFound.
func (s *store) update(ctx context.Context, orgID, id, url string, events []string, status, description, updatedAt string) (Endpoint, error) {
	if err := dialect.Text(id, url, encodeEvents(events), status, description, updatedAt); err != nil {
		return Endpoint{}, fmt.Errorf("webhooks update: %w", err)
	}
	if _, err := s.get(ctx, id); err != nil {
		return Endpoint{}, err
	}
	ref, err := s.esc.Put(ctx, orgID, id, "url", url)
	if err != nil {
		return Endpoint{}, fmt.Errorf("webhooks update: %w", err)
	}
	n, err := s.db.Update(ctx, "endpoint", tenant.Row{
		"url":         ref,
		"events":      encodeEvents(events),
		"status":      status,
		"description": description,
		"updated_at":  updatedAt,
	}, tenant.Eq("id", id))
	if err != nil {
		return Endpoint{}, fmt.Errorf("webhooks update: %w", err)
	}
	if n == 0 {
		return Endpoint{}, errNotFound
	}
	e, err := s.get(ctx, id)
	if err != nil {
		return Endpoint{}, err
	}
	e.URL = url
	return e, nil
}

// del removes an endpoint and asks KMS to forget its URL and its secret, reporting whether
// a row was deleted.
func (s *store) del(ctx context.Context, id string) (bool, error) {
	e, err := s.get(ctx, id)
	if errors.Is(err, errNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	n, err := s.db.Delete(ctx, "endpoint", tenant.Eq("id", id))
	if err != nil {
		return false, fmt.Errorf("webhooks delete: %w", err)
	}
	if n == 0 {
		return false, nil
	}
	for _, ref := range []string{e.urlRef, e.secretRef} {
		if err := s.esc.Drop(ctx, e.Org, ref); err != nil {
			return true, fmt.Errorf("webhooks delete: the endpoint is gone but KMS still holds a value: %w", err)
		}
	}
	return true, nil
}

// setSecret rotates an endpoint's signing secret, stamping updated_at and leaving every
// other field (url/events/status/description/created_at) untouched. The new secret
// replaces the old one in KMS at the same path. It returns the stored row with the new
// secret, so the caller can reveal it once, or errNotFound.
func (s *store) setSecret(ctx context.Context, orgID, id, secret, updatedAt string) (Endpoint, error) {
	if err := dialect.Text(id, updatedAt); err != nil {
		return Endpoint{}, fmt.Errorf("webhooks set secret: %w", err)
	}
	if _, err := s.get(ctx, id); err != nil {
		return Endpoint{}, err
	}
	ref, err := s.esc.Put(ctx, orgID, id, "secret", secret)
	if err != nil {
		return Endpoint{}, fmt.Errorf("webhooks set secret: %w", err)
	}
	n, err := s.db.Update(ctx, "endpoint", tenant.Row{
		"secret":     ref,
		"updated_at": updatedAt,
	}, tenant.Eq("id", id))
	if err != nil {
		return Endpoint{}, fmt.Errorf("webhooks set secret: %w", err)
	}
	if n == 0 {
		return Endpoint{}, errNotFound
	}
	e, err := s.get(ctx, id)
	if err != nil {
		return Endpoint{}, err
	}
	e.Secret = secret
	return e, nil
}

// recordDelivery appends ONE delivery-attempt row, then prunes the endpoint's log back to
// the newest maxDeliveryRowsPerEndpoint rows (opportunistic retention on insert — no
// background sweep). It is called best-effort from the delivery goroutine; the caller
// swallows any error so a log write can never affect delivery.
func (s *store) recordDelivery(ctx context.Context, r DeliveryRow) error {
	if err := dialect.Text(r.EndpointID, r.DeliveryID, r.Subject, r.Status, r.Error, r.Created); err != nil {
		return fmt.Errorf("webhooks record delivery: %w", err)
	}
	return s.db.Tx(ctx, func(tx *tenant.DB) error {
		m, _, err := tx.Select[maxIDRow]("delivery", "MAX(id) AS max_id").First(ctx)
		if err != nil {
			return fmt.Errorf("webhooks record delivery: %w", err)
		}
		if err := tx.Insert(ctx, "delivery", deliveryDBRow{
			ID:         m.MaxID.Int64 + 1,
			EndpointID: r.EndpointID,
			DeliveryID: r.DeliveryID,
			Subject:    r.Subject,
			Attempt:    int64(r.Attempt),
			Status:     r.Status,
			HTTPStatus: int64(r.HTTPStatus),
			Error:      r.Error,
			DurationMs: r.DurationMs,
			Created:    r.Created,
		}); err != nil {
			return fmt.Errorf("webhooks record delivery: %w", err)
		}
		cutoff, ok, err := tx.Select[idRow]("delivery", "id").
			Where(tenant.Eq("endpoint_id", r.EndpointID)).
			OrderBy("id DESC").
			Limit(1).
			Offset(maxDeliveryRowsPerEndpoint - 1).
			First(ctx)
		if err != nil {
			return fmt.Errorf("webhooks prune delivery: %w", err)
		}
		if ok {
			if _, err := tx.Delete(ctx, "delivery", tenant.And(
				tenant.Eq("endpoint_id", r.EndpointID),
				tenant.Lt("id", cutoff.ID),
			)); err != nil {
				return fmt.Errorf("webhooks prune delivery: %w", err)
			}
		}
		return nil
	})
}

// deliveries returns an endpoint's delivery-attempt log, newest first, capped at limit and
// optionally filtered to one status (e.g. "failed"). An empty status means all rows.
func (s *store) deliveries(ctx context.Context, endpointID string, limit int, status string) ([]DeliveryRow, error) {
	q := s.db.Select[deliveryDBRow]("delivery").Where(tenant.Eq("endpoint_id", endpointID))
	if status != "" {
		q = q.Where(tenant.Eq("status", status))
	}
	rows, err := q.OrderBy("id DESC").Limit(limit).All(ctx)
	if err != nil {
		return nil, fmt.Errorf("webhooks deliveries: %w", err)
	}
	out := make([]DeliveryRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.toDeliveryRow())
	}
	return out, nil
}

// usage tallies every endpoint's completed/failed deliveries since the given RFC3339
// instant in ONE grouped aggregate (created is stored as sortable RFC3339-UTC, so a
// lexical >= is a time comparison). Endpoints with no rows in the window are simply
// absent from the map — the caller defaults them to a zero tally.
func (s *store) usage(ctx context.Context, since string) (map[string]usageCounts, error) {
	rows, err := s.db.Select[usageRow]("delivery", "endpoint_id", "status", "COUNT(*) AS cnt").
		Where(tenant.And(tenant.Ge("created", since), tenant.In("status", "ok", "failed"))).
		GroupBy("endpoint_id", "status").
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("webhooks usage: %w", err)
	}
	out := map[string]usageCounts{}
	for _, r := range rows {
		u := out[r.EndpointID]
		u.Deliveries += int(r.Count)
		if r.Status == "failed" {
			u.Failures += int(r.Count)
		}
		out[r.EndpointID] = u
	}
	return out, nil
}

// encodeEvents serializes the subject-pattern list to the stored JSON text. A nil or
// empty list stores "[]" (which decodes back to an empty slice → "all events").
func encodeEvents(events []string) string {
	if len(events) == 0 {
		return "[]"
	}
	b, err := json.Marshal(events)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// decodeEvents parses the stored JSON text back to the pattern list. A malformed or
// empty value decodes to an empty slice (matches everything), never an error.
func decodeEvents(s string) []string {
	if s == "" {
		return []string{}
	}
	var out []string
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return []string{}
	}
	return out
}
