package trust

import (
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
)

var (
	controlIDRe   = regexp.MustCompile(`^[a-z0-9]+(\.[a-z0-9-]+)+$`)
	slugRe        = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	originRe      = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)
	wsRe          = regexp.MustCompile(`\s`)
	traversalRe   = regexp.MustCompile(`(^|/)\.\.?(/|$)`)
	frameworkIDRe = regexp.MustCompile(`^[a-z0-9]+$`)

	claimPatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bcertifi(ed|cation)\b`),
		regexp.MustCompile(`(?i)\baccredit(ed|ation)\b`),
		regexp.MustCompile(`(?i)\battest(ed|ation)\b`),
		regexp.MustCompile(`(?i)\bcompliant\b`),
		regexp.MustCompile(`(?i)\bcompliance with\b`),
		regexp.MustCompile(`(?i)\baudited by\b`),
		regexp.MustCompile(`(?i)\bfips[\s-]?(140[\s-]?[23][\s-]?)?(validated|certified|compliant|approved)\b`),
	}

	frameworkWords = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bsoc[\s-]?[12]\b`),
		regexp.MustCompile(`(?i)\biso[\s-]?270\d\d\b`),
		regexp.MustCompile(`(?i)\b800[\s-]?53\b`),
		regexp.MustCompile(`(?i)\bfedramp\b`),
		regexp.MustCompile(`(?i)\bpci[\s-]?dss\b`),
		regexp.MustCompile(`(?i)\bhitrust\b`),
		regexp.MustCompile(`(?i)\bhipaa\b`),
		regexp.MustCompile(`(?i)\bcsa[\s-]?star\b`),
	}

	validCategories = []string{
		"infrastructure", "data", "access", "network",
		"endpoint", "corporate", "product", "incident",
	}
	validStatuses  = []string{"automated", "partial", "absent"}
	validStrengths = []string{"full", "partial"}
	validMethods   = []string{"read", "test", "audit"}
	validRoles     = []string{"processor", "vendor"}
	validTiers     = []string{"public", "gated"}
)

type docKindMeta struct {
	label    string
	attested bool
}

var docKinds = map[string]docKindMeta{
	"soc2":          {label: "SOC 2 report", attested: true},
	"iso":           {label: "ISO/IEC 27001 certificate", attested: true},
	"pentest":       {label: "Penetration test report", attested: true},
	"letter":        {label: "Auditor letter", attested: true},
	"caiq":          {label: "CAIQ self-assessment", attested: false},
	"sig":           {label: "SIG self-assessment", attested: false},
	"vsa":           {label: "VSA self-assessment", attested: false},
	"questionnaire": {label: "Security questionnaire", attested: false},
	"policy":        {label: "Policy", attested: false},
	"other":         {label: "Document", attested: false},
}

var recordKinds = map[string]bool{
	"profile":      true,
	"control":      true,
	"document":     true,
	"subprocessor": true,
	"policy":       true,
	"faq":          true,
	"update":       true,
	"risk":         true,
}

var singleKinds = map[string]bool{
	"profile": true,
	"risk":    true,
}

func trimStr(v any) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func hasStr(v any) bool { return trimStr(v) != "" }

func isWholePositive(v any) bool {
	f, ok := v.(float64)
	return ok && !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f && f >= 1
}

// collectProse gathers every string in v except keys "maps" and "id".
func collectProse(v any) string {
	var out []string
	var walk func(any)
	walk = func(x any) {
		switch t := x.(type) {
		case string:
			out = append(out, t)
		case []any:
			for _, e := range t {
				walk(e)
			}
		case map[string]any:
			for k, val := range t {
				if k == "maps" || k == "id" {
					continue
				}
				walk(val)
			}
		}
	}
	walk(v)
	return strings.Join(out, "\n")
}

func checkPlace(v any, where string, problems *[]string) {
	place, ok := v.(map[string]any)
	if !ok || place == nil {
		*problems = append(*problems, where+": not an object")
		return
	}
	if !hasStr(place["repo"]) {
		*problems = append(*problems, where+": repo is required")
	}
	if !hasStr(place["path"]) {
		*problems = append(*problems, where+": path is required")
	} else {
		p, _ := place["path"].(string)
		if strings.HasPrefix(p, "/") || wsRe.MatchString(p) || traversalRe.MatchString(p) {
			*problems = append(*problems, fmt.Sprintf(`%s: path must be repo-relative with no spaces (got "%s")`, where, p))
		}
	}
	if line, exists := place["line"]; exists && !isWholePositive(line) {
		*problems = append(*problems, where+": line must be a positive whole number when present")
	}
}

