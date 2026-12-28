package platform

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	ociMediaTypeLayerGzip = "application/vnd.oci.image.layer.v1.tar+gzip"
	ociMediaTypeConfig    = "application/vnd.oci.image.config.v1+json"
	ociMediaTypeManifest  = "application/vnd.oci.image.manifest.v1+json"
	ociMediaTypeIndex     = "application/vnd.oci.image.index.v1+json"

	defaultPQTLSDir       = "/etc/hanzo/pq-zap-tls"
	defaultPQCAPath       = "/etc/hanzo/pq-zap-tls/ca.crt"
	defaultPQTLSLeafSAN   = "hanzo-pq-zap.internal"
	canonicalOCIRegistry  = "oci.hanzo.ai"
	inClusterOCIRegistry  = "oci.zt"
)

// OCIFileMapping maps a host file or directory into a clean path inside an OCI layer.
type OCIFileMapping struct {
	Src string
	Dst string
}

// OCIPushOptions configures native pure-Go OCI Distribution v2 image/index packing and pushing.
type OCIPushOptions struct {
	Image           string
	ExtraTags       []string
	Files           []OCIFileMapping
	Dirs            []OCIFileMapping
	Entrypoint      []string
	Cmd             []string
	Env             []string
	WorkingDir      string
	User            string
	Architecture    string
	OS              string
	Labels          map[string]string
	Username        string
	Password        string
	BearerToken     string
	DockerConfigDir string
	CAPath          string
	PQTLSPath       string
	Scheme          string
	HTTPClient      *http.Client
	LookupHost      func(ctx context.Context, host string) ([]string, error)

	Index     bool
	IndexFrom []string
}

// OCIPushResult reports the canonical sha256 manifest or index digest pushed to the registry.
type OCIPushResult struct {
	Image        string
	RegistryBase string
	Repository   string
	Reference    string
	Digest       string
	ConfigDigest string
	Size         int64
}

type ociDescriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Platform    *ociPlatformSpec  `json:"platform,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type ociPlatformSpec struct {
	Architecture string `json:"architecture"`
	OS           string `json:"os"`
}

type ociConfigDoc struct {
	Created      string           `json:"created"`
	Architecture string           `json:"architecture"`
	OS           string           `json:"os"`
	Config       ociRuntimeCfg    `json:"config"`
	RootFS       ociRootFS        `json:"rootfs"`
	History      []ociHistoryItem `json:"history,omitempty"`
}

type ociRuntimeCfg struct {
	User       string            `json:"User,omitempty"`
	Env        []string          `json:"Env,omitempty"`
	Entrypoint []string          `json:"Entrypoint,omitempty"`
	Cmd        []string          `json:"Cmd,omitempty"`
	WorkingDir string            `json:"WorkingDir,omitempty"`
	Labels     map[string]string `json:"Labels,omitempty"`
}

type ociRootFS struct {
	Type    string   `json:"type"`
	DiffIDs []string `json:"diff_ids"`
}

type ociHistoryItem struct {
	Created   string `json:"created"`
	CreatedBy string `json:"created_by,omitempty"`
}

type ociManifestDoc struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType"`
	Config        ociDescriptor     `json:"config"`
	Layers        []ociDescriptor   `json:"layers"`
	Annotations   map[string]string `json:"annotations,omitempty"`
}

type ociIndexDoc struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType"`
	Manifests     []ociDescriptor   `json:"manifests"`
	Annotations   map[string]string `json:"annotations,omitempty"`
}

