package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/k8s"
	"hanzo.ai/cloud/sdk"
	mintid "hanzo.ai/cloud/sdk/mint"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"zap-proto.io/zip"
)

// job.go — a queued Factory workflow job becomes one ephemeral ci-worker-* runner.
//
// Hanzo Factory delivers a webhook when a workflow job is queued, and that one
// delivery becomes one Job here: a runner that registers for that job, takes it,
// and exits. Capacity is therefore the cluster's, not a fixed pool's, and an
// idle fleet costs nothing. Deferred Factory jobs are resumed by the queue loop
// (queue.go) as cluster capacity frees.
//
// Platform holds the cluster and launches every Factory runner under its org's
// own IAM runner credential, mounted only in the pod's broker sidecar (broker.go).

const (
	// runnerImageEnv is an optional cluster-manifest image pin when no live
	// admin.hanzo.ai platform setting overrides RunnerImage. When unset,
	// SANDBOX_IMAGE (unified Native Hanzo OS Runner) or defaultRunnerImage is used.
	runnerImageEnv   = "RUNNER_IMAGE"
	sandboxImageEnv  = "SANDBOX_IMAGE"
	buildCacheURLEnv = "BUILD_CACHE_URL"
	goCacheProgEnv   = "GOCACHEPROG"
	// The runner image may live on either registry, so the Job carries both.
	ghcrPullSecret = "ghcr-secret"
	ociPullSecret  = "oci-hanzo-ai"
	// runnerPriorityClass ranks a runner below every serving workload, so a
	// build waits for capacity rather than taking it from a customer.
	runnerPriorityClass = "hanzo-ci"
	// deployPriorityClass is a platform job whose labels say deploy
	// (deploy-linux-amd64): a site going live. It is still below every serving
	// workload, and above every other runner, so it is placed first when a node
	// frees and may evict a test shard for one (universe infra/k8s/priority).
	deployPriorityClass = "hanzo-deploy"
	deployPart          = "deploy"
	// deployOrg is the one org whose jobs may take deployPriorityClass: the
	// reserved SuperAdmin org (owner == "admin"). A label is the job author's to
	// write, and the class preempts every other runner.
	deployOrg = "admin"
	// runnerDeadline bounds one job in seconds: three hours, the limit the
	// runner holds (act_runner's default) and Hanzo Factory holds ([actions]
	// ENDLESS_TASK_TIMEOUT in universe's hanzo-git values). A job past it is
	// dead, and the pod goes with it. cloud's gate, the longest job, runs 1h40m
	// on a node of its own.
	runnerDeadline = int64(3 * 60 * 60)
	// Allow a single job claim to finish under load before the VM exits.
	// Production Factory post_runner_task RPCs can reach 25-30s during DB
	// replication or compaction spikes; 90s prevents premature claim timeouts.
	runnerFetchTimeout = "90s"
	// runnerTTL keeps a finished Job for its log, then lets it go.
	runnerTTL = int64(600)
	// cleanupTimeout bounds the delete of a Job a launch made and could not
	// finish, which runs past the launch's own context.
	cleanupTimeout = 30 * time.Second
)

// safeLabel is what a runner label or a repository segment may be. It is an
// INPUT guard — it keeps anything a provider sends from reaching a shell or a
// Job name unquoted — and it deliberately admits `_`, because a repository may
// carry one and refusing the repo is not ours to do.
//
// It is NOT the Kubernetes alphabet, which is the mistake the old comment here
// invited by calling it "the same alphabet a hostname allows": a hostname has no
// underscore, and neither does an object name. Composing a name straight from
// this alphabet produced `ci-worker-hanzoai_extension-3903`, which the API
// server refuses outright — so every repository with `_` in its name could never
// launch a runner and 500'd its webhook. [cloud.RunnerName] maps the repository
// onto the object alphabet — mapping rather than refusing, because the name is an
// ADDRESS this code chooses, and the job id that follows keeps it unique.
var safeLabel = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// safeSegment is a name that is one segment of a path: a label that is neither `.` nor `..`. An org
// is a segment of the path its runner credential is read from, and a repository of the Job's, so a
// name that climbs out of its segment is refused where it is read.
func safeSegment(s string) bool { return safeLabel.MatchString(s) && s != "." && s != ".." }

