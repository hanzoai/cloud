package git

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-billy/v5/memfs"
	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/memory"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/kit"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// TestSmartHTTPAndMaintenanceDelegateToVMWorker proves that when
// GIT_WORKER_ZAP_ADDR is set, smart-HTTP upload-pack/receive-pack and
// maintenance repack route over Binary ZAP v2 through vmPackExecutor instead
// of shelling out to local git packs inside the cloud process.
func TestSmartHTTPAndMaintenanceDelegateToVMWorker(t *testing.T) {
	sock := filepath.Join(kit.Sockets(t), "git-worker.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer func() { _ = ln.Close() }()

	var seenUpload, seenReceive, seenRepack atomic.Int32
	doneSrv := make(chan struct{})
	go func() {
		defer close(doneSrv)
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go serveMockVMWorkerConn(t, c, func(req VMWorkerRequest, stdin []byte) ([]byte, []byte, PackResult) {
				switch req.OpCode {
				case VMOpUploadPack:
					seenUpload.Add(1)
					return []byte("0008NAK\nPACK-FROM-WORKER"), nil, PackResult{ExitCode: 0}
				case VMOpReceivePack:
					seenReceive.Add(1)
					return []byte("000eunpack ok\n0000"), nil, PackResult{
						ExitCode: 0,
						UpdatedRefs: []RefUpdate{{
							Ref:    "refs/heads/main",
							OldSHA: zeroOID,
							NewSHA: strings.Repeat("c", 40),
						}},
						PackArtifacts: []PackArtifact{{
							Kind:      PackArtifactKindPack,
							Name:      "pack-worker.pack",
							SHA256:    sha256.Sum256(stdin),
							SizeBytes: uint64(len(stdin)),
						}},
					}
				case VMOpRepack:
					seenRepack.Add(1)
					return nil, nil, PackResult{ExitCode: 0}
				default:
					return nil, []byte("unexpected op"), PackResult{ExitCode: 1}
				}
			})
		}
	}()

	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("ZIP_RUNTIME_DIR", filepath.Join(kit.Sockets(t), "run"))
	t.Setenv("CLOUD_DOMAIN", "api.hanzo.test")
	t.Setenv("GIT_WORKER_ZAP_ADDR", "unix://"+sock)
	t.Setenv("GIT_SSH_ENABLED", "false")
	admitHosts(t, "127.0.0.1")

	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	if err := Use(app, cloud.Deps{}); err != nil {
		t.Fatalf("Use: %v", err)
	}
	t.Cleanup(func() { _ = Shutdown() })

	// Provision a bare directory repo (objs == nil) with one commit so
	// smart-HTTP and maintenance delegate through *vmPackExecutor.
	st, body := do(t, app, http.MethodPost, "/v1/git/repos", "acme", map[string]any{"name": "app"})
	if st != http.StatusCreated {
		t.Fatalf("create repo = %d: %s", st, body)
	}
	var view repoView
	_ = json.Unmarshal(body, &view)

	svc := mounted.Load()
	if _, ok := svc.State.packExec.(*vmPackExecutor); !ok {
		t.Fatalf("packExec = %T, want *vmPackExecutor", svc.State.packExec)
	}
	if err := svc.State.storage.initBare("acme", "", "app", "main"); err != nil {
		t.Fatalf("initBare: %v", err)
	}
	bareDir := svc.State.storage.absRepoPath("acme", "", "app")

	wt, _ := gogit.InitWithOptions(memory.NewStorage(), memfs.New(), gogit.InitOptions{
		DefaultBranch: plumbing.Main,
	})
	wtree, _ := wt.Worktree()
	f, _ := wtree.Filesystem.Create("README.md")
	_, _ = f.Write([]byte("hi\n"))
	_ = f.Close()
	_, _ = wtree.Add("README.md")
	headHash, err := wtree.Commit("init", &gogit.CommitOptions{
		Author: &object.Signature{Name: "alice", Email: "alice@hanzo.ai"},
	})
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	_, _ = wt.CreateRemote(&config.RemoteConfig{
		Name: "origin",
		URLs: []string{bareDir},
	})
	if err := wt.Push(&gogit.PushOptions{
		RemoteName: "origin",
	}); err != nil {
		t.Fatalf("seed push: %v", err)
	}
	objs, err := objectsFor(svc, "acme")
	if err != nil {
		t.Fatalf("objectsFor: %v", err)
	}
	_ = objs.Remove(context.Background(), view.ID)
	svc.State.vault.mu.Lock()
	svc.State.vault.failed["acme//app"] = time.Now()
	svc.State.vault.mu.Unlock()

	// 1. Smart-HTTP upload-pack streams response bytes from git-worker.
	wantLine := fmt.Sprintf("want %s\n", headHash.String())
	upBody := fmt.Sprintf("%04x%s00000009done\n", 4+len(wantLine), wantLine)
	upReq := httptest.NewRequest(http.MethodPost, "/v1/git/acme/app.git/git-upload-pack", bytes.NewBufferString(upBody))
	upReq.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	upReq.Header.Set("X-Org-Id", "acme")
	upReq.Header.Set("X-User-Id", "u_acme")
	upResp, err := app.Test(upReq, testCfg)
	if err != nil || upResp.StatusCode != http.StatusOK {
		t.Fatalf("upload-pack = %v (err=%v)", upResp, err)
	}
	var upBuf bytes.Buffer
	_, _ = upBuf.ReadFrom(upResp.Body)
	_ = upResp.Body.Close()
	if upBuf.String() != "0008NAK\nPACK-FROM-WORKER" || seenUpload.Load() != 1 {
		t.Fatalf("upload-pack body=%q seenUpload=%d", upBuf.String(), seenUpload.Load())
	}

	// 2. Smart-HTTP receive-pack dispatches to git-worker and schedules Repack.
	recBody := append([]byte("0000"), []byte("PACK-STUB")...)
	recReq := httptest.NewRequest(http.MethodPost, "/v1/git/acme/app.git/git-receive-pack", bytes.NewReader(recBody))
	recReq.Header.Set("Content-Type", "application/x-git-receive-pack-request")
	recReq.Header.Set("X-Org-Id", "acme")
	recReq.Header.Set("X-User-Id", "u_acme")
	recResp, err := app.Test(recReq, testCfg)
	if err != nil || recResp.StatusCode != http.StatusOK {
		t.Fatalf("receive-pack = %v (err=%v)", recResp, err)
	}
	var recOut bytes.Buffer
	_, _ = recOut.ReadFrom(recResp.Body)
	_ = recResp.Body.Close()
	if recOut.String() != "000eunpack ok\n0000" || seenReceive.Load() != 1 {
		t.Fatalf("receive-pack body=%q seenReceive=%d", recOut.String(), seenReceive.Load())
	}

	// 3. Explicit GC delegates Repack to git-worker.
	st, gcBody := do(t, app, http.MethodPost, "/v1/git/repos/app/gc", "acme", map[string]any{})
	if st != http.StatusOK || seenRepack.Load() == 0 {
		t.Fatalf("gc = %d (%s), seenRepack=%d", st, gcBody, seenRepack.Load())
	}
	_ = Shutdown()
	_ = ln.Close()
	<-doneSrv
}
