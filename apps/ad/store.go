package ad

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"hanzo.ai/cloud/sdk/dialect"
	// locus.Use is the ONE opener (it moves the store off its file first, when asked): on hanzo-sql the store is a schema of the system
	// namespace; without it the database is born encrypted under the key cek derives
	// from the process master and that namespace, with the single-connection cap
	// already applied.
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/namespace"

	// The ONE "sqlite" driver.
	_ "hanzo.ai/sqlite"
)

// Sentinel errors. Handlers map these to HTTP status codes:
//
//	errNotFound → 404, errConflict → 409.
var (
	errNotFound = errors.New("ads: not found")
	errConflict = errors.New("ads: already exists")
)

// Store is the ads database. ONE database — the system namespace's "ads", a schema
// on hanzo-sql or a SQLite file — holds every org's records; tenant isolation is
// the `org` column, enforced on EVERY query. This mirrors clients/crm exactly (the
// ONE storage pattern). Its SQL is the dialect both engines share
// (sdk/dialect); on SQLite MaxOpenConns(1) serializes writes against the
// single-writer file.
type Store struct {
	db *sql.DB
}

func openStore(dir string) (*Store, error) {
	return locus.Use(context.Background(), nil, namespace.System(), "ads", dir, func(db *sql.DB) (*Store, error) {
		s := &Store{db: db}
		if err := s.migrate(); err != nil {
			return nil, err
		}
		return s, nil
	})
}

// migrate creates the campaigns table. Idempotent (IF NOT EXISTS). The table
// leads its lookup indexes with `org` so tenant isolation is a physical
// property, not just a WHERE clause. account + external_id link a stored campaign
// to its launched provider execution (provider.go); they are added idempotently
// so a DB created before the connector-execution edge existed gains them cleanly.
func (s *Store) migrate() error {
	const ddl = `
CREATE TABLE IF NOT EXISTS ads_campaigns (
  id                     TEXT PRIMARY KEY,
  org                    TEXT NOT NULL,
  name                   TEXT NOT NULL,
  platform               TEXT NOT NULL DEFAULT 'meta',
  account                TEXT NOT NULL DEFAULT '',
  external_id            TEXT NOT NULL DEFAULT '',
  placements             TEXT NOT NULL DEFAULT '[]',
  adset_id               TEXT NOT NULL DEFAULT '',
  creative_id            TEXT NOT NULL DEFAULT '',
  page_id                TEXT NOT NULL DEFAULT '',
  landing_url            TEXT NOT NULL DEFAULT '',
  target_cpa_cents       BIGINT NOT NULL DEFAULT 0,
  max_daily_budget_cents BIGINT NOT NULL DEFAULT 0,
  scale_factor           DOUBLE PRECISION NOT NULL DEFAULT 0,
  status                 TEXT NOT NULL DEFAULT 'draft',
  objective              TEXT NOT NULL DEFAULT '',
  budget                 BIGINT NOT NULL DEFAULT 0,
  spend                  BIGINT NOT NULL DEFAULT 0,
  created_at             BIGINT NOT NULL,
  updated_at             BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS ix_ads_campaigns_org_updated  ON ads_campaigns(org, updated_at);
CREATE INDEX IF NOT EXISTS ix_ads_campaigns_org_status   ON ads_campaigns(org, status);
CREATE INDEX IF NOT EXISTS ix_ads_campaigns_org_platform ON ads_campaigns(org, platform);
`
	// One transaction through tx alone (Dialect.Migrate). A column is added only when
	// the table lacks it, for databases created before account/external_id existed;
	// the names are package constants (never user input), so inlining them is safe.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	d := dialect.Of(s.db)
	return d.Migrate(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("ads migrate: %w", err)
		}
		for _, add := range []struct{ column, def string }{
			{"account", "TEXT NOT NULL DEFAULT ''"},
			{"external_id", "TEXT NOT NULL DEFAULT ''"},
			{"placements", "TEXT NOT NULL DEFAULT '[]'"},
			{"adset_id", "TEXT NOT NULL DEFAULT ''"},
			{"creative_id", "TEXT NOT NULL DEFAULT ''"},
			{"page_id", "TEXT NOT NULL DEFAULT ''"},
			{"landing_url", "TEXT NOT NULL DEFAULT ''"},
			{"target_cpa_cents", "BIGINT NOT NULL DEFAULT 0"},
			{"max_daily_budget_cents", "BIGINT NOT NULL DEFAULT 0"},
			{"scale_factor", "DOUBLE PRECISION NOT NULL DEFAULT 0"},
		} {
			has, err := d.HasColumn(ctx, tx, "ads_campaigns", add.column)
			if err != nil {
				return fmt.Errorf("ads migrate column %s: %w", add.column, err)
			}
			if has {
				continue
			}
			if _, err := tx.ExecContext(ctx, `ALTER TABLE ads_campaigns ADD COLUMN `+add.column+` `+add.def); err != nil {
				return fmt.Errorf("ads migrate column %s: %w", add.column, err)
			}
		}
		return nil
	})
}

