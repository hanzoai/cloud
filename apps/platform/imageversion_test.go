package platform

import (
	"slices"
	"strings"
	"testing"
)

// VERSION and GIT_VERSION come from one splitImageRef call, so they agree by
// construction: same tag, and GIT_VERSION without the leading v because that is
// how a Makefile writes a version it would otherwise get from `git describe`.
// latest names no release and a digest names no version, so both are suppressed
// rather than stamped as one.
func TestBuildArgsFromImageTag(t *testing.T) {
	for _, c := range []struct{ image, version, gitVersion string }{
		{"ghcr.io/hanzoai/git:v1.26.25", "v1.26.25", "1.26.25"},
		{"ghcr.io/hanzoai/console:v8.5.29", "v8.5.29", "8.5.29"},
		{"ghcr.io/hanzoai/git:1.26.25", "1.26.25", "1.26.25"},
		{"registry.example.com:5000/team/app:v2.0.0", "v2.0.0", "2.0.0"},
		{"registry.example.com:5000/team/app", "", ""},                    // implicit latest
		{"ghcr.io/hanzoai/git:latest", "", ""},                            // names no release
		{"ghcr.io/hanzoai/git@sha256:" + strings.Repeat("a", 64), "", ""}, // names no version
	} {
		cmd := buildFrontendCmd(estate, "ctx", "Dockerfile", c.image)
		if got, _ := argvKV(cmd, "--build-arg", "VERSION"); got != c.version {
			t.Errorf("%s: VERSION = %q, want %q", c.image, got, c.version)
		}
		if got, _ := argvKV(cmd, "--build-arg", "GIT_VERSION"); got != c.gitVersion {
			t.Errorf("%s: GIT_VERSION = %q, want %q", c.image, got, c.gitVersion)
		}
	}
}

// Every build job is a fresh pod with an empty local cache, so without a shared
// cache each build re-downloads its whole dependency set (for studio: the entire
// torch stack plus requirements, on every push).
//
// The cache lives in the OBJECT STORE, not the registry. A registry cache is
// pulled whole onto the node before any of it can be read and pushed back after,
// so its size lands on the same 105GB disk that holds the images, the snapshots
// and the build's working set — which is what filled the runner pool and evicted
// builds fifteen minutes in. S3 is read ranged and per-blob, so the node holds
// the working set and nothing else.
func TestBuildFrontendCmdCarriesASharedCache(t *testing.T) {
	join := func(cmd []any) string {
		out := ""
		for _, a := range cmd {
			out += " " + a.(string)
		}
		return out
	}
	got := join(buildFrontendCmd(estate, "ctx", "Dockerfile", "ghcr.io/hanzoai/studio:v1.2.3"))
	for _, want := range []string{
		"--cache-ref type=registry,ref=ghcr.io/hanzoai/studio:buildcache,mode=min",
		"--image ghcr.io/hanzoai/studio:v1.2.3",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("build command missing %q\ngot:%s", want, got)
		}
	}
	// A digest-pinned ref names no tag to hang a cache off — no cache flags, no crash.
	if d := join(buildFrontendCmd(estate, "ctx", "Dockerfile", "ghcr.io/hanzoai/studio@sha256:abc")); strings.Contains(d, "--cache-ref") {
		t.Errorf("digest ref must carry no cache flags, got:%s", d)
	}
}

func TestTheImageAndItsCacheAgreeOnCompression(t *testing.T) {
	cmd := buildFrontendCmd(estate, "ctx", "Dockerfile", "ghcr.io/hanzoai/studio:v1.2.3")
	if len(cmd) < 2 || cmd[0] != runnerBinPath || cmd[1] != "oci-push" {
		t.Fatalf("expected canonical runner oci-push argv, got %v", cmd)
	}
	if cache, ok := argvFlag(cmd, "--cache-ref"); !ok || !strings.Contains(cache, "mode=min") {
		t.Errorf("the cache export must be mode=min, got %q (ok=%v)", cache, ok)
	}
}

// Hanzo Factory's git credential is offered to Hanzo Factory and to nothing else.
// buildkit presents GIT_AUTH_TOKEN to whatever host the context names; github.com
// answers a credential it does not know with 401 even for a public repository,
// and an empty GIT_AUTH_TOKEN.<host> falls back to Hanzo Factory's rather than going
// anonymous. A foreign context therefore declares no git credential at all.
func TestTheForgeCredentialIsNotOfferedElsewhere(t *testing.T) {
	forgeHost = "git.hanzo.ai"
	t.Cleanup(func() { forgeHost = "" })

	for _, ctx := range []string{"https://git.hanzo.ai/hanzoai/app.git#main"} {
		if got := solveSecrets(estate, ctx, false); !slices.Contains(got, forgeRead) {
			t.Errorf("%s must carry Hanzo Factory credential\ngot: %v", ctx, got)
		}
	}
	for _, ctx := range []string{
		"https://github.com/hanzoai/app.git#v1",
		"https://gitlab.com/someone/app.git",
		"git@github.com:hanzoai/app.git",
		"https://git.hanzo.ai/someone-else/app.git#main",
		"ctx",
	} {
		if got := solveSecrets(estate, ctx, false); slices.Contains(got, forgeRead) {
			t.Errorf("%s must fetch with no git credential\ngot: %v", ctx, got)
		}
	}
	// The argv builder declares no credential of its own: which ones a solve
	// holds is solveSecrets' decision alone.
	for _, a := range buildFrontendCmd(estate, "https://git.hanzo.ai/hanzoai/app.git#main", "Dockerfile", "ghcr.io/hanzoai/app:v1") {
		if a == "--secret" {
			t.Fatal("buildFrontendCmd declares a build secret; only buildJobSpec may, from solveSecrets")
		}
	}
}