// forgeRunnerLabels maps the labels a Factory workflow job requested to the
// `<label>:host` entries the ephemeral Kata runner advertises. Standard Ubuntu
// 24.04 / Linux amd64 jobs (`linux-amd64`, `ubuntu-24.04`, `ubuntu-latest`,
// without an explicit `arm64`/`aarch64` label) advertise all three standard
// Ubuntu 24.04 labels out of the box so workflows targeting
// `runs-on: ubuntu-24.04` or `ubuntu-latest` match ephemeral Kata runners
// cleanly without retired static runners or env-var configuration.
// Specialized labels (build, deploy, arm64, gpu) stay scoped to what was asked.
func forgeRunnerLabels(requested []string) []string {
	var out []string
	seen := make(map[string]bool, len(requested)+3)
	add := func(label string) {
		entry := label + ":host"
		key := strings.ToLower(entry)
		if !seen[key] {
			seen[key] = true
			out = append(out, entry)
		}
	}
	standardUbuntu := false
	explicitArm64 := false
	for _, l := range requested {
		add(l)
		norm := strings.ToLower(strings.TrimSpace(l))
		switch norm {
		case "linux-amd64", "ubuntu-24.04", "ubuntu-latest":
			standardUbuntu = true
		}
		for part := range strings.SplitSeq(norm, "-") {
			if part == "arm64" || part == "aarch64" {
				explicitArm64 = true
			}
		}
	}
	if standardUbuntu && !explicitArm64 {
		add("linux-amd64")
		add("ubuntu-24.04")
		add("ubuntu-latest")
	}
	return out
}

// runnerNode is the architecture a job's labels name, amd64 or arm64.
// Standard Ubuntu labels (`ubuntu-24.04`, `ubuntu-latest`) default to amd64 —
// matching forgeRunnerLabels, which advertises `linux-amd64:host` alongside
// them — unless an explicit architecture label (e.g. `linux-arm64`, `arm64`)
// is present. A job that names none runs on either node. macOS and Windows
// have no node here and are refused ([cloud.Podless]). Labels are read in any
// case, as GitHub matches them: its own runners answer to X64 and ARM64.
func runnerNode(labels []string) (string, error) {
	arch := ""
	defaultAMD64 := false
	for _, l := range labels {
		if isSizingLabel(l) {
			continue
		}
		if cloud.Podless(l) {
			return "", fmt.Errorf("runner: label %q names a platform with no node in this cluster", l)
		}
		norm := strings.ToLower(strings.TrimSpace(l))
		if norm == "ubuntu-24.04" || norm == "ubuntu-latest" {
			defaultAMD64 = true
		}
		for part := range strings.SplitSeq(norm, "-") {
			switch part {
			case "arm64", "aarch64":
				arch = "arm64"
			case "amd64", "x64", "x86_64":
				arch = "amd64"
			}
		}
	}
	if arch == "" && defaultAMD64 {
		arch = "amd64"
	}
	return arch, nil
}

// runnerPriority is the priority class of org's job with these labels: a
// platform deploy job's above every other runner, every other job's hanzo-ci. A
// deploy part is read as the architecture is, a part between hyphens in any
// case, and only for deployOrg.
func runnerPriority(org string, labels []string) string {
	if org != deployOrg {
		return runnerPriorityClass
	}
	for _, l := range labels {
		for part := range strings.SplitSeq(strings.ToLower(l), "-") {
			if part == deployPart {
				return deployPriorityClass
			}
		}
	}
	return runnerPriorityClass
}

// errRunnerLocalMode reports that the process is running locally (outside a
// Kubernetes cluster) with no RunnerNamespace configured in live platform settings.
var errRunnerLocalMode = errors.New("runner: local execution mode (not in a Kubernetes cluster and no runnerNamespace configured)")

