// Copyright © 2026 Hanzo AI. MIT License.

package git

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/forge"
)

// lapseForge is a forge whose accounts sign in as the IAM subjects in subs, and
// which records the accounts it is asked to bar.
type lapseForge struct {
	mu     sync.Mutex
	subs   map[string]string // login -> subject
	barred []string
}

func (f *lapseForge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, forge.API)
	switch {
	case path == "/admin/users" && r.Method == http.MethodGet:
		type row struct {
			Login     string `json:"login"`
			LoginName string `json:"login_name"`
		}
		var rows []row
		for login, sub := range f.subs {
			if !slices.Contains(f.barred, login) {
				rows = append(rows, row{login, sub})
			}
		}
		slices.SortFunc(rows, func(a, b row) int { return strings.Compare(a.Login, b.Login) })
		n, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		p, _ := strconv.Atoi(r.URL.Query().Get("page"))
		lo := min(max(p-1, 0)*n, len(rows))
		_ = json.NewEncoder(w).Encode(rows[lo:min(lo+n, len(rows))])
	case strings.HasPrefix(path, "/admin/users/") && r.Method == http.MethodPatch:
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		login := strings.TrimPrefix(path, "/admin/users/")
		if in["prohibit_login"] != true || in["login_name"] != f.subs[login] {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		f.barred = append(f.barred, login)
		_ = json.NewEncoder(w).Encode(map[string]any{"login": login})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// sub is the i'th IAM subject of a test.
func sub(i int) string { return fmt.Sprintf("0b9f5e2c-6a1d-4c3e-9f7a-%012d", i) }

// lapseWith points lapse at a forge holding n signing-in accounts (p0..p<n-1>,
// bound to sub(0)..) and at a directory read answering dir and err.
func lapseWith(t *testing.T, n int, dir *client.Directory, err error) *lapseForge {
	t.Helper()
	f := &lapseForge{subs: map[string]string{}}
	for i := range n {
		f.subs[fmt.Sprintf("p%02d", i)] = sub(i)
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	wasSrc, wasDir := madeSource, directoryFn
	t.Cleanup(func() { madeSource, directoryFn = wasSrc, wasDir })
	madeSource = func(context.Context) (*forge.Client, error) { return forge.New(srv.URL, "machine") }
	directoryFn = func(context.Context) (*client.Directory, error) { return dir, err }
	return f
}

// A LAPSED SUBJECT'S ACCOUNT IS BARRED: a subject the directory no longer holds,
// or holds forbidden, loses sign-in on the forge; a live one keeps it.
func TestALapsedSubjectsAccountIsBarred(t *testing.T) {
	dir := &client.Directory{Users: []client.DirectoryUser{
		{ID: sub(0)}, {ID: sub(1), Forbidden: true}, {ID: sub(3)}, {ID: sub(4)}, {ID: sub(5)},
	}}
	f := lapseWith(t, 6, dir, nil)
	barred, err := lapse(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, b := range barred {
		got = append(got, b.Login)
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"p01", "p02"}) || !slices.Equal(f.barred, got) {
		t.Fatalf("barred %v (forge %v), want p01 (forbidden) and p02 (deleted)", got, f.barred)
	}
}

// A DIRECTORY THAT FAILED BARS NOBODY: one that cannot be read, one that names
// nobody, and one that leaves out more than the ceiling are not believed.
func TestAFailedDirectoryBarsNobody(t *testing.T) {
	live := func(from, to int) *client.Directory {
		d := &client.Directory{}
		for i := from; i < to; i++ {
			d.Users = append(d.Users, client.DirectoryUser{ID: sub(i)})
		}
		return d
	}
	for name, c := range map[string]struct {
		dir  *client.Directory
		err  error
		want string
	}{
		"unread":  {nil, errors.New("iam down"), "iam down"},
		"empty":   {&client.Directory{}, nil, "names nobody"},
		"partial": {live(0, 62), nil, "ceiling of 7"}, // 70 accounts, 8 missing
	} {
		t.Run(name, func(t *testing.T) {
			f := lapseWith(t, 70, c.dir, c.err)
			barred, err := lapse(context.Background())
			if err == nil || !strings.Contains(err.Error(), c.want) || len(barred) != 0 || len(f.barred) != 0 {
				t.Fatalf("lapse = %v, %v (want %q); forge barred %v", barred, err, c.want, f.barred)
			}
		})
	}
}
