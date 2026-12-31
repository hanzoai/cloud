package cloud

import (
	"strconv"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/validation"
)

// A runner's name is an object name and a label value — the Job's own, and the
// job-name label its pod carries — whatever the repository is called. A dot
// beside a hyphen is neither, so foo._bar was a Job the API server refused.
func TestRunnerNameIsAnObjectName(t *testing.T) {
	for repo, want := range map[string]string{
		"hanzo-inc/cloud":    "ci-worker-hanzo-inc-cloud-7",
		"hanzoai/cloud":      "ci-worker-hanzoai-cloud-7",
		"hanzoai/edge":       "ci-worker-hanzoai-edge-7",
		"hanzo-inc/universe": "ci-worker-hanzo-inc-universe-7",
		"hanzoai/universe":   "ci-worker-hanzoai-universe-7",
		"hanzoai/hanzo.ai":   "ci-worker-hanzoai-hanzo.ai-7",
		"hanzo-inc//cloud":   "ci-worker-hanzo-inc-cloud-7",
		"hanzo-inc/_cloud":   "ci-worker-hanzo-inc-cloud-7",
		"/hanzo-inc/cloud/":  "ci-worker-hanzo-inc-cloud-7",
		"foo._bar":           "ci-worker-foo.bar-7",
		"a.-b":               "ci-worker-a.b-7",
		"a..b":               "ci-worker-a.b-7",
		"hanzo.ai":           "ci-worker-hanzo.ai-7",
		"hanzoai_extension":  "ci-worker-hanzoai-extension-7",
		"weird__name__":      "ci-worker-weird-name-7",
		"_.lead":             "ci-worker-lead-7",
		"trail._":            "ci-worker-trail-7",
		"Ünï.code":           "ci-worker-n.code-7",
		"":                   "ci-worker-7",
		"/":                  "ci-worker-7",
	} {
		if got := RunnerName("factory", repo, 7, 0); got != want {
			t.Errorf("RunnerName(%q) = %q, want %q", repo, got, want)
		}
	}
	// Distinct orgs sharing a repo name produce distinct worker names.
	if a, b := RunnerName("factory", "hanzoai/cloud", 205514, 0), RunnerName("factory", "hanzo-inc/cloud", 205514, 0); a == b {
		t.Fatalf("org collision: both produced %q", a)
	}
	// Long org/repo truncates the prefix to <= 63 chars while preserving -<id>[-r<try>].
	longOrgRepo := "hanzo-inc/" + strings.Repeat("very-long-repo-name-", 5)
	if got := RunnerName("factory", longOrgRepo, 205514, 2); len(got) > 63 || !strings.HasSuffix(got, "-205514-r2") || strings.Contains(got, "--") {
		t.Fatalf("truncated org/repo name = %q (len=%d)", got, len(got))
	} else if errs := validation.IsDNS1123Subdomain(got); len(errs) > 0 {
		t.Fatalf("truncated org/repo name %q invalid DNS1123: %v", got, errs)
	} else if errs := validation.IsValidLabelValue(got); len(errs) > 0 {
		t.Fatalf("truncated org/repo name %q invalid label: %v", got, errs)
	}
	// Every provider (including empty or legacy strings) emits the canonical
	// ci-worker- pod prefix for both org/repo and bare repo inputs.
	for _, provider := range []string{"factory", "forge", "", "github"} {
		if got, want := RunnerName(provider, "cloud", 42, 0), "ci-worker-cloud-42"; got != want {
			t.Errorf("RunnerName(%q, cloud, 42, 0) = %q, want %q", provider, got, want)
		}
		if got, want := RunnerName(provider, "cloud", 42, 2), "ci-worker-cloud-42-r2"; got != want {
			t.Errorf("RunnerName(%q, cloud, 42, 2) = %q, want %q", provider, got, want)
		}
		if got, want := RunnerName(provider, "hanzo-inc/cloud", 205514, 0), "ci-worker-hanzo-inc-cloud-205514"; got != want {
			t.Errorf("RunnerName(%q, hanzo-inc/cloud, 205514, 0) = %q, want %q", provider, got, want)
		}
		if got, want := RunnerName(provider, "hanzo-inc/cloud", 205514, 2), "ci-worker-hanzo-inc-cloud-205514-r2"; got != want {
			t.Errorf("RunnerName(%q, hanzo-inc/cloud, 205514, 2) = %q, want %q", provider, got, want)
		}
	}
}

func FuzzRunnerName(f *testing.F) {
	for _, repo := range []string{
		"foo._bar", "hanzo.ai", "a_.-_b", strings.Repeat("x.", 60), "Ünïcode", "-.-", "", strings.Repeat("_", 100),
		"hanzo-inc/cloud", "hanzoai/cloud", "hanzoai/edge", "hanzo-inc/universe", "/cloud", "cloud/", "hanzo-inc//cloud", "hanzo-inc/_cloud",
		strings.Repeat("org-", 10) + "/" + strings.Repeat("repo-", 10),
	} {
		f.Add(repo, int64(52011983745), 3)
	}
	f.Fuzz(func(t *testing.T, repo string, id int64, try int) {
		if id <= 0 {
			return
		}
		try = min(max(try, 0), 9)
		name := RunnerName("", repo, id, try)
		if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
			t.Fatalf("RunnerName(%q, %d, %d) = %q: %v", repo, id, try, name, errs)
		}
		if errs := validation.IsValidLabelValue(name); len(errs) > 0 {
			t.Fatalf("RunnerName(%q, %d, %d) = %q is no label value: %v", repo, id, try, name, errs)
		}
		if strings.Contains(name, "--") {
			t.Fatalf("RunnerName(%q, %d, %d) = %q contains double hyphen", repo, id, try, name)
		}
		tail := "-" + strconv.FormatInt(id, 10)
		if try > 0 {
			tail += "-r" + strconv.Itoa(try)
		}
		if !strings.HasSuffix(name, tail) {
			t.Fatalf("RunnerName(%q, %d, %d) = %q lost its id", repo, id, try, name)
		}
	})
}

// macOS and Windows are hosts, by any of their spellings, read part by part —
// never a substring, so a windmill is not Windows — and a label naming linux is
// Linux's.
func TestPodless(t *testing.T) {
	for _, l := range []string{"macOS", "macos-14", "macos14", "osx", "darwin-arm64", "m1", "M2", "m3", "m4", "m5",
		"metal", "Metal", "apple", "apple-metal", "cuda", "cuda-h100", "rocm", "rocm-gfx1151",
		"self_hosted_mac", "Windows", "windows-2022", "win-amd64", "win32", "Win64", "windows_x64"} {
		if !Podless(l) {
			t.Errorf("Podless(%q) = false, want a host", l)
		}
	}
	for _, l := range []string{"windmill", "machine-learning", "twin", "gpu-macro", "baremetal",
		"linux-win-cross", "linux_mac_tools", "linux-metal", "linux-cuda", "linux-rocm",
		"linux-amd64", "self-hosted", "ubuntu-latest", "X64", "ARM64", "m10", "hanzo-build-linux-amd64"} {
		if Podless(l) {
			t.Errorf("Podless(%q) = true, want a pod's", l)
		}
	}
}
