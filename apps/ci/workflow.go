// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package ci

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

var (
	// ErrWorkflowEmpty is returned when workflow YAML contains no jobs and no
	// hanzo.yml test/images blocks.
	ErrWorkflowEmpty = errors.New("ci workflow: no jobs defined")
	// ErrWorkflowInvalid is returned when workflow YAML fails structural validation.
	ErrWorkflowInvalid = errors.New("ci workflow: invalid workflow definition")
	// ErrWorkflowCycle is returned fail-closed when job `needs` edges form a cycle.
	ErrWorkflowCycle = errors.New("ci workflow: cyclic job dependency detected")
	// ErrWorkflowUnknownNeed is returned when a job declares a `needs` entry that
	// does not match any job in the workflow.
	ErrWorkflowUnknownNeed = errors.New("ci workflow: job depends on unknown job")
	// ErrWorkflowSelfNeed is returned when a job lists itself in `needs`.
	ErrWorkflowSelfNeed = errors.New("ci workflow: job cannot depend on itself")
)

// StringList decodes either a single YAML scalar string or a YAML sequence of
// strings (used by `runs-on`, `needs`, `branches`, `tags`, `paths`).
type StringList []string

// UnmarshalYAML implements yaml.Unmarshaler for StringList.
func (s *StringList) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.ScalarNode:
		var one string
		if err := value.Decode(&one); err != nil {
			return err
		}
		one = strings.TrimSpace(one)
		if one == "" {
			*s = nil
			return nil
		}
		*s = StringList{one}
		return nil
	case yaml.SequenceNode:
		var many []string
		if err := value.Decode(&many); err != nil {
			return err
		}
		out := make(StringList, 0, len(many))
		for _, item := range many {
			if trimmed := strings.TrimSpace(item); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		*s = out
		return nil
	case 0:
		*s = nil
		return nil
	default:
		return fmt.Errorf("%w: expected string or list of strings", ErrWorkflowInvalid)
	}
}

// Workflow is the parsed native representation of a hanzo.yml or
// .hanzo/workflows/*.yml CI specification.
type Workflow struct {
	Name string                  `yaml:"name" json:"name"`
	On   TriggerConfig           `yaml:"on" json:"on"`
	Env  map[string]string       `yaml:"env,omitempty" json:"env,omitempty"`
	Jobs map[string]*WorkflowJob `yaml:"jobs" json:"jobs"`
}

// TriggerConfig declares which repository events start a workflow.
type TriggerConfig struct {
	Push             *PushTrigger             `yaml:"push,omitempty" json:"push,omitempty"`
	PullRequest      *PullRequestTrigger      `yaml:"pull_request,omitempty" json:"pull_request,omitempty"`
	WorkflowDispatch *WorkflowDispatchTrigger `yaml:"workflow_dispatch,omitempty" json:"workflow_dispatch,omitempty"`
}

// PushTrigger matches git push events by branch, tag, and changed path globs.
type PushTrigger struct {
	Branches       StringList `yaml:"branches,omitempty" json:"branches,omitempty"`
	BranchesIgnore StringList `yaml:"branches-ignore,omitempty" json:"branchesIgnore,omitempty"`
	Tags           StringList `yaml:"tags,omitempty" json:"tags,omitempty"`
	TagsIgnore     StringList `yaml:"tags-ignore,omitempty" json:"tagsIgnore,omitempty"`
	Paths          StringList `yaml:"paths,omitempty" json:"paths,omitempty"`
	PathsIgnore    StringList `yaml:"paths-ignore,omitempty" json:"pathsIgnore,omitempty"`
}

// PullRequestTrigger matches pull request events by target branch, action type, and paths.
type PullRequestTrigger struct {
	Branches       StringList `yaml:"branches,omitempty" json:"branches,omitempty"`
	BranchesIgnore StringList `yaml:"branches-ignore,omitempty" json:"branchesIgnore,omitempty"`
	Paths          StringList `yaml:"paths,omitempty" json:"paths,omitempty"`
	PathsIgnore    StringList `yaml:"paths-ignore,omitempty" json:"pathsIgnore,omitempty"`
	Types          StringList `yaml:"types,omitempty" json:"types,omitempty"`
}

