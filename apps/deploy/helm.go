package deploy

// helm.go — pure-Go offline Helm v3 chart renderer with full .Files API,
// values.schema.json validation, subchart scoping (including nested .tgz
// subcharts and Chart.yaml dependency conditions/tags), and strict offline
// template purity (no env/expandenv/getHostByName/lookup).

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"
	"text/template"

	sprig "github.com/Masterminds/sprig/v3"
	"github.com/xeipuuv/gojsonschema"
	"hanzo.ai/cloud/client"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	syaml "sigs.k8s.io/yaml"
	"zap-proto.io/zip"
)

// helmFiles implements the Helm v3 .Files object (Get, GetBytes, Glob, Lines,
// AsConfig, AsSecrets) over the non-template files bundled inside a chart.
type helmFiles map[string][]byte

func (f helmFiles) GetBytes(name string) []byte {
	if f == nil {
		return nil
	}
	clean := strings.TrimPrefix(path.Clean(strings.TrimSpace(name)), "./")
	if b, ok := f[clean]; ok {
		return slices.Clone(b)
	}
	return nil
}

func (f helmFiles) Get(name string) string {
	return string(f.GetBytes(name))
}

func (f helmFiles) Lines(name string) []string {
	raw := f.Get(name)
	if raw == "" {
		return nil
	}
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.TrimSuffix(raw, "\n")
	if raw == "" {
		return nil
	}
	return strings.Split(raw, "\n")
}

func (f helmFiles) Glob(pattern string) helmFiles {
	out := helmFiles{}
	pat := strings.TrimPrefix(strings.TrimSpace(pattern), "./")
	if pat == "" {
		return out
	}
	for k, v := range f {
		if helmGlobMatch(pat, k) {
			out[k] = slices.Clone(v)
		}
	}
	return out
}

func (f helmFiles) AsConfig() string {
	if len(f) == 0 {
		return ""
	}
	m := make(map[string]string, len(f))
	for _, k := range slices.Sorted(maps.Keys(f)) {
		m[path.Base(k)] = string(f[k])
	}
	b, err := syaml.Marshal(m)
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(string(b), "\n")
}

func (f helmFiles) AsSecrets() string {
	if len(f) == 0 {
		return ""
	}
	m := make(map[string]string, len(f))
	for _, k := range slices.Sorted(maps.Keys(f)) {
		m[path.Base(k)] = base64.StdEncoding.EncodeToString(f[k])
	}
	b, err := syaml.Marshal(m)
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(string(b), "\n")
}

// helmGlobMatch matches slash-separated chart paths with '*', '?', '[...]', and '**'.
func helmGlobMatch(pattern, name string) bool {
	pSegs := strings.Split(pattern, "/")
	nSegs := strings.Split(name, "/")
	return matchSegments(pSegs, nSegs)
}

func matchSegments(p, n []string) bool {
	for len(p) > 0 {
		if p[0] == "**" {
			// '**' matches zero or more path segments.
			if len(p) == 1 {
				return true
			}
			for i := 0; i <= len(n); i++ {
				if matchSegments(p[1:], n[i:]) {
					return true
				}
			}
			return false
		}
		if len(n) == 0 {
			return false
		}
		ok, err := path.Match(p[0], n[0])
		if err != nil || !ok {
			return false
		}
		p, n = p[1:], n[1:]
	}
	return len(n) == 0
}

type helmAPIVersions []string

func (a helmAPIVersions) Has(v string) bool {
	return slices.Contains(a, v)
}

type helmChartDep struct {
	Name      string   `yaml:"name" json:"name"`
	Alias     string   `yaml:"alias" json:"alias"`
	Condition string   `yaml:"condition" json:"condition"`
	Tags      []string `yaml:"tags" json:"tags"`
	Enabled   *bool    `yaml:"enabled" json:"enabled"`
}

type parsedHelmChart struct {
	name      string
	meta      map[string]any
	deps      []helmChartDep
	values    map[string]any
	schema    string
	files     helmFiles
	helpers   map[string]string
	templates map[string]string
	subcharts map[string]*parsedHelmChart
}

