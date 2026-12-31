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

// job.go — a queued workflow job becomes one runner.
//
// Hanzo Factory and GitHub each say when a job is queued, and that one delivery
// becomes one Job here: a runner that registers for that job, takes it, and
// exits. Capacity is therefore the cluster's, not a fixed pool's, and an idle
// fleet costs nothing. A GitHub delivery that starts no runner is picked up by
// the queue loop (queue.go).
//
// Platform holds the cluster and nothing about either provider. GitHub's
// just-in-time configuration is minted by the receiver that verified the
// delivery and arrives here as a value in the event. A Factory runner is its
// org's: it registers with the runner credential held for the org the job bills
// to (broker.go), and no event carries one.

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
// 24.04 / Linux amd64 jobs (`linux-amd64`, `ubuntu-24.04`, `ubuntu-latest`)
// advertise all three standard Ubuntu 24.04 labels out of the box so workflows
// targeting `runs-on: ubuntu-24.04` or `ubuntu-latest` match ephemeral Kata
// runners cleanly without retired static runners or env-var configuration.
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
	for _, l := range requested {
		add(l)
		switch strings.ToLower(strings.TrimSpace(l)) {
		case "linux-amd64", "ubuntu-24.04", "ubuntu-latest":
			standardUbuntu = true
		}
	}
	if standardUbuntu {
		add("linux-amd64")
		add("ubuntu-24.04")
		add("ubuntu-latest")
	}
	return out
}

