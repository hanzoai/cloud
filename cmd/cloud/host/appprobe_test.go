package host

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"hanzo.ai/cloud/manifest"
	"zap-proto.io/zip"
)

// marked is a child binary that leaves a file each time it is executed and then
// exits non-zero, so a test can tell "a process was started" from "none was".
func marked(t *testing.T, name string) (bin, mark string) {
	t.Helper()
	dir := t.TempDir()
	mark = filepath.Join(dir, "started")
	bin = filepath.Join(dir, "child")
	script := "#!/bin/sh\necho x >> '" + mark + "'\nexit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLOUD_"+strings.ToUpper(name)+"_BIN", bin)
	return bin, mark
}

func starts(mark string) int {
	b, _ := os.ReadFile(mark)
	return strings.Count(string(b), "x")
}

// TestProbeOfAStoppedAppStartsNothing: a lazy app nobody has asked for is
// healthy and the probe leaves it stopped.
func TestProbeOfAStoppedAppStartsNothing(t *testing.T) {
	_, mark := marked(t, "billing")
	app := zip.New(zip.Config{AppName: "cloud", DisableStartupMessage: true})
	if err := mount(app, manifest.App{Name: "billing", Prefixes: []string{"/v1/billing"}}, false); err != nil {
		t.Fatal(err)
	}
	probeApp(app)

	for range 5 {
		code, _, body := do(t, app, "/v1/platform/capabilities/billing")
		if code != 200 || !strings.Contains(body, `"state":"idle"`) {
			t.Fatalf("probe of a stopped app = %d %s, want 200 idle", code, body)
		}
	}
	if n := starts(mark); n != 0 {
		t.Fatalf("probing started the app %d times, want 0", n)
	}
	for _, s := range app.Plugins() {
		if s.Running || s.Error != "" {
			t.Fatalf("plugin %s changed state under a probe: %+v", s.Name, s)
		}
	}
	if code, _, _ := do(t, app, "/v1/platform/capabilities/nope"); code != 404 {
		t.Fatalf("probe of an unknown app = %d, want 404", code)
	}

	// Control: a real request does start it, so the marker detects a start.
	if code, _, _ := do(t, app, "/v1/billing/plans"); code != 503 {
		t.Fatalf("request to an app that cannot start = %d, want 503", code)
	}
	if n := starts(mark); n != 1 {
		t.Fatalf("a real request started the child %d times, want 1 (the detector is blind)", n)
	}
}

// TestProbeOfABrokenAppIsUnhealthy: an app whose start fails reads red, with a
// closed reason, and a monitor cannot turn that into a restart loop.
func TestProbeOfABrokenAppIsUnhealthy(t *testing.T) {
	_, mark := marked(t, "billing")
	app := zip.New(zip.Config{AppName: "cloud", DisableStartupMessage: true})
	if err := mount(app, manifest.App{Name: "billing", Prefixes: []string{"/v1/billing"}}, false); err != nil {
		t.Fatal(err)
	}
	probeApp(app)

	do(t, app, "/v1/billing/plans") // the first request fails to start it
	before := starts(mark)

	// The first probe is the one retry; it fails again, and is red.
	code, _, body := do(t, app, "/v1/platform/capabilities/billing")
	if code != 503 || !strings.Contains(body, `"state":"failed"`) || !strings.Contains(body, `"reason":"unavailable"`) {
		t.Fatalf("probe of a broken app = %d %s, want 503 failed unavailable", code, body)
	}
	if strings.Contains(body, "/") && strings.Contains(body, "child") {
		t.Fatalf("probe leaked the raw failure: %s", body)
	}
	retried := starts(mark)
	if retried != before+1 {
		t.Fatalf("first probe of a failed app made %d start attempts, want 1", retried-before)
	}
	for range 5 {
		if code, _, _ := do(t, app, "/v1/platform/capabilities/billing"); code != 503 {
			t.Fatalf("repeat probe = %d, want 503", code)
		}
	}
	if n := starts(mark); n != retried {
		t.Fatalf("probes inside the retry window started the app %d more times, want 0", n-retried)
	}
}