func compileCustomerHelmChart(in CompileInput, cs client.DeployChartSpec) ([]*unstructured.Unstructured, error) {
	rawFiles := map[string][]byte{}
	if strings.TrimSpace(cs.Archive) != "" {
		extracted, err := extractChartArchiveBytes(cs.Archive)
		if err != nil {
			return nil, err
		}
		maps.Copy(rawFiles, extracted)
	}
	for k, v := range cs.Templates {
		clean, err := cleanChartPath(k)
		if err != nil {
			return nil, err
		}
		rawFiles[clean] = []byte(v)
	}

	releaseName := cmp.Or(strings.TrimSpace(cs.ReleaseName), in.App)
	if !appNameRE.MatchString(releaseName) {
		return nil, zip.ErrBadRequest("chart releaseName must be a DNS-1123 label")
	}

	chart, err := buildParsedHelmChart(cmp.Or(cs.Chart, in.App), rawFiles)
	if err != nil {
		return nil, err
	}

	mergedValues := cloneAnyMap(chart.values)
	if strings.TrimSpace(cs.Values) != "" {
		over := map[string]any{}
		if err := syaml.Unmarshal([]byte(cs.Values), &over); err != nil {
			return nil, zip.ErrBadRequest("invalid override values YAML: " + err.Error())
		}
		deepMergeValues(mergedValues, over)
	}

	// Validate root chart values against values.schema.json when present.
	if err := validateHelmValuesSchema(chart.name, chart.schema, mergedValues); err != nil {
		return nil, err
	}

	// Build shared template engine (Helm v3 shares _*.tpl named templates across
	// parent and subcharts).
	root := template.New("chart")
	root.Funcs(helmFuncMap(root))
	if err := registerChartTemplates(root, chart, ""); err != nil {
		return nil, err
	}

	caps := map[string]any{
		"KubeVersion": map[string]any{
			"Version":    "v1.36.0",
			"GitVersion": "v1.36.0",
			"Major":      "1",
			"Minor":      "36",
		},
		"APIVersions": helmAPIVersions{
			"v1", "apps/v1", "batch/v1", "networking.k8s.io/v1",
			"autoscaling/v2", "policy/v1", "rbac.authorization.k8s.io/v1",
			"kms.hanzo.ai/v1", "cert-manager.io/v1",
		},
	}
	releaseMeta := map[string]any{
		"Name":      releaseName,
		"Namespace": in.Namespace,
		"Service":   "HanzoCD",
		"IsInstall": true,
		"IsUpgrade": false,
		"Revision":  1,
	}

	var rendered strings.Builder
	renderedAny, err := renderHelmChartTree(root, chart, "", mergedValues, releaseMeta, caps, &rendered)
	if err != nil {
		return nil, err
	}
	if !renderedAny {
		return nil, zip.ErrBadRequest("chart contains no templates/*.yaml files")
	}
	return compileK8s(rendered.String())
}

