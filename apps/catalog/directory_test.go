package catalog

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"testing"
	"testing/fstest"
)

func directoryGET(t *testing.T, path string) (int, string) {
	t.Helper()
	return do(t, mount(t), http.MethodGet, path, "", nil)
}

// TestAppDirectoryServesThePinnedCatalog: GET /v1/catalog/apps answers the
// embedded first-party directory, pinned to its source catalog, with every
// application in catalog-number order and the suite layout HIP-1418 states.
func TestAppDirectoryServesThePinnedCatalog(t *testing.T) {
	code, body := directoryGET(t, "/v1/catalog/apps")
	if code != http.StatusOK {
		t.Fatalf("GET /v1/catalog/apps = %d: %s", code, body)
	}
	var d AppDirectory
	if err := json.Unmarshal([]byte(body), &d); err != nil {
		t.Fatal(err)
	}
	if d.Source.SHA256 != directorySourceSHA256 || d.Source.Commit != directorySourceCommit {
		t.Fatalf("source = %+v, want the pinned catalog", d.Source)
	}
	if d.Count != 97 || len(d.Apps) != 97 {
		t.Fatalf("count = %d, apps = %d, want 97", d.Count, len(d.Apps))
	}
	if d.Live+d.Beta != d.Count {
		t.Fatalf("live %d + beta %d != count %d", d.Live, d.Beta, d.Count)
	}
	if len(d.Suites) != 11 {
		t.Fatalf("suites = %d, want 11", len(d.Suites))
	}
	for i := 1; i < len(d.Apps); i++ {
		if d.Apps[i-1].Number >= d.Apps[i].Number {
			t.Fatalf("apps out of number order at %s", d.Apps[i].ID)
		}
	}
	if d.Info.PreferenceKey != "app_rail" || d.Info.Preferences != "/v1/pref" {
		t.Fatalf("directory info = %+v, want the app_rail preference on /v1/pref", d.Info)
	}
	ids, err := DirectoryAppIDs()
	if err != nil || len(ids) != 97 {
		t.Fatalf("DirectoryAppIDs = %d ids, %v", len(ids), err)
	}
}

// TestAppDirectoryIsTheSameOnEveryRead: the answer is embedded, so two reads
// (as a local hanzod and managed Cloud would each answer) are byte-identical.
func TestAppDirectoryIsTheSameOnEveryRead(t *testing.T) {
	_, a := directoryGET(t, "/v1/catalog/apps")
	_, b := directoryGET(t, "/v1/catalog/apps")
	if string(a) != string(b) {
		t.Fatal("two reads of the directory differ")
	}
}

func TestAppDirectoryFilters(t *testing.T) {
	var d AppDirectory
	_, body := directoryGET(t, "/v1/catalog/apps?suite=office")
	if err := json.Unmarshal([]byte(body), &d); err != nil {
		t.Fatal(err)
	}
	if len(d.Apps) != 9 || d.Count != 97 {
		t.Fatalf("suite=office: %d apps, count %d; want 9 and 97", len(d.Apps), d.Count)
	}
	for _, a := range d.Apps {
		if a.Suite != "Office" {
			t.Fatalf("suite=office returned %s from %s", a.ID, a.Suite)
		}
	}
	_, body = directoryGET(t, "/v1/catalog/apps?status=live")
	_ = json.Unmarshal([]byte(body), &d)
	if len(d.Apps) != d.Live {
		t.Fatalf("status=live: %d apps, live %d", len(d.Apps), d.Live)
	}
	_, body = directoryGET(t, "/v1/catalog/apps?suite=nowhere")
	_ = json.Unmarshal([]byte(body), &d)
	if len(d.Apps) != 0 {
		t.Fatalf("unknown suite returned %d apps", len(d.Apps))
	}
}

// TestAppDirectoryIsNotTheCrossOrgBrowse: the browse keeps its own shape.
func TestAppDirectoryIsNotTheCrossOrgBrowse(t *testing.T) {
	code, body := directoryGET(t, "/v1/catalog?limit=1")
	if code != http.StatusOK {
		t.Fatalf("GET /v1/catalog = %d", code)
	}
	var m map[string]any
	_ = json.Unmarshal([]byte(body), &m)
	if _, ok := m["source"]; ok {
		t.Fatal("GET /v1/catalog answered the first-party directory")
	}
}

func TestAppDirectoryCarriesNoSecretMetadata(t *testing.T) {
	_, body := directoryGET(t, "/v1/catalog/apps")
	if k := secretKey([]byte(body)); k != "" {
		t.Fatalf("directory carries %q", k)
	}
	if k := secretKey([]byte(`{"apps":[{"id":"x","apiKey":"y"}]}`)); k != "apiKey" {
		t.Fatalf("secretKey missed apiKey: %q", k)
	}
}

// TestAppDirectoryRefusesADriftedProjection: validation refuses duplicates, a
// wrong pin and a broken suite layout.
func TestAppDirectoryRefusesADriftedProjection(t *testing.T) {
	d, err := loadDirectory()
	if err != nil {
		t.Fatal(err)
	}
	clone := func() *AppDirectory {
		raw, _ := json.Marshal(d)
		var c AppDirectory
		_ = json.Unmarshal(raw, &c)
		return &c
	}
	if err := validateDirectory(clone()); err != nil {
		t.Fatalf("the embedded directory does not validate: %v", err)
	}
	c := clone()
	c.Apps[1].ID = c.Apps[0].ID
	if validateDirectory(c) == nil {
		t.Error("a duplicate id validated")
	}
	c = clone()
	c.Apps[1].Presentation.IconID = c.Apps[0].Presentation.IconID
	if validateDirectory(c) == nil {
		t.Error("a duplicate icon id validated")
	}
	c = clone()
	c.Source.SHA256 = "00"
	if validateDirectory(c) == nil {
		t.Error("a projection pinned to another source validated")
	}
	c = clone()
	c.Suites[0].Apps = 8
	if validateDirectory(c) == nil {
		t.Error("a suite of eight validated")
	}

	// A suite file whose rows name another suite is refused at read.
	bad := fstest.MapFS{}
	for _, name := range []string{"app_directory.json"} {
		raw, _ := directoryFiles.ReadFile(name)
		bad[name] = &fstest.MapFile{Data: raw}
	}
	names, _ := fs.Glob(directoryFiles, "app_directory_*.json")
	for _, name := range names {
		raw, _ := directoryFiles.ReadFile(name)
		bad[name] = &fstest.MapFile{Data: raw}
	}
	if _, err := readDirectory(bad); err != nil {
		t.Fatalf("copy of the embedded files: %v", err)
	}
	var part directorySuiteFile
	_ = json.Unmarshal(bad[names[0]].Data, &part)
	part.Apps[0].Suite = "Elsewhere"
	raw, _ := json.Marshal(part)
	bad[names[0]] = &fstest.MapFile{Data: raw}
	if _, err := readDirectory(bad); err == nil {
		t.Error("a row filed under the wrong suite was read")
	}
}
