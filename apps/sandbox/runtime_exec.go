package sandbox

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/k8s"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	utilexec "k8s.io/client-go/util/exec"
)

// purge deletes the project VOLUME. Separate from stop, and opt-in, because the
// volume holds the only copy of the checkout and the caches.
func (r *runtime) purge(ctx context.Context, m Sandbox) error {
	r, err := r.on(ctx, m)
	if err != nil {
		return err
	}
	if m.Volume == "" {
		return nil
	}
	err = r.dyn.Resource(k8s.Volumes).Namespace(r.ns).Delete(ctx, m.Volume, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// exec runs argv in the sandbox and collects what it produced.
//
// The sandbox is addressed by POD NAME through the apiserver. There is no
// address to go stale, no shared key to present and no way for this call to
// arrive at a pod belonging to somebody else — a name is minted once per sandbox
// and never reused, so the recycled-address break the predecessor defended
// against with a header cannot be spelled here.
// say, when a caller named a session, is handed THE SAME BYTES on their way to
// the buffers, so a watcher reads the program's output while it is still being
// written. It is a pass-through and never a second read: a tap that re-ran the
// command to observe it would be observing a different command.
func (r *runtime) exec(ctx context.Context, m Sandbox, argv []string, stdin io.Reader, timeoutSec int, say *tell) (ExecResult, error) {
	r, err := r.forSession(ctx, m)
	if err != nil {
		return ExecResult{}, err
	}
	if m.Status != statusRunning || m.Pod == "" {
		return ExecResult{}, fmt.Errorf("sandbox is %s", cmp.Or(m.Status, "unknown"))
	}
	// THE CALLER'S TIMEOUT IS THE DEADLINE, longer or shorter. execTimeout is what a
	// call that names none gets; it was also a ceiling a longer ask could not pass,
	// which cut a run its caller gave an hour at fifteen minutes. The most a caller
	// can name is the sandbox's whole life (Run clamps it there).
	d := r.execTimeout
	if timeoutSec > 0 {
		d = time.Duration(timeoutSec) * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()

	if m.Runtime == hanzoVMClass && r.vm != nil {
		return r.vm.ExecSandbox(ctx, m, argv, stdin, say)
	}

	var out, errb capped
	so, se := io.Writer(&out), io.Writer(&errb)
	if say != nil {
		// BOTH streams, through one tell. A failing command says why on stderr, and
		// a watcher that only saw stdout would watch the silence.
		so, se = io.MultiWriter(&out, say.stdout()), io.MultiWriter(&errb, say)
	}
	err = r.str.stream(ctx, r.ns, m.Pod, argv, stdin, so, se)
	res := ExecResult{Stdout: out.String(), Stderr: errb.String()}
	if err == nil {
		return res, nil
	}
	// A non-zero exit is the PROGRAM's answer, not a transport failure, so it
	// comes back as data with a 0-error. Everything else is a real failure of the
	// channel and is reported as one.
	var code utilexec.CodeExitError
	if ok := asCodeExit(err, &code); ok {
		res.ExitCode = code.Code
		return res, nil
	}
	return res, err
}

// tty runs argv on a PSEUDO-TERMINAL inside the sandbox and stays for as long as
// the person on the other end does.
//
// It is a different call from exec and not a flag on it, because almost nothing
// they do is the same. exec bounds the run with a timeout, buffers both streams
// to a ceiling and reports an exit code; a terminal has no timeout that is not an
// insult to whoever is typing, keeps nothing (the bytes go straight to the
// socket), and ends when the shell does. What they share is the channel, which is
// the one thing that is stated once.
//
// STDERR IS NOT REQUESTED. A pty has one stream by construction — the kernel
// merges them onto the same device — and asking the apiserver for a second one on
// a TTY session is rejected outright.
func (r *runtime) tty(ctx context.Context, m Sandbox, argv []string, stdin io.Reader, stdout io.Writer, size remotecommand.TerminalSizeQueue) error {
	r, err := r.forSession(ctx, m)
	if err != nil {
		return err
	}
	if m.Status != statusRunning || m.Pod == "" {
		return fmt.Errorf("sandbox is %s", cmp.Or(m.Status, "unknown"))
	}
	return r.str.tty(ctx, r.ns, m.Pod, argv, stdin, stdout, size)
}

// screen carries the sandbox's DISPLAY out as bytes: RFB, exactly as the VNC
// server inside the pod speaks it, in both directions.
//
// It is the third shape of the one channel and not a third channel. There is no
// address to dial — the desktop image binds its VNC server to loopback on
// purpose, so the pod network can no more reach a screen than the internet can —
// and the exec subresource is the only way into a sandbox that exists. `socat`
// joins that stream to the loopback port, and what comes back is the protocol
// unaltered: this function transports and never interprets.
//
// NO TTY, and that is the difference that matters. A pty translates — CR to LF,
// among others — and RFB is arbitrary bytes, so a screen on a terminal is a
// screen that corrupts the moment a pixel happens to be 0x0d. The plain stream
// carries what it is given.
//
// stderr is COLLECTED rather than discarded, because the one failure anybody
// will hit says its whole reason there. A pod whose screen is not running
// refuses the connection, socat says so in one line and exits non-zero, and
// without this the person watching gets a blank rectangle and a close frame that
// says the command exited. With it, they get "connection refused".
func (r *runtime) screen(ctx context.Context, m Sandbox, in io.Reader, out io.Writer) error {
	r, err := r.forSession(ctx, m)
	if err != nil {
		return err
	}
	if m.Status != statusRunning || m.Pod == "" {
		return fmt.Errorf("sandbox is %s", cmp.Or(m.Status, "unknown"))
	}
	var why capped
	err = r.str.stream(ctx, r.ns, m.Pod,
		[]string{"socat", "-", "TCP:127.0.0.1:" + strconv.Itoa(rfb)}, in, out, &why)
	if said := strings.TrimSpace(why.String()); err != nil && said != "" {
		return fmt.Errorf("%s", said)
	}
	return err
}

func asCodeExit(err error, out *utilexec.CodeExitError) bool {
	for err != nil {
		if c, ok := err.(utilexec.CodeExitError); ok {
			*out = c
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// capped is an output buffer with a ceiling. A sandbox's whole job is running
// something that might print forever, and an unbounded buffer on the cloud side
// turns that into our memory problem.
type capped struct {
	b   strings.Builder
	cut bool
}

const maxOutput = 1 << 20 // 1 MiB per stream

func (w *capped) Write(p []byte) (int, error) {
	if room := maxOutput - w.b.Len(); room > 0 {
		if len(p) > room {
			p, w.cut = p[:room], true
		}
		w.b.Write(p)
	} else {
		w.cut = true
	}
	return len(p), nil // the writer consumed it; a short write would abort the stream
}

func (w *capped) String() string {
	if w.cut {
		return w.b.String() + "\n[truncated at 1MiB]"
	}
	return w.b.String()
}

// spdy is the real channel: the Kubernetes exec subresource.
type spdy struct{ cfg *rest.Config }

func (s *spdy) stream(ctx context.Context, ns, pod string, argv []string, stdin io.Reader, stdout, stderr io.Writer) error {
	cl, err := rest.RESTClientFor(coreConfig(s.cfg))
	if err != nil {
		return err
	}
	req := cl.Post().Resource("pods").Namespace(ns).Name(pod).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: container,
			Command:   argv,
			Stdin:     stdin != nil,
			Stdout:    true,
			Stderr:    true,
		}, scheme.ParameterCodec)
	ex, err := remotecommand.NewSPDYExecutor(s.cfg, "POST", req.URL())
	if err != nil {
		return err
	}
	return ex.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdin: stdin, Stdout: stdout, Stderr: stderr,
	})
}

func (s *spdy) tty(ctx context.Context, ns, pod string, argv []string, stdin io.Reader, stdout io.Writer, size remotecommand.TerminalSizeQueue) error {
	cl, err := rest.RESTClientFor(coreConfig(s.cfg))
	if err != nil {
		return err
	}
	req := cl.Post().Resource("pods").Namespace(ns).Name(pod).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: container,
			Command:   argv,
			Stdin:     true,
			Stdout:    true,
			Stderr:    false,
			TTY:       true,
		}, scheme.ParameterCodec)
	ex, err := remotecommand.NewSPDYExecutor(s.cfg, "POST", req.URL())
	if err != nil {
		return err
	}
	return ex.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdin: stdin, Stdout: stdout, Tty: true, TerminalSizeQueue: size,
	})
}

// coreConfig points a REST client at the core/v1 group. A copy, because the
// shared config is also the one the SPDY dialer reads.
func coreConfig(in *rest.Config) *rest.Config {
	out := rest.CopyConfig(in)
	out.GroupVersion = &corev1.SchemeGroupVersion
	out.APIPath = "/api"
	out.NegotiatedSerializer = scheme.Codecs.WithoutConversion()
	return out
}