func buildParsedHelmChart(fallbackName string, rawFiles map[string][]byte) (*parsedHelmChart, error) {
	c := &parsedHelmChart{
		name:      fallbackName,
		meta:      map[string]any{"Name": fallbackName, "Version": "0.1.0", "AppVersion": "1.0.0"},
		values:    map[string]any{},
		files:     helmFiles{},
		helpers:   map[string]string{},
		templates: map[string]string{},
		subcharts: map[string]*parsedHelmChart{},
	}

	subRaw := map[string]map[string][]byte{}
	for _, p := range slices.Sorted(maps.Keys(rawFiles)) {
		data := rawFiles[p]
		switch {
		case p == "Chart.yaml":
			var m map[string]any
			if err := syaml.Unmarshal(data, &m); err != nil {
				return nil, zip.ErrBadRequest("invalid Chart.yaml: " + err.Error())
			}
			for k, v := range m {
				if len(k) > 0 {
					c.meta[strings.ToUpper(k[:1])+k[1:]] = v
				}
				c.meta[k] = v
			}
			if n, _ := m["name"].(string); strings.TrimSpace(n) != "" {
				c.name = strings.TrimSpace(n)
			}
			var metaStruct struct {
				Dependencies []helmChartDep `yaml:"dependencies" json:"dependencies"`
			}
			if err := syaml.Unmarshal(data, &metaStruct); err == nil {
				c.deps = metaStruct.Dependencies
			}
		case p == "values.yaml":
			if len(bytes.TrimSpace(data)) > 0 {
				if err := syaml.Unmarshal(data, &c.values); err != nil {
					return nil, zip.ErrBadRequest("invalid chart values.yaml: " + err.Error())
				}
			}
		case p == "values.schema.json":
			c.schema = string(data)
		case strings.HasPrefix(p, "templates/"):
			base := path.Base(p)
			if strings.HasSuffix(base, ".tpl") || strings.HasPrefix(base, "_") {
				c.helpers[p] = string(data)
			} else if strings.HasSuffix(base, ".yaml") || strings.HasSuffix(base, ".yml") {
				c.templates[p] = string(data)
			}
		case strings.HasPrefix(p, "charts/"):
			rest := strings.TrimPrefix(p, "charts/")
			if strings.HasSuffix(rest, ".tgz") && !strings.Contains(rest, "/") {
				extracted, err := extractRawTarGz(data)
				if err != nil {
					return nil, fmt.Errorf("subchart archive %s: %w", p, err)
				}
				subName := strings.TrimSuffix(rest, ".tgz")
				if rawMeta, ok := extracted["Chart.yaml"]; ok {
					var m map[string]any
					if err := syaml.Unmarshal(rawMeta, &m); err == nil {
						if n, _ := m["name"].(string); strings.TrimSpace(n) != "" {
							subName = strings.TrimSpace(n)
						}
					}
				}
				subRaw[subName] = extracted
				continue
			}
			subName, subPath, ok := strings.Cut(rest, "/")
			if !ok || subName == "" || subPath == "" {
				continue
			}
			if subRaw[subName] == nil {
				subRaw[subName] = map[string][]byte{}
			}
			subRaw[subName][subPath] = data
		default:
			c.files[p] = slices.Clone(data)
		}
	}

	for _, subName := range slices.Sorted(maps.Keys(subRaw)) {
		sc, err := buildParsedHelmChart(subName, subRaw[subName])
		if err != nil {
			return nil, fmt.Errorf("subchart %s: %w", subName, err)
		}
		c.subcharts[subName] = sc
	}
	return c, nil
}

func registerChartTemplates(root *template.Template, c *parsedHelmChart, prefix string) error {
	for _, p := range slices.Sorted(maps.Keys(c.helpers)) {
		key := prefix + p
		if _, err := root.New(key).Parse(c.helpers[p]); err != nil {
			return zip.ErrBadRequest(fmt.Sprintf("parse chart helper %s: %v", key, err))
		}
	}
	for _, p := range slices.Sorted(maps.Keys(c.templates)) {
		key := prefix + p
		if _, err := root.New(key).Parse(c.templates[p]); err != nil {
			return zip.ErrBadRequest(fmt.Sprintf("parse chart template %s: %v", key, err))
		}
	}
	for _, subName := range slices.Sorted(maps.Keys(c.subcharts)) {
		if err := registerChartTemplates(root, c.subcharts[subName], prefix+"charts/"+subName+"/"); err != nil {
			return err
		}
	}
	return nil
}

