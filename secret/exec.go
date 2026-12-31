package secret

// exec.go implements `cloud secret exec`: zero-file, zero-K8s-Secret RAM-only
// secret injection via syscall.Exec.
//
//	cloud secret exec --path <p> --key <K>[=<ENV>] [--key …] -- <cmd> [args...]
//	cloud secret exec --ref <p>:<K>[=<ENV>] [--ref …] -- <cmd> [args...]
//
// It exchanges the pod's projected ServiceAccount token over Pure-PQ ZAP,
// fetches every requested key into memory, merges them into the child's
// environment slice, and replaces itself with <cmd> via syscall.Exec. Nothing
// touches disk and no Kubernetes Secret object is created.

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
)

// Overridable in unit tests so exec behavior is verified without replacing the
// test runner process.
var (
	execLookPath = exec.LookPath
	execProcess  = syscall.Exec
)

type execBinding struct {
	path string
	key  string
	env  string
}

type execPlan struct {
	groups   []pathGroup
	bindings []execBinding
	cmd      []string
}

// execFlagState captures --path, --key, and --ref in left-to-right CLI order so
// a caller can either pass one --path with multiple --key flags (in any order)
// or repeat --path to scope groups of --key flags, or use --ref path:key[=ENV].
type execFlagState struct {
	currentPath string
	pathCount   int
	bindings    []execBinding
}

type pathFlag struct{ st *execFlagState }

func (f *pathFlag) String() string {
	if f == nil || f.st == nil {
		return ""
	}
	return f.st.currentPath
}
func (f *pathFlag) Set(v string) error {
	p := strings.Trim(strings.TrimSpace(v), "/")
	if p == "" {
		return errors.New("path must not be empty")
	}
	f.st.currentPath = p
	f.st.pathCount++
	return nil
}

type keyFlag struct{ st *execFlagState }

func (f *keyFlag) String() string { return "" }
func (f *keyFlag) Set(v string) error {
	key, envName, renamed := strings.Cut(v, "=")
	if !renamed {
		envName = key
	}
	if !name(key) {
		return fmt.Errorf("%q is not a secret name", key)
	}
	if !validEnvName(envName) {
		return fmt.Errorf("%q is not a valid environment variable name", envName)
	}
	f.st.bindings = append(f.st.bindings, execBinding{
		path: f.st.currentPath,
		key:  key,
		env:  envName,
	})
	return nil
}

type refFlag struct{ st *execFlagState }

func (f *refFlag) String() string { return "" }
func (f *refFlag) Set(v string) error {
	rawPath, rest, ok := strings.Cut(v, ":")
	if !ok {
		return fmt.Errorf("%q must have the form <path>:<key>[=<ENV>]", v)
	}
	p := strings.Trim(strings.TrimSpace(rawPath), "/")
	if p == "" {
		return fmt.Errorf("%q has an empty path", v)
	}
	key, envName, renamed := strings.Cut(rest, "=")
	if !renamed {
		envName = key
	}
	if !name(key) {
		return fmt.Errorf("%q is not a secret name", key)
	}
	if !validEnvName(envName) {
		return fmt.Errorf("%q is not a valid environment variable name", envName)
	}
	f.st.bindings = append(f.st.bindings, execBinding{
		path: p,
		key:  key,
		env:  envName,
	})
	return nil
}

func parseExecArgs(args []string) (*execPlan, error) {
	st := &execFlagState{}
	set := flag.NewFlagSet("cloud secret exec", flag.ContinueOnError)
	set.Var(&pathFlag{st: st}, "path", "coordinate beneath your org's root; repeat to group subsequent --key flags")
	set.Var(&keyFlag{st: st}, "key", "secret name to inject, or KEY=ENV when the process reads another env name; repeat for more than one")
	set.Var(&refFlag{st: st}, "ref", "full secret coordinate <path>:<key>[=<ENV>]; repeat for multi-path injection")
	if err := set.Parse(args); err != nil {
		return nil, err
	}

	cmdArgs := set.Args()
	if len(cmdArgs) == 0 || strings.TrimSpace(cmdArgs[0]) == "" {
		return nil, errors.New("cloud secret exec: command is required after --")
	}
	if len(st.bindings) == 0 {
		return nil, errors.New("cloud secret exec: name at least one --key or --ref")
	}

	// If exactly one --path was provided after --key (e.g. `--key K --path p`),
	// backfill bindings whose path was not yet set. When multiple --path flags
	// are given, any --key before the first --path is ambiguous and rejected.
	for i := range st.bindings {
		if st.bindings[i].path != "" {
			continue
		}
		if st.pathCount == 1 {
			st.bindings[i].path = st.currentPath
			continue
		}
		if st.pathCount == 0 {
			return nil, errors.New("cloud secret exec: --path is required when using --key")
		}
		return nil, fmt.Errorf("cloud secret exec: --key %q appeared before any --path", st.bindings[i].key)
	}

	seenEnv := make(map[string]struct{}, len(st.bindings))
	groupIdx := make(map[string]int)
	var groups []pathGroup
	for _, b := range st.bindings {
		if _, dup := seenEnv[b.env]; dup {
			return nil, fmt.Errorf("cloud secret exec: duplicate target environment variable %q", b.env)
		}
		seenEnv[b.env] = struct{}{}
		idx, ok := groupIdx[b.path]
		if !ok {
			idx = len(groups)
			groupIdx[b.path] = idx
			groups = append(groups, pathGroup{path: b.path})
		}
		groups[idx].keys = append(groups[idx].keys, b.key)
	}

	return &execPlan{
		groups:   groups,
		bindings: st.bindings,
		cmd:      cmdArgs,
	}, nil
}

func execWithSecrets(ctx context.Context, args []string) error {
	plan, err := parseExecArgs(args)
	if err != nil {
		return err
	}

	values, err := bootGroups(ctx, plan.groups)
	if err != nil {
		return err
	}

	injected := make(map[string]string, len(plan.bindings))
	for _, b := range plan.bindings {
		injected[b.env] = values[secretCoord{path: b.path, key: b.key}]
	}

	binary, err := execLookPath(plan.cmd[0])
	if err != nil {
		return fmt.Errorf("cloud secret exec: lookup %q: %w", plan.cmd[0], err)
	}

	envSlice := mergeEnv(os.Environ(), injected)
	// Count and target command only — never log secret values.
	fmt.Fprintf(os.Stderr, "cloud secret exec: injecting %d secret(s) into %s\n", len(injected), plan.cmd[0])
	if err := execProcess(binary, plan.cmd, envSlice); err != nil {
		return fmt.Errorf("cloud secret exec: exec %s: %w", binary, err)
	}
	return nil
}

// mergeEnv copies base, removes any entries whose key is overridden by
// injected, and appends injected entries in deterministic key order.
func mergeEnv(base []string, injected map[string]string) []string {
	out := make([]string, 0, len(base)+len(injected))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok {
			if _, override := injected[k]; override {
				continue
			}
		}
		out = append(out, entry)
	}
	keys := make([]string, 0, len(injected))
	for k := range injected {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		out = append(out, k+"="+injected[k])
	}
	return out
}

func validEnvName(k string) bool {
	if k == "" || k != strings.TrimSpace(k) {
		return false
	}
	return !strings.ContainsAny(k, "=\x00\r\n \t")
}
