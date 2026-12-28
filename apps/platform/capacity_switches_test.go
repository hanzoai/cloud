package platform

import (
	"context"
	"maps"
	"net"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"zap-proto.io/zip"

	"hanzo.ai/cloud/client"
	flagsplane "hanzo.ai/cloud/client/flag"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/plane"
)

func TestRunnerMemorySwitchesApplyLiveWithoutRestart(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "zflag-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	t.Setenv("ZIP_RUNTIME_DIR", sockDir)
	plane.Unbind()
	cloud.ResetPlane()
	var mu sync.Mutex
	flags := map[string]int{}
	cloud.Plane().Post("/flags/value", func(_ context.Context, in *client.FlagValueIn) (*client.FlagValue, error) {
		mu.Lock()
		n, ok := flags[in.Key]
		mu.Unlock()
		if ok {
			return &client.FlagValue{Value: strconv.Itoa(n), N: n, Set: true}, nil
		}
		def, _ := strconv.Atoi(in.Default)
		return &client.FlagValue{Value: in.Default, N: def}, nil
	}, zip.WithOperationID(client.FlagsValue))
	stop, err := cloud.ServePlane(flagsplane.App, nil)
	if err != nil {
		t.Fatalf("ServePlane(flag): %v", err)
	}
	t.Cleanup(func() { _ = stop(); cloud.ResetPlane() })
	for range 200 {
		if c, derr := net.Dial("unix", zip.SocketPath(flagsplane.App)); derr == nil {
			_ = c.Close()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	setFlags := func(kv map[string]int) {
		mu.Lock()
		defer mu.Unlock()
		clear(flags)
		maps.Copy(flags, kv)
	}

	ctx := context.Background()
	n := node{labels: map[string]string{"kubernetes.io/arch": "arm64"}}

	// 1. Default seeds match standardMem (3Gi) and standardMin (1Gi).
	pol := runnerPolicy(ctx)
	if pol.baseMem != 3072*mi || pol.floorMem != 1024*mi {
		t.Fatalf("default runnerPolicy = (%d, %d), want (3Gi, 1Gi)", pol.baseMem, pol.floorMem)
	}

	// 2. Live SuperAdmin update applies immediately to standard pools without restart.
	setFlags(map[string]int{
		client.PlatformRunnerBaselineMemMiB: 4096,
		client.PlatformRunnerFloorMemMiB:    1536,
	})
	pol = runnerPolicy(ctx)
	pl := placement{
		standard: true,
		policy:   pol,
		runs:     map[string][]run{"arm64": {{mem: 512 * mi}, {mem: 512 * mi}, {mem: 512 * mi}}},
	}
	base, least := pl.memory(n)
	if base != 4096*mi || least != 1536*mi {
		t.Fatalf("warm live pl.memory = (%d, %d), want (4Gi, 1.5Gi)", base, least)
	}

	// 3. Floor > baseline clamps to baseline.
	setFlags(map[string]int{
		client.PlatformRunnerBaselineMemMiB: 2048,
		client.PlatformRunnerFloorMemMiB:    4096,
	})
	pol = runnerPolicy(ctx)
	if pol.baseMem != 2048*mi || pol.floorMem != 2048*mi {
		t.Fatalf("clamped runnerPolicy = (%d, %d), want (2Gi, 2Gi)", pol.baseMem, pol.floorMem)
	}

	// 4. Out-of-range values fall back to compiled seeds (3Gi / 1Gi).
	setFlags(map[string]int{
		client.PlatformRunnerBaselineMemMiB: 64,
		client.PlatformRunnerFloorMemMiB:    99999,
	})
	pol = runnerPolicy(ctx)
	if pol.baseMem != 3072*mi || pol.floorMem != 1024*mi {
		t.Fatalf("fallback runnerPolicy = (%d, %d), want (3Gi, 1Gi)", pol.baseMem, pol.floorMem)
	}
}
