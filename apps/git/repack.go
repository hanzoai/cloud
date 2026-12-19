package git

import (
	"context"
	"strconv"
	"strings"
)

// Pause only scheduled merges. Pushes, reads and grace-period collection
// remain available. All maintenance owners must use the same setting.
func repackPaused(value string) (bool, error) {
	paused, err := strconv.ParseBool(strings.TrimSpace(value))
	return paused || err != nil, err
}

type objectMaintenance interface {
	Maintain(context.Context) (int, int, error)
	CollectDue(context.Context) (int, error)
}

func runObjectMaintenance(ctx context.Context, st objectMaintenance, paused bool) (int, int, error) {
	if !paused {
		return st.Maintain(ctx)
	}
	collected, err := st.CollectDue(ctx)
	return 0, collected, err
}
