package factory

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Job is one Actions job. [Client.Queued] reads the queue and fills the first
// four fields; [Client.Jobs] reads a run and fills them all.
type Job struct {
	// ID is the job's id on Hanzo Factory.
	ID int64
	// Owner is the namespace the job's repository lives under.
	Owner string
	// Repo is the repository's name.
	Repo string
	// Labels is what the job's runs-on asked for.
	Labels []string
	// Runner is the name of the runner that took the job; empty until one has.
	Runner string
	// Run is the id of the run the job belongs to.
	Run int64
	// Name is the job's name as the workflow declares it.
	Name string
	// Status and Conclusion are Hanzo Factory's words, as on [Run].
	Status     string
	Conclusion string
	// URL is the job's page on Hanzo Factory.
	URL string
	// StartedAt and EndedAt are zero while unknown.
	StartedAt time.Time
	EndedAt   time.Time
	// Steps are the job's steps, in order.
	Steps []Step
}

// QueuedJob checks one failed VM's assignment. A runner may retry only a
// job that Hanzo Factory still reports as unclaimed.
func (c *Client) QueuedJob(ctx context.Context, owner, repo string, id int64) (Job, bool, error) {
	if err := validSegment(owner); err != nil {
		return Job{}, false, err
	}
	if err := validSegment(repo); err != nil {
		return Job{}, false, err
	}
	if id <= 0 {
		return Job{}, false, fmt.Errorf("%w: job %d", ErrBadName, id)
	}
	var j struct {
		ID         int64     `json:"id"`
		Run        int64     `json:"run_id"`
		URL        string    `json:"url"`
		Labels     []string  `json:"labels"`
		Status     string    `json:"status"`
		Conclusion string    `json:"conclusion"`
		RunnerID   int64     `json:"runner_id"`
		Runner     string    `json:"runner_name"`
		Started    time.Time `json:"started_at"`
		Caller     bool      `json:"is_reusable_caller"`
	}
	path := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/actions/jobs/" + strconv.FormatInt(id, 10)
	if err := c.do(ctx, path, nil, &j); err != nil {
		return Job{}, false, err
	}
	o, r, ok := jobRepo(j.URL, id)
	if !ok || o != owner || r != repo || j.ID != id || j.Run <= 0 {
		return Job{}, false, fmt.Errorf("unexpected job identity for %s/%s#%d", owner, repo, id)
	}
	// Factory serializes an unset Unix timestamp as 1970-01-01T00:00:00Z.
	started := !j.Started.IsZero() && !j.Started.Equal(time.Unix(0, 0))
	if j.Status != "queued" || j.Caller || j.RunnerID != 0 || j.Runner != "" || started || j.Conclusion != "" || len(j.Labels) == 0 {
		return Job{}, false, nil
	}
	return Job{ID: id, Owner: owner, Repo: repo, Run: j.Run, Labels: j.Labels, Status: j.Status}, true, nil
}

// queuePage is how many jobs one read of the queue asks for: Hanzo Factory's
// largest page.
const queuePage = 50

// Queued lists every job waiting for a runner across the whole forge, oldest
// first. The listing is the site administrator's, so it answers on the machine
// client.
func (c *Client) Queued(ctx context.Context) ([]Job, error) {
	var jobs []Job
	for page := 1; page <= maxPages; page++ {
		var out struct {
			Jobs []struct {
				ID               int64     `json:"id"`
				URL              string    `json:"url"`
				Labels           []string  `json:"labels"`
				Status           string    `json:"status"`
				Conclusion       string    `json:"conclusion"`
				RunnerID         int64     `json:"runner_id"`
				Runner           string    `json:"runner_name"`
				Started          time.Time `json:"started_at"`
				IsReusableCaller bool      `json:"is_reusable_caller"`
			} `json:"jobs"`
			Total int `json:"total_count"`
		}
		q := url.Values{
			"status": {"queued"}, "sort": {"id"}, "order": {"asc"},
			"page": {strconv.Itoa(page)}, "limit": {strconv.Itoa(queuePage)},
		}
		if err := c.do(ctx, "/admin/actions/jobs", q, &out); err != nil {
			return nil, err
		}
		for _, j := range out.Jobs {
			// A reusable caller tracks its children and never takes a runner.
			// Skip jobs that have already been claimed or terminated even if a stale page lists them.
			started := !j.Started.IsZero() && !j.Started.Equal(time.Unix(0, 0))
			if j.IsReusableCaller || j.RunnerID != 0 || j.Runner != "" || j.Conclusion != "" || started || (j.Status != "" && j.Status != "queued") {
				continue
			}
			owner, repo, ok := jobRepo(j.URL, j.ID)
			if !ok {
				return nil, fmt.Errorf("factory: job %d names no repository in %q", j.ID, j.URL)
			}
			jobs = append(jobs, Job{ID: j.ID, Owner: owner, Repo: repo, Labels: j.Labels})
		}
		if len(out.Jobs) < queuePage || page*queuePage >= out.Total {
			return jobs, nil
		}
	}
	return nil, fmt.Errorf("factory: more than %d jobs queued", maxPages*queuePage)
}

