// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package manifest_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// legacyPerTenantSchemaFiles is the FROZEN allowlist of non-test source files
// that still instantiate a legacy s_<hash> schema-per-tenant store via
// cloud.NewOrgStore / cloud.NewOrgStoreAt / cloud.OrgDB or non-System
// locus.{Open,Use,UseShared,Shared,Described,Placed}.
//
// THIS LIST ONLY SHRINKS (ratchet toward 0).
//
// Adding a new subsystem that creates per-tenant s_<hash> PostgreSQL schemas is
// forbidden: every new or migrated multi-tenant SQL subsystem must use
// locus.Tenants (hanzo.ai/orm/tenant: single shared schema + leading org_id +
// forced RLS) or ZapDB KV. When a legacy file migrates off s_<hash> schemas,
// remove it from this allowlist and decrement frozenLegacySchemaCeiling.
const frozenLegacySchemaCeiling = 44

var legacyPerTenantSchemaFiles = map[string]bool{
	"apps/agents/agents.go":                     true,
	"apps/agents/chat_store.go":                 true,
	"apps/base/sql.go":                          true,
	"apps/captable/wire.go":                     true,
	"apps/ci/ci.go":                             true,
	"apps/code/code.go":                         true,
	"apps/commerce/base.go":                     true, // locus.Placed via local ns := namespace.System()
	"apps/commerce/use.go":                      true,
	"apps/compute/compute.go":                   true,
	"apps/compute/device/device.go":             true,
	"apps/dataroom/wire.go":                     true,
	"apps/dev/runtime.go":                       true,
	"apps/environment/environment.go":           true,
	"apps/flags/flags.go":                       true,
	"apps/flow/flow.go":                         true,
	"apps/framework/framework.go":               true,
	"apps/functions/functions.go":               true,
	"apps/git/git.go":                           true,
	"apps/graph/graph.go":                       true,
	"apps/guide/guide.go":                       true,
	"apps/kms/store.go":                         true,
	"apps/knowledge/subsystem.go":               true,
	"apps/label/label.go":                       true,
	"apps/network/network.go":                   true,
	"apps/plugin/registry.go":                   true,
	"apps/reference/reference.go":               true,
	"apps/research/research.go":                 true,
	"apps/s3/lab_store.go":                      true,
	"apps/sandbox/sandbox.go":                   true,
	"apps/science/experiment/experiments.go":    true,
	"apps/science/science.go":                   true,
	"apps/science/zoo/frontier_store.go":        true,
	"apps/science/zoo/store.go":                 true,
	"apps/security/trust/store.go":              true,
	"apps/sync/sync.go":                         true,
	"apps/task/task.go":                         true,
	"apps/tax/tax.go":                           true,
	"apps/team/store.go":                        true,
	"apps/train/train.go":                       true,
	"apps/translate/translate.go":               true,
	"apps/treasury/ledger/sqlstore/sqlstore.go": true,
	"apps/treasury/treasury.go":                 true,
	"apps/webhook/webhooks.go":                  true,
	"internal/host/books.go":                    true,
}

func TestNoNewPerTenantSSchemaCallers(t *testing.T) {
	if len(legacyPerTenantSchemaFiles) > frozenLegacySchemaCeiling {
		t.Fatalf("legacyPerTenantSchemaFiles has %d entries (ceiling %d): this ratchet only shrinks",
			len(legacyPerTenantSchemaFiles), frozenLegacySchemaCeiling)
	}

	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}

	skipDirs := map[string]bool{
		".git":                     true,
		"vendor":                   true,
		"node_modules":             true,
		"webui":                    true,
		"docs":                     true,
		"samples":                  true,
		"scripts":                  true,
		"script":                   true,
		"harness":                  true,
		"internal/driver/postgres": true,
		"internal/migratetest":     true,
		"sdk/locus":                true,
		"cmd/gitimport":            true,
		"cmd/cloud/host":           true,
	}

	fset := token.NewFileSet()
	found := map[string][]string{}

	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if skipDirs[rel] || skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
			return nil
		}
		if rel == "sdk/orgdb.go" {
			return nil
		}

		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}

		cloudAliases := importAliases(file, "hanzo.ai/cloud/sdk", "cloud")
		locusAliases := importAliases(file, "hanzo.ai/cloud/sdk/locus", "locus")
		if len(cloudAliases) == 0 && len(locusAliases) == 0 {
			return nil
		}

		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			pkg, fn, ok := calledSelector(call.Fun)
			if !ok {
				return true
			}
			if cloudAliases[pkg] {
				switch fn {
				case "NewOrgStore", "NewOrgStoreAt":
					found[rel] = append(found[rel], pkg+"."+fn)
				case "OrgDB":
					if len(call.Args) >= 2 && !isSystemNamespaceCall(call.Args[1]) {
						found[rel] = append(found[rel], pkg+"."+fn)
					}
				}
			}
			if locusAliases[pkg] {
				nsArgIdx := -1
				switch fn {
				case "Open", "Shared", "Described":
					nsArgIdx = 0
				case "Use", "UseShared", "Placed":
					nsArgIdx = 2
				}
				if nsArgIdx >= 0 && nsArgIdx < len(call.Args) && !isSystemNamespaceCall(call.Args[nsArgIdx]) {
					found[rel] = append(found[rel], pkg+"."+fn)
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}

	var unexpected []string
	for rel := range found {
		if !legacyPerTenantSchemaFiles[rel] {
			unexpected = append(unexpected, rel)
		}
	}
	slices.Sort(unexpected)
	for _, rel := range unexpected {
		t.Errorf("%s adds a NEW per-tenant s_<hash> schema caller (%s); "+
			"dynamic per-tenant schemas are forbidden — use locus.Tenants (hanzo.ai/orm/tenant shared schema + org_id + forced RLS) or ZapDB KV",
			rel, strings.Join(found[rel], ", "))
	}

	var stale []string
	for rel := range legacyPerTenantSchemaFiles {
		if _, ok := found[rel]; !ok {
			stale = append(stale, rel)
		}
	}
	slices.Sort(stale)
	for _, rel := range stale {
		t.Errorf("%s no longer creates per-tenant s_<hash> schemas: remove it from legacyPerTenantSchemaFiles and shrink frozenLegacySchemaCeiling", rel)
	}
}

func importAliases(f *ast.File, targetPath, defaultName string) map[string]bool {
	out := map[string]bool{}
	for _, imp := range f.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil || p != targetPath {
			continue
		}
		if imp.Name != nil {
			if imp.Name.Name != "_" && imp.Name.Name != "." {
				out[imp.Name.Name] = true
			}
		} else {
			out[defaultName] = true
		}
	}
	return out
}

func calledSelector(expr ast.Expr) (pkg, fn string, ok bool) {
	for {
		switch x := expr.(type) {
		case *ast.IndexExpr:
			expr = x.X
		case *ast.IndexListExpr:
			expr = x.X
		case *ast.SelectorExpr:
			id, isIdent := x.X.(*ast.Ident)
			if !isIdent {
				return "", "", false
			}
			return id.Name, x.Sel.Name, true
		default:
			return "", "", false
		}
	}
}

func isSystemNamespaceCall(expr ast.Expr) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) != 0 {
		return false
	}
	pkg, fn, ok := calledSelector(call.Fun)
	if !ok || fn != "System" {
		return false
	}
	return pkg == "namespace" || pkg == "tenant"
}