// runnerNamespace resolves the Kubernetes namespace for ephemeral CI runner
// Jobs without requiring any operational environment variable:
//   - live admin.hanzo.ai PlatformSettings.RunnerNamespace when set in hanzo-sql,
//   - "hanzo-ci" automatically when running in a Kubernetes cluster
//     (KUBERNETES_SERVICE_HOST present),
//   - errRunnerLocalMode when running locally outside Kubernetes.
func runnerNamespace(ctx context.Context, s *cloud.Service[state]) (string, error) {
	cfg, _, _, err := effectivePlatformSettings(ctx, s)
	if err != nil {
		return "", fmt.Errorf("runner namespace: %w", err)
	}
	return cfg.runnerNamespace()
}

func (cfg PlatformSettings) runnerNamespace() (string, error) {
	if cfg.RunnerNamespace == "" {
		return "", errRunnerLocalMode
	}
	return cfg.RunnerNamespace, nil
}

// exposeJob publishes the launcher on the plane, for the process that verified
// a delivery when platform is not the one that received it.
func exposeJob() {
	cloud.Plane().Post("/platform/job",
		func(ctx context.Context, in *client.JobIn) (*client.Launched, error) {
			who := cloud.Who(ctx)
			if who.Org == "" {
				return nil, zip.ErrForbidden("platform job: org required")
			}
			s := mounted
			if s == nil {
				return nil, zip.Errorf(503, "platform job: platform not mounted")
			}
			name, err := launch(s, ctx, cloud.JobEvent{
				Org: who.Org, Provider: in.Provider, Repo: in.Repo, ID: in.ID,
				Labels: in.Labels, URL: in.URL, Token: in.Token, Try: in.Try,
			})
			if err != nil {
				// The Factory webhook translates 429 into an acknowledgement of queued work.
				if errors.Is(err, cloud.ErrRunnerCapacity) {
					return nil, zip.Errorf(429, "platform job: %v", err)
				}
				// A job the Factory pairs no runner for is not started now or later: 422.
				if errors.Is(err, cloud.ErrRunnerRefused) {
					return nil, zip.Errorf(422, "platform job: %v", err)
				}
				return nil, err
			}
			return &client.Launched{Job: name}, nil
		},
		zip.WithOperationID(client.PlatformJob),
		zip.WithSummary("Run one queued workflow job on a runner that lives for it"))
}

// createRunnerSecret writes the credential Secret BEFORE its Job is created so
// kubelet never races MountVolume.SetUp for volume "iam-credential" against a
// not-yet-created Secret ("secret ... not found", "object ... not registered",
// or "failed to sync secret cache"). bindRunnerSecretOwner attaches the Job's
// ownerReference as soon as Job.Create returns the Job's UID. The name is the
// Job's own (registrationName), so a former runner's Secret the garbage
// collector has not reached yet is never this one.
func createRunnerSecret(ctx context.Context, k *k8sClient, ns, name, jobName, token string) error {
	secret := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":      name,
			"namespace": ns,
			"labels": map[string]any{
				"hanzo.ai/managed-by": "platform",
				"hanzo.ai/runner-job": jobName,
			},
		},
		"type":       "Opaque",
		"stringData": map[string]any{"token": token},
	}}
	if _, err := k.dyn.Resource(secretsGVR).Namespace(ns).Create(ctx, secret, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("runner: registration secret: %w", err)
	}
	return nil
}

