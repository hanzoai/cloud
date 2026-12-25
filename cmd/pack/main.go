package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
)

// host is the binary the image starts: the one layer that differs on every build.
const host = "cloud"

// init is what runs it, as the release does (Dockerfile, ENTRYPOINT).
var entrypoint = []string{"/sbin/tini", "--", "/" + host}

// The user the image runs as: the release's, which the Deployment also states.
const (
	user   = "65532:65532"
	passwd = "root:x:0:0:root:/root:/sbin/nologin\nnobody:x:65534:65534:nobody:/:/sbin/nologin\nnonroot:x:65532:65532:nonroot:/home/nonroot:/sbin/nologin\n"
	group  = "root:x:0:root\nnobody:x:65534:\nnonroot:x:65532:nonroot\n"
)

type options struct {
	base, bin, out  string
	name            string
	source          string
	version, commit string
	groups          int
}

func main() {
	var o options
	flag.StringVar(&o.base, "base", "", "the runtime image: an OCI archive (hanzo build --target runtime -o)")
	flag.StringVar(&o.bin, "bin", "", "the directory of binaries to lay on it; one of them is "+host)
	flag.StringVar(&o.out, "out", "", "the OCI image layout directory to write")
	flag.StringVar(&o.name, "name", "", "the image's name, without a tag")
	flag.StringVar(&o.source, "source", "https://github.com/hanzoai/cloud", "org.opencontainers.image.source")
	flag.StringVar(&o.version, "version", "", "org.opencontainers.image.version")
	flag.StringVar(&o.commit, "revision", "", "org.opencontainers.image.revision")
	flag.IntVar(&o.groups, "groups", 64, "how many layers the apps are spread over")
	flag.Parse()
	if o.base == "" || o.bin == "" || o.out == "" || o.name == "" || o.groups < 1 || flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: pack -base <oci archive> -bin <dir> -out <layout dir> -name <image name> [-version v] [-revision r] [-groups n]")
		os.Exit(2)
	}
	ref, err := pack(o)
	if err != nil {
		fmt.Fprintln(os.Stderr, "pack:", err)
		os.Exit(1)
	}
	fmt.Println(ref)
}