// WorkflowDispatchTrigger enables manual workflow dispatch with optional typed inputs.
type WorkflowDispatchTrigger struct {
	Inputs map[string]WorkflowInput `yaml:"inputs,omitempty" json:"inputs,omitempty"`
}

// WorkflowInput describes one manual workflow_dispatch input parameter.
type WorkflowInput struct {
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
	Required    bool   `yaml:"required,omitempty" json:"required,omitempty"`
	Default     string `yaml:"default,omitempty" json:"default,omitempty"`
	Type        string `yaml:"type,omitempty" json:"type,omitempty"`
}

// UnmarshalYAML decodes `on:` in scalar (`on: push`), sequence (`on: [push, pull_request]`),
// or mapping (`on: { push: ..., pull_request:, workflow_dispatch: }`) form.
func (t *TriggerConfig) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.ScalarNode:
		var ev string
		if err := value.Decode(&ev); err != nil {
			return err
		}
		return t.enableByName(ev)
	case yaml.SequenceNode:
		var evs []string
		if err := value.Decode(&evs); err != nil {
			return err
		}
		for _, ev := range evs {
			if err := t.enableByName(ev); err != nil {
				return err
			}
		}
		return nil
	case yaml.MappingNode:
		for i := 0; i+1 < len(value.Content); i += 2 {
			key := strings.ToLower(strings.TrimSpace(value.Content[i].Value))
			val := value.Content[i+1]
			switch key {
			case "push":
				pt := &PushTrigger{}
				if val.Kind == yaml.MappingNode {
					if err := val.Decode(pt); err != nil {
						return fmt.Errorf("%w: on.push: %v", ErrWorkflowInvalid, err)
					}
				}
				t.Push = pt
			case "pull_request":
				pr := &PullRequestTrigger{}
				if val.Kind == yaml.MappingNode {
					if err := val.Decode(pr); err != nil {
						return fmt.Errorf("%w: on.pull_request: %v", ErrWorkflowInvalid, err)
					}
				}
				t.PullRequest = pr
			case "workflow_dispatch":
				wd := &WorkflowDispatchTrigger{}
				if val.Kind == yaml.MappingNode {
					if err := val.Decode(wd); err != nil {
						return fmt.Errorf("%w: on.workflow_dispatch: %v", ErrWorkflowInvalid, err)
					}
				}
				t.WorkflowDispatch = wd
			}
		}
		return nil
	case 0:
		return nil
	default:
		return fmt.Errorf("%w: unsupported on trigger syntax", ErrWorkflowInvalid)
	}
}

func (t *TriggerConfig) enableByName(name string) error {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "push":
		if t.Push == nil {
			t.Push = &PushTrigger{}
		}
	case "pull_request":
		if t.PullRequest == nil {
			t.PullRequest = &PullRequestTrigger{}
		}
	case "workflow_dispatch":
		if t.WorkflowDispatch == nil {
			t.WorkflowDispatch = &WorkflowDispatchTrigger{}
		}
	}
	return nil
}

// WorkflowJob is one node in a workflow's execution DAG.
type WorkflowJob struct {
	ID     string            `yaml:"-" json:"id"`
	Name   string            `yaml:"name,omitempty" json:"name,omitempty"`
	RunsOn StringList        `yaml:"runs-on,omitempty" json:"runsOn,omitempty"`
	Needs  StringList        `yaml:"needs,omitempty" json:"needs,omitempty"`
	Image  string            `yaml:"image,omitempty" json:"image,omitempty"`
	Env    map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	Steps  []WorkflowStep    `yaml:"steps,omitempty" json:"steps,omitempty"`
	Uses   string            `yaml:"uses,omitempty" json:"uses,omitempty"`
}

// WorkflowStep is one sequential command or reusable action step inside a job.
type WorkflowStep struct {
	Name             string            `yaml:"name,omitempty" json:"name,omitempty"`
	Run              string            `yaml:"run,omitempty" json:"run,omitempty"`
	Uses             string            `yaml:"uses,omitempty" json:"uses,omitempty"`
	With             map[string]string `yaml:"with,omitempty" json:"with,omitempty"`
	Env              map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	WorkingDirectory string            `yaml:"working-directory,omitempty" json:"workingDirectory,omitempty"`
}

// TriggerEvent describes an incoming repository event evaluated against Workflow.On.
type TriggerEvent struct {
	Event  string
	Ref    string
	Action string
	Files  []string
}