// jobRepo reads the repository out of a job's API address,
// <forge>/v1/repos/<owner>/<repo>/actions/jobs/<id>, which is the one place the
// listing names it.
func jobRepo(raw string, id int64) (owner, repo string, ok bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", false
	}
	p, found := strings.CutSuffix(u.Path, "/actions/jobs/"+strconv.FormatInt(id, 10))
	seg := strings.Split(p, "/")
	if !found || len(seg) < 3 || seg[len(seg)-3] != "repos" || seg[len(seg)-2] == "" || seg[len(seg)-1] == "" {
		return "", "", false
	}
	return seg[len(seg)-2], seg[len(seg)-1], true
}

// Runner is one Actions runner registered on Hanzo Factory.
type Runner struct {
	// ID is the runner's id on Hanzo Factory.
	ID int64
	// Name is what the runner registered as. A runner the platform starts for one
	// queued job is named for that job ([cloud.RunnerName]).
	Name string
	// Online is whether Hanzo Factory heard from it within its offline window.
	Online bool
	// Busy is whether it is executing a job now.
	Busy bool
	// Disabled is whether Hanzo Factory has stopped handing it jobs.
	Disabled bool
	// Ephemeral means it takes one job and leaves, so its absence afterwards is
	// not a fault.
	Ephemeral bool
	// Labels are what a job's runs-on selects it by.
	Labels []string
	// LastOnline is when it last called Hanzo Factory, and LastActive when it last
	// worked a job; zero when Hanzo Factory has not said.
	LastOnline time.Time
	LastActive time.Time
}

// runnerPage is how many runners one read of the registry asks for.
const runnerPage = 50

// Runners lists every runner registered on Hanzo Factory. The fleet's runners
// authenticate to the Factory's runner protocol as IAM service accounts, so the
// listing is the site administrator's and answers on the machine client.
func (c *Client) Runners(ctx context.Context) ([]Runner, error) {
	var out []Runner
	for p := 1; p <= maxPages; p++ {
		var w struct {
			Runners []struct {
				ID        int64  `json:"id"`
				Name      string `json:"name"`
				Status    string `json:"status"`
				Busy      bool   `json:"busy"`
				Disabled  bool   `json:"disabled"`
				Ephemeral bool   `json:"ephemeral"`
				Labels    []struct {
					Name string `json:"name"`
				} `json:"labels"`
				LastOnline string `json:"last_online"`
				LastActive string `json:"last_active"`
			} `json:"runners"`
			Total int `json:"total_count"`
		}
		q := url.Values{"page": {strconv.Itoa(p)}, "limit": {strconv.Itoa(runnerPage)}}
		if err := c.Machine().do(ctx, "/admin/actions/runners", q, &w); err != nil {
			return nil, err
		}
		for _, r := range w.Runners {
			labels := make([]string, 0, len(r.Labels))
			for _, l := range r.Labels {
				labels = append(labels, l.Name)
			}
			out = append(out, Runner{
				ID: r.ID, Name: r.Name, Online: r.Status == "online", Busy: r.Busy,
				Disabled: r.Disabled, Ephemeral: r.Ephemeral, Labels: labels,
				LastOnline: when(r.LastOnline), LastActive: when(r.LastActive),
			})
		}
		if len(w.Runners) < runnerPage || len(out) >= w.Total {
			return out, nil
		}
	}
	return nil, fmt.Errorf("factory: more than %d runners registered", maxPages*runnerPage)
}