// deleteRunnerSecret deletes a pre-created registration Secret when Job
// creation fails, ignoring NotFound.
func deleteRunnerSecret(ctx context.Context, k *k8sClient, ns, name string) error {
	if err := k.dyn.Resource(secretsGVR).Namespace(ns).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

// bindRunnerSecretOwner attaches the Job's ownerReference onto its pre-created
// registration Secret so Kubernetes garbage-collects the Secret with its Job.
// blockOwnerDeletion is false because Kubernetes OwnerReferencesPermissionEnforcement
// rejects blockOwnerDeletion=true unless the caller also holds update on
// batch/jobs/finalizers; controller=true with blockOwnerDeletion=false still
// cascade-deletes the Secret when the owning Job is deleted.
// It runs on a detached timeout so caller context cancellation right after
// Job.Create cannot leave an unowned Secret, and retries transient API errors.
func bindRunnerSecretOwner(ctx context.Context, k *k8sClient, ns, name string, job *unstructured.Unstructured) error {
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"ownerReferences": []any{map[string]any{
				"apiVersion":         "batch/v1",
				"kind":               "Job",
				"name":               job.GetName(),
				"uid":                string(job.GetUID()),
				"controller":         true,
				"blockOwnerDeletion": false,
			}},
		},
	})
	if err != nil {
		return fmt.Errorf("runner: registration secret owner patch: %w", err)
	}
	octx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	var lastErr error
	for attempt := range 3 {
		if attempt > 0 {
			select {
			case <-octx.Done():
				return fmt.Errorf("runner: registration secret owner patch: %w", octx.Err())
			case <-time.After(time.Duration(attempt) * 100 * time.Millisecond):
			}
		}
		_, err = k.dyn.Resource(secretsGVR).Namespace(ns).Patch(octx, name, types.MergePatchType, patch, metav1.PatchOptions{})
		if err == nil {
			return nil
		}
		if apierrors.IsForbidden(err) || apierrors.IsNotFound(err) {
			return err
		}
		lastErr = err
	}
	return fmt.Errorf("runner: registration secret owner patch: %w", lastErr)
}

// runnerSecretName returns the ephemeral registration Secret mounted as
// "iam-credential" by a platform-managed runner Job, or "" for any other Job.
func runnerSecretName(job *unstructured.Unstructured) string {
	if job == nil {
		return ""
	}
	labels := job.GetLabels()
	if labels["hanzo.ai/managed-by"] != "platform" || labels["hanzo.ai/runner"] == "" {
		return ""
	}
	vols, _, _ := unstructured.NestedSlice(job.Object, "spec", "template", "spec", "volumes")
	for _, raw := range vols {
		v, _ := raw.(map[string]any)
		if v["name"] != "iam-credential" {
			continue
		}
		if name, ok, _ := unstructured.NestedString(v, "secret", "secretName"); ok {
			return name
		}
	}
	return ""
}

// cleanupRunnerSecret deletes a runner Job's ephemeral registration Secret on a
// detached timeout, ignoring NotFound. Called on terminal Job transitions and
// Job reaping so Secrets never leak even if secrets/patch was forbidden at launch.
func cleanupRunnerSecret(ctx context.Context, k *k8sClient, ns string, job *unstructured.Unstructured) error {
	secret := runnerSecretName(job)
	if secret == "" || k == nil || k.ready() != nil {
		return nil
	}
	if ns == "" {
		ns = job.GetNamespace()
	}
	if ns == "" {
		return nil
	}
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	return deleteRunnerSecret(dctx, k, ns, secret)
}

// registrationName is the name of runner Job name's registration Secret: the
// Job's name and a random part, one Secret to one Job.
func registrationName(name string) string { return strings.ReplaceAll(mintid.ID(name), "_", "-") }

// forgeURL is where a Factory runner registers: the Factory this deployment dials (forgeHost, from
// factory.Host), never an address that came with a job.
func forgeURL() (string, error) {
	if forgeHost == "" || strings.Contains(forgeHost, "/") {
		return "", fmt.Errorf("runner: no Factory host to register with")
	}
	return "https://" + forgeHost, nil
}

const runnerLaunchSubject = "platform:runner:launch"

type runnerLaunchReply struct {
	Name     string `json:"name,omitempty"`
	Err      string `json:"err,omitempty"`
	Capacity bool   `json:"capacity,omitempty"`
	Refused  bool   `json:"refused,omitempty"`
}

func marshalLaunchReply(name string, err error) []byte {
	rep := runnerLaunchReply{Name: name}
	if err != nil {
		rep.Err = err.Error()
		rep.Capacity = errors.Is(err, cloud.ErrRunnerCapacity)
		rep.Refused = errors.Is(err, cloud.ErrRunnerRefused)
	}
	b, _ := json.Marshal(rep)
	return b
}