// JobDAGState represents the current lifecycle state of one job node when
// computing which downstream jobs are unblocked or must be skipped.
type JobDAGState struct {
	Status     string
	Conclusion string
}

// hanzoRootSpec captures the root `hanzo.yml` shorthand (`version`, `test`, `images`)
// so repositories using root `hanzo.yml` without an explicit `jobs:` map parse
// cleanly into the same validated Workflow DAG.
type hanzoRootSpec struct {
	Name    string            `yaml:"name"`
	Version string            `yaml:"version"`
	On      *TriggerConfig    `yaml:"on"`
	Env     map[string]string `yaml:"env"`
	Test    []struct {
		Name   string            `yaml:"name"`
		Run    string            `yaml:"run"`
		Image  string            `yaml:"image"`
		RunsOn StringList        `yaml:"runs-on"`
		Env    map[string]string `yaml:"env"`
	} `yaml:"test"`
	Images []struct {
		Name       string            `yaml:"name"`
		Context    string            `yaml:"context"`
		Dockerfile string            `yaml:"dockerfile"`
		Repo       string            `yaml:"repo"`
		Platforms  []string          `yaml:"platforms"`
		Args       map[string]string `yaml:"args"`
	} `yaml:"images"`
}

// ParseWorkflow parses either a standard `.hanzo/workflows/*.yml` / `hanzo.yml`
// workflow (`name`, `on`, `jobs`) or a root `hanzo.yml` (`test:`, `images:`)
// and validates its job dependency DAG fail-closed.
func ParseWorkflow(data []byte) (*Workflow, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, ErrWorkflowEmpty
	}

	var wf Workflow
	if err := yaml.Unmarshal(data, &wf); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrWorkflowInvalid, err)
	}

	if len(wf.Jobs) == 0 {
		var root hanzoRootSpec
		if err := yaml.Unmarshal(data, &root); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrWorkflowInvalid, err)
		}
		if len(root.Test) == 0 && len(root.Images) == 0 {
			return nil, ErrWorkflowEmpty
		}
		wf = synthesizeFromHanzoRoot(root)
	}

	if strings.TrimSpace(wf.Name) == "" {
		wf.Name = "hanzo.yml"
	}
	for id, job := range wf.Jobs {
		if job == nil {
			return nil, fmt.Errorf("%w: job %q is empty", ErrWorkflowInvalid, id)
		}
		job.ID = id
		if strings.TrimSpace(job.Name) == "" {
			job.Name = id
		}
	}

	if err := wf.Validate(); err != nil {
		return nil, err
	}
	return &wf, nil
}

func synthesizeFromHanzoRoot(root hanzoRootSpec) Workflow {
	wf := Workflow{
		Name: strings.TrimSpace(root.Name),
		Env:  root.Env,
		Jobs: make(map[string]*WorkflowJob, len(root.Test)+len(root.Images)),
	}
	if wf.Name == "" {
		wf.Name = "hanzo.yml"
	}
	if root.On != nil {
		wf.On = *root.On
	} else {
		wf.On = TriggerConfig{
			Push: &PushTrigger{
				Branches: StringList{"main"},
				Tags:     StringList{"v*"},
			},
			PullRequest:      &PullRequestTrigger{},
			WorkflowDispatch: &WorkflowDispatchTrigger{},
		}
	}

	testIDs := make([]string, 0, len(root.Test))
	for i, tc := range root.Test {
		id := strings.TrimSpace(tc.Name)
		if id == "" {
			id = fmt.Sprintf("test-%d", i+1)
		}
		runsOn := tc.RunsOn
		if len(runsOn) == 0 {
			runsOn = StringList{"linux-amd64"}
		}
		wf.Jobs[id] = &WorkflowJob{
			ID:     id,
			Name:   id,
			RunsOn: runsOn,
			Image:  strings.TrimSpace(tc.Image),
			Env:    tc.Env,
			Steps: []WorkflowStep{
				{
					Name: id,
					Run:  tc.Run,
				},
			},
		}
		testIDs = append(testIDs, id)
	}
	sort.Strings(testIDs)

	for i, img := range root.Images {
		name := strings.TrimSpace(img.Name)
		if name == "" {
			name = fmt.Sprintf("image-%d", i+1)
		}
		jobID := "image-" + name
		if _, exists := wf.Jobs[jobID]; exists {
			jobID = fmt.Sprintf("image-%s-%d", name, i+1)
		}
		ctxDir := strings.TrimSpace(img.Context)
		if ctxDir == "" {
			ctxDir = "."
		}
		dockerfile := strings.TrimSpace(img.Dockerfile)
		if dockerfile == "" {
			dockerfile = "Dockerfile"
		}
		cmd := fmt.Sprintf("hanzo build --context %s --dockerfile %s", ctxDir, dockerfile)
		if repo := strings.TrimSpace(img.Repo); repo != "" {
			cmd += " --repo " + repo
		}
		if len(img.Platforms) > 0 {
			cmd += " --platforms " + strings.Join(img.Platforms, ",")
		}
		needs := make(StringList, len(testIDs))
		copy(needs, testIDs)
		wf.Jobs[jobID] = &WorkflowJob{
			ID:     jobID,
			Name:   "Build image " + name,
			RunsOn: StringList{"linux-amd64"},
			Needs:  needs,
			Steps: []WorkflowStep{
				{
					Name: "Build & push " + name,
					Run:  cmd,
				},
			},
		}
	}
	return wf
}

