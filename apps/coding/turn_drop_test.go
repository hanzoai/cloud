package coding

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"zap-proto.io/zip"
)

// loseAnswer makes the harness turn's sandbox_run do its work and then lose
// its answer, as a connection closed before the response does (#252: "http:
// read response: EOF"). It returns how many answers it lost.
func loseAnswer(t *testing.T, drops int) *int {
	t.Helper()
	lost := new(int)
	var mu sync.Mutex
	prev := runTurn
	runTurn = func(ctx context.Context, in *client.RunIn) (*client.Ran, error) {
		ran, err := prev(ctx, in)
		if err != nil || !slices.Contains(in.Argv, "--skip-git-repo-check") {
			return ran, err
		}
		mu.Lock()
		defer mu.Unlock()
		if *lost < drops {
			*lost++
			return nil, zip.Errorf(http.StatusBadGateway, "zip: call sandbox_run at /var/lib/cloud/run/sandbox.sock: http: read response: EOF")
		}
		return ran, err
	}
	t.Cleanup(func() { runTurn = prev })
	return lost
}

// turnPod is a fake sandbox whose harness turn changes the tree, and whose
// answers to the questions a dropped turn asks are scripted.
type turnPod struct {
	pod
	tip   string
	mu2   sync.Mutex
	looks []string // answers to lookTurn, in order; the last repeats
	kept  string   // the kept turn output, stdout then separator then stderr
}

func (p *turnPod) script(argv []string) client.Ran {
	line := strings.Join(argv, " ")
	switch {
	case strings.Contains(line, "ended %s"):
		p.mu2.Lock()
		defer p.mu2.Unlock()
		if len(p.looks) == 0 {
			return client.Ran{Stdout: "absent\n"}
		}
		s := p.looks[0]
		if len(p.looks) > 1 {
			p.looks = p.looks[1:]
		}
		return client.Ran{Stdout: s + "\n"}
	case strings.Contains(line, turnSep) && strings.Contains(line, "cat"):
		return client.Ran{Stdout: p.kept}
	case slices.Contains(argv, "--skip-git-repo-check"):
		return client.Ran{Stdout: workedTurn}
	case slices.Contains(argv, "commit"):
		p.tip = newSHA
		return client.Ran{}
	case slices.Contains(argv, "rev-parse"):
		if p.tip == "" {
			return client.Ran{Stdout: theSHA + "\n"}
		}
		return client.Ran{Stdout: p.tip + "\n"}
	case slices.Contains(argv, "diff"):
		return client.Ran{Stdout: " 1 file changed, 2 insertions(+)\n"}
	}
	return client.Ran{}
}

func shortenDrop(t *testing.T) {
	t.Helper()
	poll, grace := dropPoll, dropGrace
	dropPoll, dropGrace = 10*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { dropPoll, dropGrace = poll, grace })
}

// A TURN WHOSE ANSWER WAS LOST IS TAKEN FROM WHAT THE POD KEPT, and the run
// goes on to commit and push its work (#252).
func TestATurnWhoseAnswerWasLostContinuesFromTheKeptResult(t *testing.T) {
	shortenDrop(t)
	p := &turnPod{looks: []string{"running", "ended 0"}, kept: workedTurn + "\n" + turnSep + "\n"}
	p.answer = p.script
	servePod(t, &p.pod)
	lost := loseAnswer(t, 1)

	var said []string
	res, err := sandboxRunner{}.Run(context.Background(), "acme", "u_1", aRun(), steps(&said))
	if err != nil {
		t.Fatalf("a run whose turn's answer was lost failed: %v\n%s", err, strings.Join(p.lines(), "\n"))
	}
	if *lost != 1 {
		t.Fatalf("lost %d answers, want 1", *lost)
	}
	if !res.OK || !res.Changed {
		t.Fatalf("the recovered turn's work was not reported: %+v\n%s\nsteps: %s", res, strings.Join(p.lines(), "\n | "), strings.Join(said, "\n | "))
	}
	if _, ok := p.did(" push "); !ok {
		t.Fatalf("nothing was pushed:\n%s", strings.Join(p.lines(), "\n"))
	}
	if _, ok := p.did(".done"); !ok {
		t.Fatalf("the kept turn output was not cleaned up:\n%s", strings.Join(p.lines(), "\n"))
	}
}

