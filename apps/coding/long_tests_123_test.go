package coding

// Long test suites in the sandbox (cloud#123): dev and codex are given a longer
// wait on a command that is still running, and an agent is told to keep waiting
// on a test command that has not finished.

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLongTestsGetALongerWaitOnDevAndCodex(t *testing.T) {
	const want = "background_terminal_max_timeout=1800000"
	if longTestWait != 30*time.Minute {
		t.Fatalf("longTestWait = %s, want 30m", longTestWait)
	}
	for name, argv := range map[string][]string{
		"dev":    argvFor("dev", "", "", ""),
		"":       argvFor("", "", "", ""),
		"gen":    argvFor("gen", "", "", ""),
		"codex":  argvFor("codex", "", "", ""),
		"resume": resumeFor("0199c3a1-7b2e-7f00-8000-000000000001", "", "", ""),
	} {
		idx := slices.Index(argv, want)
		if idx <= 0 || argv[idx-1] != "-c" {
			t.Fatalf("%q argv missing %q: %v", name, "-c "+want, argv)
		}
		end := slices.Index(argv, "--")
		if r := slices.Index(argv, "resume"); r >= 0 {
			end = r
		}
		if end < 0 || idx > end {
			t.Fatalf("%q argv placed %s after the subcommand or -- separator: %v", name, want, argv)
		}
	}
	for _, tool := range []string{"claude", "python", "node"} {
		if strings.Contains(strings.Join(argvFor(tool, "", "", ""), " "), "background_terminal_max_timeout") {
			t.Fatalf("%s argv carries a dev/codex config override: %v", tool, argvFor(tool, "", "", ""))
		}
	}
}

func TestAnAgentIsToldToKeepWaitingOnLongTests(t *testing.T) {
	for _, want := range []string{"still running", "keep waiting", "timed out"} {
		if !strings.Contains(longTestLine, want) {
			t.Fatalf("longTestLine does not say %q: %q", want, longTestLine)
		}
	}
	if !strings.HasSuffix(longTestLine, "\n\n") {
		t.Fatalf("longTestLine does not end with a blank line: %q", longTestLine)
	}
}