// Validate checks structural validity and DAG acyclicity fail-closed.
func (w *Workflow) Validate() error {
	if w == nil || len(w.Jobs) == 0 {
		return ErrWorkflowEmpty
	}
	for id, job := range w.Jobs {
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("%w: empty job id", ErrWorkflowInvalid)
		}
		if job == nil {
			return fmt.Errorf("%w: job %q is nil", ErrWorkflowInvalid, id)
		}
		if len(job.Steps) == 0 && strings.TrimSpace(job.Uses) == "" {
			return fmt.Errorf("%w: job %q must define at least one step or uses", ErrWorkflowInvalid, id)
		}
		for i, step := range job.Steps {
			if strings.TrimSpace(step.Run) == "" && strings.TrimSpace(step.Uses) == "" {
				return fmt.Errorf("%w: job %q step %d must define run or uses", ErrWorkflowInvalid, id, i+1)
			}
		}
		seenNeed := make(map[string]bool, len(job.Needs))
		for _, need := range job.Needs {
			if need == id {
				return fmt.Errorf("%w: %s", ErrWorkflowSelfNeed, id)
			}
			if _, ok := w.Jobs[need]; !ok {
				return fmt.Errorf("%w: %s needs %s", ErrWorkflowUnknownNeed, id, need)
			}
			if seenNeed[need] {
				continue
			}
			seenNeed[need] = true
		}
	}
	_, err := w.TopologicalOrder()
	return err
}

// TopologicalOrder returns a deterministic topological ordering of all job IDs
// using Kahn's algorithm with lexicographical tie-breaking. Returns
// ErrWorkflowCycle fail-closed if any cycle exists.
func (w *Workflow) TopologicalOrder() ([]string, error) {
	if w == nil || len(w.Jobs) == 0 {
		return nil, ErrWorkflowEmpty
	}
	inDegree := make(map[string]int, len(w.Jobs))
	dependents := make(map[string][]string, len(w.Jobs))
	for id, job := range w.Jobs {
		if job == nil {
			return nil, fmt.Errorf("%w: job %q is nil", ErrWorkflowInvalid, id)
		}
		inDegree[id] = 0
	}
	for id, job := range w.Jobs {
		seen := make(map[string]bool, len(job.Needs))
		for _, need := range job.Needs {
			if need == id {
				return nil, fmt.Errorf("%w: %s", ErrWorkflowSelfNeed, id)
			}
			if _, ok := w.Jobs[need]; !ok {
				return nil, fmt.Errorf("%w: %s needs %s", ErrWorkflowUnknownNeed, id, need)
			}
			if seen[need] {
				continue
			}
			seen[need] = true
			inDegree[id]++
			dependents[need] = append(dependents[need], id)
		}
	}

	ready := make([]string, 0, len(w.Jobs))
	for id, deg := range inDegree {
		if deg == 0 {
			ready = append(ready, id)
		}
	}
	sort.Strings(ready)

	order := make([]string, 0, len(w.Jobs))
	for len(ready) > 0 {
		curr := ready[0]
		ready = ready[1:]
		order = append(order, curr)

		children := dependents[curr]
		sort.Strings(children)
		for _, next := range children {
			inDegree[next]--
			if inDegree[next] == 0 {
				ready = insertSortedString(ready, next)
			}
		}
	}

	if len(order) != len(w.Jobs) {
		var stuck []string
		for id, deg := range inDegree {
			if deg > 0 {
				stuck = append(stuck, id)
			}
		}
		sort.Strings(stuck)
		return nil, fmt.Errorf("%w: jobs in cycle: %s", ErrWorkflowCycle, strings.Join(stuck, ", "))
	}
	return order, nil
}