func checkControlRecord(c map[string]any, clauseIndex map[string]bool) []string {
	var problems []string
	id := trimStr(c["id"])
	at := "controls.json[" + id + "]"
	if id == "" {
		at = "controls.json[0]"
		problems = append(problems, at+": id is required")
	} else if !controlIDRe.MatchString(id) {
		problems = append(problems, at+": id must be dotted lowercase, e.g. iam.pkce.s256")
	}

	for _, k := range []string{"claim", "mechanism"} {
		if !hasStr(c[k]) {
			problems = append(problems, at+": "+k+" is required")
		}
	}
	if title, exists := c["title"]; exists && !hasStr(title) {
		problems = append(problems, at+": title must be a non-empty string when present")
	}

	status, _ := c["status"].(string)
	if !slices.Contains(validStatuses, status) {
		problems = append(problems, at+": status must be one of "+strings.Join(validStatuses, ", "))
	}
	if status != "automated" && !hasStr(c["note"]) {
		problems = append(problems, fmt.Sprintf(`%s: status "%s" requires a note saying what is missing`, at, status))
	}

	enforced, ok := c["enforced"].([]any)
	if !ok || len(enforced) == 0 {
		problems = append(problems, at+": enforced must name at least one place")
	} else {
		for n, p := range enforced {
			checkPlace(p, fmt.Sprintf("%s.enforced[%d]", at, n), &problems)
		}
	}

	verified, ok := c["verified"].([]any)
	if !ok || len(verified) == 0 {
		problems = append(problems, at+": verified must name at least one check")
	} else {
		for n, item := range verified {
			vat := fmt.Sprintf("%s.verified[%d]", at, n)
			v, ok := item.(map[string]any)
			method := ""
			if ok && v != nil {
				method, _ = v["method"].(string)
			}
			if !ok || v == nil || !slices.Contains(validMethods, method) {
				problems = append(problems, vat+": method must be one of "+strings.Join(validMethods, ", "))
				continue
			}
			if method == "audit" {
				actions, ok := v["actions"].([]any)
				allStr := ok && len(actions) > 0
				for _, a := range actions {
					if !hasStr(a) {
						allStr = false
						break
					}
				}
				if !allStr {
					problems = append(problems, vat+": an audit check must name the actions that evidence it")
				}
			} else {
				atList, ok := v["at"].([]any)
				if !ok || len(atList) == 0 {
					problems = append(problems, fmt.Sprintf("%s: a %s check must name where it is", vat, method))
				} else {
					for m, p := range atList {
						checkPlace(p, fmt.Sprintf("%s.at[%d]", vat, m), &problems)
					}
				}
			}
		}
	}

	mapList, ok := c["maps"].([]any)
	if !ok || len(mapList) == 0 {
		problems = append(problems, at+": maps must name at least one clause")
	} else {
		refs := make(map[string]bool, len(mapList))
		for _, item := range mapList {
			m, ok := item.(map[string]any)
			if !ok || m == nil || !hasStr(m["clause"]) {
				problems = append(problems, at+": a mapping has no clause")
				continue
			}
			clause, _ := m["clause"].(string)
			strength, _ := m["strength"].(string)
			if !slices.Contains(validStrengths, strength) {
				problems = append(problems, fmt.Sprintf("%s -> %s: strength must be one of %s", at, clause, strings.Join(validStrengths, ", ")))
			}
			if !clauseIndex[clause] {
				problems = append(problems, fmt.Sprintf("%s -> %s: no framework declares that clause", at, clause))
			}
			if refs[clause] {
				problems = append(problems, fmt.Sprintf("%s: duplicate mapping to %s", at, clause))
			}
			refs[clause] = true
		}
	}

	checkProseBans(at, collectProse(c), &problems)

	if cat := trimStr(c["category"]); cat != "" && !slices.Contains(validCategories, cat) {
		problems = append(problems, "category must be one of "+strings.Join(validCategories, ", "))
	}
	return problems
}

func checkEvidence(item any, where string, problems *[]string) {
	e, ok := item.(map[string]any)
	if !ok || e == nil {
		*problems = append(*problems, where+": not an object")
		return
	}
	if origin := trimStr(e["origin"]); origin != "" {
		if !originRe.MatchString(origin) || !strings.Contains(origin, ".") {
			raw, _ := e["origin"].(string)
			*problems = append(*problems, fmt.Sprintf(`%s: origin must be a bare hostname (got "%s")`, where, raw))
		}
		_, hasRepo := e["repo"]
		_, hasPath := e["path"]
		if hasRepo || hasPath {
			*problems = append(*problems, where+": an origin and a repository path are two kinds of evidence, not one entry")
		}
		return
	}
	checkPlace(e, where, problems)
}

