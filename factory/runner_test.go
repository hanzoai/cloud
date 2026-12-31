package factory

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestQueuedJobChecksOneAssignment(t *testing.T) {
	var requestCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != API+"/repos/hanzoai/vm/actions/jobs/57" || r.URL.RawQuery != "" {
			t.Errorf("unexpected lookup %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		row := map[string]any{
			"id": 57, "run_id": 12, "url": "/v1/repos/hanzoai/vm/actions/jobs/57",
			"status": "queued", "labels": []string{"linux-arm64"}, "started_at": "1970-01-01T00:00:00Z",
		}
		switch requestCount.Add(1) {
		case 1:
		case 2:
			row["status"] = "in_progress"
		case 3:
			row["status"] = "completed"
		case 4:
			row["is_reusable_caller"] = true
		case 5:
			row["runner_id"] = 22
		case 6:
			row["started_at"] = "2026-01-01T01:01:01Z"
		case 7:
			row["labels"] = []string{}
		case 8:
			row["url"] = "/v1/repos/other/vm/actions/jobs/57"
		default:
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, row)
	}))
	defer srv.Close()
	client, err := New(srv.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 9; i++ {
		j, queued, err := client.Machine().QueuedJob(t.Context(), "hanzoai", "vm", 57)
		if queued != (i == 1) || (err != nil) != (i >= 8) {
			t.Fatalf("case %d: queued=%v err=%v", i, queued, err)
		}
		if queued && (j.ID != 57 || j.Run != 12 || !slices.Equal(j.Labels, []string{"linux-arm64"})) {
			t.Fatalf("job = %+v", j)
		}
	}
}

// queue serves n queued jobs, oldest first, paged the way Hanzo Factory pages them,
// and records what each read asked for.
func queue(t *testing.T, n int, jobURL func(id int) string) (*Client, *[]url.Values) {
	t.Helper()
	return queueRows(t, n, func(id int) map[string]any {
		return map[string]any{"id": id, "url": jobURL(id), "labels": []string{"linux-amd64"}}
	})
}

func queueRows(t *testing.T, n int, row func(int) map[string]any) (*Client, *[]url.Values) {
	t.Helper()
	var asked []url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != API+"/admin/actions/jobs" || r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("Sudo") != "" {
			http.Error(w, "not the machine reading the site queue", http.StatusBadRequest)
			return
		}
		q := r.URL.Query()
		asked = append(asked, q)
		page, _ := strconv.Atoi(q.Get("page"))
		limit, _ := strconv.Atoi(q.Get("limit"))
		jobs := []map[string]any{}
		for id := (page-1)*limit + 1; id <= min(page*limit, n); id++ {
			jobs = append(jobs, row(id))
		}
		writeJSON(w, map[string]any{"jobs": jobs, "total_count": n})
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, "tok")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c.Machine(), &asked
}

// Queued reads the whole queue across its pages, oldest first, and names each
// job's repository from the job's own address.
func TestQueuedReadsTheWholeQueue(t *testing.T) {
	const n = queuePage + 3
	c, asked := queue(t, n, func(id int) string {
		return fmt.Sprintf("https://git.hanzo.ai/v1/repos/hanzo-apps/repo-%d/actions/jobs/%d", id, id)
	})
	jobs, err := c.Queued(context.Background())
	if err != nil {
		t.Fatalf("Queued: %v", err)
	}
	if len(jobs) != n {
		t.Fatalf("%d jobs, want %d", len(jobs), n)
	}
	for i, j := range jobs {
		if j.ID != int64(i+1) || j.Owner != "hanzo-apps" || j.Repo != fmt.Sprintf("repo-%d", i+1) || !slices.Equal(j.Labels, []string{"linux-amd64"}) {
			t.Fatalf("job %d = %+v", i, j)
		}
	}
	if len(*asked) != 2 {
		t.Fatalf("%d reads, want 2 pages", len(*asked))
	}
	q := (*asked)[0]
	if q.Get("status") != "queued" || q.Get("sort") != "id" || q.Get("order") != "asc" {
		t.Fatalf("read asked %v, want the queued jobs oldest first", q)
	}
}

// A job whose address names no repository fails the read, rather than dropping
// out of a queue that would then look shorter than it is.
func TestQueuedRefusesAJobWithNoRepository(t *testing.T) {
	c, _ := queue(t, 1, func(id int) string { return "https://git.hanzo.ai/v1/actions/jobs/1" })
	if _, err := c.Queued(context.Background()); err == nil {
		t.Fatal("a job with no repository was read")
	}
}

