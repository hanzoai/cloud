# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package catalog

struct AppDirectory {
    Source bytes       @0
    Info   bytes       @8
    Count  i64         @16
    Live   i64         @24
    Beta   i64         @32
    Suites list<bytes> @40
    Apps   list<bytes> @48
}

struct browseQuery {
    Q         text @0
    Org       text @8
    Kind      text @16
    Origin    text @24
    Archetype text @32
    Language  text @40
    Template  text @48
    Forkable  text @56
    Limit     text @64
    Offset    text @72
}

struct directoryQuery {
    Suite  text @0
    Status text @8
}

interface catalog {
    # Answers the first-party application directory.
    # Read-only and the same for every caller: it is generated from the canonical
    # HIP catalog at build time and reads no tenant data. ?suite= and ?status=
    # narrow the list; the counts and suite summary always describe the whole
    # directory.
    get_catalog_apps(req: directoryQuery) returns (rep: AppDirectory)
}

# ---------------------------------------------------------------------
# 1 op(s) here. What follows is what this schema does not carry.
#
# blocked (1) — the op is absent; the field has no wire form:
#   get_catalog  catalogPage.Facets  map[string]catalog.counts  (map)
#
# opaque (4) — crosses, arrives without its name:
#   AppDirectory.Apps  catalog.DirectoryApp (list element)
#   AppDirectory.Info  catalog.DirectoryInfo
#   AppDirectory.Source  catalog.DirectorySource
#   AppDirectory.Suites  catalog.DirectorySuite (list element)
