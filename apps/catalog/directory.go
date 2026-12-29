package catalog

// directory.go serves GET /v1/catalog/apps: the first-party application
// directory (HIP-1418), a typed read-only projection of the canonical
// hanzoai/hips app-catalog.json.
//
// It is a DIFFERENT corpus from the browse at GET /v1/catalog, which lists every
// project, app and site the fleet's orgs have built. This one lists Hanzo's own
// applications, by their stable catalog ids, with the presentation (tagline,
// description, icon id), release status and candidate backend subsystems each
// surface needs to draw the directory and the personal app rail.
//
// The projection is embedded (app_directory*.json), so neither the local hanzod
// nor managed Cloud reaches the network to answer it, and both answer the same
// bytes. It is digest-pinned to the source catalog it was generated from
// (source.sha256, source.commit), and it is validated once, on first use, before
// any of it is served: a projection that drifted from its contract is refused
// rather than served half-right.
//
// The directory grants nothing. Admission, billing, artifact signing and tenant
// access stay with their own authorities; a row here says what an application
// is and where it is presented, never that the caller may use it.

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"
	"sync"
)

//go:embed app_directory.json app_directory_*.json
var directoryFiles embed.FS

// directorySourceSHA256 is the sha256 of hanzoai/hips app-catalog.json at
// directorySourceCommit, the catalog the embedded projection was generated from.
const (
	directorySourceCommit = "466787540a5b9508a9eb81683b2d818792d56c8f"
	directorySourceSHA256 = "65fe88d0e2c99a85cf463c8f0bc0af9051e14180d42902d7c47ef4ca32f04f03"
)

// The suite layout HIP-1418 states: eleven suites, ten of nine applications and
// Business Operations of seven since #78 (Sign) and #80 (CapTable) were retired.
const (
	directorySuites       = 11
	directorySuiteSize    = 9
	directorySmallSuite   = "Business Operations"
	directorySmallSuiteSz = 7
)

// retiredNumbers are the catalog numbers of the retired applications. Their
// numbers stay unused, so the numbering still runs to 99.
var retiredNumbers = map[int]bool{78: true, 80: true}

// DirectorySource pins the projection to the catalog it came from.
type DirectorySource struct {
	// Repository is the source catalog repository, hanzoai/hips.
	Repository string `json:"repository"`
	// Path is the source catalog file, app-catalog.json.
	Path string `json:"path"`
	// Commit is the hanzoai/hips commit the projection was generated from.
	Commit string `json:"commit"`
	// SHA256 is the sha256 of the source app-catalog.json at Commit: the digest pin.
	SHA256 string `json:"sha256"`
	// SchemaVersion is the source catalog schema version.
	SchemaVersion string `json:"schemaVersion"`
	// PresentationVersion is the source catalog presentation version.
	PresentationVersion string `json:"presentationVersion"`
}

// DirectoryInfo says where the directory is presented and where a person's
// rail preference is kept.
type DirectoryInfo struct {
	// CanonicalURL is where the directory is presented, https://hanzo.app/apps.
	CanonicalURL string `json:"canonicalUrl"`
	// Specification is the HIP that defines the directory, HIP-1418.
	Specification string `json:"specification"`
	// Preferences is the preference authority a personal rail is saved on, /v1/pref.
	Preferences string `json:"preferences"`
	// PreferenceKey is the preference key holding the ordered rail app ids, app_rail.
	PreferenceKey string `json:"preferenceKey"`
}

// DirectoryPresentation is how an application is presented: its tagline,
// description, category references and icon.
type DirectoryPresentation struct {
	// Tagline is the application's short presentation line.
	Tagline string `json:"tagline"`
	// Description is the application's presentation description.
	Description string `json:"description"`
	// Alternatives are category references the application is presented beside; they are not claims of equivalence.
	Alternatives []string `json:"alternatives"`
	// IconID is the canonical icon id, unique across the directory.
	IconID string `json:"iconId"`
	// IconGlyph is the first-pass glyph direction for the icon, not a final asset.
	IconGlyph string `json:"iconGlyph"`
	// IconStatus is the icon's status, such as proposed.
	IconStatus string `json:"iconStatus"`
}