func isLoopbackEndpointHost(host string) bool {
	h := strings.TrimSpace(host)
	if parsed, _, err := net.SplitHostPort(h); err == nil {
		h = parsed
	}
	h = strings.Trim(h, "[]")
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// newPurePQTLSConfig builds a TLS 1.3 client configuration preferring MLKEM1024 and trusting /etc/hanzo/pq-zap-tls/ca.crt when present.
func newPurePQTLSConfig(targetHost, caPath, pqDir string) (*tls.Config, error) {
	if caPath == "" {
		caPath = defaultPQCAPath
	}
	if pqDir == "" {
		pqDir = defaultPQTLSDir
	}
	hostname := targetHost
	if h, _, err := net.SplitHostPort(targetHost); err == nil {
		hostname = h
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if caPEM, rerr := os.ReadFile(caPath); rerr == nil && len(caPEM) > 0 {
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("parse CA bundle %s: no certificates found", caPath)
		}
	}
	cfg := &tls.Config{
		RootCAs:          pool,
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.MLKEM1024, tls.X25519MLKEM768},
	}
	if (strings.HasSuffix(strings.ToLower(hostname), ".zt") || strings.HasSuffix(strings.ToLower(hostname), ".internal")) && pqClientBundlePresent(pqDir) {
		cert, lerr := tls.LoadX509KeyPair(filepath.Join(pqDir, "tls.crt"), filepath.Join(pqDir, "tls.key"))
		if lerr != nil {
			return nil, fmt.Errorf("load pure-pq client keypair: %w", lerr)
		}
		cfg.Certificates = []tls.Certificate{cert}
		if len(cert.Certificate) > 0 {
			if leaf, perr := x509.ParseCertificate(cert.Certificate[0]); perr == nil {
				if leaf.VerifyHostname(hostname) != nil && slices.Contains(leaf.DNSNames, defaultPQTLSLeafSAN) {
					cfg.ServerName = defaultPQTLSLeafSAN
				}
			}
		}
	}
	return cfg, nil
}

func pqClientBundlePresent(dir string) bool {
	for _, f := range []string{"ca.crt", "tls.crt", "tls.key"} {
		st, err := os.Stat(filepath.Join(dir, f))
		if err != nil || st.IsDir() {
			return false
		}
	}
	return true
}

func parseOCIImageRef(ref string) (host, repo, tag string, err error) {
	s := strings.TrimSpace(ref)
	s = strings.TrimPrefix(s, "https://")
	if strings.HasPrefix(s, "http://") {
		return "", "", "", fmt.Errorf("image reference %q must not use plaintext http://", ref)
	}
	slash := strings.IndexByte(s, '/')
	if slash <= 0 || slash == len(s)-1 {
		return "", "", "", fmt.Errorf("image reference %q must include registry host and repository", ref)
	}
	host = s[:slash]
	rest := s[slash+1:]
	if !strings.Contains(host, ".") && !strings.Contains(host, ":") && host != "localhost" {
		return "", "", "", fmt.Errorf("image reference %q is missing explicit registry host", ref)
	}
	if at := strings.IndexByte(rest, '@'); at > 0 {
		repo, tag = rest[:at], rest[at+1:]
	} else if colon := strings.LastIndexByte(rest, ':'); colon > 0 {
		repo, tag = rest[:colon], rest[colon+1:]
	} else {
		repo, tag = rest, "latest"
	}
	if repo == "" || tag == "" {
		return "", "", "", fmt.Errorf("image reference %q has empty repository or tag", ref)
	}
	return host, repo, tag, nil
}

func resolveOCIRegistryBase(ctx context.Context, host, explicitScheme string, lookup func(context.Context, string) ([]string, error)) (string, string, error) {
	if lookup == nil {
		lookup = net.DefaultResolver.LookupHost
	}
	dialHost := host
	if strings.EqualFold(host, canonicalOCIRegistry) {
		if addrs, err := lookup(ctx, inClusterOCIRegistry); err == nil && len(addrs) > 0 {
			dialHost = inClusterOCIRegistry
		}
	}
	scheme := strings.ToLower(strings.TrimSpace(explicitScheme))
	if scheme == "" {
		scheme = "https"
	}
	if scheme != "https" && scheme != "http" {
		return "", "", fmt.Errorf("unsupported registry scheme %q", scheme)
	}
	if scheme == "http" && !isLoopbackEndpointHost(dialHost) {
		return "", "", fmt.Errorf("registry %q refuses plaintext http:// for non-loopback host", dialHost)
	}
	return scheme + "://" + dialHost, dialHost, nil
}

