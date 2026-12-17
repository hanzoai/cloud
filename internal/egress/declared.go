package egress

import "hanzo.ai/cloud/manifest"

// Declared is the policy the manifest states: each app in manifest.Egress gets its
// rule, and every other child gets none, so a plugin nobody has declared can
// reach nothing.
func Declared() Table {
	t := make(Table, len(manifest.Egress))
	for app, row := range manifest.Egress {
		r := Rule{Hosts: row.Hosts, MaxInflight: row.Inflight}
		for _, k := range row.Keys {
			r.Inject = append(r.Inject, Inject(k))
		}
		t[app] = r
	}
	return t
}
