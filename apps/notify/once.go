package notify

// once.go — a send that may arrive twice goes out once.
//
// A caller that loses the answer to "send this" (a timeout, a 502, a dropped
// connection) cannot know whether the message left. Retrying blind sends it twice;
// not retrying may send nothing. The Idempotency-Key header lets it retry safely,
// by the rule tel already keeps for calls and messages (apps/tel/once.go, the
// tel_keys table in apps/tel/store.go):
//
//   - The first request under a key claims it BEFORE any provider is asked.
//   - A repeat with the same request is answered with the first one's outcome and
//     sends nothing.
//   - The same key with another request is 409.
//   - A key is one org's: the claim is keyed by the org the validated principal
//     acts in, so another org sending the same key meets its own claim.
//
// A claim is released when nothing was sent under it (every recipient failed), so
// the same key can be tried again. One under which anything was sent is kept: the
// message is real whatever happens next.
//
// The claim keeps the BLIND INDEX of what was asked and the SEALED outcome, both
// bound to the deployment's master: recipients and text are personal data.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/hanzoai/cloud/sdk/dialect"
	"github.com/hanzoai/cloud/sdk/locus"
	"github.com/hanzoai/cloud/sdk/tenure"
	"github.com/hanzoai/namespace"
	"github.com/zap-proto/zip"
)

// subsystem names the store in the system namespace; manifest.SQLStores lists it.
const subsystem = "notify"

// keyMax bounds an Idempotency-Key: a handle the caller makes up, not a document.
const keyMax = 128

// keys holds the claims Idempotency-Keys make, one row per (org, key).
type keys struct {
	db     *sql.DB
	fields *tenure.Fields
}

// openKeys opens the claims under dir. master is cloud.Deps.MasterKey; with none the
// store does not open, so no outcome is ever written in the clear.
func openKeys(dir string, master []byte) (*keys, error) {
	c, err := tenure.NewCipher(master)
	if err != nil {
		return nil, fmt.Errorf("notify: %w", err)
	}
	if dir == "" {
		return nil, errors.New("notify: empty DataDir")
	}
	fields, err := c.Fields(namespace.System(), subsystem)
	if err != nil {
		return nil, fmt.Errorf("notify: %w", err)
	}
	return locus.Use(context.Background(), nil, namespace.System(), subsystem, dir, func(db *sql.DB) (*keys, error) {
		k := &keys{db: db, fields: fields}
		if err := k.migrate(); err != nil {
			return nil, err
		}
		return k, nil
	})
}

func (k *keys) Close() error { return k.db.Close() }