// PushOCIImage packs files/directories into a reproducible OCI v2 image (or multi-arch index when opts.Index is true) and pushes it over Pure-PQ TLS 1.3.
func PushOCIImage(ctx context.Context, opts OCIPushOptions) (*OCIPushResult, error) {
	if opts.Index {
		return PushOCIIndex(ctx, opts)
	}
	host, repo, ref, err := parseOCIImageRef(opts.Image)
	if err != nil {
		return nil, err
	}
	if len(opts.Files) == 0 && len(opts.Dirs) == 0 {
		return nil, errors.New("oci push requires at least one file or directory mapping")
	}

	baseURL, dialHost, err := resolveOCIRegistryBase(ctx, host, opts.Scheme, opts.LookupHost)
	if err != nil {
		return nil, err
	}
	hc, err := ociHTTPClient(opts, dialHost)
	if err != nil {
		return nil, err
	}
	rc := &ociRegistryClient{
		baseURL: baseURL,
		client:  hc,
		creds:   resolveOCICredentials(opts, host, dialHost),
		tokens:  map[string]string{},
	}

	layerFile, layerDesc, diffID, err := packDeterministicLayer(opts.Files, opts.Dirs)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = layerFile.Close()
		_ = os.Remove(layerFile.Name())
	}()

	osName, archName := normalizeOCIPlatform(opts.OS, opts.Architecture)
	var labels map[string]string
	if len(opts.Labels) > 0 {
		labels = make(map[string]string, len(opts.Labels))
		for k, v := range opts.Labels {
			labels[k] = v
		}
	}
	envVars := append([]string(nil), opts.Env...)
	sort.Strings(envVars)

	cfgDoc := ociConfigDoc{
		Created:      "1970-01-01T00:00:00Z",
		Architecture: archName,
		OS:           osName,
		Config: ociRuntimeCfg{
			User:       opts.User,
			Env:        envVars,
			Entrypoint: opts.Entrypoint,
			Cmd:        opts.Cmd,
			WorkingDir: opts.WorkingDir,
			Labels:     labels,
		},
		RootFS: ociRootFS{
			Type:    "layers",
			DiffIDs: []string{diffID},
		},
		History: []ociHistoryItem{{
			Created:   "1970-01-01T00:00:00Z",
			CreatedBy: "hanzo-oci-push",
		}},
	}
	cfgBytes, err := json.Marshal(cfgDoc)
	if err != nil {
		return nil, fmt.Errorf("marshal oci config: %w", err)
	}
	cfgHash := sha256.Sum256(cfgBytes)
	cfgDesc := ociDescriptor{
		MediaType: ociMediaTypeConfig,
		Digest:    "sha256:" + hex.EncodeToString(cfgHash[:]),
		Size:      int64(len(cfgBytes)),
	}

	if err := rc.ensureBlobFile(ctx, repo, layerDesc.Digest, layerDesc.Size, layerFile); err != nil {
		return nil, fmt.Errorf("upload layer blob: %w", err)
	}
	if err := rc.ensureBlobBytes(ctx, repo, cfgDesc.Digest, cfgBytes); err != nil {
		return nil, fmt.Errorf("upload config blob: %w", err)
	}

	manifest := ociManifestDoc{
		SchemaVersion: 2,
		MediaType:     ociMediaTypeManifest,
		Config:        cfgDesc,
		Layers:        []ociDescriptor{layerDesc},
		Annotations:   labels,
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return nil, fmt.Errorf("marshal oci manifest: %w", err)
	}
	mHash := sha256.Sum256(manifestBytes)
	manifestDigest := "sha256:" + hex.EncodeToString(mHash[:])

	refs, err := collectOCIRefs(host, repo, ref, opts.ExtraTags)
	if err != nil {
		return nil, err
	}
	for _, r := range refs {
		if err := rc.putManifest(ctx, repo, r, ociMediaTypeManifest, manifestBytes); err != nil {
			return nil, err
		}
	}

	return &OCIPushResult{
		Image:        opts.Image,
		RegistryBase: baseURL,
		Repository:   repo,
		Reference:    ref,
		Digest:       manifestDigest,
		ConfigDigest: cfgDesc.Digest,
		Size:         int64(len(manifestBytes)),
	}, nil
}

