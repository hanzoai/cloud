// Copyright © 2026 Hanzo AI. MIT License.

package git

import (
	"context"
	"errors"
	"fmt"
	"time"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/client"
	iampeer "hanzo.ai/cloud/client/iam"
	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/sdk"
)

// A forge account that signs in is bound to an IAM subject (its login_name).
// When IAM deletes that subject or forbids it, the account stays able to sign in
// until something bars it. lapse does, every lapseEvery, on the one process
// holding the loop's lease.

// lapseEvery is how often the forge's signing-in accounts are checked against
// IAM's directory.
const lapseEvery = 15 * time.Minute

// lapseFloor is how many accounts one pass may always bar. Past it a pass bars
// at most a tenth of the accounts: a directory that leaves out more is read as a
// failed directory, and the pass bars nobody.
const lapseFloor = 5

// directoryFn is IAM's directory, a variable so a test can answer it.
var directoryFn = iampeer.IAMDirectory

// runLapse runs lapse every lapseEvery until ctx ends.
func runLapse(s *cloud.Service[state], ctx context.Context) {
	lead := s.Coord.Lead("git:lapse")
	t := time.NewTicker(lapseEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_ = lead.Do(ctx, func(ctx context.Context) {
				barred, err := lapse(ctx)
				for _, b := range barred {
					s.Log.Warn("git: forge account barred: its IAM subject is deleted or forbidden", "login", b.Login, "subject", b.Subject)
				}
				if err != nil {
					s.Log.Warn("git: barring the forge accounts of lapsed IAM subjects", "barred", len(barred), "err", err)
				}
			})
		}
	}
}

// lapse bars every forge account whose IAM subject the directory no longer
// holds or holds forbidden, and answers the accounts it barred. A directory that
// cannot be read, names nobody, or would bar more than the ceiling bars nobody.
func lapse(ctx context.Context) ([]forge.Signer, error) {
	fc, err := madeSource(ctx)
	if err != nil {
		return nil, fmt.Errorf("the forge is unreachable: %w", err)
	}
	m := fc.Machine()
	signers, err := m.Signers(ctx)
	if err != nil || len(signers) == 0 {
		return nil, err
	}
	dir, err := directoryFn(cloud.For(ctx, authz.AdminOrg))
	if err != nil {
		return nil, fmt.Errorf("read the IAM directory: %w", err)
	}
	if dir == nil || len(dir.Users) == 0 {
		return nil, errors.New("the IAM directory names nobody")
	}
	gone := lapsed(signers, dir.Users)
	if ceiling := max(lapseFloor, len(signers)/10); len(gone) > ceiling {
		return nil, fmt.Errorf("%d of %d accounts have no live IAM subject, past the ceiling of %d: none barred", len(gone), len(signers), ceiling)
	}
	var barred []forge.Signer
	var errs []error
	for _, g := range gone {
		if err := m.Bar(ctx, g); err != nil {
			errs = append(errs, fmt.Errorf("bar %s: %w", g.Login, err))
			continue
		}
		barred = append(barred, g)
	}
	return barred, errors.Join(errs...)
}

// lapsed is the signers whose subject users does not hold, or holds forbidden.
func lapsed(signers []forge.Signer, users []client.DirectoryUser) []forge.Signer {
	live := make(map[string]bool, len(users))
	for _, u := range users {
		if !u.Forbidden {
			live[u.ID] = true
		}
	}
	var out []forge.Signer
	for _, s := range signers {
		if !live[s.Subject] {
			out = append(out, s)
		}
	}
	return out
}
