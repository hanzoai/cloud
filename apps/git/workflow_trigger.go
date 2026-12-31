package git

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// workflowTriggers is the parsed `on:` section of a workflow document.
type workflowTriggers struct {
	Declared         bool
	Push             *pushTrigger
	Create           bool
	WorkflowDispatch bool
	Schedule         []string
	Other            []string
}

// pushTrigger holds the branch and tag filters declared under `on.push`.
type pushTrigger struct {
	Branches       []string
	BranchesIgnore []string
	Tags           []string
	TagsIgnore     []string
}

// parseWorkflowTriggers decodes a workflow document's `on:` trigger declaration.
func parseWorkflowTriggers(doc []byte) (workflowTriggers, error) {
	var d declared
	if err := yaml.Unmarshal(doc, &d); err != nil {
		return workflowTriggers{}, fmt.Errorf("read workflow: %w", err)
	}
	return parseOnNode(&d.On), nil
}

func resolveAlias(n *yaml.Node) *yaml.Node {
	for n != nil && n.Kind == yaml.AliasNode && n.Alias != nil {
		n = n.Alias
	}
	if n != nil && n.Kind == yaml.DocumentNode && len(n.Content) > 0 {
		return resolveAlias(n.Content[0])
	}
	return n
}

func parseOnNode(n *yaml.Node) workflowTriggers {
	n = resolveAlias(n)
	if n == nil || n.Kind == 0 || (n.Kind == yaml.ScalarNode && n.Tag == "!!null") {
		return workflowTriggers{}
	}
	t := workflowTriggers{Declared: true}
	switch n.Kind {
	case yaml.ScalarNode:
		applyTriggerEvent(&t, n.Value)
	case yaml.SequenceNode:
		for _, c := range n.Content {
			c = resolveAlias(c)
			if c != nil && c.Kind == yaml.ScalarNode {
				applyTriggerEvent(&t, c.Value)
			}
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := resolveAlias(n.Content[i])
			v := resolveAlias(n.Content[i+1])
			if k == nil || k.Kind != yaml.ScalarNode {
				continue
			}
			key := strings.ToLower(strings.TrimSpace(k.Value))
			switch key {
			case "push":
				pt := &pushTrigger{}
				if v != nil && v.Kind == yaml.MappingNode {
					for j := 0; j+1 < len(v.Content); j += 2 {
						fk := resolveAlias(v.Content[j])
						fv := resolveAlias(v.Content[j+1])
						if fk == nil || fk.Kind != yaml.ScalarNode || fv == nil {
							continue
						}
						switch strings.ToLower(strings.TrimSpace(fk.Value)) {
						case "branches":
							pt.Branches = labels(*fv)
						case "branches-ignore":
							pt.BranchesIgnore = labels(*fv)
						case "tags":
							pt.Tags = labels(*fv)
						case "tags-ignore":
							pt.TagsIgnore = labels(*fv)
						}
					}
				}
				t.Push = pt
			case "create":
				t.Create = true
			case "workflow_dispatch":
				t.WorkflowDispatch = true
			case "schedule":
				if v != nil && v.Kind == yaml.SequenceNode {
					for _, item := range v.Content {
						item = resolveAlias(item)
						if item == nil {
							continue
						}
						switch item.Kind {
						case yaml.ScalarNode:
							if expr := strings.TrimSpace(item.Value); expr != "" {
								t.Schedule = append(t.Schedule, expr)
							}
						case yaml.MappingNode:
							for j := 0; j+1 < len(item.Content); j += 2 {
								ck := resolveAlias(item.Content[j])
								cv := resolveAlias(item.Content[j+1])
								if ck != nil && cv != nil && strings.EqualFold(strings.TrimSpace(ck.Value), "cron") {
									if expr := strings.TrimSpace(cv.Value); expr != "" {
										t.Schedule = append(t.Schedule, expr)
									}
								}
							}
						}
					}
				}
			default:
				if key != "" && !slices.Contains(t.Other, key) {
					t.Other = append(t.Other, key)
				}
			}
		}
	}
	return t
}

func applyTriggerEvent(t *workflowTriggers, raw string) {
	key := strings.ToLower(strings.TrimSpace(raw))
	switch key {
	case "":
		return
	case "push":
		if t.Push == nil {
			t.Push = &pushTrigger{}
		}
	case "create":
		t.Create = true
	case "workflow_dispatch":
		t.WorkflowDispatch = true
	default:
		if !slices.Contains(t.Other, key) {
			t.Other = append(t.Other, key)
		}
	}
}

// matches reports whether this workflow trigger declaration fires for (event, fullRef).
// A workflow that omits `on:` defaults to matching `push` events for compatibility.
func (t workflowTriggers) matches(event, fullRef string) bool {
	ev := strings.ToLower(strings.TrimSpace(event))
	if ev == "" {
		ev = "push"
	}
	if !t.Declared {
		return ev == "push"
	}
	switch ev {
	case "push":
		return t.Push != nil && t.Push.matches(fullRef)
	case "create":
		return t.Create
	case "workflow_dispatch":
		return t.WorkflowDispatch
	case "schedule":
		return len(t.Schedule) > 0
	default:
		return slices.Contains(t.Other, ev)
	}
}

