// Copyright © 2026 Hanzo AI. MIT License.

package commerce

// statement_rpc.go — the customer's statement, over the internal plane: the
// billing account, its roster, the org's payouts and one page of a subject's
// ledger.
//
// All four rows live in commerce's per-tenant datastore, which has one owner, so
// the endpoint that publishes them (apps/billing, at /v1/billing) asks this process
// by name. Each op is a thin adapter over a value-taking core the module exports
// — the query is written once, in the module, and this file only moves the
// answer onto the wire.
//
// TWO THINGS THE ADAPTER MUST DO, and they are the whole reason it is not a cast.
//
// A TIME BECOMES TEXT. A time.Time crosses this plane as an EMPTY struct: the
// layout is derived from the type and every field of time.Time is unexported, so
// reflection cannot read one and the value arrives as the zero instant with
// nothing reporting the loss. RFC3339Nano is what a time.Time marshals to, so
// text is both the shape that survives and the shape that renders identically.
//
// A DOMAIN TYPE BECOMES ITS TEXT. currency.Type and payout.Status are string
// kinds and marshal as their text, so the plane carries the text and the wire is
// unchanged — without every reader of the contract having to link commerce's
// models to read a currency code.

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	commercebilling "github.com/hanzoai/commerce/api/billing"
	"github.com/zap-proto/zip"

	"github.com/hanzoai/cloud/client"
	financeclient "github.com/hanzoai/cloud/finance"
	"github.com/hanzoai/cloud/sdk"
)

// exposeStatement publishes the five statement reads. Mount calls it.
func exposeStatement() {
	cloud.Plane().Post("/billing/accounts", planeAccounts,
		zip.WithOperationID(client.BillingAccounts),
		zip.WithSummary("The caller's billing accounts"))
	cloud.Plane().Post("/billing/account/members", planeMembers,
		zip.WithOperationID(client.BillingAccountMembers),
		zip.WithSummary("The roster of one billing account"))
	cloud.Plane().Post("/billing/payouts", planePayouts,
		zip.WithOperationID(client.BillingPayouts),
		zip.WithSummary("Outbound payouts for this org"))
	cloud.Plane().Post("/billing/transactions", planeTransactions,
		zip.WithOperationID(client.BillingTransactions),
		zip.WithSummary("One page of a subject's ledger"))
	cloud.Plane().Post("/billing/transaction", planeTransaction,
		zip.WithOperationID(client.BillingTransaction),
		zip.WithSummary("One ledger entry by its id"))
}

// Lists the caller's billing accounts — one, because in commerce an org IS its
// billing account.
//
// The caller's own standing travels IN, which looks backwards until you ask who
// else could supply it: the membership roster is IAM's, not commerce's, so a
// callee that answered "what role does this person hold" would be inventing the
// answer. The edge validated it; this reports it. The org is still the caller's
// and cannot be named, so the account described is always the caller's own.
//
// A named handler, not a closure, so zipdoc can lift this prose into the registry.
func planeAccounts(ctx context.Context, in *client.CallerIn) (*client.Accounts, error) {
	org, err := orgOf(ctx, "accounts")
	if err != nil {
		return nil, err
	}
	rows, aerr := commercebilling.ListAccounts(ctx, org, in.Subject, in.Role)
	if aerr != nil {
		return nil, zip.Errorf(502, "accounts: %v", aerr)
	}
	out := make([]client.BillingAccount, 0, len(rows))
	for _, a := range rows {
		out = append(out, client.BillingAccount{
			ID: a.Id, Name: a.Name, OrgID: a.OrgId, OrgName: a.OrgName,
			Currency: string(a.Currency), CreatedAt: stamp(a.CreatedAt), Role: a.Role,
		})
	}
	return &client.Accounts{Rows: out}, nil
}

