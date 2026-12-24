package x402

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"time"
)

// TxState is the finality state reported by an independent facilitator or chain
// RPC during receipt reconciliation.
type TxState string

const (
	TxConfirmed TxState = "confirmed"
	TxPending   TxState = "pending"
	TxReversed  TxState = "reversed"
	TxNotFound  TxState = "not_found"
)

// TxReceiptStatus is the verifiable settlement status returned for a txHash.
type TxReceiptStatus struct {
	TxHash      string  `json:"txHash"`
	Network     string  `json:"network"`
	State       TxState `json:"state"`
	BlockNumber uint64  `json:"blockNumber,omitempty"`
	Reason      string  `json:"reason,omitempty"`
}

// FacilitatorStatusClient queries an independent facilitator (or chain RPC) for
// settlement finality and reversal/reorg status.
type FacilitatorStatusClient interface {
	TxStatus(ctx context.Context, txHash, network string) (TxReceiptStatus, error)
}

// HTTPRemoteStatusClient queries GET {BaseURL}/tx/{txHash} on an independent
// facilitator.
type HTTPRemoteStatusClient struct {
	BaseURL string
	Client  *http.Client
}

func (c HTTPRemoteStatusClient) TxStatus(ctx context.Context, txHash, network string) (TxReceiptStatus, error) {
	httpClient := c.Client
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	url := strings.TrimRight(c.BaseURL, "/") + "/tx/" + txHash
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return TxReceiptStatus{}, err
	}
	req.Header.Set("X-X402-Network", network)
	resp, err := httpClient.Do(req)
	if err != nil {
		return TxReceiptStatus{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return TxReceiptStatus{TxHash: txHash, Network: network, State: TxNotFound, Reason: "tx not found"}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return TxReceiptStatus{}, fmt.Errorf("x402 status: HTTP %d from %s", resp.StatusCode, url)
	}
	var out TxReceiptStatus
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return TxReceiptStatus{}, err
	}
	return out, nil
}

// ReconciliationDiscrepancy records a reversed, missing, or unreachable receipt.
type ReconciliationDiscrepancy struct {
	ReplayKey     string  `json:"replayKey"`
	FacilitatorID string  `json:"facilitatorId"`
	TxHash        string  `json:"txHash"`
	Amount        string  `json:"amount"`
	State         TxState `json:"state"`
	Reason        string  `json:"reason"`
}

// ReconciliationReport summarizes receipt verification across all facilitators.
type ReconciliationReport struct {
	Checked               int                         `json:"checked"`
	Confirmed             int                         `json:"confirmed"`
	Pending               int                         `json:"pending"`
	Reversed              int                         `json:"reversed"`
	Unreachable           int                         `json:"unreachable"`
	ConfirmedAmountAtomic string                      `json:"confirmedAmountAtomic"`
	ReversedAmountAtomic  string                      `json:"reversedAmountAtomic"`
	ProviderNetAtomic     string                      `json:"providerNetAtomic"`
	Discrepancies         []ReconciliationDiscrepancy `json:"discrepancies,omitempty"`
}