// Close closes the underlying database. Idempotent-safe via sql.DB.
func (s *Store) Close() error { return s.db.Close() }

// AdCampaign is an org-scoped ad campaign — the root of the ad hierarchy
// (campaign → ad sets/ad groups → creatives → ads). Budget and Spend are minor
// units (cents). Platform is the ad network (meta/google/tiktok/x/reddit/linkedin);
// Status is the lifecycle (draft/active/paused/completed) — both validated at
// the write layer against the fixed vocabularies in ads.go.
type AdCampaign struct {
	// ID is the campaign's server-minted handle, "camp_" + 32 hex. A create body
	// cannot choose it, and it is the id every other route addresses.
	ID string `json:"id"`
	// Org is the owning tenant, stamped from the validated principal. `json:"-"`
	// keeps it off the wire entirely: a body could otherwise name a tenant.
	Org string `json:"-"`
	// Name is the campaign's display label, and the name the network creates the
	// campaign object under at launch. Required; trimmed and bounded to 1024 bytes.
	Name string `json:"name"`
	// Platform is the ad network: meta, google, tiktok, x, reddit or linkedin, and
	// nothing else — a write naming another is 400. Empty stores as meta.
	Platform string `json:"platform"`
	// Account is the provider ad-account the campaign runs under (e.g. Meta
	// act_<id>, Reddit account id, LinkedIn sponsored account). Empty until supplied
	// or resolved at launch.
	Account string `json:"account,omitempty"`
	// ExternalID is the ad network's own campaign id, written by a successful
	// launch and by nothing else — an update never touches it. Empty means this
	// campaign has never reached its network.
	ExternalID string `json:"externalId,omitempty"`
	// AdSetID is the provider-side ad set (Meta) or ad group (Reddit) identifier
	// recorded when a launch creates or attaches delivery targeting.
	AdSetID string `json:"adset_id,omitempty"`
	// CreativeID is the provider-side ad creative identifier attached at launch
	// or supplied ahead of launch.
	CreativeID string `json:"creative_id,omitempty"`
	// Placements selects the ad surfaces this campaign targets (for example
	// facebook, instagram, reddit). Empty defaults to the provider's standard mix.
	Placements []string `json:"placements,omitempty"`
	// PageID is the Facebook Page identifier used when publishing Meta ad
	// creatives alongside an AdSet.
	PageID string `json:"page_id,omitempty"`
	// LandingURL is the destination URL promoted by newly created ad creatives.
	LandingURL string `json:"landing_url,omitempty"`
	// TargetCPACents is the target cost-per-acquisition in MINOR units (cents)
	// evaluated by automated scaling rules. 0 leaves CPA scaling disabled.
	TargetCPACents int64 `json:"target_cpa_cents,omitempty"`
	// MaxDailyBudgetCents is the hard upper ceiling on daily budget in MINOR
	// units (cents) enforced during scaling. 0 applies bounded step protection.
	MaxDailyBudgetCents int64 `json:"max_daily_budget_cents,omitempty"`
	// ScaleFactor is the bounded multiplier applied when scaling daily budget up
	// or down (for example 1.20 for +20%). 0 defaults to 1.20 on scale-up.
	ScaleFactor float64 `json:"scale_factor,omitempty"`
	// Status is the lifecycle: draft, active, paused or completed, and nothing else
	// — a write naming another is 400. Empty stores as draft; a successful launch
	// sets active. It records what this deployment did, not what the ad network
	// currently reports.
	Status string `json:"status"`
	// Objective is the campaign goal spelled as the provider names it
	// ("conversions", "OUTCOME_TRAFFIC"), passed through to the network verbatim at
	// launch — Meta defaults an empty one to OUTCOME_TRAFFIC. Free text, bounded to
	// 1024 bytes; no vocabulary is enforced here.
	Objective string `json:"objective"`
	// Budget is the campaign's authorized spend in MINOR units (cents). Negative
	// clamps to 0.
	Budget int64 `json:"budget"`
	// Spend is spend-to-date in MINOR units (cents), as last written through create
	// or update. Negative clamps to 0. It is NOT read back from the network — that
	// is a separate insights call — so 0 means nothing was recorded here, not that
	// nothing was spent.
	Spend int64 `json:"spend"`
	// CreatedAt is when the campaign was first stored, in unix seconds. It never
	// changes, including across a full-replace update.
	CreatedAt int64 `json:"createdAt"`
	// UpdatedAt is when the row was last written, in unix seconds — set by create,
	// update, launch and scale. Listings are ordered by it, newest first.
	UpdatedAt int64 `json:"updatedAt"`
}