func unmarshalLaunchReply(b []byte) (string, error) {
	var rep runnerLaunchReply
	if err := json.Unmarshal(b, &rep); err != nil {
		return "", fmt.Errorf("runner launch forward: decode reply: %w", err)
	}
	if rep.Err == "" {
		return rep.Name, nil
	}
	switch {
	case rep.Capacity:
		return "", fmt.Errorf("%w: %s", cloud.ErrRunnerCapacity, rep.Err)
	case rep.Refused:
		return "", fmt.Errorf("%w: %s", cloud.ErrRunnerRefused, rep.Err)
	default:
		return "", errors.New(rep.Err)
	}
}

// serveRunnerLaunch answers forwarded runner launches and pending-job evictions
// on the replica that holds queueLease. Non-leader replicas return yes=false so
// the leader answers alone, eliminating the 2/3 drop rate when Factory webhooks
// land on non-leader pods.
func serveRunnerLaunch(s *cloud.Service[state]) func() {
	if s == nil || s.Coord == nil {
		return func() {}
	}
	unsubLaunch := s.Coord.Serve(runnerLaunchSubject, func(ctx context.Context, _ string, body []byte) ([]byte, bool) {
		if s.Coord.Lead(queueLease).Hold(ctx) != nil {
			return nil, false
		}
		var ev cloud.JobEvent
		if err := json.Unmarshal(body, &ev); err != nil {
			return marshalLaunchReply("", fmt.Errorf("runner launch forward: decode event: %w", err)), true
		}
		name, err := launchLocal(s, ctx, ev)
		return marshalLaunchReply(name, err), true
	})
	unsubEvict := s.Coord.Serve(runnerEvictSubject, func(ctx context.Context, _ string, body []byte) ([]byte, bool) {
		if s.Coord.Lead(queueLease).Hold(ctx) != nil {
			return nil, false
		}
		var ev cloud.JobEvent
		if err := json.Unmarshal(body, &ev); err == nil && ev.Repo != "" && ev.ID > 0 {
			retireJob(s, ctx, ev)
		}
		return []byte("ok"), true
	})
	return func() {
		unsubLaunch()
		unsubEvict()
	}
}

func forwardRunnerLaunch(s *cloud.Service[state], ctx context.Context, ev cloud.JobEvent) (string, error, bool) {
	if s == nil || s.Coord == nil {
		return "", nil, false
	}
	body, err := json.Marshal(ev)
	if err != nil {
		return "", err, true
	}
	ans, ok, err := s.Coord.Call(ctx, runnerLaunchSubject, body)
	if err != nil || !ok {
		return "", nil, false
	}
	name, rerr := unmarshalLaunchReply(ans.Body)
	return name, rerr, true
}

// launch creates the Job for one queued workflow job and answers its name.
// When this replica does not hold queueLease, it forwards the launch to the
// leader over Coord.Call so Forge deliveries landing on any replica launch
// immediately while preserving single-writer capacity admission.
func launch(s *cloud.Service[state], ctx context.Context, ev cloud.JobEvent) (string, error) {
	if s != nil && s.Coord != nil && s.Coord.Lead(queueLease).Hold(ctx) != nil {
		if name, err, handled := forwardRunnerLaunch(s, ctx, ev); handled {
			return name, err
		}
	}
	return launchLocal(s, ctx, ev)
}

// A placement failure is useful to the local scheduler, but only a retained
// Factory job may carry the capacity signal that acknowledges its webhook.
type unqueuedJob struct{ error }

func (e unqueuedJob) Is(target error) bool {
	return target != cloud.ErrRunnerCapacity && errors.Is(e.error, target)
}

// A settings outage affects every pool. Only a successful read can establish
// a permanent policy refusal and retire a pending job.
var errRunnerSettings = errors.New("runner settings")