// ReadyJobs returns the sorted IDs of all jobs whose `needs` are all present and
// true in completed and which are not themselves already present in completed.
func (w *Workflow) ReadyJobs(completed map[string]bool) []string {
	if w == nil || len(w.Jobs) == 0 {
		return nil
	}
	var ready []string
	for id, job := range w.Jobs {
		if job == nil || completed[id] {
			continue
		}
		allDone := true
		for _, need := range job.Needs {
			if !completed[need] {
				allDone = false
				break
			}
		}
		if allDone {
			ready = append(ready, id)
		}
	}
	sort.Strings(ready)
	return ready
}

// NextDAGActions inspects the current states of all workflow jobs and returns:
//   - ready: waiting jobs whose upstream `needs` all completed with success,
//   - skippable: waiting jobs with at least one upstream `needs` that completed
//     with a non-success conclusion (failure, cancelled, skipped).
func (w *Workflow) NextDAGActions(states map[string]JobDAGState) (ready []string, skippable []string) {
	if w == nil || len(w.Jobs) == 0 {
		return nil, nil
	}
	for id, job := range w.Jobs {
		if job == nil {
			continue
		}
		st, ok := states[id]
		if ok && st.Status != "" && st.Status != StatusWaiting {
			continue
		}
		allSucceeded := true
		upstreamFailed := false
		for _, need := range job.Needs {
			nst := states[need]
			if nst.Status != StatusCompleted {
				allSucceeded = false
				continue
			}
			if nst.Conclusion != ConclusionSuccess {
				upstreamFailed = true
				allSucceeded = false
			}
		}
		if upstreamFailed {
			skippable = append(skippable, id)
		} else if allSucceeded {
			ready = append(ready, id)
		}
	}
	sort.Strings(ready)
	sort.Strings(skippable)
	return ready, skippable
}

// MatchesPush reports whether a git push on ref with changed files matches this
// workflow's `on.push` configuration.
func (w *Workflow) MatchesPush(ref string, files []string) bool {
	return w.Matches(TriggerEvent{
		Event: "push",
		Ref:   ref,
		Files: files,
	})
}

// Matches reports whether ev triggers this workflow.
func (w *Workflow) Matches(ev TriggerEvent) bool {
	if w == nil {
		return false
	}
	event := strings.ToLower(strings.TrimSpace(ev.Event))
	if event == "" {
		event = "push"
	}
	switch event {
	case "push":
		return matchPushTrigger(w.On.Push, ev.Ref, ev.Files)
	case "pull_request":
		return matchPullRequestTrigger(w.On.PullRequest, ev.Ref, ev.Action, ev.Files)
	case "workflow_dispatch":
		return w.On.WorkflowDispatch != nil
	default:
		return false
	}
}

func matchPushTrigger(pt *PushTrigger, ref string, files []string) bool {
	if pt == nil {
		return false
	}
	kind, short := normalizeRef(ref)
	if short == "" {
		return false
	}
	switch kind {
	case "tag":
		if len(pt.Tags) > 0 {
			if !matchAnyGlob(pt.Tags, short) {
				return false
			}
		} else if len(pt.Branches) > 0 && len(pt.TagsIgnore) == 0 {
			// Push trigger scoped strictly to branches does not match tags.
			return false
		}
		if len(pt.TagsIgnore) > 0 && matchAnyGlob(pt.TagsIgnore, short) {
			return false
		}
	default:
		if len(pt.Branches) > 0 {
			if !matchAnyGlob(pt.Branches, short) {
				return false
			}
		} else if len(pt.Tags) > 0 && len(pt.BranchesIgnore) == 0 {
			// Push trigger scoped strictly to tags does not match branches.
			return false
		}
		if len(pt.BranchesIgnore) > 0 && matchAnyGlob(pt.BranchesIgnore, short) {
			return false
		}
	}
	return matchPathFilters(pt.Paths, pt.PathsIgnore, files)
}