func renderHelmChartTree(
	root *template.Template,
	c *parsedHelmChart,
	prefix string,
	values map[string]any,
	releaseMeta map[string]any,
	caps map[string]any,
	out *strings.Builder,
) (bool, error) {
	renderedAny := len(c.templates) > 0
	basePath := strings.TrimSuffix(prefix+c.name+"/templates", "/")
	for _, p := range slices.Sorted(maps.Keys(c.templates)) {
		key := prefix + p
		ctxData := map[string]any{
			"Values":       values,
			"Chart":        c.meta,
			"Files":        c.files,
			"Release":      releaseMeta,
			"Capabilities": caps,
			"Template": map[string]any{
				"Name":     c.name + "/" + p,
				"BasePath": basePath,
			},
		}
		var buf bytes.Buffer
		if err := root.ExecuteTemplate(&buf, key, ctxData); err != nil {
			return false, zip.ErrBadRequest(fmt.Sprintf("render chart template %s: %v", key, err))
		}
		if s := strings.TrimSpace(buf.String()); s != "" {
			out.WriteString("\n---\n")
			out.WriteString(s)
		}
	}

	for _, subName := range slices.Sorted(maps.Keys(c.subcharts)) {
		sc := c.subcharts[subName]
		valKey, enabled := resolveSubchartBinding(c.deps, subName, values)
		if !enabled {
			continue
		}
		subVals := cloneAnyMap(sc.values)
		if override, ok := values[valKey].(map[string]any); ok {
			deepMergeValues(subVals, override)
		}
		if global, ok := values["global"].(map[string]any); ok {
			if existing, ok := subVals["global"].(map[string]any); ok {
				mergedGlobal := cloneAnyMap(existing)
				deepMergeValues(mergedGlobal, global)
				subVals["global"] = mergedGlobal
			} else {
				subVals["global"] = cloneAnyMap(global)
			}
		}
		if err := validateHelmValuesSchema(sc.name, sc.schema, subVals); err != nil {
			return false, err
		}
		subAny, err := renderHelmChartTree(root, sc, prefix+"charts/"+subName+"/", subVals, releaseMeta, caps, out)
		if err != nil {
			return false, err
		}
		renderedAny = renderedAny || subAny
	}
	return renderedAny, nil
}

func resolveSubchartBinding(deps []helmChartDep, subName string, parentValues map[string]any) (string, bool) {
	valKey := subName
	var matched *helmChartDep
	for i := range deps {
		if deps[i].Name == subName || deps[i].Alias == subName {
			matched = &deps[i]
			if deps[i].Alias != "" {
				valKey = deps[i].Alias
			}
			break
		}
	}
	if matched == nil {
		// Implicit subchart in charts/ without Chart.yaml dependency entry:
		// honor `<subchart>.enabled: false` if explicitly set, else enabled.
		if subMap, ok := parentValues[valKey].(map[string]any); ok {
			if b, ok := subMap["enabled"].(bool); ok {
				return valKey, b
			}
		}
		return valKey, true
	}
	if matched.Condition != "" {
		for _, condPath := range strings.Split(matched.Condition, ",") {
			if v, ok := lookupNestedBool(parentValues, strings.TrimSpace(condPath)); ok {
				return valKey, v
			}
		}
	}
	if len(matched.Tags) > 0 {
		if tagsMap, ok := parentValues["tags"].(map[string]any); ok {
			anyMatched := false
			anyTrue := false
			for _, tag := range matched.Tags {
				if b, ok := tagsMap[tag].(bool); ok {
					anyMatched = true
					if b {
						anyTrue = true
					}
				}
			}
			if anyMatched {
				return valKey, anyTrue
			}
		}
	}
	if matched.Enabled != nil {
		return valKey, *matched.Enabled
	}
	return valKey, true
}

func lookupNestedBool(m map[string]any, dotted string) (bool, bool) {
	parts := strings.Split(dotted, ".")
	var cur any = m
	for _, p := range parts {
		cm, ok := cur.(map[string]any)
		if !ok {
			return false, false
		}
		cur, ok = cm[p]
		if !ok {
			return false, false
		}
	}
	b, ok := cur.(bool)
	return b, ok
}

func validateHelmValuesSchema(chartName, schemaJSON string, values map[string]any) error {
	if strings.TrimSpace(schemaJSON) == "" {
		return nil
	}
	valBytes, err := json.Marshal(values)
	if err != nil {
		return zip.ErrBadRequest(fmt.Sprintf("chart %s: marshal values for schema check: %v", chartName, err))
	}
	res, err := gojsonschema.Validate(
		gojsonschema.NewStringLoader(schemaJSON),
		gojsonschema.NewBytesLoader(valBytes),
	)
	if err != nil {
		return zip.ErrBadRequest(fmt.Sprintf("chart %s: invalid values.schema.json: %v", chartName, err))
	}
	if !res.Valid() {
		errs := make([]string, 0, len(res.Errors()))
		for _, e := range res.Errors() {
			errs = append(errs, e.String())
		}
		return zip.ErrBadRequest(fmt.Sprintf("chart %s values failed values.schema.json validation: %s", chartName, strings.Join(errs, "; ")))
	}
	return nil
}