// ReconcileSettlements audits every settled receipt against its independent
// facilitator. Any reversed/reorged transaction is atomically transitioned to
// StatusReversed in store, deducted from ProviderNetAtomic, and recorded as a
// discrepancy so providers never double-credit reversed settlements.
func ReconcileSettlements(
	ctx context.Context,
	store ReplayStore,
	clients map[string]FacilitatorStatusClient,
	now time.Time,
) (ReconciliationReport, error) {
	settled, err := store.List(ctx, StatusSettled)
	if err != nil {
		return ReconciliationReport{}, err
	}
	alreadyReversed, err := store.List(ctx, StatusReversed)
	if err != nil {
		return ReconciliationReport{}, err
	}

	confirmedSum := new(big.Int)
	reversedSum := new(big.Int)
	for _, r := range alreadyReversed {
		if v, ok := new(big.Int).SetString(r.Amount, 10); ok {
			reversedSum.Add(reversedSum, v)
		}
	}

	rep := ReconciliationReport{Reversed: len(alreadyReversed)}
	for _, rec := range settled {
		rep.Checked++
		client, ok := clients[rec.FacilitatorID]
		if !ok || client == nil {
			rep.Unreachable++
			rep.Discrepancies = append(rep.Discrepancies, ReconciliationDiscrepancy{
				ReplayKey:     rec.ReplayKey,
				FacilitatorID: rec.FacilitatorID,
				TxHash:        rec.TxHash,
				Amount:        rec.Amount,
				State:         TxNotFound,
				Reason:        "no status client registered for facilitator",
			})
			continue
		}
		st, err := client.TxStatus(ctx, rec.TxHash, rec.Network)
		if err != nil {
			rep.Unreachable++
			rep.Discrepancies = append(rep.Discrepancies, ReconciliationDiscrepancy{
				ReplayKey:     rec.ReplayKey,
				FacilitatorID: rec.FacilitatorID,
				TxHash:        rec.TxHash,
				Amount:        rec.Amount,
				State:         TxNotFound,
				Reason:        err.Error(),
			})
			continue
		}

		amt, _ := new(big.Int).SetString(rec.Amount, 10)
		switch st.State {
		case TxConfirmed:
			rep.Confirmed++
			if amt != nil {
				confirmedSum.Add(confirmedSum, amt)
			}
		case TxPending:
			rep.Pending++
		case TxReversed, TxNotFound:
			reason := st.Reason
			if reason == "" {
				reason = string(st.State)
			}
			if err := store.MarkReversed(ctx, rec.ReplayKey, reason, now.Unix()); err != nil {
				return rep, err
			}
			rep.Reversed++
			if amt != nil {
				reversedSum.Add(reversedSum, amt)
			}
			rep.Discrepancies = append(rep.Discrepancies, ReconciliationDiscrepancy{
				ReplayKey:     rec.ReplayKey,
				FacilitatorID: rec.FacilitatorID,
				TxHash:        rec.TxHash,
				Amount:        rec.Amount,
				State:         st.State,
				Reason:        reason,
			})
		default:
			rep.Unreachable++
			rep.Discrepancies = append(rep.Discrepancies, ReconciliationDiscrepancy{
				ReplayKey:     rec.ReplayKey,
				FacilitatorID: rec.FacilitatorID,
				TxHash:        rec.TxHash,
				Amount:        rec.Amount,
				State:         st.State,
				Reason:        "unrecognized transaction state",
			})
		}
	}

	rep.ConfirmedAmountAtomic = confirmedSum.String()
	rep.ReversedAmountAtomic = reversedSum.String()
	rep.ProviderNetAtomic = confirmedSum.String()
	return rep, nil
}

// VerifyReceipt performs offline, fail-closed verification of a SettlementRecord
// against its provider SignedQuote. Reversed or unsettled receipts are rejected.
func VerifyReceipt(rec SettlementRecord, sq SignedQuote) error {
	if rec.Status != StatusSettled {
		return fmt.Errorf("x402 receipt: status is %q, expected settled", rec.Status)
	}
	if strings.TrimSpace(rec.TxHash) == "" {
		return errors.New("x402 receipt: missing txHash")
	}
	digest, err := sq.Quote.Digest()
	if err != nil {
		return err
	}
	wantQuoteDigest := fmt.Sprintf("0x%x", digest[:])
	if !strings.EqualFold(rec.QuoteDigest, wantQuoteDigest) {
		return errors.New("x402 receipt: quote digest mismatch")
	}
	if rec.QuoteID != sq.Quote.QuoteID ||
		!strings.EqualFold(rec.Network, sq.Quote.Network) ||
		!strings.EqualFold(rec.Asset, sq.Quote.Asset) ||
		!strings.EqualFold(rec.PayTo, sq.Quote.PayTo) ||
		rec.Amount != sq.Quote.Amount {
		return errors.New("x402 receipt: settlement fields do not match signed quote")
	}
	wantReceiptDigest := ComputeReceiptDigest(rec)
	if !strings.EqualFold(rec.ReceiptDigest, wantReceiptDigest) {
		return errors.New("x402 receipt: receipt digest mismatch")
	}
	return nil
}

// ReceiptExportBundle is a self-contained, portable JSON archive of all
// settlements for provider/user sovereignty, audit, and migration.
type ReceiptExportBundle struct {
	Version    string             `json:"version"`
	ExportedAt int64              `json:"exportedAt"`
	Count      int                `json:"count"`
	Receipts   []SettlementRecord `json:"receipts"`
}

// ExportReceiptsJSON exports all settlement records (settled, reversed, claimed)
// as a deterministic JSON bundle with zero dependency on Hanzo infrastructure.
func ExportReceiptsJSON(ctx context.Context, store ReplayStore, now time.Time) ([]byte, error) {
	all, err := store.List(ctx, "")
	if err != nil {
		return nil, err
	}
	bundle := ReceiptExportBundle{
		Version:    "x402-receipts/v1",
		ExportedAt: now.Unix(),
		Count:      len(all),
		Receipts:   all,
	}
	return json.MarshalIndent(bundle, "", "  ")
}