// runnerNode is the architecture a job's labels name, linux-amd64 or
// linux-arm64. A job that names none runs on either node. macOS and Windows
// have no node here and are refused ([cloud.Podless]). Labels are read in any
// case, as GitHub matches them: its own runners answer to X64 and ARM64.
func runnerNode(labels []string) (string, error) {
	arch := ""
	for _, l := range labels {
		if cloud.Podless(l) {
			return "", fmt.Errorf("runner: label %q names a platform with no node in this cluster", l)
		}
		for part := range strings.SplitSeq(strings.ToLower(l), "-") {
			switch part {
			case "arm64", "aarch64":
				arch = "arm64"
			case "amd64", "x64", "x86_64":
				arch = "amd64"
			}
		}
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

// The registration is a credential: whoever holds it can register a runner and
// take the owner's jobs. So it rides a Secret named for the Job and owned by it —
// garbage-collected with the Job — and the pod reads it by reference. Nothing in
// the Job object carries it, so `get job` shows no credential. A Factory runner's
// is the org's runner credential, which only the pod's broker mounts (broker.go).
func registration(name, secret string) map[string]any {
	return map[string]any{"name": name, "valueFrom": map[string]any{
		"secretKeyRef": map[string]any{"name": secret, "key": "token"},
	}}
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
				"blockOwnerDeletion": true,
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
	if forgeProvider(ev.Provider) {
		owner, _, _ := strings.Cut(ev.Repo, "/")
		if err := cfg.runnerPaired(ev.Org, owner); err != nil {
			if firstRefusal(ev.Org, owner) {
				s.Log.Warn("Factory runner refused: no pair", "org", ev.Org, "namespace", owner, "err", err)
			}
			return "", err
		}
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
	owner, repo, ok := strings.Cut(ev.Repo, "/")
	if !ok || !safeSegment(owner) || !safeSegment(repo) || ev.ID <= 0 || ev.Try < 0 {
		return "", fmt.Errorf("runner: malformed job coordinate")
	}
	for _, l := range ev.Labels {
		if !safeLabel.MatchString(l) {
			return "", fmt.Errorf("runner: malformed label")
		}
	}
	if !forgeProvider(ev.Provider) && strings.TrimSpace(ev.Token) == "" {
		return "", fmt.Errorf("runner: no registration for the job")
	}
	name := cloud.RunnerName(ev.Provider, repo, ev.ID, ev.Try)
	secret := registrationName(name)
	var env []any
	credential := ev.Token // a GitHub runner's one-use configuration, or the credential IAM signs a Factory job's runner for its org
	registered := name     // what the runner calls itself to Hanzo Factory
	switch ev.Provider {
	case "factory", "forge":
		ev.Provider = "factory"
		if len(ev.Labels) == 0 {
			return "", fmt.Errorf("runner: Hanzo Factory job needs labels")
		}
		// The runner presents the org's credential to the Factory this deployment dials, and to no address
		// a caller names: the URL on the event is not read.
		var err error
		if ev.URL, err = forgeURL(); err != nil {
			return "", err
		}
		// A runner is the org's: IAM signs its credential for this job, and an org IAM gives none has no
		// runner. No platform pool takes the job in its place.
		if credential, err = s.State.runnerCredential(ctx, ev.Org); err != nil {
			return "", fmt.Errorf("runner: %w", err)
		}
		if registered, err = runnerName(name); err != nil {
			return "", err
		}
		labels := forgeRunnerLabels(ev.Labels)
		env = []any{
			map[string]any{"name": "RUNNER_INSTANCE_URL", "value": ev.URL},
			map[string]any{"name": "RUNNER_LABELS", "value": strings.Join(labels, ",")},
			map[string]any{"name": "RUNNER_OWNER", "value": owner},
			map[string]any{"name": "GIT_TERMINAL_PROMPT", "value": "0"},
			map[string]any{"name": "RUNNER_FETCH_TIMEOUT", "value": runnerFetchTimeout},
		}
	case "github":
		env = []any{
			registration("RUNNER_JITCONFIG", secret),
			map[string]any{"name": "GIT_TERMINAL_PROMPT", "value": "0"},
		}
	default:
		return "", fmt.Errorf("runner: unknown provider %q", ev.Provider)
	}
	env = append(env, map[string]any{"name": "RUNNER_NAME", "value": registered})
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
			// No retry. GitHub's just-in-time registration is single-use, so a
			// retried pod holds a slot it cannot use; a failed runner frees its
			// slot, and the queue loop starts a fresh one while its job is queued.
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
	var broker map[string]any // Hanzo Factory runner's credential container
	if forgeProvider(ev.Provider) {
		if broker, err = addRunnerBroker(pod, image, secret, ev); err != nil {
			return "", err
		}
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
		// Placement supplies the final requests and history-sized limits.
		container["resources"] = pick.shape.resources()
		// The guest sees the host's cores. Bound default compiler fan-out by
		// the admitted VM, including when its memory shrank after light runs.
		if forgeProvider(ev.Provider) {
			workers := strconv.FormatInt(max(1, min(pick.shape.lim.mem/(1536*mi), pick.shape.lim.cpu/1000)), 10)
			for _, key := range []string{"GOMAXPROCS", "CARGO_BUILD_JOBS", "CMAKE_BUILD_PARALLEL_LEVEL", "RAYON_NUM_THREADS"} {
				container["env"] = append(container["env"].([]any), envVar(key, workers))
			}
			container["env"] = append(container["env"].([]any), runnerCacheEnv()...)
		}
		memoryMax := pick.shape.lim.mem + v.runtime.overhead.mem
		if broker != nil {
			sidecar := brokerShape(v.bounds)
			broker["resources"] = sidecar.resources()
			memoryMax += sidecar.lim.mem
		}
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
		if !forgeProvider(ev.Provider) {
			contends(s, ctx, ev.Provider, "") // a provider served one job at a time may have more behind it
		}
		// The runner takes the oldest job of its pool its labels cover, which may
		// be another repository's than the one that queued it.
		s.Log.Info("runner launched", "org", ev.Org, "provider", ev.Provider, "repo", ev.Repo, "queued", ev.ID, "name", name,
			"workload", work, "node", pick.node, "arch", pick.arch, "accelerator", nd.accel, "priority", priority,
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
			if !forgeProvider(ev.Provider) && !errors.Is(err, errShare) && !errors.Is(err, errElsewhere) {
				contends(s, ctx, ev.Provider, waitsOn(err, arch)) // refused for room, not for its org's share or the lease
			}
			if forgeProvider(ev.Provider) {
				if errors.Is(err, errElsewhere) {
					return "", unqueuedJob{err}
				}
				if queueErr := s.State.pending.enqueue(s, ctx, ev); queueErr != nil {
					return "", fmt.Errorf("runner: cannot defer Factory job: %w", queueErr)
				}
			}
			s.Log.Info("runner deferred", "org", ev.Org, "provider", ev.Provider, "repo", ev.Repo, "queued", ev.ID, "err", err)
		} else if forgeProvider(ev.Provider) && errors.Is(err, cloud.ErrRunnerCapacity) {
			return "", unqueuedJob{err}
		}
		return "", err
	}
	if forgeProvider(ev.Provider) {
		s.State.pending.launch(s, ctx, ev, time.Now())
	}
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
