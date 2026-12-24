// SPDX-License-Identifier: Apache-2.0 OR MIT

package governance

import (
	"context"
	"errors"
	"net/http"

	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// Mount exposes the HIP-1352 open protocol governance HTTP surface on app under
// /v1/governance using zip's typed operation registry (REST, OpenAPI, MCP, CLI, SDK).
// It imports only zip, luxlog, the Go standard library, and this package — never its host.
func Mount(app *zip.App, log luxlog.Logger, dao *DAO, exporter *KeyPair) error {
	if app == nil {
		return errors.New("governance: nil app")
	}
	if dao == nil {
		return errors.New("governance: nil dao")
	}
	o := httpOps{dao: dao, exporter: exporter}
	g := app.Group("/v1/governance")
	g.Get("/health", o.health)
	g.Get("/state", o.state)
	g.Get("/proposals", o.listProposals)
	g.Post("/proposals", o.propose)
	g.Get("/proposals/:id", o.getProposal)
	g.Post("/proposals/:id/vote", o.vote)
	g.Post("/proposals/:id/queue", o.queue)
	g.Post("/proposals/:id/execute", o.execute)
	g.Post("/emergency/pause", o.emergencyPause)
	g.Get("/records", o.records)
	g.Post("/records/replay", o.replay)
	g.Get("/fork/export", o.exportFork)
	g.Post("/fork/verify", o.verifyFork)

	if log != nil {
		dom := dao.Domain()
		log.Info("governance mounted", "protocol", ProtocolVersion, "chainId", dom.ChainID)
	}
	return nil
}

type httpOps struct {
	dao      *DAO
	exporter *KeyPair
}

type emptyIn struct{}

// HealthOut reports HIP-1352 governance service status.
type HealthOut struct {
	OK                bool   `json:"ok"`
	Protocol          string `json:"protocol"`
	VerificationClass string `json:"verificationClass"`
	ChainID           uint64 `json:"chainId"`
	CurrentEpoch      uint64 `json:"currentEpoch"`
	StateRoot         string `json:"stateRoot"`
	HanzoAdminBypass  bool   `json:"hanzoAdminBypass"`
}

// ProposalsOut wraps a sorted list of governance proposals.
type ProposalsOut struct {
	Proposals []Proposal `json:"proposals"`
}

// ProposalIDIn extracts the :id path parameter.
type ProposalIDIn struct {
	ID string `path:"id"`
}

// RecordsOut wraps the hash-chained governance record log.
type RecordsOut struct {
	Count   int           `json:"count"`
	Records []RecordEvent `json:"records"`
}

// ReplayIn provides genesis + record log for deterministic verification.
type ReplayIn struct {
	Genesis GenesisState  `json:"genesis"`
	Records []RecordEvent `json:"records"`
}

// ReplayOut reports deterministic replay verification status.
type ReplayOut struct {
	Verified  bool   `json:"verified"`
	StateRoot string `json:"stateRoot"`
	Records   int    `json:"records"`
}

// VerifyForkOut reports offline fork bundle verification status.
type VerifyForkOut struct {
	Verified  bool   `json:"verified"`
	StateRoot string `json:"stateRoot"`
	ChainID   uint64 `json:"chainId"`
}

func mapError(err error) error {
	switch {
	case errors.Is(err, ErrProposalNotFound):
		return zip.Errorf(http.StatusNotFound, "%s", err.Error())
	case errors.Is(err, ErrInvalidSignature), errors.Is(err, ErrUnauthorizedGuardian), errors.Is(err, ErrAdminOverrideForbidden):
		return zip.Errorf(http.StatusForbidden, "%s", err.Error())
	case errors.Is(err, ErrAlreadyVoted), errors.Is(err, ErrAlreadyExecuted), errors.Is(err, ErrProposalExists), errors.Is(err, ErrTimelockNotReady), errors.Is(err, ErrTimelockExpired):
		return zip.Errorf(http.StatusConflict, "%s", err.Error())
	case errors.Is(err, ErrReplayTampered), errors.Is(err, ErrForkInvalid):
		return zip.Errorf(http.StatusUnprocessableEntity, "%s", err.Error())
	default:
		return zip.Errorf(http.StatusBadRequest, "%s", err.Error())
	}
}

func (o httpOps) health(_ context.Context, _ *emptyIn) (*HealthOut, error) {
	snap := o.dao.Snapshot()
	return &HealthOut{
		OK:                true,
		Protocol:          ProtocolVersion,
		VerificationClass: VerificationClass,
		ChainID:           snap.Domain.ChainID,
		CurrentEpoch:      snap.CurrentEpoch,
		StateRoot:         snap.StateRoot,
		HanzoAdminBypass:  false,
	}, nil
}

func (o httpOps) state(_ context.Context, _ *emptyIn) (*StateSnapshot, error) {
	snap := o.dao.Snapshot()
	return &snap, nil
}

func (o httpOps) listProposals(_ context.Context, _ *emptyIn) (*ProposalsOut, error) {
	return &ProposalsOut{Proposals: o.dao.Proposals()}, nil
}

func (o httpOps) getProposal(_ context.Context, in *ProposalIDIn) (*Proposal, error) {
	p, err := o.dao.Proposal(in.ID)
	if err != nil {
		return nil, mapError(err)
	}
	return p, nil
}

func (o httpOps) propose(_ context.Context, in *ProposalRequest) (*Proposal, error) {
	p, err := o.dao.Propose(*in)
	if err != nil {
		return nil, mapError(err)
	}
	return p, nil
}

func (o httpOps) vote(_ context.Context, in *SignedBallot) (*VoteReceipt, error) {
	rec, err := o.dao.CastVote(*in)
	if err != nil {
		return nil, mapError(err)
	}
	return rec, nil
}

func (o httpOps) queue(_ context.Context, in *ProposalIDIn) (*Proposal, error) {
	p, err := o.dao.Queue(in.ID)
	if err != nil {
		return nil, mapError(err)
	}
	return p, nil
}

func (o httpOps) execute(_ context.Context, in *ProposalIDIn) (*Proposal, error) {
	p, err := o.dao.Execute(in.ID)
	if err != nil {
		return nil, mapError(err)
	}
	return p, nil
}

func (o httpOps) emergencyPause(_ context.Context, in *EmergencyPauseRequest) (*PauseState, error) {
	ps, err := o.dao.EmergencyPause(*in)
	if err != nil {
		return nil, mapError(err)
	}
	return ps, nil
}

func (o httpOps) records(_ context.Context, _ *emptyIn) (*RecordsOut, error) {
	recs := o.dao.Records()
	return &RecordsOut{Count: len(recs), Records: recs}, nil
}

func (o httpOps) replay(_ context.Context, in *ReplayIn) (*ReplayOut, error) {
	replayed, err := VerifyAndReplay(in.Genesis, in.Records)
	if err != nil {
		return nil, mapError(err)
	}
	return &ReplayOut{
		Verified:  true,
		StateRoot: replayed.Snapshot().StateRoot,
		Records:   len(in.Records),
	}, nil
}

func (o httpOps) exportFork(_ context.Context, _ *emptyIn) (*ForkBundle, error) {
	if o.exporter == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "governance: exporter key not configured")
	}
	bundle, err := o.dao.ExportForkBundle(o.exporter)
	if err != nil {
		return nil, mapError(err)
	}
	return bundle, nil
}

func (o httpOps) verifyFork(_ context.Context, in *ForkBundle) (*VerifyForkOut, error) {
	replayed, err := VerifyForkBundleOffline(in)
	if err != nil {
		return nil, mapError(err)
	}
	return &VerifyForkOut{
		Verified:  true,
		StateRoot: replayed.Snapshot().StateRoot,
		ChainID:   in.SourceDomain.ChainID,
	}, nil
}