// migrate creates the claims table. Idempotent (IF NOT EXISTS).
func (k *keys) migrate() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	return dialect.Of(k.db).Migrate(ctx, k.db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS notify_keys (
  org     TEXT NOT NULL,
  idem    TEXT NOT NULL,
  facts   TEXT NOT NULL,
  outcome TEXT NOT NULL DEFAULT '',
  claimed BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (org, idem)
);`)
		return err
	})
}

// claim is what a key already names.
type claim struct {
	// fresh is true when this request made the claim and may go on to send.
	fresh bool
	// same is false when the key was first used for another request.
	same bool
	// outcome is what the first request answered, nil while it is being sent.
	outcome []notifyOutcome
}

// claim takes the key for this send, or reports what it already names.
func (k *keys) claim(ctx context.Context, org, key, facts string) (claim, error) {
	if err := dialect.Text(org, key); err != nil {
		return claim{}, fmt.Errorf("claim: %w", err)
	}
	blind := k.fields.Blind("notify_keys", "facts", facts)
	res, err := k.db.ExecContext(ctx,
		`INSERT INTO notify_keys (org,idem,facts,claimed) VALUES ($1,$2,$3,$4)
		 ON CONFLICT(org,idem) DO NOTHING`, org, key, blind, time.Now().Unix())
	if err != nil {
		return claim{}, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return claim{}, err
	} else if n == 1 {
		return claim{fresh: true, same: true}, nil
	}
	var held, sealed string
	if err := k.db.QueryRowContext(ctx,
		`SELECT facts,outcome FROM notify_keys WHERE org=$1 AND idem=$2`, org, key).Scan(&held, &sealed); err != nil {
		return claim{}, err
	}
	c := claim{same: held == blind}
	if sealed == "" {
		return c, nil
	}
	r := k.fields.Row("notify_keys", org, key)
	plain := r.Open("outcome", sealed)
	if err := r.Err(); err != nil {
		return claim{}, err
	}
	if err := json.Unmarshal([]byte(plain), &c.outcome); err != nil {
		return claim{}, fmt.Errorf("claim: outcome: %w", err)
	}
	return c, nil
}

// settle records what the first request answered, so a repeat is answered with it.
func (k *keys) settle(ctx context.Context, org, key string, out []notifyOutcome) error {
	raw, err := json.Marshal(out)
	if err != nil {
		return err
	}
	r := k.fields.Row("notify_keys", org, key)
	sealed := r.Seal("outcome", string(raw))
	if err := r.Err(); err != nil {
		return err
	}
	_, err = k.db.ExecContext(ctx,
		`UPDATE notify_keys SET outcome=$1 WHERE org=$2 AND idem=$3`, sealed, org, key)
	return err
}

// release gives a claim back when nothing was sent under it. A settled claim is
// never released.
func (k *keys) release(ctx context.Context, org, key string) error {
	_, err := k.db.ExecContext(ctx,
		`DELETE FROM notify_keys WHERE org=$1 AND idem=$2 AND outcome=''`, org, key)
	return err
}

// cleanKey trims a caller's key and refuses one that is too long or holds a control
// character, so what is claimed is what was meant.
func cleanKey(v string) (string, error) {
	v = strings.TrimSpace(v)
	if utf8.RuneCountInString(v) > keyMax {
		return "", zip.Errorf(http.StatusBadRequest, "notify: Idempotency-Key is at most %d characters", keyMax)
	}
	for _, r := range v {
		if unicode.IsControl(r) {
			return "", zip.Errorf(http.StatusBadRequest, "notify: Idempotency-Key must not contain control characters")
		}
	}
	return v, nil
}

// factsOf digests the request a key was first used for. Fields are length-framed
// (%q) so no two requests share a digest by shifting text between fields.
func factsOf(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%q\n", p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// once runs act at most once per (org, key). With no key it only acts.
func (s *service) once(ctx context.Context, org, key, facts string, act func() *notifyDelivery) (*notifyDelivery, error) {
	if key == "" {
		return act(), nil
	}
	if s.keys == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "notify: nothing was sent: this deployment cannot check an Idempotency-Key")
	}
	c, err := s.keys.claim(ctx, org, key, facts)
	if err != nil {
		s.fault("notify: claim not read", org, err)
		return nil, zip.Errorf(http.StatusServiceUnavailable, "notify: nothing was sent: the request could not be checked, try again")
	}
	switch {
	case !c.same:
		return nil, zip.Errorf(http.StatusConflict, "notify: this Idempotency-Key was used for another message: send a new key for a new one")
	case !c.fresh && c.outcome != nil:
		return &notifyDelivery{Items: c.outcome}, nil
	case !c.fresh:
		return nil, zip.Errorf(http.StatusConflict, "notify: this message is already being sent: ask again in a moment")
	}
	out := act()
	for _, o := range out.Items {
		if o.Status == "sent" {
			if err := s.keys.settle(ctx, org, key, out.Items); err != nil {
				s.fault("notify: claim not settled", org, err)
			}
			return out, nil
		}
	}
	if err := s.keys.release(ctx, org, key); err != nil {
		s.fault("notify: claim not released", org, err)
	}
	return out, nil
}

// fault logs a claim the store failed to read or write.
func (s *service) fault(msg, org string, err error) {
	if s.log != nil {
		s.log.Error(msg, "org", org, "err", err)
	}
}
