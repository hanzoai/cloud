package agents

import (
	"context"
	"fmt"
)

// DeleteRun removes one run row. It takes back the "running" row a synchronous
// run wrote at its start when the run turns out to be a budget refusal, which is
// not recorded.
func (s *Store) DeleteRun(ctx context.Context, org, id string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM agent_runs WHERE org=$1 AND id=$2`, org, id); err != nil {
		return fmt.Errorf("delete run: %w", err)
	}
	return nil
}