const campaignCols = `id,org,name,platform,account,external_id,placements,adset_id,creative_id,page_id,landing_url,target_cpa_cents,max_daily_budget_cents,scale_factor,status,objective,budget,spend,created_at,updated_at`

func encodePlacements(xs []string) string {
	if len(xs) == 0 {
		return "[]"
	}
	b, err := json.Marshal(xs)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func decodePlacements(raw string) []string {
	if raw == "" || raw == "[]" {
		return nil
	}
	var xs []string
	if json.Unmarshal([]byte(raw), &xs) != nil || len(xs) == 0 {
		return nil
	}
	return xs
}

func scanCampaign(sc interface{ Scan(...any) error }) (AdCampaign, error) {
	var (
		c              AdCampaign
		placementsJSON string
	)
	err := sc.Scan(&c.ID, &c.Org, &c.Name, &c.Platform, &c.Account, &c.ExternalID,
		&placementsJSON, &c.AdSetID, &c.CreativeID, &c.PageID, &c.LandingURL,
		&c.TargetCPACents, &c.MaxDailyBudgetCents, &c.ScaleFactor,
		&c.Status, &c.Objective, &c.Budget, &c.Spend, &c.CreatedAt, &c.UpdatedAt)
	c.Placements = decodePlacements(placementsJSON)
	return c, err
}

func (s *Store) CreateCampaign(ctx context.Context, c AdCampaign) (AdCampaign, error) {
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO ads_campaigns (`+campaignCols+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20)`,
		c.ID, c.Org, c.Name, c.Platform, c.Account, c.ExternalID,
		encodePlacements(c.Placements), c.AdSetID, c.CreativeID, c.PageID, c.LandingURL,
		c.TargetCPACents, c.MaxDailyBudgetCents, c.ScaleFactor,
		c.Status, c.Objective, c.Budget, c.Spend, c.CreatedAt, c.UpdatedAt); err != nil {
		return AdCampaign{}, fmt.Errorf("insert campaign: %w", err)
	}
	return c, nil
}

func (s *Store) GetCampaign(ctx context.Context, org, id string) (AdCampaign, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+campaignCols+` FROM ads_campaigns WHERE org=$1 AND id=$2`, org, id)
	c, err := scanCampaign(row)
	if errors.Is(err, sql.ErrNoRows) {
		return AdCampaign{}, errNotFound
	}
	if err != nil {
		return AdCampaign{}, fmt.Errorf("get campaign: %w", err)
	}
	return c, nil
}