// PushOCIIndex assembles and pushes a multi-arch OCI Image Index over per-arch manifests in opts.IndexFrom.
func PushOCIIndex(ctx context.Context, opts OCIPushOptions) (*OCIPushResult, error) {
	host, repo, ref, err := parseOCIImageRef(opts.Image)
	if err != nil {
		return nil, err
	}
	if len(opts.IndexFrom) == 0 {
		return nil, errors.New("oci index push requires at least one member manifest reference")
	}
	baseURL, dialHost, err := resolveOCIRegistryBase(ctx, host, opts.Scheme, opts.LookupHost)
	if err != nil {
		return nil, err
	}
	hc, err := ociHTTPClient(opts, dialHost)
	if err != nil {
		return nil, err
	}
	rc := &ociRegistryClient{
		baseURL: baseURL,
		client:  hc,
		creds:   resolveOCICredentials(opts, host, dialHost),
		tokens:  map[string]string{},
	}

	manifests := make([]ociDescriptor, 0, len(opts.IndexFrom))
	for _, member := range opts.IndexFrom {
		mRepo := repo
		mRef := strings.TrimSpace(member)
		if strings.Contains(mRef, "/") {
			_, pr, pt, perr := parseOCIImageRef(mRef)
			if perr != nil {
				return nil, perr
			}
			mRepo, mRef = pr, pt
		}
		raw, mt, err := rc.getManifest(ctx, mRepo, mRef)
		if err != nil {
			return nil, fmt.Errorf("fetch member manifest %s: %w", member, err)
		}
		sum := sha256.Sum256(raw)
		desc := ociDescriptor{
			MediaType: mt,
			Digest:    "sha256:" + hex.EncodeToString(sum[:]),
			Size:      int64(len(raw)),
		}
		var m ociManifestDoc
		if json.Unmarshal(raw, &m) == nil && m.Config.Digest != "" {
			if cfgRaw, cerr := rc.getBlobBytes(ctx, mRepo, m.Config.Digest); cerr == nil {
				var cfg ociConfigDoc
				if json.Unmarshal(cfgRaw, &cfg) == nil && cfg.Architecture != "" {
					osVal := cfg.OS
					if osVal == "" {
						osVal = "linux"
					}
					desc.Platform = &ociPlatformSpec{Architecture: cfg.Architecture, OS: osVal}
				}
			}
		}
		manifests = append(manifests, desc)
	}

	idx := ociIndexDoc{
		SchemaVersion: 2,
		MediaType:     ociMediaTypeIndex,
		Manifests:     manifests,
		Annotations:   opts.Labels,
	}
	idxBytes, err := json.Marshal(idx)
	if err != nil {
		return nil, fmt.Errorf("marshal oci index: %w", err)
	}
	sum := sha256.Sum256(idxBytes)
	digest := "sha256:" + hex.EncodeToString(sum[:])

	refs, err := collectOCIRefs(host, repo, ref, opts.ExtraTags)
	if err != nil {
		return nil, err
	}
	for _, r := range refs {
		if err := rc.putManifest(ctx, repo, r, ociMediaTypeIndex, idxBytes); err != nil {
			return nil, err
		}
	}
	return &OCIPushResult{
		Image:        opts.Image,
		RegistryBase: baseURL,
		Repository:   repo,
		Reference:    ref,
		Digest:       digest,
		Size:         int64(len(idxBytes)),
	}, nil
}

func collectOCIRefs(host, repo, primary string, extras []string) ([]string, error) {
	seen := map[string]bool{primary: true}
	out := []string{primary}
	for _, extra := range extras {
		e := strings.TrimSpace(extra)
		if e == "" {
			continue
		}
		if strings.Contains(e, "/") {
			eh, er, et, err := parseOCIImageRef(e)
			if err != nil {
				return nil, err
			}
			if !strings.EqualFold(eh, host) || er != repo {
				return nil, fmt.Errorf("extra tag %q targets %s/%s instead of %s/%s", e, eh, er, host, repo)
			}
			e = et
		}
		if !seen[e] {
			seen[e] = true
			out = append(out, e)
		}
	}
	return out, nil
}

func normalizeOCIPlatform(osVal, archVal string) (string, string) {
	osName := strings.TrimSpace(osVal)
	archName := strings.TrimSpace(archVal)
	if strings.Contains(archName, "/") {
		parts := strings.SplitN(archName, "/", 2)
		if osName == "" {
			osName = parts[0]
		}
		archName = parts[1]
	}
	if osName == "" {
		osName = "linux"
	}
	if archName == "" {
		archName = runtime.GOARCH
	}
	return osName, archName
}

func ociHTTPClient(opts OCIPushOptions, dialHost string) (*http.Client, error) {
	if opts.HTTPClient != nil {
		return opts.HTTPClient, nil
	}
	tlsCfg, err := newPurePQTLSConfig(dialHost, opts.CAPath, opts.PQTLSPath)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Transport: &http.Transport{
			TLSClientConfig:     tlsCfg,
			ForceAttemptHTTP2:   true,
			MaxIdleConnsPerHost: 4,
			IdleConnTimeout:     30 * time.Second,
		},
		Timeout: 5 * time.Minute,
	}, nil
}

type ociTarEntry struct {
	dst      string
	src      string
	isDir    bool
	linkDest string
	mode     int64
}

func cleanOCITarPath(p string) string {
	cleaned := path.Clean("/" + strings.TrimSpace(filepath.ToSlash(p)))
	return strings.TrimPrefix(cleaned, "/")
}

