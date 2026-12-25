package cloud

import (
	"errors"
	"sync"
)

// unclosed holds every OrgStore this process made and has not closed. A store's
// file is written when it closes, so the host closes what is left after the
// drain, whether or not the app registered a shutdown hook for it.
var (
	unclosedMu sync.Mutex
	unclosed   = map[interface{ CloseAll() error }]struct{}{}
)

func track(s interface{ CloseAll() error }) {
	unclosedMu.Lock()
	defer unclosedMu.Unlock()
	unclosed[s] = struct{}{}
}

func untrack(s interface{ CloseAll() error }) {
	unclosedMu.Lock()
	defer unclosedMu.Unlock()
	delete(unclosed, s)
}

// CloseStores closes every OrgStore still open. A host calls it once requests
// have drained and the apps' shutdown hooks have run.
func CloseStores() error {
	unclosedMu.Lock()
	left := make([]interface{ CloseAll() error }, 0, len(unclosed))
	for s := range unclosed {
		left = append(left, s)
	}
	unclosedMu.Unlock()
	var errs []error
	for _, s := range left {
		errs = append(errs, s.CloseAll())
	}
	return errors.Join(errs...)
}
