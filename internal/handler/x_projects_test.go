// HTTP checks use contract fixtures and an isolated Discovery SQLite database.
package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/starcat-app/starcat-discovery-api/internal/model"
	"github.com/starcat-app/starcat-discovery-api/internal/store"
	"github.com/starcat-app/starcat-discovery-api/internal/xprojects"
)

func TestXProjectsHTTPCatalogAndSources(t *testing.T) {
	database, err := store.NewSQLiteStore(t.Context(), filepath.Join(t.TempDir(), "discovery.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	handler := NewXProjectsHandler(database, xprojects.NewService(database, nil))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /bulk", handler.Catalog)
	mux.HandleFunc("GET /repos/{gh_repo_id}/sources", handler.Sources)
	mux.HandleFunc("POST /sync", handler.Sync)
	get := func(method, path, etag string, code int) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(method, path, nil)
		request.Header.Set("If-None-Match", etag)
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		if response.Code != code {
			t.Fatalf("%s: %d, expected %d: %s", path, response.Code, code, response.Body)
		}
		return response
	}
	get(http.MethodGet, "/bulk", "", 503)
	get(http.MethodPost, "/sync", "", 503)

	fixturePath := os.Getenv("STARCAT_X_CONTRACT_FIXTURES")
	var catalog model.XProjectCatalog
	var source model.XProjectSources
	if fixturePath != "" {
		catalog = readXFixture[model.XProjectCatalog](t, filepath.Join(fixturePath, "catalog.json"))
		source = readXFixture[model.XProjectSources](t, filepath.Join(fixturePath, "sources-101.json"))
	} else {
		catalog = model.XProjectCatalog{
			Total: 1, Accounts: []model.XProjectAccount{{ID: "801", Handle: "northcode"}},
			Repositories:  []model.DiscoveryItem{{RepoID: 101, FullName: "example/widget"}},
			EvidenceIndex: []model.XProjectEvidenceIndex{{RepoID: 101, PostID: "9007199254741021", AuthorID: "801", PublishedAt: time.Now().UTC()}},
		}
		source = model.XProjectSources{RepoID: 101, Sources: []model.XProjectSource{{
			XProjectEvidenceIndex: catalog.EvidenceIndex[0], AuthorHandle: "northcode", URL: "https://x.com/northcode/status/9007199254741021",
			LinkKind: "repository", VerifiedAt: time.Now().UTC(),
		}}}
	}
	stamp := time.Now().UTC()
	if _, err := database.PublishXProjects(t.Context(), 0, catalog, map[int64][]model.XProjectSource{101: source.Sources}, stamp); err != nil {
		t.Fatal(err)
	}
	first := get(http.MethodGet, "/bulk", "", 200)
	if tag := first.Header().Get("ETag"); tag == "" || get(http.MethodGet, "/bulk", tag, 304).Body.Len() != 0 {
		t.Fatal("expected conditional bodyless response")
	}
	firstSources := get(http.MethodGet, "/repos/101/sources?revision=1", "", 200)
	get(http.MethodGet, "/repos/101/sources?revision=1", firstSources.Header().Get("ETag"), 304)
	get(http.MethodGet, "/repos/101/sources", "", 400)
	get(http.MethodGet, "/repos/201/sources?revision=1", "", 404)
	get(http.MethodGet, "/repos/101/sources?revision=2", "", 409)

	empty := model.XProjectCatalog{
		Accounts: []model.XProjectAccount{}, Repositories: []model.DiscoveryItem{}, EvidenceIndex: []model.XProjectEvidenceIndex{},
	}
	if _, err := database.PublishXProjects(t.Context(), 1, empty, nil, stamp.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	get(http.MethodGet, "/bulk", first.Header().Get("ETag"), 200)
	get(http.MethodGet, "/repos/101/sources?revision=1", "", 409)
	get(http.MethodGet, "/repos/101/sources?revision=2", "", 404)
}

func readXFixture[Value any](t *testing.T, path string) Value {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var envelope model.Envelope[Value]
	if err := json.Unmarshal(body, &envelope); err != nil || envelope.SchemaVersion != 1 {
		t.Fatalf("invalid fixture: %v", err)
	}
	return envelope.Data
}