// Lists one billing account's roster.
//
// commerce stores no roster, so the only member it can name is the caller — and
// that is what it names. What it DOES enforce is that the account asked about is
// the caller's own: a foreign id is refused rather than answered empty, because
// an empty roster and somebody else's account are different facts and only one
// of them is a refusal.
//
// A named handler, not a closure, so zipdoc can lift this prose into the registry.
func planeMembers(ctx context.Context, in *client.HoldersIn) (*client.Holders, error) {
	org, err := orgOf(ctx, "account members")
	if err != nil {
		return nil, err
	}
	rows, merr := commercebilling.ListMembers(ctx, org, in.Account, in.Subject, in.Email, in.Role)
	if merr != nil {
		// The core's one error is the foreign-account refusal, and 403 is what
		// the endpoint has always answered it with. It is not a 404: the caller named
		// an account, and saying "not yours" tells them nothing they did not
		// already know about their own org.
		return nil, zip.Errorf(403, "account members: %v", merr)
	}
	out := make([]client.Holder, 0, len(rows))
	for _, m := range rows {
		out = append(out, client.Holder{
			ID: m.Id, UserID: m.UserId, Email: m.Email, Role: m.Role, AddedAt: stamp(m.AddedAt),
		})
	}
	return &client.Holders{Rows: out}, nil
}

// Lists the org's outbound payouts, newest first.
//
// It takes NO input: the org comes from the caller and a payout is org-scoped
// rather than subject-scoped, so there is nothing else to name and one org can
// never list another's.
//
// A named handler, not a closure, so zipdoc can lift this prose into the registry.
func planePayouts(ctx context.Context, _ *cloud.Unit) (*client.Payouts, error) {
	org, err := orgOf(ctx, "payouts")
	if err != nil {
		return nil, err
	}
	rows, perr := commercebilling.ListPayouts(ctx, org)
	if perr != nil {
		return nil, zip.Errorf(502, "payouts: %v", perr)
	}
	out := make([]client.Payout, 0, len(rows))
	for _, p := range rows {
		row := client.Payout{
			ID: p.Id, Amount: p.Amount,
			Currency: string(p.Currency), Status: string(p.Status),
			DestinationType: p.DestinationType, DestinationID: p.DestinationId,
			Created: stamp(p.Created), Description: p.Description,
			ProviderRef: p.ProviderRef, FailureCode: p.FailureCode,
			FailureMessage: p.FailureMessage, Metadata: p.Metadata,
		}
		if p.ArrivalDate != nil {
			row.ArrivalDate = stamp(*p.ArrivalDate)
		}
		out = append(out, row)
	}
	return &client.Payouts{Rows: out}, nil
}

// Reads one page of a subject's ledger, newest first.
//
// The SUBJECT travels and the org does not, which is the tenancy rule this plane
// keeps everywhere: a subject is a wallet inside the caller's own org, so naming
// one can reach another account of that org and nothing beyond it. The edge
// resolves it from the validated principal, so a query cannot widen the read.
//
// Count is the size of the whole history rather than of the page, because that
// difference is how a reader knows there is more to ask for.
//
// A named handler, not a closure, so zipdoc can lift this prose into the registry.
// financeTransactionKinds are the non-usage money movements surfaced by
// GET /v1/billing/transactions. Metered usage ticks live on /v1/billing/usage
// and /v1/billing/ledger so high-volume per-request debits never crowd out
// deposits, plan payments, or holds.
var financeTransactionKinds = []financeclient.Kind{
	financeclient.KindDeposit,
	financeclient.KindPayment,
	financeclient.KindHold,
}