func (p *pushTrigger) matches(fullRef string) bool {
	if p == nil {
		return false
	}
	if branch, ok := strings.CutPrefix(fullRef, "refs/heads/"); ok {
		if len(p.Tags) > 0 && len(p.Branches) == 0 && len(p.BranchesIgnore) == 0 {
			return false
		}
		if len(p.Branches) > 0 && !matchRefFilter(p.Branches, branch) {
			return false
		}
		if len(p.BranchesIgnore) > 0 && matchRefFilter(p.BranchesIgnore, branch) {
			return false
		}
		return true
	}
	if tag, ok := strings.CutPrefix(fullRef, "refs/tags/"); ok {
		if len(p.Branches) > 0 && len(p.Tags) == 0 && len(p.TagsIgnore) == 0 {
			return false
		}
		if len(p.Tags) > 0 && !matchRefFilter(p.Tags, tag) {
			return false
		}
		if len(p.TagsIgnore) > 0 && matchRefFilter(p.TagsIgnore, tag) {
			return false
		}
		return true
	}
	if len(p.Branches) == 0 && len(p.BranchesIgnore) == 0 && len(p.Tags) == 0 && len(p.TagsIgnore) == 0 {
		return true
	}
	if len(p.Branches) > 0 && !matchRefFilter(p.Branches, fullRef) {
		return false
	}
	if len(p.BranchesIgnore) > 0 && matchRefFilter(p.BranchesIgnore, fullRef) {
		return false
	}
	return len(p.Branches) > 0 || len(p.BranchesIgnore) > 0
}

// matchRefFilter evaluates ordered glob patterns with `!` negation (GitHub Actions semantics).
func matchRefFilter(patterns []string, name string) bool {
	hasPositive := false
	for _, pat := range patterns {
		if !strings.HasPrefix(pat, "!") {
			hasPositive = true
			break
		}
	}
	matched := !hasPositive
	for _, pat := range patterns {
		if neg, isNeg := strings.CutPrefix(pat, "!"); isNeg {
			if matchRefGlob(neg, name) {
				matched = false
			}
		} else if matchRefGlob(pat, name) {
			matched = true
		}
	}
	return matched
}

// matchRefGlob matches a ref name against a workflow glob pattern:
//   - `*` matches zero or more non-`/` runes
//   - `**` matches zero or more runes including `/` (`**/` also matches zero segments)
//   - `?` matches one non-`/` rune
func matchRefGlob(pattern, name string) bool {
	p := []rune(pattern)
	s := []rune(name)
	dp := make([][]bool, len(p)+1)
	for i := range dp {
		dp[i] = make([]bool, len(s)+1)
	}
	dp[0][0] = true
	for pi := 0; pi <= len(p); pi++ {
		for si := 0; si <= len(s); si++ {
			if !dp[pi][si] || pi == len(p) {
				continue
			}
			switch {
			case pi+1 < len(p) && p[pi] == '*' && p[pi+1] == '*':
				dp[pi+2][si] = true
				if pi+2 < len(p) && p[pi+2] == '/' && (si == 0 || s[si-1] == '/') {
					dp[pi+3][si] = true
				}
				if si < len(s) {
					dp[pi][si+1] = true
				}
			case p[pi] == '*':
				dp[pi+1][si] = true
				if si < len(s) && s[si] != '/' {
					dp[pi][si+1] = true
				}
			case p[pi] == '?':
				if si < len(s) && s[si] != '/' {
					dp[pi+1][si+1] = true
				}
			default:
				if si < len(s) && p[pi] == s[si] {
					dp[pi+1][si+1] = true
				}
			}
		}
	}
	return dp[len(p)][len(s)]
}

// workflowMatches reports whether doc's `on:` declaration matches (event, fullRef).
// Invalid YAML returns an error so the caller surfaces the syntax fault.
func workflowMatches(doc []byte, event, fullRef string) (bool, error) {
	tr, err := parseWorkflowTriggers(doc)
	if err != nil {
		return false, err
	}
	return tr.matches(event, fullRef), nil
}