// pack writes the layout and answers the image's reference.
func pack(o options) (string, error) {
	l, err := open(o.out)
	if err != nil {
		return "", err
	}
	base, err := l.adopt(o.base)
	if err != nil {
		return "", fmt.Errorf("%s: %w", o.base, err)
	}
	items, err := binEntries(o.bin)
	if err != nil {
		return "", err
	}
	hasHost := false
	for _, it := range items {
		if it.name == host && it.linkname == "" {
			hasHost = true
		}
	}
	if !hasHost {
		return "", fmt.Errorf("%s holds no %s: the host is what the image starts", o.bin, host)
	}

	// The layers above the runtime, in the order they stack.
	meta := []entry{
		{name: "etc/passwd", mode: 0o644, data: []byte(passwd)},
		{name: "etc/group", mode: 0o644, data: []byte(group)},
	}
	if lockBytes, err := os.ReadFile(filepath.Join(o.bin, "plugins.lock")); err == nil && len(lockBytes) > 0 {
		meta = append(meta, entry{name: "etc/cloud/plugins.lock", mode: 0o644, data: lockBytes})
	}
	plan := []spec{{entries: meta}}

	// Multi-call fleet packs (core, ext, fleet) each get their own cached layer
	// so single-app overrides or host rebuilds never re-compress or re-push them.
	var packs, links []entry
	spread := make([][]entry, o.groups)
	for _, it := range items {
		if it.name == host {
			continue
		}
		if it.linkname != "" {
			links = append(links, it)
			continue
		}
		switch it.name {
		case "core", "ext", "fleet":
			packs = append(packs, it)
		default:
			g := bucket(it.name, o.groups)
			spread[g] = append(spread[g], it)
		}
	}
	for _, p := range packs {
		plan = append(plan, spec{entries: []entry{p}})
	}
	if len(links) > 0 {
		plan = append(plan, spec{entries: links})
	}
	for _, g := range spread {
		if len(g) > 0 {
			plan = append(plan, spec{entries: g})
		}
	}
	plan = append(plan, spec{entries: []entry{{name: host, mode: 0o755, path: filepath.Join(o.bin, host)}}})

	built, err := l.layers(plan)
	if err != nil {
		return "", err
	}

	cfg := config{
		Architecture: base.config.Architecture,
		OS:           base.config.OS,
		Variant:      base.config.Variant,
	}
	cfg.Config.Env = append([]string(nil), base.config.Config.Env...)
	hasGOGC := false
	for _, kv := range cfg.Config.Env {
		if strings.HasPrefix(kv, "GOGC=") {
			hasGOGC = true
			break
		}
	}
	if !hasGOGC {
		cfg.Config.Env = append(cfg.Config.Env, "GOGC=30")
	}
	cfg.Config.Entrypoint = entrypoint
	cfg.Config.User = user
	cfg.Config.WorkingDir = "/"
	cfg.Config.ExposedPorts = map[string]struct{}{"8080/tcp": {}, "9090/tcp": {}, "9653/tcp": {}}
	source := o.source
	if source == "" {
		source = "https://github.com/hanzoai/cloud"
	}
	cfg.Config.Labels = map[string]string{
		"org.opencontainers.image.source":   source,
		"org.opencontainers.image.revision": o.commit,
		"org.opencontainers.image.version":  o.version,
		"ai.hanzo.image.built":              "local",
	}
	cfg.RootFS.Type = "layers"
	cfg.RootFS.DiffIDs = append(cfg.RootFS.DiffIDs, base.config.RootFS.DiffIDs...)
	layers := append([]descriptor(nil), base.manifest.Layers...)
	for _, b := range built {
		cfg.RootFS.DiffIDs = append(cfg.RootFS.DiffIDs, b.diffID)
		layers = append(layers, b.descriptor)
	}

	cd, err := l.putJSON(cfg, mediaConfig)
	if err != nil {
		return "", err
	}
	md, err := l.putJSON(manifest{SchemaVersion: 2, MediaType: mediaManifest, Config: cd, Layers: layers}, mediaManifest)
	if err != nil {
		return "", err
	}
	tag := md.Digest[len("sha256:"):][:16]
	ref := o.name + ":" + tag
	md.Annotations = map[string]string{
		"io.containerd.image.name":          ref,
		"org.opencontainers.image.ref.name": tag,
	}
	md.Platform = &platform{Architecture: cfg.Architecture, OS: cfg.OS, Variant: cfg.Variant}
	if err := l.finish(index{SchemaVersion: 2, MediaType: mediaIndex, Manifests: []descriptor{md}}, append(layers, cd, md)); err != nil {
		return "", err
	}
	return ref, nil
}

// binEntries are the regular executables and symlinks in dir a process could start.
func binEntries(dir string) ([]entry, error) {
	des, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []entry
	for _, de := range des {
		if strings.HasPrefix(de.Name(), ".") {
			continue
		}
		full := filepath.Join(dir, de.Name())
		fi, err := de.Info()
		if err != nil {
			return nil, err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(full)
			if err != nil {
				return nil, err
			}
			out = append(out, entry{name: de.Name(), linkname: target})
			continue
		}
		exec := fi.Mode()&0o111 != 0 || (runtime.GOOS == "windows" && filepath.Ext(de.Name()) == "")
		if fi.Mode().IsRegular() && exec {
			out = append(out, entry{name: de.Name(), mode: 0o755, path: full})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out, nil
}

// bucket is the layer an app is in: a property of its name alone, so adding an app
// moves no other one.
func bucket(name string, n int) int {
	h := fnv.New32a()
	h.Write([]byte(name))
	return int(h.Sum32() % uint32(n))
}

// layers builds every planned layer, several at a time, and answers them in order.
func (l *layout) layers(plan []spec) ([]layer, error) {
	out := make([]layer, len(plan))
	errs := make([]error, len(plan))
	sem := make(chan struct{}, runtime.NumCPU())
	var wg sync.WaitGroup
	for i := range plan {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			out[i], errs[i] = l.layer(plan[i])
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return out, l.remember()
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
