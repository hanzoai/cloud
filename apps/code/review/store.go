package review

// store.go — where reviews live, and the shape they live in.
//
// A review is a record of the org's own Base, in one collection this file
// declares and grows into that Base the first time the org writes one. The
// public index (which public site id is which org) is the one collection
// outside an org: in the platform org's Base, as forms keep theirs. The host
// implements Store; the service never opens a database.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"
)

// Record is one record's fields, as JSON gives them.
type Record = map[string]any

// Query asks for a page of one collection.
type Query struct {
	// Where is a Base where clause: {"and": [...]} or a leaf
	// {"field": "...", "op": "is", "value": ...}. Every value is bound, never
	// spliced into filter text.
	Where any
	// Sort is Base's sort expression, "-published,id".
	Sort string
	// Page is 1-based; PerPage at most 1000.
	Page, PerPage int
	// Count asks for Total; without it Total is -1.
	Count bool
}

// Page is one page of a collection.
type Page struct {
	Items []Record
	// Total counts the whole filtered collection, or is -1 when not asked.
	Total int
}

// Store is one Base per org.
type Store interface {
	// Install grows org's Base by the collections given (Base's import shape).
	Install(ctx context.Context, org string, collections json.RawMessage) error
	// Get reads one record; ErrNotFound when there is none.
	Get(ctx context.Context, org, collection, id string) (Record, error)
	// List reads a page of one collection.
	List(ctx context.Context, org, collection string, q Query) (*Page, error)
	// Put creates each record or, when one with its id exists, sets the fields it names.
	Put(ctx context.Context, org, collection string, records ...Record) error
	// Delete removes the records by id; one already gone is not an error.
	Delete(ctx context.Context, org, collection string, ids ...string) error
}

// ErrNotFound is a record the store does not hold.
var ErrNotFound = errors.New("review: no such record")

// Reviews is the org's collection of reviews; Index the platform's public index.
const (
	Reviews = "reviews"
	Index   = "review_index"
)

// admins is the rule the collections read and write under in Base's own records
// API: an org's admins. The service itself writes as the org.
const admins = `@request.auth.admin = true`

// of is one collection in Base's import shape, stamped created and updated.
func of(name string, fields []Record, indexes ...string) Record {
	return Record{
		"name": name, "type": "base",
		"listRule": admins, "viewRule": admins, "createRule": admins, "updateRule": admins, "deleteRule": admins,
		"fields": append(fields,
			Record{"name": "created", "type": "autodate", "onCreate": true},
			Record{"name": "updated", "type": "autodate", "onCreate": true, "onUpdate": true},
		),
		"indexes": indexes,
	}
}

func text(name string, max int) Record { return Record{"name": name, "type": "text", "max": max} }

func schema(c ...Record) json.RawMessage {
	b, err := json.Marshal(c)
	if err != nil {
		panic(err)
	}
	return b
}

// collections is the org's schema.
var collections = schema(of(Reviews, []Record{
	text("site", 120), text("product", 20), text("handle", 255), text("order", 20),
	{"name": "rating", "type": "number"},
	text("title", maxTitle), text("body", maxBody), text("name", maxName),
	{"name": "photos", "type": "json", "maxSize": 4096},
	text("status", 16), text("reason", maxReason), text("reply", maxBody),
	{"name": "published", "type": "date"},
}, "CREATE INDEX `idx_reviews_site_product_status` ON `reviews` (`site`, `product`, `status`)"))

// indexCollection is the public index's schema.
var indexCollection = schema(of(Index, []Record{text("public", 120), text("org", 100), text("name", 40)}))

// installs remembers which Bases this process has grown, so a write asks once.
type installs struct{ done sync.Map }

func (i *installs) once(ctx context.Context, s Store, org, key string, c json.RawMessage) error {
	if _, ok := i.done.Load(key); ok {
		return nil
	}
	if err := s.Install(ctx, org, c); err != nil {
		return err
	}
	i.done.Store(key, true)
	return nil
}

// derived is a record id derived from what the record is: 15 hex characters of
// the SHA-256 of its kind and key, inside Base's id shape. A review's id is its
// site, order and product, so one order line holds one review.
func derived(kind, key string) string {
	sum := sha256.Sum256([]byte(kind + "\x00" + key))
	return hex.EncodeToString(sum[:])[:15]
}

// fresh is a new random name in Base's id shape.
func fresh() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	var b [15]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b[:])
}

// recordID reports whether s has a record id's shape.
func recordID(s string) bool {
	if len(s) != 15 {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

// field reads one field of a record as text.
func field(r Record, name string) string {
	v, _ := r[name].(string)
	return v
}

// number reads one field of a record as a number.
func number(r Record, name string) float64 {
	v, _ := r[name].(float64)
	return v
}

// keys reads a json field of a record as a list of strings.
func keys(r Record, name string) []string {
	var out []string
	switch x := r[name].(type) {
	case nil:
	case string:
		_ = json.Unmarshal([]byte(x), &out)
	default:
		b, _ := json.Marshal(x)
		_ = json.Unmarshal(b, &out)
	}
	return out
}

// baseTime is a time as Base stores a date.
func baseTime(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05.000Z") }

// stamp is a date a record holds as the wire carries it, RFC 3339; empty for none.
func stamp(r Record, name string) string {
	s := strings.TrimSpace(field(r, name))
	for _, layout := range []string{"2006-01-02 15:04:05.000Z", "2006-01-02 15:04:05Z", time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().Format(time.RFC3339)
		}
	}
	return ""
}

// leaf is one condition of a where clause.
func leaf(name, op string, value any) Record { return Record{"field": name, "op": op, "value": value} }

// and joins conditions.
func and(c ...Record) Record { return Record{"and": c} }
