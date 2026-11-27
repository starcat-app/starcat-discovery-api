// Published snapshots are exercised against a loopback X server, never a real token.
package xprojects

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/starcat-app/starcat-discovery-api/internal/github"
	"github.com/starcat-app/starcat-discovery-api/internal/model"
	"github.com/starcat-app/starcat-discovery-api/internal/store"
)

type testGitHub struct{}

func (testGitHub) GetRepository(_ context.Context, name string) (github.Repository, error) {
	switch strings.ToLower(name) {
	case "example/widget", "previous/widget":
		return github.Repository{
			ID: 101, FullName: "example/widget", Name: "widget", Language: "JavaScript", Owner: github.Owner{Login: "example"},
		}, nil
	case "example/private":
		return github.Repository{ID: 102, Private: true, FullName: "example/private", Name: "private", Owner: github.Owner{Login: "example"}}, nil
	default:
		return github.Repository{}, &github.APIError{StatusCode: 404}
	}
}

func TestXProjectsPublicationMergesAndWithdrawsConfirmedEvidence(t *testing.T) {
	ctx := t.Context()
	database, err := store.NewSQLiteStore(ctx, filepath.Join(t.TempDir(), "discovery.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	const firstID = "9007199254741021"
	const secondID = "9007199254741022"
	const secondPage = "fixture-page"
	var mode atomic.Int32
	var requests atomic.Int32
	timestamp := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	fake := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		if request.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("missing application authentication")
		}
		writer.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/2/users/801":
			if mode.Load() == 3 {
				writer.Header().Set("Retry-After", "300")
				writer.WriteHeader(429)
				return
			}
			fmt.Fprint(writer, `{"data":{"id":"801","username":"northcode","protected":false}}`)
		case "/2/users/801/tweets":
			if request.URL.Query().Get("exclude") != "replies,retweets" || request.URL.Query().Get("start_time") == "" {
				t.Error("unbounded or unfiltered timeline request")
			}
			if mode.Load() != 0 {
				fmt.Fprint(writer, `{"meta":{"result_count":0}}`)
				return
			}
			if request.URL.Query().Get("pagination_token") == secondPage {
				fmt.Fprintf(writer, `{"data":[{"id":%q,"created_at":%q,"text":"https://github.com/EXAMPLE/Widget.git, https://github.com/example/private"}],"meta":{"result_count":1}}`, secondID, timestamp)
				return
			}
			fmt.Fprintf(writer, `{"data":[{"id":%q,"created_at":%q,"text":"https://github.com/previous/widget/releases/tag/v1","entities":{"urls":[{"expanded_url":"https://github.com/example/widget/blob/main/README.md"}]}}],"meta":{"result_count":1,"next_token":%q}}`, firstID, timestamp, secondPage)
		case "/2/tweets":
			if request.URL.Query().Get("expansions") != "author_id,referenced_posts" {
				t.Error("lookup must request author and post relationships")
			}
			if mode.Load() == 1 {
				writer.WriteHeader(503)
				return
			}
			fmt.Fprintf(writer, `{"data":[{"id":%q,"author_id":"801","created_at":%q,"text":"https://github.com/example/widget"}],"errors":[{"type":"https://api.x.com/2/problems/resource-not-found","resource_type":"tweet","resource_id":%q}]}`, secondID, timestamp, firstID)
		default:
			t.Errorf("unexpected request to %s", request.URL.Path)
			writer.WriteHeader(404)
		}
	}))
	t.Cleanup(fake.Close)
	client := &TimelineClient{baseURL: fake.URL, client: fake.Client(), token: "fixture"}
	collector, err := NewCollector(client, testGitHub{}, []string{"801"}, 24*time.Hour, 2)
	if err != nil {
		t.Fatal(err)
	}
	service := NewService(database, collector)
	if revision, err := service.Sync(ctx); err != nil || revision != 1 {
		t.Fatalf("initial publication: revision=%d err=%v", revision, err)
	}
	initial, err := database.XProjectCatalogJSON(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var catalog model.Envelope[model.XProjectCatalog]
	if err := json.Unmarshal(initial, &catalog); err != nil {
		t.Fatal(err)
	}
	if catalog.Data.Total != 1 || len(catalog.Data.EvidenceIndex) != 2 ||
		catalog.Data.EvidenceIndex[0].PostID != secondID || catalog.Data.EvidenceIndex[1].PostID != firstID ||
		strings.Contains(string(initial), "previous/widget") || strings.Contains(string(initial), "fixture-page") {
		t.Fatalf("unexpected public catalog: %s", initial)
	}
	mode.Store(1)
	if _, err := service.Sync(ctx); err == nil {
		t.Fatal("incomplete lookup published")
	}
	retained, _ := database.XProjectCatalogJSON(ctx)
	if string(initial) != string(retained) {
		t.Fatal("failed collection replaced last catalog")
	}
	mode.Store(2)
	if revision, err := service.Sync(ctx); err != nil || revision != 2 {
		t.Fatalf("revalidation: revision=%d err=%v", revision, err)
	}
	body, err := database.XProjectSourcesJSON(ctx, 101, 2)
	if err != nil || strings.Contains(string(body), firstID) || !strings.Contains(string(body), secondID) {
		t.Fatalf("only the confirmed removal should be withdrawn: %s, %v", body, err)
	}
	mode.Store(3)
	if _, err := service.Sync(ctx); err == nil {
		t.Fatal("rate limit should stop the run")
	}
	before := requests.Load()
	if _, err := service.Sync(ctx); err != ErrCooldown || requests.Load() != before {
		t.Fatalf("collection called X during cooldown: %v", err)
	}
}