func planeTransactions(ctx context.Context, in *client.TransactionsIn) (*client.Transactions, error) {
	org, err := orgOf(ctx, "transactions")
	if err != nil {
		return nil, err
	}
	user := strings.ToLower(strings.TrimSpace(in.Subject))
	cur := strings.ToLower(strings.TrimSpace(in.Currency))
	limit := in.Limit
	if limit <= 0 {
		limit = 100
	}
	offset := in.Offset
	if offset < 0 {
		offset = 0
	}
	fetchLimit := limit + offset
	if fetchLimit < 200 {
		fetchLimit = 200
	}
	if fetchLimit > usageReadLimit {
		fetchLimit = usageReadLimit
	}

	page, terr := commercebilling.ListTransactions(ctx, org, in.Subject, in.Currency, fetchLimit, 0)
	if terr != nil {
		return nil, zip.Errorf(502, "transactions: %v", terr)
	}
	merged := make([]client.Transaction, 0, len(page.Transactions))
	for _, t := range page.Transactions {
		merged = append(merged, client.Transaction{
			ID: t.Id, Type: t.Type, Amount: t.Amount, Currency: t.Currency,
			Tags: t.Tags, Notes: t.Notes, Metadata: t.Metadata,
			CreatedAt: t.CreatedAt, ExpiresAt: t.ExpiresAt,
		})
	}

	if cur == "" || cur == "usd" {
		if finRows, ferr := listFinanceTransactions(ctx, org.Name, in.Subject, sandboxed(org.TestMode()), fetchLimit); ferr != nil {
			return nil, zip.Errorf(502, "transactions: finance ledger: %v", ferr)
		} else if len(finRows) > 0 {
			merged = mergeFinanceTransactions(merged, finRows)
		}
	}

	slices.SortFunc(merged, func(a, b client.Transaction) int {
		if c := cmp.Compare(b.CreatedAt, a.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(b.ID, a.ID)
	})

	total := len(merged)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	return &client.Transactions{Rows: merged[offset:end], Count: total, User: cmp.Or(page.User, user)}, nil
}

func listFinanceTransactions(ctx context.Context, org, subject string, test bool, limit int) ([]financeclient.TxnRow, error) {
	fin := financeclient.Current()
	if fin == nil {
		return nil, nil
	}
	if byKind, ok := fin.(interface {
		ListEntriesByKind(context.Context, string, string, bool, []financeclient.Kind, int) ([]financeclient.TxnRow, error)
	}); ok {
		return byKind.ListEntriesByKind(ctx, org, subject, test, financeTransactionKinds, limit)
	}
	if lister, ok := fin.(interface {
		ListEntries(context.Context, string, string, bool, int) ([]financeclient.TxnRow, error)
	}); ok {
		all, err := lister.ListEntries(ctx, org, subject, test, limit)
		if err != nil {
			return nil, err
		}
		out := make([]financeclient.TxnRow, 0, len(all))
		for _, r := range all {
			if slices.Contains(financeTransactionKinds, r.Kind) {
				out = append(out, r)
			}
		}
		return out, nil
	}
	return nil, nil
}

func mergeFinanceTransactions(legacy []client.Transaction, finRows []financeclient.TxnRow) []client.Transaction {
	seenID := make(map[string]bool, len(legacy))
	legacyTxHashes := make([]string, 0, len(legacy))
	for _, t := range legacy {
		if t.ID != "" {
			seenID[t.ID] = true
		}
		if len(t.Metadata) > 0 {
			var meta map[string]any
			if json.Unmarshal(t.Metadata, &meta) == nil {
				if h, _ := meta["txHash"].(string); strings.TrimSpace(h) != "" {
					legacyTxHashes = append(legacyTxHashes, strings.ToLower(strings.TrimSpace(h)))
				}
			}
		}
	}

	out := make([]client.Transaction, len(legacy), len(legacy)+len(finRows))
	copy(out, legacy)

	for _, r := range finRows {
		if r.Amount.IsZero() || seenID[r.ID] {
			continue
		}
		typ := financeTransactionType(r.Kind)
		if typ == "" {
			continue
		}
		if matchesLegacyTransaction(r, legacy, legacyTxHashes) {
			continue
		}
		seenID[r.ID] = true
		out = append(out, client.Transaction{
			ID:        r.ID,
			Type:      typ,
			Amount:    r.Amount.Cents(),
			Currency:  "usd",
			Tags:      r.Ref,
			Notes:     r.Memo,
			CreatedAt: time.Unix(r.CreatedAt, 0).UTC().Format("2006-01-02T15:04:05Z"),
		})
	}
	return out
}

func financeTransactionType(k financeclient.Kind) string {
	switch k {
	case financeclient.KindDeposit:
		return "deposit"
	case financeclient.KindPayment:
		return "payment"
	case financeclient.KindHold:
		return "hold"
	default:
		return ""
	}
}

func matchesLegacyTransaction(fin financeclient.TxnRow, legacy []client.Transaction, legacyTxHashes []string) bool {
	ref := strings.TrimSpace(fin.Ref)
	if ref == "" {
		return false
	}
	refLower := strings.ToLower(ref)
	stripped := strings.TrimPrefix(refLower, "crypto-deposit:")
	for _, h := range legacyTxHashes {
		if strings.Contains(refLower, h) || (stripped != refLower && strings.Contains(stripped, h)) {
			return true
		}
	}
	for _, t := range legacy {
		if strings.EqualFold(t.ID, ref) {
			return true
		}
		if strings.Contains(strings.ToLower(t.Notes), refLower) ||
			(stripped != refLower && strings.Contains(strings.ToLower(t.Notes), stripped)) {
			return true
		}
		if len(t.Metadata) > 0 && strings.Contains(strings.ToLower(string(t.Metadata)), refLower) {
			return true
		}
	}
	return false
}

// stamp renders a time the way a time.Time marshals itself, which is what makes
// the text on this plane and the text on the wire the same bytes. The ZERO
// instant renders too, rather than becoming an empty string: a shape that always
// carried a date must keep carrying one, and "0001-01-01T00:00:00Z" is the date
// it carried.
func stamp(t time.Time) string { return t.Format(time.RFC3339Nano) }

// Reads one ledger entry by its id, for the caller's own books.
//
// It is [commercebilling.ReadPayment] — the module's own published read of the
// row — so the receipt a top-up hands back and the row a statement lists are the
// same record read the same way. That core loads a transaction by id and refuses
// anything that is not a DEPOSIT, which is why this answers 404 for a row that
// exists but is not a top-up: the read is narrower than the collection beside it,
// and saying so is better than widening a money read to close a asymmetry nobody
// asked about.
//
// The org is the caller's and cannot be named, so a guessed id misses rather than
// reaching another tenant's ledger.
//
// A named handler, not a closure, so zipdoc can lift this prose into the registry.
func planeTransaction(ctx context.Context, in *client.TransactionRef) (*client.Transaction, error) {
	org, err := orgOf(ctx, "read transaction")
	if err != nil {
		return nil, err
	}
	rec, f := commercebilling.ReadPayment(ctx, org, in.ID)
	if f == nil {
		return &client.Transaction{
			ID:        rec.ID,
			Type:      "deposit",
			Amount:    rec.AmountCents,
			Currency:  rec.Currency,
			Notes:     rec.Notes,
			CreatedAt: rec.CreatedAt,
		}, nil
	}
	if f.Status == http.StatusNotFound {
		if rows, ferr := listFinanceTransactions(ctx, org.Name, "", sandboxed(org.TestMode()), usageReadLimit); ferr == nil {
			for _, r := range rows {
				if r.ID == in.ID && r.Kind == financeclient.KindDeposit {
					return &client.Transaction{
						ID:        r.ID,
						Type:      "deposit",
						Amount:    r.Amount.Cents(),
						Currency:  "usd",
						Tags:      r.Ref,
						Notes:     r.Memo,
						CreatedAt: time.Unix(r.CreatedAt, 0).UTC().Format("2006-01-02T15:04:05Z"),
					}, nil
				}
			}
		}
	}
	return nil, zip.Errorf(f.Status, "%s", f.Message)
}