// A TURN THAT ENDED WITH AN ERROR IS RECOVERED WITH ITS EXIT STATUS.
func TestARecoveredTurnKeepsItsExitStatus(t *testing.T) {
	shortenDrop(t)
	p := &turnPod{looks: []string{"ended 3"}, kept: "" + "\n" + turnSep + "\nthe harness failed\n"}
	p.answer = p.script
	servePod(t, &p.pod)
	in := sandbox{ctx: context.Background(), id: "sbx_1"}
	ran, err := in.afterDrop(context.Background(), "/tmp/hanzo-run/turn.00", errors.New("http: read response: EOF"))
	if err != nil {
		t.Fatalf("afterDrop: %v", err)
	}
	if ran.ExitCode != 3 || ran.Stderr != "the harness failed\n" || ran.Stdout != "" {
		t.Fatalf("recovered %+v, want exit 3 and the kept stderr", ran)
	}
}

// WHEN NOTHING CAN BE RECOVERED, THE ERROR SAYS WHAT STOPPED.
func TestADroppedTurnSaysWhetherTheSandboxTheAgentOrTheConnectionStopped(t *testing.T) {
	for _, tc := range []struct {
		name  string
		looks []string
		want  string
	}{
		{"the agent stopped", []string{"stopped"}, "the agent stopped"},
		{"still running, then gone", []string{"running", "stopped"}, "the agent stopped"},
		{"no trace of the turn", []string{"absent"}, "the connection to the sandbox stopped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shortenDrop(t)
			p := &turnPod{looks: tc.looks}
			p.answer = p.script
			servePod(t, &p.pod)
			in := sandbox{ctx: context.Background(), id: "sbx_1"}
			_, err := in.afterDrop(context.Background(), "/tmp/hanzo-run/turn.00", errors.New("http: read response: EOF"))
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "read response: EOF") {
				t.Fatalf("afterDrop = %v, want %q and the original error", err, tc.want)
			}
		})
	}
}

// A SANDBOX THAT SAYS THE POD IS LOST IS THE SANDBOX STOPPING.
func TestADroppedTurnWhoseSandboxLostItsPodSaysTheSandboxStopped(t *testing.T) {
	shortenDrop(t)
	p := &turnPod{}
	p.answer = p.script
	p.refuse = func(argv []string) error {
		if strings.Contains(strings.Join(argv, " "), "ended %s") {
			return zip.Errorf(http.StatusServiceUnavailable, "sandbox sbx_1 lost its pod (Evicted) and has a new one under the same id")
		}
		return nil
	}
	servePod(t, &p.pod)
	in := sandbox{ctx: context.Background(), id: "sbx_1"}
	_, err := in.afterDrop(context.Background(), "/tmp/hanzo-run/turn.00", errors.New("http: read response: EOF"))
	if err == nil || !strings.Contains(err.Error(), "the sandbox stopped") {
		t.Fatalf("afterDrop = %v, want the sandbox stopped", err)
	}
}

// A SANDBOX APP THAT STOPS ANSWERING IS THE CONNECTION STOPPING, and one that
// comes back and says the sandbox is gone is the sandbox stopping.
func TestADroppedTurnWhoseSandboxStaysSilentSaysWhatStopped(t *testing.T) {
	for _, tc := range []struct {
		name string
		back error
		want string
	}{
		{"silent", zip.Errorf(http.StatusBadGateway, "zip: call sandbox_run at /var/lib/cloud/run/sandbox.sock: http: read response: EOF"), "the connection to the sandbox stopped: it did not answer again"},
		{"gone", zip.ErrNotFound("sandbox not found"), "the sandbox stopped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shortenDrop(t)
			p := &turnPod{}
			p.answer = p.script
			p.refuse = func(argv []string) error {
				if slices.Equal(argv, []string{"true"}) || strings.Contains(strings.Join(argv, " "), "ended %s") {
					return tc.back
				}
				return nil
			}
			servePod(t, &p.pod)
			in := sandbox{ctx: context.Background(), id: "sbx_1"}
			_, err := in.afterDrop(context.Background(), "/tmp/hanzo-run/turn.00", errors.New("http: read response: EOF"))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("afterDrop = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestDroppedRecognizesALostAnswer(t *testing.T) {
	for _, s := range []string{
		"zip: call sandbox_run at /var/lib/cloud/run/sandbox.sock: http: read response: EOF",
		"read: connection reset by peer",
		"unexpected EOF",
	} {
		if !dropped(errors.New(s)) {
			t.Errorf("dropped(%q) = false", s)
		}
	}
	for _, err := range []error{
		errors.New("context deadline exceeded"),
		context.Canceled,
		zip.Errorf(http.StatusBadGateway, "exec: urpc EOF"),
		zip.Errorf(http.StatusNotFound, "sandbox not found"),
		nil,
	} {
		if dropped(err) {
			t.Errorf("dropped(%v) = true", err)
		}
	}
}
