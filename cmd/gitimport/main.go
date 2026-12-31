package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"time"

	"hanzo.ai/cloud/apps/git"
	"hanzo.ai/cloud/apps/git/factoryimport"
	"hanzo.ai/cloud/apps/git/objects"
	"hanzo.ai/cloud/factory"
	_ "hanzo.ai/cloud/internal/driver/postgres"
	_ "hanzo.ai/cloud/internal/driver/s3"
	"hanzo.ai/cloud/sdk/egress"
	"hanzo.ai/cloud/sdk/locus"
	"hanzo.ai/cloud/sdk/object"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/namespace"
)

func main() {
	var (
		host    = flag.String("forge", "https://git.hanzo.ai", "Hanzo Factory base URL")
		list    = flag.Bool("list", false, "list every repository the credential can see and register it")
		repos   = flag.String("repos", "", "owner/name,owner/name: register these (instead of -list)")
		workers = flag.Int("workers", 4, "repositories copied at once")
		maxPack = flag.Int64("max-pack-mb", 2048, "largest pack taken in one fetch, in MiB")
		rate    = flag.Int64("rate-mbps", 0, "bandwidth bound across all workers, in MiB/s (0 is none)")
		resync  = flag.Bool("resync", false, "compare repositories already done with Hanzo Factory and fetch the difference")
		retry   = flag.Bool("retry", false, "put failed repositories back to pending")
		sample  = flag.Float64("sample", 0.05, "fraction of repositories over 64 MiB whose clone is checked")
		noClone = flag.Bool("no-clone-check", false, "check refs and counts only")
		bucket  = flag.String("bucket", "hanzo-git", "the pack bucket")
		dir     = flag.String("dir", "", "data directory when there is no CLOUD_SQL_DSN")
		status  = flag.Bool("status", false, "print the registry and exit")
	)
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	if err := run(ctx, log, *host, *list, *repos, *workers, *maxPack<<20, *rate<<20, *resync, *retry, *sample, *noClone, *bucket, *dir, *status); err != nil {
		fmt.Fprintln(os.Stderr, "gitimport:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, log *slog.Logger, host string, list bool, repos string, workers int, maxPack, rate int64,
	resync, retry bool, sample float64, noClone bool, bucket, dir string, status bool) error {
	if dir == "" && locus.DSN() == "" {
		return fmt.Errorf("set CLOUD_SQL_DSN, or -dir for files")
	}
	regdb, err := locus.Open(namespace.System(), "gitimport", dir)
	if err != nil {
		return err
	}
	reg, err := factoryimport.OpenRegistry(ctx, regdb)
	if err != nil {
		return err
	}
	if status {
		return report(ctx, reg)
	}
	// The packs go to the deployment's shared store: an import onto this machine's
	// disk would be a copy nothing else reads.
	if !object.ConfiguredShared() {
		return fmt.Errorf("S3_ADMIN_ENDPOINT, S3_ADMIN_ACCESS_KEY and S3_ADMIN_SECRET_KEY name the pack store")
	}
	if err := object.Check(); err != nil {
		return fmt.Errorf("the pack store: %w", err)
	}
	blobs := objects.Bucket(object.Default(), bucket)
	var mu sync.Mutex
	stores := map[string]*objects.Store{}
	metaStores := map[string]*git.Store{}
	token := strings.TrimSpace(os.Getenv("HANZO_TOKEN"))
	base := strings.TrimSuffix(host, "/")
	if !strings.Contains(base, "://") {
		base = "https://" + base
	}
	openMeta := func(org string) (*git.Store, error) {
		mu.Lock()
		defer mu.Unlock()
		if s, ok := metaStores[org]; ok {
			return s, nil
		}
		ns, err := principal.OrgNamespace(org, "")
		if err != nil {
			return nil, err
		}
		db, err := locus.Open(ns, "git", dir)
		if err != nil {
			return nil, err
		}
		s, err := git.OpenStore(db)
		if err != nil {
			return nil, err
		}
		metaStores[org] = s
		return s, nil
	}
	im, err := factoryimport.New(factoryimport.Config{
		Registry: reg,
		Stores: func(org string) (*objects.Store, error) {
			mu.Lock()
			defer mu.Unlock()
			if s, ok := stores[org]; ok {
				return s, nil
			}
			ns, err := principal.OrgNamespace(org, "")
			if err != nil {
				return nil, err
			}
			db, err := locus.Open(ns, "objects", dir)
			if err != nil {
				return nil, err
			}
			s, err := objects.Open(db, blobs, ns)
			if err != nil {
				return nil, err
			}
			stores[org] = s
			return s, nil
		},
		// The org whose store holds a namespace is the closed estate table's (hanzoai,
		// hanzo-inc, zenlm, luxfi, ...); a namespace it does not name is its own org.
		Org: func(owner string) string {
			if o, err := factory.AccountOrg(owner); err == nil {
				return o
			}
			return factoryimport.DefaultOrg(owner)
		},
		OnSync: func(ctx context.Context, sr factoryimport.SyncedRepo) error {
			st, err := openMeta(sr.Org)
			if err != nil {
				return err
			}
			now := time.Now().Unix()
			return st.UpsertFactoryRepo(ctx, git.Repo{
				ID:            sr.StoreID,
				Org:           sr.Org,
				Project:       strings.ToLower(strings.TrimSpace(sr.Owner)),
				Name:          strings.ToLower(strings.TrimSpace(sr.Repo)),
				Description:   sr.Description,
				DefaultBranch: sr.DefaultBranch,
				Public:        sr.Public,
				SizeBytes:     sr.SizeBytes,
				Origin:        "",
				CreatedAt:     now,
				UpdatedAt:     now,
			})
		},
		Remote: func(owner, repo string) *factoryimport.Remote {
			r := &factoryimport.Remote{URL: base + "/" + owner + "/" + repo + ".git", Throttle: throttle}
			if token != "" {
				r.User, r.Password = "hanzo", token
			}
			r.HTTP = egress.ClientWithTransport(-1, func(tr *http.Transport) {
				tr.ResponseHeaderTimeout = 5 * time.Minute
				tr.MaxIdleConnsPerHost = 16
			})
			return r
		},
		Workers: workers,
		MaxPack: maxPack,
		Resync:  resync,
		Verify:  factoryimport.Verify{NoClone: noClone, Sample: sample},
		Holder:  holder(),
		Log:     log,
	})
	if err != nil {
		return err
	}
	throttle = factoryimport.NewThrottle(rate)

	var items []factoryimport.Item
	switch {
	case repos != "":
		for _, r := range strings.Split(repos, ",") {
			owner, name, ok := strings.Cut(strings.TrimSpace(r), "/")
			if !ok {
				return fmt.Errorf("-repos wants owner/name, got %q", r)
			}
			items = append(items, factoryimport.Item{Owner: owner, Repo: strings.TrimSuffix(name, ".git")})
		}
	case list:
		if items, err = factoryimport.Discover(ctx, nil, base, token); err != nil {
			return err
		}
		log.Info("listed", "repositories", len(items))
	}
	if err := im.Register(ctx, items); err != nil {
		return err
	}
	if retry {
		all, err := reg.All(ctx)
		if err != nil {
			return err
		}
		for _, x := range all {
			if x.State == factoryimport.Failed {
				_ = reg.Reset(ctx, x.Owner, x.Repo)
			}
		}
	}
	started := time.Now()
	sum, err := im.Run(ctx)
	log.Info("finished", "done", sum.Done, "failed", sum.Failed, "unchanged", sum.Unchanged,
		"bytes", sum.Bytes, "took", time.Since(started).Round(time.Second).String())
	if err != nil {
		return err
	}
	return report(ctx, reg)
}

// throttle is shared by every remote the config builds; it is set before the first run.
var throttle *factoryimport.Throttle

func holder() string {
	h, _ := os.Hostname()
	return fmt.Sprintf("%s/%d", h, os.Getpid())
}

func report(ctx context.Context, reg *factoryimport.Registry) error {
	all, err := reg.All(ctx)
	if err != nil {
		return err
	}
	by := map[string]int{}
	var bytes int64
	for _, x := range all {
		by[x.State]++
		bytes += x.Bytes
		if x.State == factoryimport.Failed {
			fmt.Printf("failed  %s/%s (attempt %d): %s\n", x.Owner, x.Repo, x.Attempts, x.Error)
		}
	}
	fmt.Printf("repositories %d: pending %d, running %d, done %d, failed %d; %d bytes stored\n",
		len(all), by[factoryimport.Pending], by[factoryimport.Running], by[factoryimport.Done], by[factoryimport.Failed], bytes)
	return nil
}
