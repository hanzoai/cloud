// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package o11y

import (
	"context"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hanzo.ai/cloud/sdk/env"
	o11yerrors "hanzo.ai/o11y/pkg/errors"
	"hanzo.ai/o11y/pkg/query-service/rules"
	"hanzo.ai/o11y/pkg/types/ruletypes"
)

const (
	// o11yRulerLeaderEnv enables coord-backed single-leader gating for o11y
	// PromQL and threshold alert rule evaluation so multi-replica cloud pods
	// never redundantly evaluate the same alert rules every minute.
	// A deployment with multiple writers must always fence evaluations.
	o11yRulerLeaderEnv = "CLOUD_O11Y_RULER_LEADER"

	// o11yRulerLeaseKey is the deployment-wide coord lease key shared by all
	// o11y replicas for rule evaluation leadership (beside "o11y:probes").
	o11yRulerLeaseKey = "o11y:ruler"

	rulerTaskFileSuffix = "webAppEditor"
)

// rulerLeaderGated reports whether embedded o11y rule evaluation ticks must be
// gated behind the "o11y:ruler" coord leader lease.
func rulerLeaderGated(peered bool) bool {
	if peered {
		return true
	}
	if strings.TrimSpace(os.Getenv(o11yRulerLeaderEnv)) != "" {
		return env.Bool(o11yRulerLeaderEnv, false)
	}
	return env.Stateless()
}

// rulerGate is the narrow leader-fence contract satisfied by *coord.Leader.
type rulerGate interface {
	Do(ctx context.Context, pass func(context.Context)) error
}

// newLeaderPrepareTaskFunc returns a rules.Manager PrepareTaskFunc that builds
// the canonical threshold / PromQL rule task and wraps its periodic evaluation
// loop so strictly the single replica holding gate executes each rule tick.
func newLeaderPrepareTaskFunc(gate rulerGate) func(rules.PrepareTaskOptions) (rules.Task, error) {
	return func(opts rules.PrepareTaskOptions) (rules.Task, error) {
		inner, freq, err := prepareDefaultRuleTask(opts)
		if err != nil {
			return nil, err
		}
		return newLeaderGatedTask(inner, freq, gate), nil
	}
}

func prepareDefaultRuleTask(opts rules.PrepareTaskOptions) (rules.Task, time.Duration, error) {
	ruleID := rules.RuleIDFromTaskName(opts.TaskName)
	evaluation, err := opts.Rule.Evaluation.GetEvaluation()
	if err != nil {
		return nil, 0, o11yerrors.NewInvalidInputf(o11yerrors.CodeInvalidInput, "evaluation is invalid: %v", err)
	}
	freq := evaluation.GetFrequency().Duration()
	if freq <= 0 {
		freq = rules.DefaultFrequency
	}

	switch opts.Rule.RuleType {
	case ruletypes.RuleTypeThreshold:
		tr, err := rules.NewThresholdRule(
			ruleID,
			opts.OrgID,
			opts.Rule,
			opts.Querier,
			opts.Logger,
			opts.ManagerOpts.Alertmanager.Config().ExternalURL,
			rules.WithEvalDelay(opts.ManagerOpts.EvalDelay),
			rules.WithSQLStore(opts.SQLStore),
			rules.WithQueryParser(opts.ManagerOpts.QueryParser),
			rules.WithMetadataStore(opts.ManagerOpts.MetadataStore),
			rules.WithRuleStateHistoryModule(opts.ManagerOpts.RuleStateHistoryModule),
		)
		if err != nil {
			return nil, 0, err
		}
		return rules.NewRuleTask(opts.TaskName, rulerTaskFileSuffix, freq, []rules.Rule{tr}, opts.ManagerOpts, opts.NotifyFunc), freq, nil

	case ruletypes.RuleTypeProm:
		pr, err := rules.NewPromRule(
			ruleID,
			opts.OrgID,
			opts.Rule,
			opts.Logger,
			opts.ManagerOpts.Prometheus,
			opts.ManagerOpts.Alertmanager.Config().ExternalURL,
			rules.WithSQLStore(opts.SQLStore),
			rules.WithQueryParser(opts.ManagerOpts.QueryParser),
			rules.WithMetadataStore(opts.ManagerOpts.MetadataStore),
			rules.WithRuleStateHistoryModule(opts.ManagerOpts.RuleStateHistoryModule),
		)
		if err != nil {
			return nil, 0, err
		}
		return rules.NewPromRuleTask(opts.TaskName, rulerTaskFileSuffix, freq, []rules.Rule{pr}, opts.ManagerOpts, opts.NotifyFunc), freq, nil

	default:
		return nil, 0, o11yerrors.NewInvalidInputf(
			o11yerrors.CodeInvalidInput,
			"unsupported rule type %s. Supported types: %s, %s",
			opts.Rule.RuleType, ruletypes.RuleTypeProm, ruletypes.RuleTypeThreshold,
		)
	}
}

