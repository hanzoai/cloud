package sandbox

import (
	"cmp"
	"fmt"
	"strings"

	"hanzo.ai/cloud/k8s"
	"hanzo.ai/cloud/sdk/env"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// reaper is PID 1 of a class with no screen: it sleeps, as `sleep infinity` did,
// and waits on its sleep, and a shell that waits reaps every child it has —
// which, as PID 1, is every process the pod's commands orphan. `sleep infinity`
// reaped nothing, so a harness killed mid `make test` left `[make] <defunct>` in
// `ps` for the life of the pod, and the next run read it as a hung build
// (hanzo-inc/cloud#553). A sleep the pod's own commands kill (`pkill -x sleep`)
// is started again, where the sleep that was PID 1 took the pod down with it.
const reaper = `while :; do sleep infinity & wait $!; done`

// podSpec is the sandbox, stated once.
func (r *runtime) podSpec(m Sandbox, cr cred) *unstructured.Unstructured {
	k := classes[m.Class]
	c := map[string]any{
		"name":       container,
		"image":      m.Image,
		"workingDir": workdirFor(m.Class),
		// EPHEMERAL STORAGE IS REQUESTED AND LIMITED, both, and it is not
		// optional. A pod that requests less than it uses is permanently first in
		// line for node-pressure eviction, and node-pressure eviction ignores
		// PodDisruptionBudgets. An npm install writes ~30,000 files into the
		// container rootfs, which on our nodes shares one disk with every image
		// layer and every build; a handful of unbounded sandbox take the node
		// into DiskPressure and evict their own neighbours. Measured, not feared.
		//
		// A CLASS MAY ASK FOR MORE, and until now none could. These three env vars
		// are the FLEET's envelope, one size for every sandbox, so an emulator —
		// which holds a whole guest machine's RAM before it has drawn a pixel —
		// would have been given 512Mi and killed. The class's own row wins where it
		// states a value; where it is silent the fleet default stands. A class that
		// runs an agent's build states a larger LIMIT (class.burst) and the fleet's
		// request: it may use a node's idle cores and memory, and reserves — and is
		// priced for — what exec is.
		"resources": map[string]any{
			"requests": map[string]any{
				"cpu":               cmp.Or(k.cpu, env.Or("MACHINE_CPU_REQUEST", "250m")),
				"memory":            cmp.Or(k.mem, env.Or("MACHINE_MEM_REQUEST", "512Mi")),
				"ephemeral-storage": cmp.Or(k.disk, env.Or("MACHINE_DISK_REQUEST", "2Gi")),
			},
			"limits": map[string]any{
				"cpu":               cmp.Or(k.burst.cpu, k.cpu, env.Or("MACHINE_CPU_LIMIT", "2")),
				"memory":            cmp.Or(k.burst.mem, k.mem, env.Or("MACHINE_MEM_LIMIT", "4Gi")),
				"ephemeral-storage": cmp.Or(k.burst.disk, k.disk, env.Or("MACHINE_DISK_LIMIT", "8Gi")),
			},
		},
		"securityContext": map[string]any{
			"privileged":               false,
			"runAsNonRoot":             true,
			"seccompProfile":           map[string]any{"type": "RuntimeDefault"},
			"appArmorProfile":          map[string]any{"type": "RuntimeDefault"},
			"allowPrivilegeEscalation": false,
			"capabilities":             map[string]any{"drop": []any{"ALL"}},
		},
	}
	// `sleep infinity` and nothing else — the pod is a place to run commands, not
	// a program. Every lifetime, from a one-shot invoke to a week-long session, is
	// the same pod entered through the same channel.
	//
	// EXCEPT A CLASS WITH A SCREEN, WHOSE DISPLAY IS ITS PROCESS. The desktop
	// image's CMD starts Xvfb, a window manager and the VNC/noVNC pair and only
	// then becomes the same `sleep infinity`; stating a command here replaced that
	// script outright, so the class that exists to have a display came up with no
	// X server at all — byte-identical to `dev` but for a label, and silent about
	// it, because a pod that sleeps looks perfectly healthy.
	//
	// It reads the class's own row rather than testing `!= "desktop"`, because
	// that test is a list of one written as a comparison: android has a screen
	// too, and adding it by hand here is the half of a new class it is easiest to
	// forget — with exactly the failure above as the symptom.
	//
	// Deferring to the image is not a second way to start a sandbox. Work still
	// arrives only through the exec subresource, for every class; a screen simply
	// also has something of its own to run first.
	if !k.screen {
		c["command"] = []any{"sh", "-c", reaper}
	} else {
		// Declared so the screen is addressable by name rather than by a number
		// somebody has to look up. Ports are how a reader learns a class has a
		// display; they do not open anything the entrypoint has not bound, and it
		// binds loopback.
		c["ports"] = []any{
			map[string]any{"name": "vnc", "containerPort": int64(rfb)},
			map[string]any{"name": "novnc", "containerPort": int64(6080)},
		}
	}
	// THE DEVICE IS A RESOURCE, ASKED FOR ON BOTH SIDES. Kubernetes admits an
	// extended resource only when request and limit agree, so it is stated twice
	// and cannot be stated once by mistake. Asking for it is also what SCHEDULES
	// the pod: a node with no plugin advertises none, so an android sandbox stays
	// Pending with a message naming the resource — which is the honest outcome,
	// against a pod that starts and emulates the CPU in software and never boots.
	if k.kvm {
		res := c["resources"].(map[string]any)
		res["requests"].(map[string]any)[kvmResource] = int64(1)
		res["limits"].(map[string]any)[kvmResource] = int64(1)
	}
	spec := map[string]any{
		// No token, ever. A sandbox runs somebody else's code; a projected
		// service-account token in its filesystem is an API credential handed to
		// that code. This is also why nothing else needs to strip credentials on
		// the way in — there are none to strip.
		//
		// THE POD RUNS AS uid 1000, and fsGroup is why it can WRITE.
		//
		// The image ends `USER sandbox` (uid 1000). A mounted volume — the emptyDir
		// at the exec class's workdir, or a project PVC — arrives owned by root:root
		// mode 0755, so uid 1000 gets EPERM on the very first write and the sandbox
		// is a read-only box that looks healthy. A Dockerfile `chown` cannot fix it:
		// the mount happens after the image layer and shadows it.
		//
		// fsGroup makes the kubelet chown the volume to that GID and adds it as a
		// supplemental group, which is the only mechanism that reaches a volume.
		// runAsUser/runAsGroup are stated rather than inherited so the pod does not
		// depend on the image's USER line staying 1000 — the two must agree, and the
		// one that is checkable from outside the image should say so.
		//
		// This is also what the image's own comments already ASSUMED was here and
		// was not: "the pod runs runAsNonRoot with runAsUser 1000, so the uid is
		// fixed by the securityContext". It was not fixed by anything until now, and
		// the live proof missed it only because a stock node:22 runs as root.
		"securityContext": map[string]any{
			"runAsUser":       int64(1000),
			"runAsGroup":      int64(1000),
			"fsGroup":         int64(1000),
			"runAsNonRoot":    true,
			"seccompProfile":  map[string]any{"type": "RuntimeDefault"},
			"appArmorProfile": map[string]any{"type": "RuntimeDefault"},
		},
		"automountServiceAccountToken": false,
		// The account is NAMED, and naming it is the fix for a real outage rather
		// than tidiness. Unnamed means `default`, and DOKS's registry integration
		// re-attaches its own DigitalOcean pull secrets to every namespace's
		// `default` account whenever it reconciles — so a sandbox inherited a
		// credential for a registry that is not ours and died asking
		// oci.hanzo.ai for its image ANONYMOUSLY, with a 401 that reads like a
		// bad password and was in fact no password at all. `sandbox` is ours, DOKS
		// does not manage it, and it carries exactly one thing: the pull secret.
		// See infra/k8s/sandboxes/registry.yaml. It grants nothing — it is bound to
		// no Role, and the line above still refuses it a token.
		"serviceAccountName": serviceAccount,
		// No service environment variables either. Kubernetes injects the address
		// of every Service in the namespace as env vars by default, which is a
		// free map of the neighbourhood for anything running inside.
		"enableServiceLinks": false,
		// A sandbox that dies is finished, not restarted. Its lease belongs to a
		// caller who is waiting on an answer, and a silent restart would hand that
		// caller a fresh empty sandbox wearing the same id.
		"restartPolicy": "Never",
		"containers":    []any{c},
		// SPREAD, so sandboxes do not pile onto one machine. A fleet's sandbox
		// nodes are a handful of big boxes, and the scheduler's own bias is toward
		// whichever is emptiest at admission — which on a burst is ONE of them,
		// because every pod in the burst is admitted against the same snapshot.
		// The result is a node carrying the whole burst while its neighbour is
		// idle, and a sandbox is a real 250m/512Mi reservation.
		//
		// ScheduleAnyway, NEVER DoNotSchedule. This is a preference and has to stay
		// one: DoNotSchedule turns an uneven cluster into a sandbox that cannot
		// start, which trades a working lease for a tidy distribution. A caller
		// waiting on an answer would get Pending and no reason.
		//
		// IT SAYS NOTHING ABOUT GPU, and that is a gap rather than a decision: a
		// sandbox that needs an accelerator has to ASK for one, and Sandbox carries
		// no such field. Architecture is different — it is a fact about the IMAGE,
		// not a wish of the lease, so the image's pin states it (archOf) and the
		// affinity below carries it.
		"topologySpreadConstraints": []any{map[string]any{
			"maxSkew":           int64(1),
			"topologyKey":       "kubernetes.io/hostname",
			"whenUnsatisfiable": "ScheduleAnyway",
			// EXISTS, not the id. `labSandbox` carries this sandbox's OWN id, so
			// matching it would select exactly one pod — itself — and a constraint
			// that spreads a pod against nothing is a silent no-op that reads as
			// configured. The set to balance is every sandbox, which is what
			// carrying the label at all means.
			"labelSelector": map[string]any{
				"matchExpressions": []any{map[string]any{
					"key":      labSandbox,
					"operator": "Exists",
				}},
			},
		}},
	}
	// Pin the class on the pod itself, including retries and replacements.
	required := resolvedLeaseClass(m)
	spec["runtimeClassName"] = required
	spec["nodeSelector"] = leaseSelector(required)
	// WHICH POOL is the RuntimeClass's; WHICH ARCHITECTURE is the image's. The
	// two compose: the RuntimeClass merges its nodeSelector, this adds a node
	// affinity on kubernetes.io/arch, and a node must satisfy both. An affinity
	// rather than a second nodeSelector key because an image may run on more
	// than one architecture, and `In` says so where a selector cannot.
	if arch := r.archOf(m.Image); len(arch) > 0 {
		values := make([]any, len(arch))
		for i, a := range arch {
			values[i] = a
		}
		spec["affinity"] = map[string]any{"nodeAffinity": map[string]any{
			"requiredDuringSchedulingIgnoredDuringExecution": map[string]any{
				"nodeSelectorTerms": []any{map[string]any{
					"matchExpressions": []any{map[string]any{
						"key": "kubernetes.io/arch", "operator": "In", "values": values,
					}},
				}},
			},
		}}
	}
	// A sandbox writes to its node's disk like a build does, so it stays off a
	// node under disk pressure. After the architecture, which replaces the affinity.
	k8s.AvoidPressure(spec)
	// THE WORKDIR IS MOUNTED EITHER WAY, and until now only one of the two ways
	// existed. A `dev` sandbox gets its project PVC at /work; an `exec` sandbox has
	// no project and got NOTHING, so /mnt/data was whatever the image shipped —
	// root:root 0755 — against a pod this file pins to runAsUser 1000. The
	// interpreter's own contract tells the model to "persist handoff artifacts in
	// /mnt/data", and every such write failed with EACCES: the one directory the
	// tool exists to fill was the one directory it could not write.
	//
	// It survived because nothing checks. A run that prints its answer looks
	// perfectly successful; only a run that saves a plot notices, and it notices as
	// a traceback the model apologises for rather than as an error anyone sees.
	// (Measured 2026-08-06 in a live exec sandbox: `mkdir /mnt/data/.x` →
	// Permission denied, `id` → uid=1000(sandbox).)
	//
	// emptyDir, not a PVC: a code-interpreter session is exactly as long-lived as
	// its pod, which is what emptyDir already means. And it is what makes the mount
	// WRITABLE — the kubelet chowns an emptyDir to the pod's fsGroup, which
	// securityContext above already sets to 1000, so the fix is the mount itself
	// rather than a chown in the image.
	switch {
	case m.Volume != "":
		c["volumeMounts"] = []any{map[string]any{"name": "project", "mountPath": workdirFor(m.Class)}}
		spec["volumes"] = []any{map[string]any{
			"name":                  "project",
			"persistentVolumeClaim": map[string]any{"claimName": m.Volume},
		}}
	default:
		c["volumeMounts"] = []any{map[string]any{"name": "work", "mountPath": workdirFor(m.Class)}}
		spec["volumes"] = []any{map[string]any{
			"name": "work",
			// Bounded like everything else the pod can fill. The container's own
			// ephemeral-storage limit does NOT cover an emptyDir's usage on every
			// runtime, so the volume states its own ceiling and the kubelet evicts
			// the pod that exceeds it — which is the sandbox's problem to have,
			// not the node's.
			"emptyDir": map[string]any{"sizeLimit": workdirSize()},
		}}
	}
	labels := map[string]any{
		labSandbox: m.ID,
		labOrg:     orgKey(m.Org),
		labClass:   m.Class,
	}
	if m.Network == networkZT {
		labels[labNetwork] = networkZT
		if edgeIP := strings.TrimSpace(env.Or("SANDBOX_ZT_EDGE_IP", "")); edgeIP != "" {
			spec["hostAliases"] = []any{
				map[string]any{
					"ip":        edgeIP,
					"hostnames": []any{"zt-api.hanzo.ai", "edge.zt.hanzo.ai"},
				},
			}
		}
		endpoints := ztEndpoints(m.ZTServices)
		if cr.zt != nil && len(cr.zt.Endpoints) > 0 {
			endpoints = cr.zt.Endpoints
		}
		if len(endpoints) > 0 {
			c["env"] = []any{
				map[string]any{"name": "HANZO_ZT_ENDPOINTS", "value": formatZTEndpoints(endpoints)},
			}
		}
		secretName := cmp.Or(m.ZTSecret, ztSecretName(m.ID))
		// zt-identity is mounted ONLY on the hardened zt-tunnel sidecar at
		// /run/zt (readOnly: true) — never on the untrusted sandbox container.
		// defaultMode is 0444 because podSecurityContext.fsGroup is 1000 (for
		// sandbox /work) while zt-tunnel runs as UID/GID 2171: a 0400/0440
		// Secret volume is owned by root:1000 and unreadable by UID 2171.
		spec["volumes"] = append(spec["volumes"].([]any),
			map[string]any{
				"name": "zt-identity",
				"secret": map[string]any{
					"secretName":  secretName,
					"defaultMode": int64(0o444),
				},
			},
			map[string]any{
				"name":     "zt-tmp",
				"emptyDir": map[string]any{"sizeLimit": "16Mi"},
			},
		)
		tunnelArgs := []any{"tunnel", "proxy", "--identity", "/run/zt/identity.json"}
		if len(endpoints) > 0 {
			for _, ep := range endpoints {
				tunnelArgs = append(tunnelArgs, fmt.Sprintf("%s:%d", ep.Service, ep.Port))
			}
		} else {
			tunnelArgs = append(tunnelArgs, "--svcPollRate", "30")
		}
		ztTunnel := map[string]any{
			"name":  ztTunnelContainer,
			"image": env.Or("SANDBOX_ZT_IMAGE", defaultZTImage),
			"args":  tunnelArgs,
			"resources": map[string]any{
				"requests": map[string]any{
					"cpu":               "25m",
					"memory":            "32Mi",
					"ephemeral-storage": "32Mi",
				},
				"limits": map[string]any{
					"cpu":               "250m",
					"memory":            "128Mi",
					"ephemeral-storage": "64Mi",
				},
			},
			"securityContext": map[string]any{
				"privileged":               false,
				"runAsNonRoot":             true,
				"runAsUser":                ztTunnelUID,
				"runAsGroup":               ztTunnelGID,
				"readOnlyRootFilesystem":   true,
				"allowPrivilegeEscalation": false,
				"capabilities":             map[string]any{"drop": []any{"ALL"}},
				"seccompProfile":           map[string]any{"type": "RuntimeDefault"},
				"appArmorProfile":          map[string]any{"type": "RuntimeDefault"},
			},
			"volumeMounts": []any{
				map[string]any{"name": "zt-identity", "mountPath": "/run/zt", "readOnly": true},
				map[string]any{"name": "zt-tmp", "mountPath": "/tmp"},
			},
		}
		spec["containers"] = append(spec["containers"].([]any), ztTunnel)
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      m.Pod,
			"namespace": r.ns,
			"labels":    labels,
		},
		"spec": spec,
	}}
}
