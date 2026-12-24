package coding

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"syscall"
	"time"

	"hanzo.ai/cloud/client"
	sandboxpeer "hanzo.ai/cloud/client/sandbox"
	"zap-proto.io/zip"
)

// A TURN WHOSE ANSWER WAS LOST ON THE WAY BACK (#252).
//
// A coding run's harness turn is one sandbox_run call that answers when the
// harness ends. On 2026-12-12 such a call ended in
// "zip: call sandbox_run at /var/lib/cloud/run/sandbox.sock: http: read response: EOF":
// the connection to the sandbox app closed before its answer arrived, and the
// run failed with that line and nothing else, 106 seconds in, with no
// artifacts. The line does not say whether the sandbox stopped, the agent
// stopped, or only the connection between them did, and a turn still running,
// or already finished, in the pod was thrown away with it.
//
// Closing the caller's side of an exec stops nothing in the pod (see end), so
// after such a drop the turn usually goes on. solo keeps each turn's output
// (group.d while it runs, group.done after it ends) and its exit status
// (group.exit), so the runner can ask the pod what became of the turn:
//
//	ended     the turn ended and kept its result: that result is the turn's.
//	running   the turn is still going: wait for it, then take its result.
//	stopped   the turn's wrapper is gone without leaving a result: the agent
//	          stopped without finishing its turn.
//	absent    the turn left no trace: it never started its wrapper, or its pod
//	          was replaced (a new pod has an empty /tmp).
//
// When the pod cannot be asked at all, the sandbox itself is asked with a short
// command: if that answers, the sandbox is up and it was the connection that
// stopped; if the sandbox says it lost its pod or is gone, the sandbox stopped.

// dropPoll is how often a turn still running after a drop is asked about, and
// dropGrace how long the sandbox is given to answer again before the connection
// is declared stopped. Vars so a test can shorten them.
var (
	dropPoll  = 2 * time.Second
	dropGrace = 30 * time.Second
)

// dropAsk bounds one question to the pod.
const dropAsk = 20 * time.Second

// dropped reports a sandbox_run whose connection ended before an answer came
// back: the peer closed it (EOF), reset it, or the socket went away. A refusal
// the sandbox answered with, a timeout, and a cancelled call are not drops.
func dropped(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, net.ErrClosed) {
		return true
	}
	msg := err.Error()
	for _, s := range []string{
		"read response: EOF", "unexpected EOF", "connection reset by peer", "broken pipe",
		"use of closed network connection", "connection closed",
	} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// lookTurn is what the pod says about a turn whose answer was lost.
const lookTurn = `g=$1
if [ -f "$g.exit" ]; then
  printf 'ended %s
' "$(head -c 8 "$g.exit" | tr -dc '0-9')"
elif [ -d "$g.d" ]; then
  p=$(head -c 16 "$g" 2>/dev/null)
  case $p in ''|*[!0-9]*) p= ;; esac
  if [ -n "$p" ] && kill -0 "$p" 2>/dev/null; then echo running; else echo stopped; fi
elif [ -f "$g" ]; then
  echo stopped
else
  echo absent
fi`

// keptTurn prints a finished turn's kept output: its stdout, a separator line,
// and its stderr. A turn that stopped without ending left its output in
// group.d; one that ended moved it to group.done.
const keptTurn = `g=$1
d=$g.done; [ -d "$d" ] || d=$g.d
cat "$d/o" 2>/dev/null
printf '
%s
' "$2"
cat "$d/e" 2>/dev/null`

// turnSep separates a kept turn's stdout from its stderr.
const turnSep = "hanzo-turn-output-separator"

// forget removes what a turn kept, once the runner has its result.
func (in sandbox) forget(group string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(in.ctx), dropAsk)
	defer cancel()
	_, _ = runIn(ctx, in.id, []string{"rm", "-rf", "--", group + ".done", group + ".exit", group + ".d"}, int(dropAsk/time.Second), "", "", in.secrets()...)
}

// ask runs one short command in the pod on a context of its own.
func (in sandbox) ask(argv []string) (*client.Ran, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(in.ctx), dropAsk)
	defer cancel()
	return runIn(ctx, in.id, argv, int(dropAsk/time.Second), "", "", in.secrets()...)
}

