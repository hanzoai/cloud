package platform

// Runner history feeds placement (capacity.go). The shared pod watch supplies
// confirmed OOMs. A terminal Pod has no CPU or memory high-water measurements,
// so an ordinary exit never replaces previous measurements with a guess.

import (
	"context"
	"fmt"
	"time"

	"hanzo.ai/cloud/sdk"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	usageKept          = 200
	workloadAnnotation = "hanzo.ai/workload"
	orgAnnotation      = "hanzo.ai/org"
	archAnnotation     = "hanzo.ai/arch"
)

// recordRunnerUsage consumes a terminal pod from the runner namespace. Replayed
// events and initial lists use the same idempotent (org, pod) history row.
func recordRunnerUsage(s *cloud.Service[state], ctx context.Context, pod *unstructured.Unstructured) error {
	if pod == nil || pod.GetName() == "" {
		return nil
	}
	phase, _, _ := unstructured.NestedString(pod.Object, "status", "phase")
	if phase != "Failed" && phase != "Succeeded" {
		return nil
	}
	labels, a := pod.GetLabels(), pod.GetAnnotations()
	org, work, arch := a[orgAnnotation], a[workloadAnnotation], a[archAnnotation]
	if labels["hanzo.ai/runner"] == "" || org == "" || labels[orgAnnotation] != org || work == "" || arch == "" {
		return nil
	}
	held, at := killedAt(pod.Object)
	if held.mem <= 0 {
		return nil
	}
	// Relisting an old pod must not renew its history window.
	if at.IsZero() {
		at = pod.GetCreationTimestamp().Time
	}
	if at.IsZero() || at.Before(time.Now().Add(-historyAge)) {
		return nil
	}
	// The admitted CPU request is the sizing fallback for both CPU fields.
	// The memory limit is a lower bound for the next placement.
	return s.State.store.recordRun(ctx, record{
		org: org, workload: work, arch: arch, pod: pod.GetName(),
		cpu: held.cpu, cpuPeak: held.cpu, mem: held.mem,
	}, at)
}

// killedAt reads only the runner's kubelet status and admitted resources. Exit
// 137 alone can also be preemption or a deadline. Neither VM overhead nor a
// broker's resources belong to the runner's memory limit.
func killedAt(pod map[string]any) (amount, time.Time) {
	statuses, _, _ := unstructured.NestedSlice(pod, "status", "containerStatuses")
	for _, st := range statuses {
		m, _ := st.(map[string]any)
		if m["name"] != "runner" {
			continue
		}
		for _, state := range []string{"state", "lastState"} {
			reason, _, _ := unstructured.NestedString(m, state, "terminated", "reason")
			if reason != "OOMKilled" {
				continue
			}
			end, _, _ := unstructured.NestedString(m, state, "terminated", "finishedAt")
			at, _ := time.Parse(time.RFC3339, end)
			containers, _, _ := unstructured.NestedSlice(pod, "spec", "containers")
			for _, c := range containers {
				container, _ := c.(map[string]any)
				if container["name"] == "runner" {
					req, _, _ := unstructured.NestedMap(container, "resources", "requests")
					lim, _, _ := unstructured.NestedMap(container, "resources", "limits")
					return amount{cpu: read(req, 0).cpu, mem: read(lim, 0).mem}, at
				}
			}
		}
	}
	return amount{}, time.Time{}
}

// record is a measured run or the resource bounds of a confirmed memory kill.
type record struct {
	org, workload, arch, pod string
	cpu, cpuPeak, mem        int64
	samples                  int64
}

// recordRun keeps one finished runner's usage, once per pod, and lets its
// workload's runs past the newest usageKept go.
func (s *Store) recordRun(ctx context.Context, r record, at time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record runner usage: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO platform_runner_usage (org,pod,workload,arch,cpu,cpu_peak,memory,ended_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT DO NOTHING`,
		r.org, r.pod, r.workload, r.arch, r.cpu, r.cpuPeak, r.mem, at.Unix()); err != nil {
		return fmt.Errorf("record runner usage: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM platform_runner_usage WHERE org=$1 AND workload=$2 AND arch=$3 AND pod NOT IN (
		   SELECT pod FROM platform_runner_usage WHERE org=$4 AND workload=$5 AND arch=$6 ORDER BY ended_at DESC, pod DESC LIMIT $7)`,
		r.org, r.workload, r.arch, r.org, r.workload, r.arch, usageKept); err != nil {
		return fmt.Errorf("record runner usage: %w", err)
	}
	return tx.Commit()
}

// runs is a workload's newest n finished runs on one architecture that ended
// at or after since, newest first.
func (s *Store) runs(ctx context.Context, org, workload, arch string, n int, since time.Time) ([]run, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT cpu, cpu_peak, memory FROM platform_runner_usage WHERE org=$1 AND workload=$2 AND arch=$3 AND ended_at >= $4 ORDER BY ended_at DESC, pod DESC LIMIT $5`,
		org, workload, arch, since.Unix(), n)
	if err != nil {
		return nil, fmt.Errorf("runner usage: %w", err)
	}
	defer rows.Close()
	var out []run
	for rows.Next() {
		var r run
		if err := rows.Scan(&r.cpu, &r.peak, &r.mem); err != nil {
			return nil, fmt.Errorf("runner usage: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