// A lookup is authoritative only when it identifies the author. A verified
// reply or repost is ineligible even if it still links directly to GitHub.
func TestXProjectsLookupEligibility(t *testing.T) {
	for _, scenario := range []struct {
		name, author, reference string
		valid, eligible         bool
	}{
		{"original", "801", "", true, true},
		{"quote", "801", "quoted", true, true},
		{"reply", "801", "replied_to", true, false},
		{"repost", "801", "retweeted", true, false},
		{"missing author", "", "", false, false},
		{"different author", "802", "", false, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				entry := map[string]any{"id": "100", "author_id": scenario.author, "created_at": "2026-11-26T00:00:00Z"}
				if scenario.reference != "" {
					entry["referenced_posts"] = []map[string]string{{"id": "50", "type": scenario.reference}}
				}
				if err := json.NewEncoder(writer).Encode(map[string]any{"data": []any{entry}}); err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(server.Close)
			client := &TimelineClient{baseURL: server.URL, client: server.Client(), token: "fixture"}
			entries, err := client.lookupPosts(t.Context(), map[string]string{"100": "801"})
			if (err == nil) != scenario.valid || (err == nil && entries["100"].eligible() != scenario.eligible) {
				t.Fatalf("unexpected lookup outcome: err=%v entries=%v", err, entries)
			}
		})
	}
}

func TestXProjectsLinkNormalization(t *testing.T) {
	valid := map[string]string{
		"https://github.com/Example/Widget.GIT).":                       "repository",
		"https://github.com/Example/Widget/blob/main/README.md#heading": "readme",
		"https://github.com/Example/Widget/releases?foo=bar":            "release",
		"https://github.com/Example/Widget/issues/4":                    "subpage",
	}
	for value, kind := range valid {
		link, ok := normalizeRepoLink(value)
		if !ok || link.kind != kind || link.fullName != "Example/Widget" {
			t.Errorf("%s: %+v", value, link)
		}
	}
	for _, value := range []string{
		"https://github.com.evil.example/Example/Widget", "https://anything@github.com/Example/Widget",
		"https://github.com/Example%2FWidget/Other", "https://github.com/topics/widget", "https://t.co/dev",
	} {
		if _, ok := normalizeRepoLink(value); ok {
			t.Errorf("accepted %s", value)
		}
	}
}