// cronMatches reports whether a 5-field UTC cron expression (or standard @macro)
// matches at (truncated to the minute).
func cronMatches(expr string, at time.Time) (bool, error) {
	e := strings.TrimSpace(expr)
	switch strings.ToLower(e) {
	case "@yearly", "@annually":
		e = "0 0 1 1 *"
	case "@monthly":
		e = "0 0 1 * *"
	case "@weekly":
		e = "0 0 * * 0"
	case "@daily", "@midnight":
		e = "0 0 * * *"
	case "@hourly":
		e = "0 * * * *"
	}
	fields := strings.Fields(e)
	if len(fields) != 5 {
		return false, fmt.Errorf("cron %q: want 5 fields, got %d", expr, len(fields))
	}
	u := at.UTC()
	minOK, err := cronFieldMatches(fields[0], u.Minute(), 0, 59, false)
	if err != nil {
		return false, fmt.Errorf("cron %q minute: %w", expr, err)
	}
	hourOK, err := cronFieldMatches(fields[1], u.Hour(), 0, 23, false)
	if err != nil {
		return false, fmt.Errorf("cron %q hour: %w", expr, err)
	}
	domOK, err := cronFieldMatches(fields[2], u.Day(), 1, 31, false)
	if err != nil {
		return false, fmt.Errorf("cron %q day-of-month: %w", expr, err)
	}
	monOK, err := cronFieldMatches(fields[3], int(u.Month()), 1, 12, false)
	if err != nil {
		return false, fmt.Errorf("cron %q month: %w", expr, err)
	}
	dowOK, err := cronFieldMatches(fields[4], int(u.Weekday()), 0, 6, true)
	if err != nil {
		return false, fmt.Errorf("cron %q day-of-week: %w", expr, err)
	}
	dayMatch := domOK && dowOK
	if fields[2] != "*" && fields[4] != "*" {
		dayMatch = domOK || dowOK
	}
	return minOK && hourOK && monOK && dayMatch, nil
}

func cronFieldMatches(field string, val, lo, hi int, sundaySeven bool) (bool, error) {
	if field == "" {
		return false, errors.New("empty field")
	}
	for part := range strings.SplitSeq(field, ",") {
		if part == "" {
			return false, fmt.Errorf("empty element in %q", field)
		}
		base, stepStr, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			n, err := strconv.Atoi(stepStr)
			if err != nil || n <= 0 {
				return false, fmt.Errorf("invalid step %q", stepStr)
			}
			step = n
		}
		var start, end int
		parseHi := hi
		if sundaySeven {
			parseHi = 7
		}
		switch {
		case base == "*":
			start, end = lo, hi
		case strings.Contains(base, "-"):
			a, b, _ := strings.Cut(base, "-")
			var err error
			start, err = parseCronNum(a, lo, parseHi)
			if err != nil {
				return false, err
			}
			end, err = parseCronNum(b, lo, parseHi)
			if err != nil {
				return false, err
			}
			if start > end {
				return false, fmt.Errorf("range %d-%d inverted", start, end)
			}
		default:
			n, err := parseCronNum(base, lo, parseHi)
			if err != nil {
				return false, err
			}
			if hasStep {
				start, end = n, hi
			} else {
				start, end = n, n
			}
		}
		if val >= start && val <= end && (val-start)%step == 0 {
			return true, nil
		}
		if sundaySeven && val == 0 && 7 >= start && 7 <= end && (7-start)%step == 0 {
			return true, nil
		}
	}
	return false, nil
}

func parseCronNum(s string, lo, hi int) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("invalid number %q", s)
	}
	if n < lo || n > hi {
		return 0, fmt.Errorf("value %d out of range [%d,%d]", n, lo, hi)
	}
	return n, nil
}

// parseJobNeeds extracts per-job `needs:` lists from a workflow YAML document.
// Returns nil when doc is empty or does not declare a jobs map.
func parseJobNeeds(doc []byte) map[string][]string {
	if len(doc) == 0 {
		return nil
	}
	var d declared
	if err := yaml.Unmarshal(doc, &d); err != nil || len(d.Jobs) == 0 {
		return nil
	}
	out := make(map[string][]string, len(d.Jobs))
	for name, job := range d.Jobs {
		need := dedupeStrings(labels(job.Needs))
		if len(need) > 0 {
			out[name] = need
		}
	}
	return out
}

func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || slices.Contains(out, s) {
			continue
		}
		out = append(out, s)
	}
	return out
}

// validateJobDAG checks that every `needs:` reference points to a job in jobs
// and that the dependency graph is acyclic.
func validateJobDAG(jobs []Job) error {
	byName := make(map[string]Job, len(jobs))
	names := make([]string, 0, len(jobs))
	for _, j := range jobs {
		byName[j.Name] = j
		names = append(names, j.Name)
	}
	sort.Strings(names)
	for _, name := range names {
		for _, dep := range byName[name].Needs {
			if dep == name {
				return fmt.Errorf("job %q cannot need itself", name)
			}
			if _, ok := byName[dep]; !ok {
				return fmt.Errorf("job %q needs unknown job %q", name, dep)
			}
		}
	}
	// 3-color DFS: 0=unvisited, 1=visiting, 2=visited.
	color := make(map[string]uint8, len(jobs))
	var visit func(string) error
	visit = func(name string) error {
		color[name] = 1
		for _, dep := range byName[name].Needs {
			switch color[dep] {
			case 1:
				return fmt.Errorf("workflow has cyclic needs involving job %q", dep)
			case 0:
				if err := visit(dep); err != nil {
					return err
				}
			}
		}
		color[name] = 2
		return nil
	}
	for _, name := range names {
		if color[name] == 0 {
			if err := visit(name); err != nil {
				return err
			}
		}
	}
	return nil
}