func helmFuncMap(root *template.Template) template.FuncMap {
	f := sprig.TxtFuncMap()
	// Remove non-deterministic/host-reading sprig functions so chart rendering is
	// strictly pure and cannot read the cloud process's environment.
	for _, banned := range []string{"env", "expandenv", "getHostByName"} {
		delete(f, banned)
	}
	f["toYaml"] = func(v any) string {
		b, err := syaml.Marshal(v)
		if err != nil {
			return ""
		}
		return strings.TrimSuffix(string(b), "\n")
	}
	f["fromYaml"] = func(s string) map[string]any {
		m := map[string]any{}
		if err := syaml.Unmarshal([]byte(s), &m); err != nil {
			m["Error"] = err.Error()
		}
		return m
	}
	f["fromYamlArray"] = func(s string) []any {
		var a []any
		if err := syaml.Unmarshal([]byte(s), &a); err != nil {
			return []any{err.Error()}
		}
		return a
	}
	f["toJson"] = func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			return ""
		}
		return string(b)
	}
	f["fromJson"] = func(s string) any {
		var v any
		if err := json.Unmarshal([]byte(s), &v); err != nil {
			return map[string]any{"Error": err.Error()}
		}
		return v
	}
	f["fromJsonArray"] = func(s string) []any {
		var a []any
		if err := json.Unmarshal([]byte(s), &a); err != nil {
			return []any{err.Error()}
		}
		return a
	}
	f["include"] = func(name string, data any) (string, error) {
		var buf bytes.Buffer
		if err := root.ExecuteTemplate(&buf, name, data); err != nil {
			return "", err
		}
		return buf.String(), nil
	}
	f["tpl"] = func(text string, data any) (string, error) {
		t, err := root.Clone()
		if err != nil {
			return "", err
		}
		if _, err := t.New("tpl").Parse(text); err != nil {
			return "", err
		}
		var buf bytes.Buffer
		if err := t.ExecuteTemplate(&buf, "tpl", data); err != nil {
			return "", err
		}
		return buf.String(), nil
	}
	f["required"] = func(warn string, val any) (any, error) {
		if val == nil || val == "" {
			return nil, errors.New(warn)
		}
		return val, nil
	}
	return f
}

func extractChartArchiveBytes(b64 string) (map[string][]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return nil, zip.ErrBadRequest("chart.archive must be valid base64: " + err.Error())
	}
	if len(raw) > maxChartArchiveBytes {
		return nil, zip.ErrBadRequest("chart.archive exceeds size limit")
	}
	return extractRawTarGz(raw)
}

func extractRawTarGz(raw []byte) (map[string][]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, zip.ErrBadRequest("chart.archive must be gzip-compressed tar: " + err.Error())
	}
	defer gz.Close()
	tr := tar.NewReader(io.LimitReader(gz, maxChartArchiveBytes))
	files := map[string][]byte{}
	count := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, zip.ErrBadRequest("invalid chart tar archive: " + err.Error())
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if count++; count > maxChartArchiveFiles {
			return nil, zip.ErrBadRequest("chart archive exceeds file count limit")
		}
		// Helm archives carry a single leading "<chartname>/" directory; strip it.
		rel := strings.TrimPrefix(path.Clean(hdr.Name), "./")
		if _, rest, ok := strings.Cut(rel, "/"); ok && rest != "" {
			rel = rest
		}
		clean, err := cleanChartPath(rel)
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(io.LimitReader(tr, maxChartArchiveBytes))
		if err != nil {
			return nil, zip.ErrBadRequest("read chart archive entry: " + err.Error())
		}
		files[clean] = data
	}
	return files, nil
}

func cloneAnyMap(in map[string]any) map[string]any {
	if in == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		if m, ok := v.(map[string]any); ok {
			out[k] = cloneAnyMap(m)
		} else {
			out[k] = v
		}
	}
	return out
}