// DirectoryApp is one first-party application in the directory.
type DirectoryApp struct {
	// ID is the stable catalog id of the application.
	ID string `json:"id"`
	// Number is the catalog number, 1 to 99; 78 and 80 are retired and unused.
	Number int `json:"number"`
	// Name is the display name.
	Name string `json:"name"`
	// Suite is the suite the application belongs to.
	Suite string `json:"suite"`
	// Summary is the catalog's one-line summary.
	Summary string `json:"summary"`
	// HIP is the one canonical HIP that owns the application.
	HIP string `json:"hip"`
	// Status is the release status: live | beta.
	Status string `json:"status"`
	// Tier is the catalog tier, such as free or founders. It grants no entitlement.
	Tier string `json:"tier"`
	// Route is the canonical slug route, /<id>.
	Route string `json:"route"`
	// SiteURL is the public site address.
	SiteURL string `json:"siteUrl"`
	// AppURL is the hanzo.app address.
	AppURL string `json:"appUrl"`
	// Presentation is how the application is presented.
	Presentation DirectoryPresentation `json:"presentation"`
	// BackendCandidates are the Cloud subsystems the application is a candidate to use: candidates, not a grant and not a verified mapping.
	BackendCandidates []string `json:"backendCandidates"`
	// RuntimeProfile is the runtime profile, such as hanzod-or-managed-cloud.
	RuntimeProfile string `json:"runtimeProfile"`
}

// DirectorySuite counts one suite's applications by release status.
type DirectorySuite struct {
	// Name is the suite name.
	Name string `json:"name"`
	// Apps is how many applications the suite lists.
	Apps int `json:"apps"`
	// Live is how many of them are live.
	Live int `json:"live"`
	// Beta is how many of them are beta.
	Beta int `json:"beta"`
}

// AppDirectory is the answer of GET /v1/catalog/apps.
type AppDirectory struct {
	// Source pins the directory to the catalog it was generated from.
	Source DirectorySource `json:"source"`
	// Info says where the directory is presented and where a personal rail is saved.
	Info DirectoryInfo `json:"directory"`
	// Count is how many applications the whole directory lists.
	Count int `json:"count"`
	// Live is how many of them are live.
	Live int `json:"live"`
	// Beta is how many of them are beta.
	Beta int `json:"beta"`
	// Suites summarizes each suite, in catalog order.
	Suites []DirectorySuite `json:"suites"`
	// Apps lists the applications in catalog-number order, narrowed by ?suite= and ?status=.
	Apps []DirectoryApp `json:"apps"`
}

// directoryQuery narrows the directory. Both filters are case-insensitive and
// an unknown value answers an empty list rather than an error.
type directoryQuery struct {
	// Suite narrows to one suite, by name ("Office", "Design & Photography"). Case-insensitive.
	Suite string `json:"suite"`
	// Status narrows to one release status: live | beta. Case-insensitive.
	Status string `json:"status"`
}

type directoryMeta struct {
	Source DirectorySource `json:"source"`
	Info   struct {
		CanonicalURL  string `json:"canonical_url"`
		Specification string `json:"specification"`
		Preferences   string `json:"preferences"`
		PreferenceKey string `json:"preference_key"`
	} `json:"directory"`
	Suites []string `json:"suites"`
}

type directorySuiteFile struct {
	Suite string         `json:"suite"`
	Apps  []DirectoryApp `json:"apps"`
}

var (
	directoryOnce sync.Once
	directoryDoc  *AppDirectory
	directoryErr  error
	directoryIDs  map[string]bool
)

var hexRE = regexp.MustCompile(`^[0-9a-f]+$`)

var directoryIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// loadDirectory parses and validates the embedded projection once.
func loadDirectory() (*AppDirectory, error) {
	directoryOnce.Do(func() {
		directoryDoc, directoryErr = readDirectory(directoryFiles)
		if directoryErr == nil {
			directoryIDs = make(map[string]bool, len(directoryDoc.Apps))
			for _, a := range directoryDoc.Apps {
				directoryIDs[a.ID] = true
			}
		}
	})
	return directoryDoc, directoryErr
}

func readDirectory(fsys fs.FS) (*AppDirectory, error) {
	metaRaw, err := fs.ReadFile(fsys, "app_directory.json")
	if err != nil {
		return nil, err
	}
	var meta directoryMeta
	if err := json.Unmarshal(metaRaw, &meta); err != nil {
		return nil, fmt.Errorf("catalog: app directory metadata: %w", err)
	}
	names, err := fs.Glob(fsys, "app_directory_*.json")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	bySuite := map[string][]DirectoryApp{}
	for _, name := range names {
		raw, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, err
		}
		var part directorySuiteFile
		if err := json.Unmarshal(raw, &part); err != nil {
			return nil, fmt.Errorf("catalog: %s: %w", name, err)
		}
		for _, a := range part.Apps {
			if a.Suite != part.Suite {
				return nil, fmt.Errorf("catalog: %s lists %s under suite %q", name, a.ID, a.Suite)
			}
		}
		if _, dup := bySuite[part.Suite]; dup {
			return nil, fmt.Errorf("catalog: suite %q is embedded twice", part.Suite)
		}
		bySuite[part.Suite] = part.Apps
	}

	out := &AppDirectory{
		Source: meta.Source,
		Info: DirectoryInfo{
			CanonicalURL:  meta.Info.CanonicalURL,
			Specification: meta.Info.Specification,
			Preferences:   meta.Info.Preferences,
			PreferenceKey: meta.Info.PreferenceKey,
		},
		Suites: []DirectorySuite{},
		Apps:   []DirectoryApp{},
	}
	for _, suite := range meta.Suites {
		apps, ok := bySuite[suite]
		if !ok {
			return nil, fmt.Errorf("catalog: suite %q has no embedded file", suite)
		}
		delete(bySuite, suite)
		row := DirectorySuite{Name: suite, Apps: len(apps)}
		for _, a := range apps {
			switch a.Status {
			case "live":
				row.Live++
			case "beta":
				row.Beta++
			}
			out.Apps = append(out.Apps, a)
		}
		out.Suites = append(out.Suites, row)
	}
	if len(bySuite) > 0 {
		return nil, fmt.Errorf("catalog: embedded suite files the metadata does not name")
	}
	sort.SliceStable(out.Apps, func(i, j int) bool { return out.Apps[i].Number < out.Apps[j].Number })
	for _, a := range out.Apps {
		switch a.Status {
		case "live":
			out.Live++
		case "beta":
			out.Beta++
		}
	}
	out.Count = len(out.Apps)
	if err := validateDirectory(out); err != nil {
		return nil, err
	}
	return out, nil
}