// afterDrop settles a turn whose sandbox_run call lost its answer. It answers
// the turn's result when the pod kept one, and otherwise an error that says
// whether the sandbox, the agent or the connection stopped, wrapping drop.
func (in sandbox) afterDrop(ctx context.Context, group string, drop error) (*client.Ran, error) {
	var unreachable time.Time
	waiting := false
	for {
		if ctx.Err() != nil {
			return nil, drop
		}
		look, err := in.ask([]string{"sh", "-c", lookTurn, "sh", group})
		switch {
		case err != nil && dropped(err):
			// The sandbox app is not answering. Give it a moment to come back.
			if unreachable.IsZero() {
				unreachable = time.Now()
			}
			if time.Since(unreachable) >= dropGrace {
				return nil, in.unreachable(drop)
			}
			if !waitForRetry(ctx, dropPoll) {
				return nil, drop
			}
			continue
		case err != nil:
			// The sandbox answered, with a refusal.
			return nil, refusedAfterDrop(err, drop)
		}
		unreachable = time.Time{}
		state := strings.TrimSpace(look.Stdout)
		switch {
		case strings.HasPrefix(state, "ended"):
			code, cerr := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(state, "ended")))
			if cerr != nil {
				return nil, fmt.Errorf("the connection to the sandbox stopped (%w), and the agent's turn ended but its exit status was not kept", drop)
			}
			return in.kept(group, code, drop)
		case state == "running":
			waiting = true
			if !waitForRetry(ctx, dropPoll) {
				return nil, drop
			}
		case state == "stopped":
			in.end(group)
			return nil, fmt.Errorf("the agent stopped: its turn's wrapper is gone and left no result after the connection to the sandbox stopped (%w)", drop)
		default: // absent, or an image whose shell answered something else
			if waiting {
				return nil, fmt.Errorf("the agent stopped: its turn was still running after the connection to the sandbox stopped, and then left no result (%w)", drop)
			}
			return nil, fmt.Errorf("the connection to the sandbox stopped (%w); the sandbox is answering again, and the agent's turn left no result there (it never started, or its pod was replaced)", drop)
		}
	}
}

// kept reads a finished turn's kept output and exit status.
func (in sandbox) kept(group string, code int, drop error) (*client.Ran, error) {
	out, err := in.ask([]string{"sh", "-c", keptTurn, "sh", group, turnSep})
	if err != nil {
		return nil, fmt.Errorf("the connection to the sandbox stopped (%w), and the agent's finished turn could not be read back: %w", drop, err)
	}
	stdout, stderr, ok := strings.Cut(out.Stdout, "\n"+turnSep+"\n")
	if !ok {
		stdout = out.Stdout
	}
	return &client.Ran{ExitCode: code, Stdout: stdout, Stderr: stderr}, nil
}

// refusedAfterDrop is the error for a sandbox that answered the question about
// a dropped turn with a refusal.
func refusedAfterDrop(refusal, drop error) error {
	msg := refusal.Error()
	var h *zip.HTTPError
	gone := errors.As(refusal, &h) && h.Status == 404
	if gone || strings.Contains(msg, "lost its pod") || strings.Contains(msg, "not found") || strings.Contains(msg, "sandbox ended") {
		return fmt.Errorf("the sandbox stopped: %s (after the connection to it stopped: %w)", msg, drop)
	}
	return fmt.Errorf("the connection to the sandbox stopped (%w), and the sandbox answered the question about the agent's turn with: %s", drop, msg)
}

// unreachable is the error for a sandbox app that did not answer again within
// dropGrace. One more short command tells a sandbox that stopped from a
// connection that did.
func (in sandbox) unreachable(drop error) error {
	_, err := in.ask([]string{"true"})
	switch {
	case err == nil:
		return fmt.Errorf("the connection to the sandbox stopped (%w); the sandbox is answering again, but the agent's turn could not be read back", drop)
	case dropped(err):
		return fmt.Errorf("the connection to the sandbox stopped: it did not answer again within %s (%w)", dropGrace, drop)
	}
	return refusedAfterDrop(err, drop)
}

// runTurn is the sandbox_run call a harness turn makes. A var so a test can
// lose its answer the way a closed connection does.
var runTurn = sandboxpeer.SandboxRun
