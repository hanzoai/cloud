package projects

import (
	"errors"
	"testing"

	"github.com/hanzoai/cloud/internal/sqltest"
)

// moveFixture is one project with a key, the host that claims its name, and a star.
func moveFixture(t *testing.T, s *Store, org, slug string) Project {
	t.Helper()
	p := mkProject(org, slug, "Shop")
	if err := setProjectDefaults(&p, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateProject(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	if err := s.BindHost(t.Context(), slug, org, slug, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.Star(t.Context(), org, "u-1", p.ID); err != nil {
		t.Fatal(err)
	}
	return p
}

// A move changes every row that names the project's org, in one commit, and
// leaves the key where it was.
func TestStoreMoveRehomesEveryRow(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		ctx := t.Context()
		s := newTestStore(t)
		p := moveFixture(t, s, "src", "shop")

		got, err := s.Move(ctx, "src", "dest", "shop", 50)
		if err != nil {
			t.Fatalf("Move: %v", err)
		}
		if got.Org != "dest" || got.Namespace != "dest" || got.Key != p.Key || got.UpdatedAt != 50 {
			t.Errorf("Move answered %+v", got)
		}
		if _, err := s.GetProject(ctx, "src", "shop"); !errors.Is(err, errNotFound) {
			t.Errorf("source still holds the project: %v", err)
		}
		held, err := s.GetProject(ctx, "dest", "shop")
		if err != nil || held.Key != p.Key || held.Namespace != "dest" {
			t.Errorf("destination holds %+v %v, want the project under its own key", held, err)
		}
		if byKey, err := s.ResolveKey(ctx, p.Key); err != nil || byKey.Org != "dest" {
			t.Errorf("the key resolves to %+v %v, want org dest", byKey, err)
		}
		if byHost, err := s.ResolveHost(ctx, "shop"); err != nil || byHost.Org != "dest" {
			t.Errorf("the name resolves to %+v %v, want org dest", byHost, err)
		}
		if starred, _ := s.StarredBy(ctx, "dest", "u-1"); !starred[p.ID] {
			t.Errorf("the star stayed behind: %v", starred)
		}
		if starred, _ := s.StarredBy(ctx, "src", "u-1"); starred[p.ID] {
			t.Errorf("the source still lists the star")
		}
		if _, err := s.Move(ctx, "src", "dest", "shop", 60); !errors.Is(err, errNotFound) {
			t.Errorf("a second Move from the source: %v, want errNotFound", err)
		}
	})
}

// Anything a row cannot carry stops the move whole: the project is unchanged.
func TestStoreMoveRefusesWhatItCannotCarry(t *testing.T) {
	cases := map[string]func(t *testing.T, s *Store, p Project){
		"live": func(t *testing.T, s *Store, p Project) {
			p.Status = "live"
			if err := s.UpdateProject(t.Context(), p); err != nil {
				t.Fatal(err)
			}
		},
		"a release": func(t *testing.T, s *Store, p Project) {
			if err := s.PutRelease(t.Context(), Release{ID: "rel_1", Org: p.Org, Slug: p.Slug, Prefix: "x/", CreatedAt: 1}); err != nil {
				t.Fatal(err)
			}
		},
		"a deployment": func(t *testing.T, s *Store, p Project) {
			if err := s.InsertDeployment(t.Context(), Deployment{ID: "dep_1", ProjectID: p.ID, Org: p.Org, Version: 1, Status: "error", CreatedAt: 1, UpdatedAt: 1}); err != nil {
				t.Fatal(err)
			}
		},
		"a custom host": func(t *testing.T, s *Store, p Project) {
			if err := s.BindHost(t.Context(), "shop.example.com", p.Org, p.Slug, 1); err != nil {
				t.Fatal(err)
			}
		},
		"a namespace of its own": func(t *testing.T, s *Store, p Project) {
			p.Namespace = "somebody"
			if err := s.UpdateProject(t.Context(), p); err != nil {
				t.Fatal(err)
			}
		},
		"a slug the destination holds": func(t *testing.T, s *Store, p Project) {
			if err := s.CreateProject(t.Context(), mkProject("dest", p.Slug, "Squatter")); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, block := range cases {
		t.Run(name, func(t *testing.T) {
			sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
				s := newTestStore(t)
				p := moveFixture(t, s, "src", "shop")
				block(t, s, p)
				if _, err := s.Move(t.Context(), "src", "dest", "shop", 50); !errors.Is(err, errMoveBlocked) {
					t.Fatalf("Move: %v, want errMoveBlocked", err)
				}
				if held, err := s.GetProject(t.Context(), "src", "shop"); err != nil || held.Org != "src" {
					t.Errorf("the project is %+v %v, want it still in src", held, err)
				}
			})
		})
	}
}