// The registry is read whole, as the machine, with each runner's labels and
// when it was last heard from; Hanzo Factory that does not say reads as zero.
func TestRunnersReadsTheRegistry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != API+"/admin/actions/runners" || r.Header.Get("Sudo") != "" {
			http.Error(w, "not the machine's registry read", http.StatusBadRequest)
			return
		}
		p, _ := strconv.Atoi(r.URL.Query().Get("page"))
		var rs []map[string]any
		for i := range 50 {
			if id := (p-1)*50 + i + 1; id <= 51 {
				rs = append(rs, map[string]any{"id": id, "name": "runner-" + strconv.Itoa(id), "status": "offline",
					"labels": []any{map[string]any{"name": "linux-amd64"}}})
			}
		}
		if p == 1 {
			rs[0]["status"], rs[0]["busy"] = "online", true
			rs[0]["last_online"], rs[0]["last_active"] = "2026-11-12T06:50:00Z", "2026-11-12T06:49:00Z"
		}
		writeJSON(w, map[string]any{"runners": rs, "total_count": 51})
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, "tok")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	rs, err := c.As("someone").Runners(context.Background())
	if err != nil {
		t.Fatalf("Runners: %v", err)
	}
	if len(rs) != 51 {
		t.Fatalf("%d runners, want 51", len(rs))
	}
	first := rs[0]
	if !first.Online || !first.Busy || first.Labels[0] != "linux-amd64" ||
		!first.LastOnline.Equal(time.Date(2026, 11, 12, 6, 50, 0, 0, time.UTC)) || first.LastActive.IsZero() {
		t.Fatalf("runner = %+v", first)
	}
	if rs[1].Online || !rs[1].LastOnline.IsZero() {
		t.Fatalf("an offline runner Hanzo Factory said nothing about = %+v", rs[1])
	}
}

func TestQueuedSkipsOnlyReusableCallersAcrossPages(t *testing.T) {
	c, asked := queueRows(t, queuePage+3, func(id int) map[string]any {
		row := map[string]any{
			"id":  id,
			"url": fmt.Sprintf("https://git.hanzo.ai/v1/repos/hanzo/apps/actions/jobs/%d", id),
		}
		switch {
		case id <= queuePage:
			row["is_reusable_caller"] = true
		case id == queuePage+1:
			row["is_reusable_caller"] = false
			row["labels"] = []string{"linux-amd64"}
		case id == queuePage+2:
			row["is_reusable_caller"] = true
			row["labels"] = []string{"linux-amd64"}
		}
		return row
	})
	jobs, err := c.Queued(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(*asked) != 2 || len(jobs) != 2 || jobs[0].ID != queuePage+1 || jobs[1].ID != queuePage+3 || len(jobs[1].Labels) != 0 {
		t.Fatalf("got %d pages and jobs %+v, want the child and unlabelled job from page two", len(*asked), jobs)
	}
}

func TestQueuedSkipsClaimedOrStartedJobs(t *testing.T) {
	rows := []map[string]any{
		{"id": 1, "url": "https://git.hanzo.ai/v1/repos/hanzo/app/actions/jobs/1", "labels": []string{"linux-amd64"}, "status": "queued", "started_at": "1970-01-01T00:00:00Z"},
		{"id": 2, "url": "https://git.hanzo.ai/v1/repos/hanzo/app/actions/jobs/2", "labels": []string{"linux-amd64"}, "runner_id": 9},
		{"id": 3, "url": "https://git.hanzo.ai/v1/repos/hanzo/app/actions/jobs/3", "labels": []string{"linux-amd64"}, "runner_name": "runner-1"},
		{"id": 4, "url": "https://git.hanzo.ai/v1/repos/hanzo/app/actions/jobs/4", "labels": []string{"linux-amd64"}, "started_at": "2026-12-30T07:00:00Z"},
		{"id": 5, "url": "https://git.hanzo.ai/v1/repos/hanzo/app/actions/jobs/5", "labels": []string{"linux-amd64"}, "status": "in_progress"},
	}
	c, _ := queueRows(t, len(rows), func(id int) map[string]any { return rows[id-1] })
	jobs, err := c.Queued(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].ID != 1 {
		t.Fatalf("got %+v, want only unclaimed queued job 1", jobs)
	}
}