func packDeterministicLayer(files, dirs []OCIFileMapping) (*os.File, ociDescriptor, string, error) {
	entries := map[string]ociTarEntry{}
	addParents := func(dst string) {
		d := path.Dir(dst)
		for d != "." && d != "" && d != "/" {
			if _, ok := entries[d]; !ok {
				entries[d] = ociTarEntry{dst: d, isDir: true, mode: 0o755}
			}
			d = path.Dir(d)
		}
	}

	for _, fm := range files {
		st, err := os.Lstat(fm.Src)
		if err != nil {
			return nil, ociDescriptor{}, "", fmt.Errorf("stat %s: %w", fm.Src, err)
		}
		if st.IsDir() {
			return nil, ociDescriptor{}, "", fmt.Errorf("file mapping %s points to directory", fm.Src)
		}
		dst := cleanOCITarPath(fm.Dst)
		if dst == "" {
			return nil, ociDescriptor{}, "", fmt.Errorf("invalid destination path %q", fm.Dst)
		}
		addParents(dst)
		it, err := ociEntryFromInfo(fm.Src, dst, st)
		if err != nil {
			return nil, ociDescriptor{}, "", err
		}
		entries[dst] = it
	}

	for _, dm := range dirs {
		st, err := os.Stat(dm.Src)
		if err != nil {
			return nil, ociDescriptor{}, "", fmt.Errorf("stat dir %s: %w", dm.Src, err)
		}
		if !st.IsDir() {
			return nil, ociDescriptor{}, "", fmt.Errorf("dir mapping %s is not a directory", dm.Src)
		}
		baseDst := cleanOCITarPath(dm.Dst)
		if baseDst != "" {
			addParents(baseDst)
			entries[baseDst] = ociTarEntry{dst: baseDst, isDir: true, mode: 0o755}
		}
		err = filepath.WalkDir(dm.Src, func(curr string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			rel, err := filepath.Rel(dm.Src, curr)
			if err != nil || rel == "." {
				return err
			}
			dst := cleanOCITarPath(path.Join(baseDst, filepath.ToSlash(rel)))
			if dst == "" {
				return nil
			}
			addParents(dst)
			info, err := d.Info()
			if err != nil {
				return err
			}
			it, err := ociEntryFromInfo(curr, dst, info)
			if err != nil {
				return err
			}
			entries[dst] = it
			return nil
		})
		if err != nil {
			return nil, ociDescriptor{}, "", err
		}
	}

	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	tmp, err := os.CreateTemp("", "hanzo-oci-layer-*.tar.gz")
	if err != nil {
		return nil, ociDescriptor{}, "", err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()

	gzHash := sha256.New()
	var gzBytes ociByteCounter
	gzw, err := gzip.NewWriterLevel(io.MultiWriter(tmp, gzHash, &gzBytes), gzip.BestSpeed)
	if err != nil {
		return nil, ociDescriptor{}, "", err
	}
	gzw.Header.ModTime = time.Unix(0, 0).UTC()
	gzw.Header.OS = 3

	tarHash := sha256.New()
	tw := tar.NewWriter(io.MultiWriter(gzw, tarHash))
	epoch := time.Unix(0, 0).UTC()
	buf := make([]byte, 32*1024)

	for _, k := range keys {
		it := entries[k]
		hdr := &tar.Header{
			Format:  tar.FormatPAX,
			Name:    it.dst,
			Mode:    it.mode,
			Uid:     0,
			Gid:     0,
			ModTime: epoch,
		}
		switch {
		case it.isDir:
			hdr.Typeflag = tar.TypeDir
			if !strings.HasSuffix(hdr.Name, "/") {
				hdr.Name += "/"
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return nil, ociDescriptor{}, "", err
			}
		case it.linkDest != "":
			hdr.Typeflag = tar.TypeSymlink
			hdr.Linkname = it.linkDest
			if err := tw.WriteHeader(hdr); err != nil {
				return nil, ociDescriptor{}, "", err
			}
		default:
			f, err := os.Open(it.src)
			if err != nil {
				return nil, ociDescriptor{}, "", err
			}
			st, err := f.Stat()
			if err != nil {
				_ = f.Close()
				return nil, ociDescriptor{}, "", err
			}
			hdr.Typeflag = tar.TypeReg
			hdr.Size = st.Size()
			if err := tw.WriteHeader(hdr); err != nil {
				_ = f.Close()
				return nil, ociDescriptor{}, "", err
			}
			if _, err := io.CopyBuffer(tw, io.LimitReader(f, st.Size()), buf); err != nil {
				_ = f.Close()
				return nil, ociDescriptor{}, "", err
			}
			_ = f.Close()
		}
	}
	if err := tw.Close(); err != nil {
		return nil, ociDescriptor{}, "", err
	}
	if err := gzw.Close(); err != nil {
		return nil, ociDescriptor{}, "", err
	}

	cleanup = false
	return tmp, ociDescriptor{
		MediaType: ociMediaTypeLayerGzip,
		Digest:    "sha256:" + hex.EncodeToString(gzHash.Sum(nil)),
		Size:      int64(gzBytes),
	}, "sha256:" + hex.EncodeToString(tarHash.Sum(nil)), nil
}

func ociEntryFromInfo(src, dst string, info fs.FileInfo) (ociTarEntry, error) {
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(src)
		if err != nil {
			return ociTarEntry{}, err
		}
		return ociTarEntry{dst: dst, src: src, linkDest: filepath.ToSlash(target), mode: 0o777}, nil
	}
	if info.IsDir() {
		return ociTarEntry{dst: dst, isDir: true, mode: 0o755}, nil
	}
	mode := int64(0o644)
	if info.Mode()&0o111 != 0 {
		mode = 0o755
	}
	return ociTarEntry{dst: dst, src: src, mode: mode}, nil
}