// validateDirectory holds the projection to the HIP-1418 contract: pinned to
// the source catalog, the stated suite layout, unique ids, numbers and icon
// ids, and no secret-looking metadata.
func validateDirectory(d *AppDirectory) error {
	if d.Source.Commit != directorySourceCommit || d.Source.SHA256 != directorySourceSHA256 {
		return fmt.Errorf("catalog: app directory is pinned to %s@%s, want %s@%s",
			d.Source.SHA256, d.Source.Commit, directorySourceSHA256, directorySourceCommit)
	}
	if len(d.Source.Commit) != 40 || !hexRE.MatchString(d.Source.Commit) || len(d.Source.SHA256) != 64 || !hexRE.MatchString(d.Source.SHA256) {
		return fmt.Errorf("catalog: app directory source commit %q is not a full commit sha", d.Source.Commit)
	}
	if len(d.Suites) != directorySuites {
		return fmt.Errorf("catalog: app directory has %d suites, want %d", len(d.Suites), directorySuites)
	}
	for _, s := range d.Suites {
		want := directorySuiteSize
		if s.Name == directorySmallSuite {
			want = directorySmallSuiteSz
		}
		if s.Apps != want {
			return fmt.Errorf("catalog: suite %q has %d applications, want %d", s.Name, s.Apps, want)
		}
	}
	ids, icons, numbers := map[string]bool{}, map[string]bool{}, map[int]bool{}
	for _, a := range d.Apps {
		switch {
		case !directoryIDRE.MatchString(a.ID):
			return fmt.Errorf("catalog: app directory id %q is not a catalog id", a.ID)
		case ids[a.ID]:
			return fmt.Errorf("catalog: app directory lists %q twice", a.ID)
		case a.Presentation.IconID == "" || icons[a.Presentation.IconID]:
			return fmt.Errorf("catalog: app %q has a missing or repeated icon id %q", a.ID, a.Presentation.IconID)
		case a.Number < 1 || a.Number > 99 || numbers[a.Number] || retiredNumbers[a.Number]:
			return fmt.Errorf("catalog: app %q has an invalid or repeated number %d", a.ID, a.Number)
		case a.HIP == "" || a.Name == "":
			return fmt.Errorf("catalog: app %q names no HIP or no name", a.ID)
		case a.Status != "live" && a.Status != "beta":
			return fmt.Errorf("catalog: app %q has release status %q", a.ID, a.Status)
		}
		ids[a.ID], icons[a.Presentation.IconID], numbers[a.Number] = true, true, true
	}
	if d.Count != directorySuiteSize*(directorySuites-1)+directorySmallSuiteSz {
		return fmt.Errorf("catalog: app directory lists %d applications", d.Count)
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	if k := secretKey(raw); k != "" {
		return fmt.Errorf("catalog: app directory carries secret-looking metadata %q", k)
	}
	return nil
}

// secretKey names the first key in a JSON document that looks like a
// credential, or "".
func secretKey(raw []byte) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return "unparseable"
	}
	var walk func(any) string
	walk = func(v any) string {
		switch x := v.(type) {
		case map[string]any:
			for _, k := range sortedKeys(x) {
				lk := strings.ToLower(k)
				for _, bad := range []string{"secret", "token", "password", "credential", "private_key", "privatekey", "apikey", "api_key"} {
					if strings.Contains(lk, bad) {
						return k
					}
				}
				if s := walk(x[k]); s != "" {
					return s
				}
			}
		case []any:
			for _, e := range x {
				if s := walk(e); s != "" {
					return s
				}
			}
		}
		return ""
	}
	return walk(v)
}

func sortedKeys(m map[string]any) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// DirectoryAppIDs answers the ids of every application in the first-party
// directory, for other apps that validate app ids (the app_rail preference).
func DirectoryAppIDs() ([]string, error) {
	d, err := loadDirectory()
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(d.Apps))
	for _, a := range d.Apps {
		ids = append(ids, a.ID)
	}
	return ids, nil
}

// Apps answers the first-party application directory.
//
// Read-only and the same for every caller: it is generated from the canonical
// HIP catalog at build time and reads no tenant data. ?suite= and ?status=
// narrow the list; the counts and suite summary always describe the whole
// directory.
//
// Example: {"suite":"Office"}
func (o ops) Apps(ctx context.Context, in *directoryQuery) (*AppDirectory, error) {
	d, err := loadDirectory()
	if err != nil {
		return nil, fmt.Errorf("catalog: app directory unavailable: %w", err)
	}
	suite := strings.ToLower(strings.TrimSpace(in.Suite))
	status := strings.ToLower(strings.TrimSpace(in.Status))
	if suite == "" && status == "" {
		return d, nil
	}
	out := *d
	out.Apps = []DirectoryApp{}
	for _, a := range d.Apps {
		if suite != "" && strings.ToLower(a.Suite) != suite {
			continue
		}
		if status != "" && a.Status != status {
			continue
		}
		out.Apps = append(out.Apps, a)
	}
	return &out, nil
}
