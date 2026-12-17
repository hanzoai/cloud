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
	o11ypeer "hanzo.ai/cloud/client/o11y"
	"hanzo.ai/cloud/forge"
	"hanzo.ai/cloud/sdk"
)

// A forge account that signs in is bound to an IAM subject (the subject linked
// to it, else its login_name). When IAM deletes that subject or forbids it, the
// account stays able to sign in until something bars it; when IAM reinstates
// it, the bar stays until something lifts it. lapse does both, every lapseEvery,
// on the one process holding the loop's lease.
//
// IAM's directory names the candidates. Each is confirmed by asking IAM for that
// one subject (iampeer.IAMSubject), so a directory that leaves people out bars
// nobody it left out. One pass bars at most lapseCap accounts; the rest wait
// for the next pass, and the pass pages the on-call (o11ypeer.O11yPage), as it
// does when the directory cannot be read. A pass pages once, then again only
// after a pass that refused nothing.

// lapseEvery is how often the forge's accounts are checked against IAM.
const lapseEvery = 15 * time.Minute

// lapseFloor is how many accounts one pass may always bar; past it, a tenth of
// the accounts that sign in.
const lapseFloor = 5

// lapseCap is how many of n signing-in accounts one pass may bar.
func lapseCap(n int) int { return max(lapseFloor, n/10) }

// IAM's directory, one subject as IAM holds it, and the on-call: variables so a
// test can answer them.
var (
	directoryFn = iampeer.IAMDirectory
	subjectFn   = iampeer.IAMSubject
	pageFn      = o11ypeer.O11yPage
)

// pass is what one lapse did.
type pass struct {
	Barred     []forge.Signer
	Reinstated []forge.Signer
	// Refused says why the pass left accounts IAM no longer holds able to sign
	// in: the directory could not be read, or the cap held some back.
	Refused string
}

// runLapse runs lapse every lapseEvery until ctx ends.
func runLapse(s *cloud.Service[state], ctx context.Context) {
	lead := s.Coord.Lead("git:lapse")
	t := time.NewTicker(lapseEvery)
	defer t.Stop()
	paged := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_ = lead.Do(ctx, func(ctx context.Context) {
				p, err := lapse(ctx)
				for _, b := range p.Barred {
					s.Log.Warn("git: forge account barred: IAM deleted or forbids its subject", "login", b.Login, "subject", b.Subject)
				}
				for _, b := range p.Reinstated {
					s.Log.Warn("git: forge account reinstated: IAM holds its subject again", "login", b.Login, "subject", b.Subject)
				}
				if err != nil {
					s.Log.Warn("git: checking the forge's accounts against IAM", "err", err)
				}
				if paged, err = page(ctx, p, paged); err != nil {
					s.Log.Warn("git: paging the on-call", "err", err)
				}
			})
		}
	}
}

// page tells the on-call when p refused and no refusal stands paged, and
// answers whether one now does. A page that did not land is tried again on the
// next refusing pass.
func page(ctx context.Context, p pass, paged bool) (bool, error) {
	switch {
	case p.Refused == "":
		return false, nil
	case paged:
		return true, nil
	}
	text := "git: forge accounts whose IAM subject is deleted or forbidden stay able to sign in: " + p.Refused
	if _, err := pageFn(cloud.For(ctx, authz.AdminOrg), &client.Page{Text: text}); err != nil {
		return false, err
	}
	return true, nil
}

// lapse lifts the bars of the accounts whose subject IAM holds again, then bars
// the accounts whose subject IAM no longer holds or forbids, at most lapseCap.
func lapse(ctx context.Context) (pass, error) {
	var p pass
	fc, err := madeSource(ctx)
	if err != nil {
		return p, fmt.Errorf("the forge is unreachable: %w", err)
	}
	m := fc.Machine()
	platform := cloud.For(ctx, authz.AdminOrg)
	var errs []error

	barred, err := m.Lapsed(ctx)
	if err != nil {
		errs = append(errs, err)
	}
	for _, b := range barred {
		if live, err := standing(platform, b.Subject); err != nil {
			errs = append(errs, err)
		} else if live {
			if err := m.Reinstate(ctx, b); err != nil {
				errs = append(errs, fmt.Errorf("reinstate %s: %w", b.Login, err))
			} else {
				p.Reinstated = append(p.Reinstated, b)
			}
		}
	}

	signers, err := m.Signers(ctx)
	if err != nil || len(signers) == 0 {
		return p, errors.Join(append(errs, err)...)
	}
	dir, err := directoryFn(platform)
	switch {
	case err != nil:
		p.Refused = fmt.Sprintf("IAM's directory could not be read: %v", err)
	case dir == nil || len(dir.Users) == 0:
		p.Refused = "IAM's directory names nobody"
	}
	if p.Refused != "" {
		return p, errors.Join(append(errs, errors.New(p.Refused))...)
	}

	var gone []forge.Signer
	for _, c := range candidates(signers, dir.Users) {
		if live, err := standing(platform, c.Subject); err != nil {
			errs = append(errs, err)
		} else if !live {
			gone = append(gone, c)
		}
	}
	if limit := lapseCap(len(signers)); len(gone) > limit {
		p.Refused = fmt.Sprintf("IAM confirms %d of %d accounts' subjects deleted or forbidden, past one pass's cap of %d: %d wait for the next pass",
			len(gone), len(signers), limit, len(gone)-limit)
		gone = gone[:limit]
	}
	for _, g := range gone {
		if err := m.Bar(ctx, g); err != nil {
			errs = append(errs, fmt.Errorf("bar %s: %w", g.Login, err))
			continue
		}
		p.Barred = append(p.Barred, g)
	}
	return p, errors.Join(errs...)
}

// standing asks IAM whether it holds sub live: a record, not deleted, not forbidden.
func standing(ctx context.Context, sub string) (bool, error) {
	l, err := subjectFn(ctx, &client.SubjectIn{Subject: sub})
	if err != nil {
		return false, fmt.Errorf("ask IAM for %s: %w", sub, err)
	}
	if l == nil {
		return false, fmt.Errorf("ask IAM for %s: no answer", sub)
	}
	return l.Held && !l.Forbidden, nil
}

// candidates is the signers whose subject users does not hold, or holds
// forbidden.
func candidates(signers []forge.Signer, users []client.DirectoryUser) []forge.Signer {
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