type ociByteCounter int64

func (c *ociByteCounter) Write(p []byte) (int, error) {
	*c += ociByteCounter(len(p))
	return len(p), nil
}

type ociCreds struct {
	username string
	password string
	bearer   string
}

func resolveOCICredentials(opts OCIPushOptions, host, dialHost string) ociCreds {
	if opts.BearerToken != "" {
		return ociCreds{bearer: strings.TrimSpace(opts.BearerToken)}
	}
	if opts.Username != "" || opts.Password != "" {
		return ociCreds{username: opts.Username, password: opts.Password}
	}
	for _, k := range []string{"OCI_TOKEN", "REGISTRY_TOKEN", "HANZO_IAM_TOKEN"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return ociCreds{bearer: v}
		}
	}
	cfgDir := opts.DockerConfigDir
	if cfgDir == "" {
		cfgDir = strings.TrimSpace(os.Getenv("DOCKER_CONFIG"))
	}
	if cfgDir != "" {
		if c, ok := readOCIDockerConfig(filepath.Join(cfgDir, "config.json"), host, dialHost); ok {
			return c
		}
	}
	return ociCreds{}
}

func readOCIDockerConfig(cfgPath string, hosts ...string) (ociCreds, bool) {
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return ociCreds{}, false
	}
	var parsed struct {
		Auths map[string]struct {
			Auth          string `json:"auth"`
			Username      string `json:"username"`
			Password      string `json:"password"`
			IdentityToken string `json:"identitytoken"`
			RegistryToken string `json:"registrytoken"`
		} `json:"auths"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return ociCreds{}, false
	}
	for _, h := range hosts {
		if h == "" {
			continue
		}
		for _, candidate := range []string{h, "https://" + h, "https://" + h + "/v2/"} {
			entry, ok := parsed.Auths[candidate]
			if !ok {
				continue
			}
			if entry.RegistryToken != "" {
				return ociCreds{bearer: entry.RegistryToken}, true
			}
			if entry.IdentityToken != "" {
				return ociCreds{bearer: entry.IdentityToken}, true
			}
			if entry.Username != "" || entry.Password != "" {
				return ociCreds{username: entry.Username, password: entry.Password}, true
			}
			if entry.Auth != "" {
				if dec, err := base64.StdEncoding.DecodeString(entry.Auth); err == nil {
					user, pass, found := strings.Cut(string(dec), ":")
					if found {
						if user == "<token>" || user == "oauth2accesstoken" {
							return ociCreds{bearer: pass}, true
						}
						return ociCreds{username: user, password: pass}, true
					}
				}
			}
		}
	}
	return ociCreds{}, false
}

type ociRegistryClient struct {
	baseURL string
	client  *http.Client
	creds   ociCreds
	tokens  map[string]string
}

func (r *ociRegistryClient) do(ctx context.Context, repo, method, targetURL, contentType string, body []byte, bodyFile *os.File, bodySize int64, accept string) (*http.Response, error) {
	buildReq := func() (*http.Request, error) {
		var reader io.Reader
		if bodyFile != nil {
			reader = io.NewSectionReader(bodyFile, 0, bodySize)
		} else if body != nil {
			reader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, targetURL, reader)
		if err != nil {
			return nil, err
		}
		if bodyFile != nil {
			req.ContentLength = bodySize
			req.GetBody = func() (io.ReadCloser, error) {
				return io.NopCloser(io.NewSectionReader(bodyFile, 0, bodySize)), nil
			}
		} else if body != nil {
			req.ContentLength = int64(len(body))
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		if tok := r.tokens[repo]; tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		} else if r.creds.bearer != "" {
			req.Header.Set("Authorization", "Bearer "+r.creds.bearer)
		} else if r.creds.username != "" || r.creds.password != "" {
			req.SetBasicAuth(r.creds.username, r.creds.password)
		}
		return req, nil
	}

	req, err := buildReq()
	if err != nil {
		return nil, err
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusUnauthorized {
		return resp, nil
	}
	chal := resp.Header.Get("WWW-Authenticate")
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	if err := r.authenticate(ctx, repo, chal); err != nil {
		return nil, err
	}
	req2, err := buildReq()
	if err != nil {
		return nil, err
	}
	return r.client.Do(req2)
}

func (r *ociRegistryClient) authenticate(ctx context.Context, repo, challenge string) error {
	chal := strings.TrimSpace(challenge)
	if chal == "" {
		return errors.New("registry returned 401 without WWW-Authenticate challenge")
	}
	lower := strings.ToLower(chal)
	if strings.HasPrefix(lower, "basic") {
		if r.creds.username == "" && r.creds.password == "" && r.creds.bearer == "" {
			return errors.New("registry requires Basic auth without credentials")
		}
		if r.creds.username == "" && r.creds.bearer != "" {
			r.creds.username, r.creds.password, r.creds.bearer = "token", r.creds.bearer, ""
		}
		return nil
	}
	if !strings.HasPrefix(lower, "bearer ") {
		return fmt.Errorf("unsupported WWW-Authenticate scheme %q", chal)
	}
	params := parseOCIAuthParams(chal[len("Bearer "):])
	realm := params["realm"]
	if realm == "" {
		return errors.New("WWW-Authenticate Bearer challenge missing realm")
	}
	u, err := url.Parse(realm)
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid Bearer realm URL %q", realm)
	}
	if u.Scheme == "http" && !isLoopbackEndpointHost(u.Host) {
		return fmt.Errorf("token realm %q refuses plaintext http:// for non-loopback host", realm)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return fmt.Errorf("unsupported token realm scheme %q", u.Scheme)
	}
	q := u.Query()
	if svc := params["service"]; svc != "" && q.Get("service") == "" {
		q.Set("service", svc)
	}
	scope := params["scope"]
	if scope == "" && repo != "" {
		scope = "repository:" + repo + ":pull,push"
	}
	if scope != "" && q.Get("scope") == "" {
		q.Set("scope", scope)
	}
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	if r.creds.username != "" || r.creds.password != "" {
		req.SetBasicAuth(r.creds.username, r.creds.password)
	} else if r.creds.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+r.creds.bearer)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return fmt.Errorf("token exchange failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("token exchange returned %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var tokResp struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(raw, &tokResp); err != nil {
		return fmt.Errorf("decode token response: %w", err)
	}
	tok := tokResp.Token
	if tok == "" {
		tok = tokResp.AccessToken
	}
	if tok == "" {
		return errors.New("token exchange returned empty token")
	}
	r.tokens[repo] = tok
	return nil
}

func parseOCIAuthParams(s string) map[string]string {
	out := map[string]string{}
	for len(s) > 0 {
		s = strings.TrimLeft(s, " ,")
		eq := strings.IndexByte(s, '=')
		if eq <= 0 {
			break
		}
		key := strings.ToLower(strings.TrimSpace(s[:eq]))
		s = s[eq+1:]
		if len(s) > 0 && s[0] == '"' {
			s = s[1:]
			var val strings.Builder
			for i := 0; i < len(s); i++ {
				if s[i] == '\\' && i+1 < len(s) {
					i++
					val.WriteByte(s[i])
					continue
				}
				if s[i] == '"' {
					s = s[i+1:]
					break
				}
				val.WriteByte(s[i])
			}
			out[key] = val.String()
		} else {
			comma := strings.IndexByte(s, ',')
			if comma < 0 {
				out[key] = strings.TrimSpace(s)
				break
			}
			out[key] = strings.TrimSpace(s[:comma])
			s = s[comma+1:]
		}
	}
	return out
}

func (r *ociRegistryClient) blobExists(ctx context.Context, repo, digest string) (bool, error) {
	u := fmt.Sprintf("%s/v2/%s/blobs/%s", r.baseURL, repo, digest)
	resp, err := r.do(ctx, repo, http.MethodHead, u, "", nil, nil, 0, "")
	if err != nil {
		return false, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, fmt.Errorf("HEAD blob %s: status %d", digest, resp.StatusCode)
	}
}

func (r *ociRegistryClient) startUpload(ctx context.Context, repo string) (string, error) {
	startURL := fmt.Sprintf("%s/v2/%s/blobs/uploads/", r.baseURL, repo)
	resp, err := r.do(ctx, repo, http.MethodPost, startURL, "", nil, nil, 0, "")
	if err != nil {
		return "", err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		return "", fmt.Errorf("POST blob upload: status %d (%s)", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	loc := strings.TrimSpace(resp.Header.Get("Location"))
	if loc == "" {
		return "", errors.New("POST blob upload missing Location header")
	}
	base, err := url.Parse(r.baseURL)
	if err != nil {
		return "", err
	}
	rel, err := url.Parse(loc)
	if err != nil {
		return "", err
	}
	resolved := base.ResolveReference(rel)
	if resolved.Scheme == "http" && !isLoopbackEndpointHost(resolved.Host) {
		return "", fmt.Errorf("upload Location %q downgraded to plaintext http://", resolved.String())
	}
	q := resolved.Query()
	q.Set("digest", "__DIGEST__")
	resolved.RawQuery = q.Encode()
	return resolved.String(), nil
}

func (r *ociRegistryClient) ensureBlobFile(ctx context.Context, repo, digest string, size int64, f *os.File) error {
	exists, err := r.blobExists(ctx, repo, digest)
	if err != nil || exists {
		return err
	}
	tmpl, err := r.startUpload(ctx, repo)
	if err != nil {
		return err
	}
	putURL := strings.Replace(tmpl, url.QueryEscape("__DIGEST__"), url.QueryEscape(digest), 1)
	putURL = strings.Replace(putURL, "__DIGEST__", url.QueryEscape(digest), 1)
	resp, err := r.do(ctx, repo, http.MethodPut, putURL, "application/octet-stream", nil, f, size, "")
	if err != nil {
		return err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("PUT blob %s: status %d (%s)", digest, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func (r *ociRegistryClient) ensureBlobBytes(ctx context.Context, repo, digest string, data []byte) error {
	exists, err := r.blobExists(ctx, repo, digest)
	if err != nil || exists {
		return err
	}
	tmpl, err := r.startUpload(ctx, repo)
	if err != nil {
		return err
	}
	putURL := strings.Replace(tmpl, url.QueryEscape("__DIGEST__"), url.QueryEscape(digest), 1)
	putURL = strings.Replace(putURL, "__DIGEST__", url.QueryEscape(digest), 1)
	resp, err := r.do(ctx, repo, http.MethodPut, putURL, "application/octet-stream", data, nil, 0, "")
	if err != nil {
		return err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("PUT blob %s: status %d (%s)", digest, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func (r *ociRegistryClient) putManifest(ctx context.Context, repo, ref, mediaType string, manifest []byte) error {
	u := fmt.Sprintf("%s/v2/%s/manifests/%s", r.baseURL, repo, ref)
	resp, err := r.do(ctx, repo, http.MethodPut, u, mediaType, manifest, nil, 0, "")
	if err != nil {
		return err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("PUT manifest %s:%s: status %d (%s)", repo, ref, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func (r *ociRegistryClient) getManifest(ctx context.Context, repo, ref string) ([]byte, string, error) {
	u := fmt.Sprintf("%s/v2/%s/manifests/%s", r.baseURL, repo, ref)
	accept := strings.Join([]string{ociMediaTypeManifest, ociMediaTypeIndex}, ", ")
	resp, err := r.do(ctx, repo, http.MethodGet, u, "", nil, nil, 0, accept)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("GET manifest %s:%s: status %d (%s)", repo, ref, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	mt := strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0])
	if mt == "" {
		mt = ociMediaTypeManifest
	}
	return raw, mt, nil
}

func (r *ociRegistryClient) getBlobBytes(ctx context.Context, repo, digest string) ([]byte, error) {
	u := fmt.Sprintf("%s/v2/%s/blobs/%s", r.baseURL, repo, digest)
	resp, err := r.do(ctx, repo, http.MethodGet, u, "", nil, nil, 0, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET blob %s: status %d", digest, resp.StatusCode)
	}
	return raw, nil
}
