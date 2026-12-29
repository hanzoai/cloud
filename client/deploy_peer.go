package client

import (
	"errors"
	"maps"
	"slices"
)

// DeployApplyPeerIn is the native deploy_apply request. Keep the HTTP chart's
// template map on the public API and carry ordered records over ZAP.
type DeployApplyPeerIn struct {
	App       string
	Namespace string
	Project   string
	Kind      string
	Image     *DeployImageSpec
	Fn        *DeployFnSpec
	Compose   string
	Chart     *DeployPeerChart
	Manifests string
	Probe     []string
	Note      string
	Commit    string
}

type DeployPeerChart struct {
	Chart       string
	Values      string
	Templates   []DeployTemplate
	Archive     string
	ReleaseName string
}

// DeployTemplate carries an unmodified chart-relative path and file contents.
type DeployTemplate struct {
	Path    string
	Content string
}

// PeerRequest sorts paths so equivalent template maps emit the same wire bytes.
func (in *DeployApplyIn) PeerRequest() *DeployApplyPeerIn {
	if in == nil {
		return nil
	}
	out := &DeployApplyPeerIn{
		App: in.App, Namespace: in.Namespace, Project: in.Project, Kind: in.Kind,
		Image: in.Image, Fn: in.Fn, Compose: in.Compose, Manifests: in.Manifests,
		Probe: in.Probe, Note: in.Note, Commit: in.Commit,
	}
	if c := in.Chart; c != nil {
		chart := &DeployPeerChart{Chart: c.Chart, Values: c.Values, Archive: c.Archive, ReleaseName: c.ReleaseName}
		if len(c.Templates) > 0 {
			chart.Templates = make([]DeployTemplate, 0, len(c.Templates))
			for _, name := range slices.Sorted(maps.Keys(c.Templates)) {
				chart.Templates = append(chart.Templates, DeployTemplate{Path: name, Content: c.Templates[name]})
			}
		}
		out.Chart = chart
	}
	return out
}

// ApplyRequest restores the input to the same compiler used by HTTP. Ambiguous
// peer messages must not silently overwrite one of the supplied templates.
func (in *DeployApplyPeerIn) ApplyRequest() (*DeployApplyIn, error) {
	if in == nil {
		return nil, nil
	}
	out := &DeployApplyIn{
		App: in.App, Namespace: in.Namespace, Project: in.Project, Kind: in.Kind,
		Image: in.Image, Fn: in.Fn, Compose: in.Compose, Manifests: in.Manifests,
		Probe: in.Probe, Note: in.Note, Commit: in.Commit,
	}
	if c := in.Chart; c != nil {
		chart := &DeployChartSpec{Chart: c.Chart, Values: c.Values, Archive: c.Archive, ReleaseName: c.ReleaseName}
		if len(c.Templates) > 0 {
			chart.Templates = make(map[string]string, len(c.Templates))
			for i, file := range c.Templates {
				if i > 0 && c.Templates[i-1].Path >= file.Path {
					return nil, errors.New("chart template paths must be unique and sorted")
				}
				chart.Templates[file.Path] = file.Content
			}
		}
		out.Chart = chart
	}
	return out, nil
}
