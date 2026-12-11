package git

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	tasksengine "hanzo.ai/tasks/pkg/tasks"
)

func TestRunnerClaimWaitUsesHanzoTasksEventDriven(t *testing.T) {
	emb, err := tasksengine.Embed(context.Background(), tasksengine.EmbedConfig{Address: "", DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("tasks.Embed: %v", err)
	}
	defer func() { _ = emb.Stop(context.Background()) }()
	tasksEngineOverride = func() *tasksengine.Embedded { return emb }
	defer func() { tasksEngineOverride = nil }()

	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "git.db"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	st, err := openStore(db)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}

	runner := Runner{UUID: "hanzo/runner_1", Org: "hanzo", Pool: "linux-amd64", Name: "r1"}
	host := RunnerHost{}

	type claimRes struct {
		task Task
		run  Run
		ok   bool
		err  error
	}
	ch := make(chan claimRes, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		tk, rn, ok, cerr := host.ClaimWait(ctx, st, runner, 4*time.Second)
		ch <- claimRes{tk, rn, ok, cerr}
	}()

	time.Sleep(60 * time.Millisecond)
	start := time.Now()
	_, created, err := st.Open(context.Background(), Run{
		Org: "hanzo", Project: "core", Repo: "cloud",
		Ref: "refs/heads/main", Commit: "abc123", Event: "push",
		Workflow: "ci.yml", Doc: []byte("jobs: {}"), Actor: "z",
	}, []Job{{Name: "build", Pool: "linux-amd64"}})
	if err != nil || !created {
		t.Fatalf("Open: created=%v err=%v", created, err)
	}

	got := <-ch
	if got.err != nil || !got.ok || got.task.Job != "build" {
		t.Fatalf("ClaimWait = (%+v, ok=%v, err=%v), want job=build", got.task, got.ok, got.err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("hanzoai/tasks event-driven wakeup took %v, want < 1s", elapsed)
	}
	host.ReportTaskLifecycle("hanzo", got.task.ID, Success, runner.UUID)
}