// ListCampaigns lists the org's campaigns, optionally filtered by status
// (status=="" means all). Most-recently-updated first.
func (s *Store) ListCampaigns(ctx context.Context, org, status string, limit int) ([]AdCampaign, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if status == "" {
		rows, err = s.db.QueryContext(ctx,
			`SELECT `+campaignCols+` FROM ads_campaigns WHERE org=$1 ORDER BY updated_at DESC LIMIT $2`, org, limit)
	} else {
		rows, err = s.db.QueryContext(ctx,
			`SELECT `+campaignCols+` FROM ads_campaigns WHERE org=$1 AND status=$2 ORDER BY updated_at DESC LIMIT $3`, org, status, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("list campaigns: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]AdCampaign, 0, 16)
	for rows.Next() {
		c, err := scanCampaign(rows)
		if err != nil {
			return nil, fmt.Errorf("scan campaign: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// UpdateCampaign edits the user-owned fields. external_id is deliberately NOT in
// the SET list: it is launch-owned (MarkLaunched sets it), so editing a campaign
// never clobbers the link to its live provider execution.
func (s *Store) UpdateCampaign(ctx context.Context, c AdCampaign) (AdCampaign, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE ads_campaigns SET name=$1,platform=$2,account=$3,placements=$4,adset_id=$5,creative_id=$6,page_id=$7,landing_url=$8,target_cpa_cents=$9,max_daily_budget_cents=$10,scale_factor=$11,status=$12,objective=$13,budget=$14,spend=$15,updated_at=$16 WHERE org=$17 AND id=$18`,
		c.Name, c.Platform, c.Account, encodePlacements(c.Placements), c.AdSetID, c.CreativeID, c.PageID, c.LandingURL,
		c.TargetCPACents, c.MaxDailyBudgetCents, c.ScaleFactor,
		c.Status, c.Objective, c.Budget, c.Spend, c.UpdatedAt, c.Org, c.ID)
	if err != nil {
		return AdCampaign{}, fmt.Errorf("update campaign: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return AdCampaign{}, errNotFound
	}
	return s.GetCampaign(ctx, c.Org, c.ID)
}

// MarkLaunched records the provider execution on a stored campaign: its account +
// external id, and status=active. Org-scoped — a cross-tenant id affects zero
// rows (errNotFound), never a foreign mutation. This is the ONLY writer of
// external_id, so the launch link is never clobbered by a user edit.
func (s *Store) MarkLaunched(ctx context.Context, org, id, account, externalID string, updatedAt int64) (AdCampaign, error) {
	return s.MarkLaunchedWithAssets(ctx, org, id, account, externalID, "", "", nil, updatedAt)
}

// MarkLaunchedWithAssets records the provider campaign id along with optional
// launched AdSet/AdGroup id, Creative id, and placements. Empty asset fields keep
// their stored values so backwards-compatible callers never erase them.
func (s *Store) MarkLaunchedWithAssets(ctx context.Context, org, id, account, externalID, adsetID, creativeID string, placements []string, updatedAt int64) (AdCampaign, error) {
	cur, err := s.GetCampaign(ctx, org, id)
	if err != nil {
		return AdCampaign{}, err
	}
	if adsetID == "" {
		adsetID = cur.AdSetID
	}
	if creativeID == "" {
		creativeID = cur.CreativeID
	}
	if len(placements) == 0 {
		placements = cur.Placements
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE ads_campaigns SET account=$1,external_id=$2,adset_id=$3,creative_id=$4,placements=$5,status='active',updated_at=$6 WHERE org=$7 AND id=$8`,
		account, externalID, adsetID, creativeID, encodePlacements(placements), updatedAt, org, id)
	if err != nil {
		return AdCampaign{}, fmt.Errorf("mark launched: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return AdCampaign{}, errNotFound
	}
	return s.GetCampaign(ctx, org, id)
}

// ApplyScale persists the outcome of a scaling operation (updated budget,
// optional paused status, spend reading, and scaling rule parameters).
func (s *Store) ApplyScale(ctx context.Context, org, id string, budget int64, status string, spend, targetCPA, maxDaily int64, scaleFactor float64, updatedAt int64) (AdCampaign, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE ads_campaigns SET budget=$1,status=$2,spend=$3,target_cpa_cents=$4,max_daily_budget_cents=$5,scale_factor=$6,updated_at=$7 WHERE org=$8 AND id=$9`,
		budget, status, spend, targetCPA, maxDaily, scaleFactor, updatedAt, org, id)
	if err != nil {
		return AdCampaign{}, fmt.Errorf("apply scale: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return AdCampaign{}, errNotFound
	}
	return s.GetCampaign(ctx, org, id)
}

func (s *Store) DeleteCampaign(ctx context.Context, org, id string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM ads_campaigns WHERE org=$1 AND id=$2`, org, id)
	if err != nil {
		return false, fmt.Errorf("delete campaign: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// Counts returns the per-org campaign roll-up: total campaigns, how many are
// active, and the summed budget + spend (cents) — a real, non-fabricated summary
// for the ads module's overview cards.
func (s *Store) Counts(ctx context.Context, org string) (total, active int, budget, spend int64, err error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*),
		        COALESCE(SUM(CASE WHEN status='active' THEN 1 ELSE 0 END),0),
		        COALESCE(SUM(budget),0),
		        COALESCE(SUM(spend),0)
		 FROM ads_campaigns WHERE org=$1`, org)
	if err = row.Scan(&total, &active, &budget, &spend); err != nil {
		return 0, 0, 0, 0, fmt.Errorf("count campaigns: %w", err)
	}
	return total, active, budget, spend, nil
}
