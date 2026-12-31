package platform

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"hanzo.ai/cloud/client"
	iampeer "hanzo.ai/cloud/client/iam"
	"hanzo.ai/cloud/sdk"
)

// runnerPaired is nil when the Factory pairs the IAM org the job bills to with the namespace the job's
// repository is in. Effective pairings come from live admin.hanzo.ai platform settings stored in
// hanzo-sql, falling back out of the box to the canonical Hanzo estate pairings (defaultForgeRunnerPairs)
// so zero operational environment variables are required. A pair not in the active list — or any pair
// when DisableFactoryRunners is set — is refused before a Job, Secret, or KMS read is attempted.
func (cfg PlatformSettings) runnerPaired(org, owner string) error {
	o := strings.ToLower(strings.TrimSpace(org))
	ns := strings.ToLower(strings.TrimSpace(owner))
	if o == "" || ns == "" {
		return fmt.Errorf("%w: Hanzo Factory pairs no runner of the org %q with the namespace %q", cloud.ErrRunnerRefused, org, owner)
	}
	if cfg.DisableFactoryRunners {
		return fmt.Errorf("%w: Factory runners are disabled in platform settings", cloud.ErrRunnerRefused)
	}
	want := o + ":" + ns
	for _, pair := range cfg.RunnerPairs {
		if strings.ToLower(strings.TrimSpace(pair)) == want {
			return nil
		}
	}
	return fmt.Errorf("%w: Hanzo Factory pairs no runner of the org %q with the namespace %q", cloud.ErrRunnerRefused, org, owner)
}

// maxRefusals bounds the deduplicated refusal log cache against arbitrary pairs.
const maxRefusals = 512

// refusals is the pairs a refusal was already logged for. A refused job is sent again by every delivery
// that names its namespace, and the first line says all there is to say.
var refusals = struct {
	sync.Mutex
	seen map[string]struct{}
}{seen: map[string]struct{}{}}

// firstRefusal reports whether this is the first refusal of the pair since the process started.
func firstRefusal(org, owner string) bool {
	key := org + ":" + owner
	refusals.Lock()
	defer refusals.Unlock()
	if _, ok := refusals.seen[key]; ok {
		return false
	}
	if len(refusals.seen) >= maxRefusals {
		clear(refusals.seen)
	}
	refusals.seen[key] = struct{}{}
	return true
}

// runnerCredential is the credential the runner of one of org's jobs signs in with. IAM signs it for
// the org as the runner starts and it ends with the job: nobody mints one, KMS holds none, and an org
// has a runner by being an org IAM holds whose runner account is not forbidden.
func (s *state) runnerCredential(ctx context.Context, org string) (string, error) {
	if !safeSegment(org) {
		return "", fmt.Errorf("runner credential: %q is not an org", org)
	}
	sign := s.credential
	if sign == nil {
		sign = iampeer.IAMRunner
	}
	out, err := sign(cloud.For(ctx, org), &client.RunnerIn{Seconds: runnerDeadline})
	if err != nil {
		return "", fmt.Errorf("runner credential for %q: %w", org, err)
	}
	if out.Credential == "" {
		return "", fmt.Errorf("runner credential for %q: IAM signed none", org)
	}
	return out.Credential, nil
}

// attachNativeIAMAuth wires direct Native Hanzo IAM authentication onto the
// single-container Factory runner pod (zero broker sidecar, zero per-job K8s
// Secret, zero broker-socket emptyDir).
//
// IAM signs a short-lived org runner assertion (runnerDeadline) that the runner
// loads into memory on boot and immediately scrubs from its process environment
// (os.Unsetenv) before executing any workflow step, exchanging it directly with
// Hanzo IAM via RFC 7523 jwt-bearer for 10-minute scope=runner access tokens.
func attachNativeIAMAuth(pod map[string]any, credential string, ev cloud.JobEvent) error {
	issuer := iamOrigin()
	if issuer == "" {
		return fmt.Errorf("runner: no IAM issuer to exchange the runner credential at")
	}
	if strings.TrimSpace(credential) == "" {
		return fmt.Errorf("runner: empty IAM runner credential")
	}
	pod["automountServiceAccountToken"] = false
	runner := pod["containers"].([]any)[0].(map[string]any)
	runner["env"] = append(runner["env"].([]any),
		envVar("HANZO_RUNNER_JOB", strconv.FormatInt(ev.ID, 10)),
		envVar("HANZO_IAM_ISSUER", issuer),
		envVar("HANZO_IAM_ASSERTION", credential),
		envVar("RUNNER_EPHEMERAL", "true"))
	return nil
}

// runnerName is what the runner registers as: the Job's name and a random suffix. The Job's name
// is a function of the job and so is known to whoever can read the queue; a name a stranger can
// guess is a name they can ask the Factory for first, so the registered one is not a function of
// anything.
func runnerName(job string) (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("runner: name: %w", err)
	}
	return job + "-" + hex.EncodeToString(b[:]), nil
}
