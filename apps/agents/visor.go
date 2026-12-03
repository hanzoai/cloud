package agents

import (
	"context"
	"fmt"
	"time"

	"github.com/cilium/tetragon/pkg/ebpf"
	"github.com/cilium/tetragon/pkg/policy"
	"github.com/cilium/tetragon/pkg/audit"
	"github.com/hanzoai/visor/pkg/visor"
)