func checkSubprocessorRecord(s map[string]any) []string {
	var problems []string
	id := trimStr(s["id"])
	at := "subprocessors.json[" + id + "]"
	if id == "" {
		at = "subprocessors.json[0]"
		problems = append(problems, at+": id is required")
	} else if !slugRe.MatchString(id) {
		problems = append(problems, at+": id must be a lowercase slug, e.g. digitalocean")
	}
	if !hasStr(s["name"]) {
		problems = append(problems, at+": name is required")
	}
	if !hasStr(s["purpose"]) {
		problems = append(problems, at+": purpose is required — why this party is here")
	}
	if !hasStr(s["data"]) {
		problems = append(problems, at+": data is required — what customer data reaches this party, or that none does and why")
	}
	if mark, exists := s["mark"]; exists {
		m, _ := mark.(string)
		if !hasStr(mark) || !slugRe.MatchString(m) {
			problems = append(problems, at+": mark must be a lowercase slug naming a canonical mark")
		}
	}
	if urlVal, exists := s["url"]; exists && !hasStr(urlVal) {
		problems = append(problems, at+": url must be a non-empty string when present")
	}
	role, _ := s["role"].(string)
	if !slices.Contains(validRoles, role) {
		problems = append(problems, at+": role must be one of "+strings.Join(validRoles, ", "))
	} else if role == "processor" {
		if !hasStr(s["location"]) {
			problems = append(problems, at+": a processor must state where it is — the data goes there")
		}
		if !hasStr(s["terms"]) {
			problems = append(problems, at+": a processor must name the terms it processes under")
		}
	}
	ev, ok := s["evidence"].([]any)
	if !ok || len(ev) == 0 {
		problems = append(problems, at+": evidence must name at least one place or origin")
	} else {
		for n, e := range ev {
			checkEvidence(e, fmt.Sprintf("%s.evidence[%d]", at, n), &problems)
		}
	}
	checkProseBans(at, collectProse(s), &problems)
	return problems
}

func checkProseBans(at, text string, problems *[]string) {
	for _, re := range claimPatterns {
		if hit := re.FindString(text); hit != "" {
			*problems = append(*problems, fmt.Sprintf(`%s: prose claims "%s" — this repo does not claim status`, at, hit))
		}
	}
	for _, re := range frameworkWords {
		if hit := re.FindString(text); hit != "" {
			*problems = append(*problems, fmt.Sprintf(`%s: prose names "%s" — a framework belongs in maps, where it carries a number`, at, hit))
		}
	}
}

func validateRecord(kind, id string, data map[string]any, clauseIndex map[string]bool) []string {
	switch kind {
	case "control":
		c := make(map[string]any, len(data)+1)
		maps.Copy(c, data)
		c["id"] = id
		return checkControlRecord(c, clauseIndex)
	case "document":
		var p []string
		if !hasStr(data["title"]) {
			p = append(p, "title is required")
		}
		k := trimStr(data["kind"])
		if k == "" {
			k = "other"
		}
		meta, ok := docKinds[k]
		if !ok {
			keys := slices.Sorted(maps.Keys(docKinds))
			return append(p, "kind must be one of "+strings.Join(keys, ", "))
		}
		tier := trimStr(data["tier"])
		if tier == "" {
			tier = "gated"
		}
		if !slices.Contains(validTiers, tier) {
			p = append(p, "tier must be public or gated")
		}
		if meta.attested && tier == "public" {
			p = append(p, "a "+meta.label+" is attested by someone outside this organization, so it is released through a grant rather than published")
		}
		return p
	case "subprocessor":
		sp := make(map[string]any, len(data)+1)
		maps.Copy(sp, data)
		sp["id"] = id
		return checkSubprocessorRecord(sp)
	case "policy":
		if !hasStr(data["title"]) {
			return []string{"title is required"}
		}
		return nil
	case "faq":
		var p []string
		if !hasStr(data["question"]) {
			p = append(p, "question is required")
		}
		if !hasStr(data["answer"]) {
			p = append(p, "answer is required")
		}
		return p
	case "update":
		var p []string
		if !hasStr(data["title"]) {
			p = append(p, "title is required")
		}
		if !hasStr(data["at"]) {
			p = append(p, "at is required — an update with no date cannot be read in order")
		}
		return p
	case "profile":
		if !hasStr(data["name"]) {
			return []string{"name is required"}
		}
		return nil
	case "risk":
		if _, ok := data["items"].([]any); !ok {
			return []string{"items must be a list of {label, value}"}
		}
		return nil
	default:
		return []string{"unknown section " + kind}
	}
}