func matchPullRequestTrigger(pr *PullRequestTrigger, ref, action string, files []string) bool {
	if pr == nil {
		return false
	}
	if len(pr.Types) > 0 && strings.TrimSpace(action) != "" {
		if !matchAnyGlob(pr.Types, strings.TrimSpace(action)) {
			return false
		}
	}
	_, short := normalizeRef(ref)
	if short != "" {
		if len(pr.Branches) > 0 && !matchAnyGlob(pr.Branches, short) {
			return false
		}
		if len(pr.BranchesIgnore) > 0 && matchAnyGlob(pr.BranchesIgnore, short) {
			return false
		}
	}
	return matchPathFilters(pr.Paths, pr.PathsIgnore, files)
}

func matchPathFilters(paths, pathsIgnore []string, files []string) bool {
	if len(paths) > 0 {
		if len(files) == 0 {
			return false
		}
		matched := false
		for _, f := range files {
			if matchAnyGlob(paths, cleanRelPath(f)) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(pathsIgnore) > 0 && len(files) > 0 {
		allIgnored := true
		for _, f := range files {
			if !matchAnyGlob(pathsIgnore, cleanRelPath(f)) {
				allIgnored = false
				break
			}
		}
		if allIgnored {
			return false
		}
	}
	return true
}

func cleanRelPath(p string) string {
	p = strings.TrimSpace(p)
	p = strings.TrimPrefix(p, "./")
	p = strings.TrimPrefix(p, "/")
	return p
}

// normalizeRef splits a full or short git ref into ("branch"|"tag", shortName).
func normalizeRef(ref string) (kind, short string) {
	ref = strings.TrimSpace(ref)
	switch {
	case strings.HasPrefix(ref, "refs/tags/"):
		return "tag", strings.TrimPrefix(ref, "refs/tags/")
	case strings.HasPrefix(ref, "refs/heads/"):
		return "branch", strings.TrimPrefix(ref, "refs/heads/")
	default:
		return "branch", ref
	}
}

func matchAnyGlob(patterns []string, value string) bool {
	for _, pat := range patterns {
		if matchGlob(pat, value) {
			return true
		}
	}
	return false
}

// matchGlob matches GitHub/Hanzo workflow branch, tag, and path glob patterns:
//   - `**` matches zero or more characters including `/`
//   - `*` matches zero or more characters except `/`
//   - `?` matches any single character except `/`
func matchGlob(pattern, value string) bool {
	return matchGlobAt(pattern, value)
}

func matchGlobAt(p, s string) bool {
	for len(p) > 0 {
		if strings.HasPrefix(p, "**") {
			// Collapse consecutive stars.
			for strings.HasPrefix(p, "**") {
				p = p[2:]
			}
			// Handle optional trailing slash after ** (e.g. `**/foo` matching `foo`).
			if strings.HasPrefix(p, "/") {
				if matchGlobAt(p[1:], s) {
					return true
				}
			}
			if len(p) == 0 {
				return true
			}
			for i := 0; i <= len(s); i++ {
				if matchGlobAt(p, s[i:]) {
					return true
				}
			}
			return false
		}
		if p[0] == '*' {
			p = p[1:]
			for i := 0; i <= len(s); i++ {
				if i > 0 && s[i-1] == '/' {
					break
				}
				if matchGlobAt(p, s[i:]) {
					return true
				}
			}
			return false
		}
		if len(s) == 0 {
			return false
		}
		if p[0] == '?' {
			if s[0] == '/' {
				return false
			}
			p = p[1:]
			s = s[1:]
			continue
		}
		if p[0] != s[0] {
			return false
		}
		p = p[1:]
		s = s[1:]
	}
	return len(s) == 0
}

func insertSortedString(sorted []string, val string) []string {
	idx := sort.SearchStrings(sorted, val)
	sorted = append(sorted, "")
	copy(sorted[idx+1:], sorted[idx:])
	sorted[idx] = val
	return sorted
}