// launchLocal executes runner admission and Job creation on this replica.
func launchLocal(s *cloud.Service[state], ctx context.Context, ev cloud.JobEvent) (string, error) {
	// Pairing, image and namespace must come from the same operator revision.
	cfg, _, _, err := effectivePlatformSettings(ctx, s)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errRunnerSettings, err)
	}
	if !forgeProvider(ev.Provider) {
		return "", fmt.Errorf("runner: unknown provider %q", ev.Provider)
	}
	ev.Provider = "factory"
	owner, repo, ok := strings.Cut(ev.Repo, "/")
	if err := cfg.runnerPaired(ev.Org, owner); err != nil {
		if firstRefusal(ev.Org, owner) {
			s.Log.Warn("Factory runner refused: no pair", "org", ev.Org, "namespace", owner, "err", err)
		}
		return "", err
	}
	k := s.State.k8s
	if err := k.ready(); err != nil {
		return "", err
	}
	image := cfg.RunnerImage
	if image == "" {
		image = resolveDefaultRunnerImage()
	}
	ns, err := cfg.runnerNamespace()
	if err != nil {
		return "", err
	}
	arch, err := runnerNode(ev.Labels)
	if err != nil {
		return "", err
	}
	if !ok || !safeSegment(owner) || !safeSegment(repo) || ev.ID <= 0 || ev.Try < 0 {
		return "", fmt.Errorf("runner: malformed job coordinate")
	}
	if len(ev.Labels) == 0 {
		return "", fmt.Errorf("runner: Hanzo Factory job needs labels")
	}
	for _, l := range ev.Labels {
		if !isValidRunnerLabel(l) {
			return "", fmt.Errorf("runner: malformed label")
		}
	}
	name := cloud.RunnerName(ev.Provider, owner+"/"+repo, ev.ID, ev.Try)
	secret := registrationName(name)
	// The runner presents the org's credential to the Factory this deployment dials, and to no address
	// a caller names: the URL on the event is not read.
	if ev.URL, err = forgeURL(); err != nil {
		return "", err
	}
	// A runner is the org's: IAM signs its credential for this job, and an org IAM gives none has no
	// runner. No platform pool takes the job in its place.
	credential, err := s.State.runnerCredential(ctx, ev.Org)
	if err != nil {
		return "", fmt.Errorf("runner: %w", err)
	}
	registered, err := runnerName(name)
	if err != nil {
		return "", err
	}
	labels := forgeRunnerLabels(ev.Labels)
	env := []any{
		map[string]any{"name": "RUNNER_INSTANCE_URL", "value": ev.URL},
		map[string]any{"name": "RUNNER_LABELS", "value": strings.Join(labels, ",")},
		map[string]any{"name": "RUNNER_OWNER", "value": owner},
		map[string]any{"name": "GIT_TERMINAL_PROMPT", "value": "0"},
		map[string]any{"name": "RUNNER_FETCH_TIMEOUT", "value": runnerFetchTimeout},
		map[string]any{"name": "RUNNER_NAME", "value": registered},
	}
	// One delivery becomes one runner, and a runner's memory is its node's, so a
	// runner starts only where the namespace's quota and a node's room hold it
	// (capacity.go). Deferred Factory jobs resume when capacity changes.
	nd := need{arch: arch, accel: runnerAccel(ev.Labels)}
	priority := runnerPriority(ev.Org, ev.Labels)
	work := workload(ev.Provider, ev.Repo, ev.Labels)
	var tolerations []any
	for _, t := range runnerTolerations() {
		tolerations = append(tolerations, t.render())
	}
	annotations := map[string]any{
		"cluster-autoscaler.kubernetes.io/safe-to-evict": "false",
		workloadAnnotation: work,
		orgAnnotation:      ev.Org,
	}
	container := map[string]any{
		"name":            "runner",
		"image":           image,
		"env":             env,
		"securityContext": hardenedContainerSecurityContext(runnerUID, runnerGID),
	}
	job := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "batch/v1",
		"kind":       "Job",
		"metadata": map[string]any{
			"name":      name,
			"namespace": ns,
			"labels": map[string]any{
				"hanzo.ai/org":        ev.Org,
				"hanzo.ai/managed-by": "platform",
				"hanzo.ai/runner":     ev.Provider,
			},
			// What the job bills to: the org, and the owner and job on the Factory that asked
			// for it. A runner has no other owner and no unbilled pool exists.
			"annotations": map[string]any{
				"hanzo.ai/billed-org": ev.Org,
				"hanzo.ai/job":        ev.Provider + "/" + ev.Repo + "/" + strconv.FormatInt(ev.ID, 10),
			},
		},
		"spec": map[string]any{
			// No retry. A failed runner frees its slot, and the queue loop retries
			// with a fresh attempt if Hanzo Factory still holds the job unclaimed.
			"backoffLimit":            int64(0),
			"activeDeadlineSeconds":   runnerDeadline,
			"ttlSecondsAfterFinished": runnerTTL,
			"template": map[string]any{
				// The cluster autoscaler drains a node it reads as idle, runner and
				// all. A runner evicted mid-job leaves Hanzo Factory holding a task
				// nobody will finish until ENDLESS_TASK_TIMEOUT, three hours later
				// (cloud's runs on 2026-10-30 lost their gate and unit jobs so, to
				// TaintManagerEviction). A runner keeps its node until it ends.
				//
				// Workload, org and arch attribute terminal events (usage.go).
				"metadata": map[string]any{
					"labels":      map[string]any{"hanzo.ai/runner": ev.Provider, "hanzo.ai/org": ev.Org},
					"annotations": annotations,
				},
				"spec": map[string]any{
					"restartPolicy":                "Never",
					"hostNetwork":                  false,
					"hostPID":                      false,
					"hostIPC":                      false,
					"securityContext":              hardenedPodSecurityContext(runnerUID, runnerGID, true),
					"priorityClassName":            priority,
					"tolerations":                  tolerations,
					"automountServiceAccountToken": false,
					"enableServiceLinks":           false,
					"imagePullSecrets": []any{
						map[string]any{"name": ghcrPullSecret},
						map[string]any{"name": ociPullSecret},
					},
					"containers": []any{container},
				},
			},
		},
	}}
	pod := podSpec(job.Object)
	broker, err := addRunnerBroker(pod, image, secret, ev)
	if err != nil {
		return "", err
	}
	// An org's launch counts as its demand while it runs, and as its waiting
	// when refused for room, on the architecture the refusal binds it to
	// (waitsOn, view.share). A deploy runner is the platform's: it holds no
	// org's share and is no org's demand.
	deploy := priority == deployPriorityClass
	if !deploy {
		defer s.State.demand.enter(ev.Org)()
	}
	err = admitting(s, ctx, func(ctx context.Context) error {
		pick, v, err := admitRunner(s, ctx, ns, ev, nd, priority, work)
		if err != nil {
			return err
		}
		pod["runtimeClassName"] = v.runtime.name
		selector := microVMNodeSelectorFor(v.runtime.name)
		if arch != "" {
			selector["kubernetes.io/arch"] = arch
		}
		pod["nodeSelector"] = selector
		annotations[archAnnotation] = pick.arch
		// Placement supplies the final Burstable QoS requests and cgroup limits.
		container["resources"] = pick.shape.resources()
		// Derive default compiler fan-out cleanly from ceil(CPULimit) (bounded to
		// [2, 8]) or explicit jobs=N override so runners use their admitted cgroup.
		workers := strconv.FormatInt(compilerJobs(pick.shape.lim.cpu, pick.jobs), 10)
		for _, key := range []string{"GOMAXPROCS", "CARGO_BUILD_JOBS", "CMAKE_BUILD_PARALLEL_LEVEL", "RAYON_NUM_THREADS"} {
			container["env"] = append(container["env"].([]any), envVar(key, workers))
		}
		container["env"] = append(container["env"].([]any), envVar("MAKEFLAGS", "-j"+workers))
		container["env"] = append(container["env"].([]any), runnerCacheEnv()...)
		sidecar := brokerShape(v.bounds)
		broker["resources"] = sidecar.resources()
		memoryMax := pick.shape.lim.mem + v.runtime.overhead.mem + sidecar.lim.mem
		pin(pod, pick.node)
		k8s.AvoidPressure(pod)
		// The lease is asked again as the Job is made: a process that stalled
		// since it read the cluster may have lost it to one admitting now.
		if err := s.Coord.Lead(queueLease).Hold(ctx); err != nil {
			return fmt.Errorf("%w: runners are admitted by the replica that holds %s", errElsewhere, queueLease)
		}
		if err := microVMOnly(pod); err != nil {
			return fmt.Errorf("runner: %w", err)
		}
		// Create the registration Secret BEFORE the Job so it is already in etcd
		// before job-controller spawns a Pod and kubelet mounts volume
		// "iam-credential" (eliminating FailedMount not-found / not-registered /
		// secret-cache-sync races).
		if err := createRunnerSecret(ctx, k, ns, secret, name, credential); err != nil {
			return err
		}
		created, err := k.dyn.Resource(jobsGVR).Namespace(ns).Create(ctx, job, metav1.CreateOptions{})
		if err != nil {
			// Roll back the pre-created Secret so no orphaned credential lingers
			// when Job creation is refused or fails.
			dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
			defer cancel()
			if derr := deleteRunnerSecret(dctx, k, ns, secret); derr != nil {
				s.Log.Error("runner: orphaned registration secret not deleted after Job create failure", "runner", name, "secret", secret, "err", derr)
			}
			// A quota on Jobs themselves (count/jobs.batch) refuses here, and is
			// capacity like any other: the job waits its turn.
			if apierrors.IsForbidden(err) && strings.Contains(err.Error(), "exceeded quota") {
				return fmt.Errorf("%w: %v", errTooManyRunners, err)
			}
			return err
		}
		if err := bindRunnerSecretOwner(ctx, k, ns, secret, created); err != nil {
			// Both Job and Secret exist and the runner can start cleanly; log
			// without tearing down the Job (including RBAC 403 before
			// Role/cloud-runners rolls out secrets/patch).
			s.Log.Warn("runner: registration secret ownerReference not bound", "runner", name, "secret", secret, "err", err)
		}
		if !deploy {
			serves(s, ctx, ev.Org, pick.arch)
		}
		// The runner takes the oldest job of its pool its labels cover, which may
		// be another repository's than the one that queued it.
		s.Log.Info("runner launched", "org", ev.Org, "provider", ev.Provider, "repo", ev.Repo, "queued", ev.ID, "name", name,
			"workload", work, "profile", pick.profile, "node", pick.node, "arch", pick.arch, "accelerator", nd.accel, "priority", priority,
			"cpu", milli(pick.shape.req.cpu), "memory", binary(pick.shape.req.mem),
			"cpu_limit", milli(pick.shape.lim.cpu), "memory_limit", binary(pick.shape.lim.mem),
			"memory_max", binary(memoryMax),
			"sized_by_runs", pick.runs, "score", fmt.Sprintf("%.3f", pick.score), "metrics", v.metrics,
			"limit_clamped_by", pick.clamped)
		return nil
	})
	if err != nil {
		if errors.Is(err, errTooManyRunners) {
			if !deploy {
				waits(s, ctx, ev.Org, waitsOn(err, arch))
			}
			if errors.Is(err, errElsewhere) {
				return "", unqueuedJob{err}
			}
			if queueErr := s.State.pending.enqueue(s, ctx, ev); queueErr != nil {
				return "", fmt.Errorf("runner: cannot defer Factory job: %w", queueErr)
			}
			s.Log.Info("runner deferred", "org", ev.Org, "provider", ev.Provider, "repo", ev.Repo, "queued", ev.ID, "err", err)
		} else if errors.Is(err, cloud.ErrRunnerCapacity) {
			return "", unqueuedJob{err}
		}
		return "", err
	}
	s.State.pending.launch(s, ctx, ev, time.Now())
	return name, nil
}

// runnerCacheEnv propagates optional shared build-cache settings (BUILD_CACHE_URL
// and GOCACHEPROG) into ephemeral Factory runner pods. Both fail open: when unset
// or malformed they are omitted so builds run cleanly against local cache and
// never receive S3 credentials or broken cache directives.
func runnerCacheEnv() []any {
	var out []any
	if raw := strings.TrimSpace(os.Getenv(buildCacheURLEnv)); raw != "" {
		if u, err := url.Parse(raw); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && !hasControlOrSpace(raw) {
			out = append(out, envVar(buildCacheURLEnv, raw))
		}
	}
	if prog := strings.TrimSpace(os.Getenv(goCacheProgEnv)); prog != "" && !hasControl(prog) {
		out = append(out, envVar(goCacheProgEnv, prog))
	}
	return out
}

func hasControl(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func hasControlOrSpace(s string) bool {
	for i := range len(s) {
		if s[i] <= 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}