// leaderGatedTask wraps a rules.Task so its periodic Run loop and Eval calls
// execute strictly when this replica holds the cluster ruler lease. Metadata
// and rule CRUD remain available on every replica via rules.Manager.
type leaderGatedTask struct {
	inner rules.Task
	freq  time.Duration
	gate  rulerGate

	paused atomic.Bool

	mu         sync.Mutex
	running    bool
	stopped    bool
	stopOnce   sync.Once
	done       chan struct{}
	terminated chan struct{}
}

func newLeaderGatedTask(inner rules.Task, freq time.Duration, gate rulerGate) *leaderGatedTask {
	if freq <= 0 {
		freq = rules.DefaultFrequency
	}
	return &leaderGatedTask{
		inner:      inner,
		freq:       freq,
		gate:       gate,
		done:       make(chan struct{}),
		terminated: make(chan struct{}),
	}
}

func (t *leaderGatedTask) Name() string          { return t.inner.Name() }
func (t *leaderGatedTask) Key() string           { return t.inner.Key() }
func (t *leaderGatedTask) Type() rules.TaskType  { return t.inner.Type() }
func (t *leaderGatedTask) Rules() []rules.Rule   { return t.inner.Rules() }

func (t *leaderGatedTask) CopyState(from rules.Task) error {
	if lt, ok := from.(*leaderGatedTask); ok {
		from = lt.inner
	}
	return t.inner.CopyState(from)
}

func (t *leaderGatedTask) Pause(b bool) {
	t.paused.Store(b)
	t.inner.Pause(b)
}

func (t *leaderGatedTask) Eval(ctx context.Context, ts time.Time) {
	if t.gate == nil {
		t.inner.Eval(ctx, ts)
		return
	}
	_ = t.gate.Do(ctx, func(lctx context.Context) {
		t.inner.Eval(lctx, ts)
	})
}

func (t *leaderGatedTask) nextEvalTimestamp(now time.Time) time.Time {
	if slotted, ok := t.inner.(interface{ EvalTimestamp(int64) time.Time }); ok {
		return slotted.EvalTimestamp(now.UnixNano()).Add(t.freq)
	}
	return now.Add(t.freq)
}

func (t *leaderGatedTask) Run(ctx context.Context) {
	t.mu.Lock()
	if t.stopped {
		t.mu.Unlock()
		close(t.terminated)
		return
	}
	t.running = true
	t.mu.Unlock()
	defer close(t.terminated)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-t.done:
			cancel()
		case <-runCtx.Done():
		}
	}()

	evalTimestamp := t.nextEvalTimestamp(time.Now())
	timer := time.NewTimer(time.Until(evalTimestamp))
	select {
	case <-timer.C:
	case <-runCtx.Done():
		timer.Stop()
		return
	}

	ctxWithOrigin := rules.NewQueryOriginContext(runCtx, map[string]any{
		"ruleGroup": map[string]string{
			"name": t.inner.Name(),
		},
	})

	iter := func(ts time.Time) {
		if t.paused.Load() {
			return
		}
		t.Eval(ctxWithOrigin, ts)
	}

	tick := time.NewTicker(t.freq)
	defer tick.Stop()

	iter(evalTimestamp)

	for {
		select {
		case <-runCtx.Done():
			return
		case <-tick.C:
			missed := (time.Since(evalTimestamp) / t.freq) - 1
			if missed < 0 {
				missed = 0
			}
			evalTimestamp = evalTimestamp.Add((missed + 1) * t.freq)
			iter(evalTimestamp)
		}
	}
}

func (t *leaderGatedTask) Stop() {
	t.mu.Lock()
	t.stopped = true
	t.stopOnce.Do(func() { close(t.done) })
	running := t.running
	t.mu.Unlock()
	if running {
		<-t.terminated
	}
}
