package sites

// remember.go — a site lookup is on the request path of every custom domain, so it
// is given a short time and, when the store does not answer in it, the answer the
// store gave last. A failed lookup with no earlier answer is an error: it is never
// "no such site".

import (
	"context"
	"sync"
	"time"
)

// LookupTimeout bounds one lookup.
const LookupTimeout = 3 * time.Second

// remembered is the number of answers kept of each kind.
const remembered = 8192

type answer struct {
	site  Site
	found bool
}

// memory is a Resolver that keeps what the one it wraps last answered. Sites and
// hosts that are no site are kept apart, so requests for made-up hosts cannot push
// a real site out.
type memory struct {
	Resolver
	within time.Duration

	mu     sync.Mutex
	sites  map[string]answer
	others map[string]answer
}

func remember(r Resolver) Resolver {
	if r == nil {
		return nil
	}
	return &memory{Resolver: r, within: LookupTimeout, sites: map[string]answer{}, others: map[string]answer{}}
}

func (m *memory) Resolve(ctx context.Context, slug string) (Site, bool, error) {
	return m.ask(ctx, slug, func(ctx context.Context) (Site, bool, error) {
		return m.Resolver.Resolve(ctx, slug)
	})
}

func (m *memory) ResolveOrg(ctx context.Context, org, slug string) (Site, bool, error) {
	return m.ask(ctx, org+"\x00"+slug, func(ctx context.Context) (Site, bool, error) {
		return m.Resolver.ResolveOrg(ctx, org, slug)
	})
}

func (m *memory) ask(ctx context.Context, key string, ask func(context.Context) (Site, bool, error)) (Site, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, m.within)
	defer cancel()
	site, found, err := ask(ctx)

	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		if a, ok := m.sites[key]; ok {
			return a.site, a.found, nil
		}
		if a, ok := m.others[key]; ok {
			return a.site, a.found, nil
		}
		return Site{}, false, err
	}
	into, from := m.others, m.sites
	if found {
		into, from = m.sites, m.others
	}
	delete(from, key)
	if _, ok := into[key]; !ok && len(into) >= remembered {
		for k := range into { // any one: the map's order is random
			delete(into, k)
			break
		}
	}
	into[key] = answer{site, found}
	return site, found, nil
}
