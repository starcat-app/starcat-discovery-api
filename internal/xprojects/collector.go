// A collection run builds a complete candidate in memory before making it visible.
package xprojects

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/starcat-app/starcat-discovery-api/internal/github"
	"github.com/starcat-app/starcat-discovery-api/internal/model"
)

type repositoryLookup interface {
	GetRepository(context.Context, string) (github.Repository, error)
}

// Collector joins public author timelines to authoritative GitHub repository IDs.
type Collector struct {
	timeline  *TimelineClient
	github    repositoryLookup
	ids       []string
	retention time.Duration
	maxPages  int
}

// NewCollector requires an explicit retention window and per-account page budget.
func NewCollector(timeline *TimelineClient, gitHub repositoryLookup, ids []string, retention time.Duration, maxPages int) (*Collector, error) {
	if retention <= 0 || maxPages <= 0 || maxPages > 32 || len(ids) > 100 {
		return nil, errors.New("invalid X retention or collection budget")
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !postIDPattern.MatchString(id) || seen[id] {
			return nil, errors.New("invalid or repeated X account ID")
		}
		seen[id] = true
	}
	return &Collector{timeline: timeline, github: gitHub, ids: append([]string(nil), ids...), retention: retention, maxPages: maxPages}, nil
}

// collect validates all author, post and repository observations. A missing
// timeline entry is checked by ID before it can remove previously published evidence.
func (collector *Collector) collect(
	ctx context.Context, previous []model.XProjectSource, now time.Time,
) (model.XProjectCatalog, map[int64][]model.XProjectSource, error) {
	cutoff := now.UTC().Add(-collector.retention).Truncate(time.Second)
	accounts := make([]model.XProjectAccount, 0, len(collector.ids))
	handles := make(map[string]string, len(collector.ids))
	posts := make(map[string]post)
	for _, id := range collector.ids {
		user, err := collector.timeline.lookupAccount(ctx, id)
		if errors.Is(err, errAccountUnavailable) {
			continue
		}
		if err != nil {
			return model.XProjectCatalog{}, nil, err
		}
		if *user.Protected {
			continue
		}
		accounts = append(accounts, model.XProjectAccount{ID: id, Handle: user.Username})
		handles[id] = user.Username
		timeline, err := collector.timeline.timeline(ctx, id, cutoff, collector.maxPages)
		if err != nil {
			return model.XProjectCatalog{}, nil, err
		}
		for postID, entry := range timeline {
			if older, exists := posts[postID]; exists && older.AuthorID != entry.AuthorID {
				return model.XProjectCatalog{}, nil, errors.New("X timelines disagree about post ownership")
			}
			posts[postID] = entry
		}
	}
	missing := make(map[string]string)
	for _, source := range previous {
		if handles[source.AuthorID] == "" || source.PublishedAt.Before(cutoff) {
			continue
		}
		if entry, found := posts[source.PostID]; !found {
			missing[source.PostID] = source.AuthorID
		} else if entry.AuthorID != source.AuthorID {
			return model.XProjectCatalog{}, nil, errors.New("X timeline returned a changed post owner")
		}
	}
	verified, err := collector.timeline.lookupPosts(ctx, missing)
	if err != nil {
		return model.XProjectCatalog{}, nil, err
	}
	for id, entry := range verified {
		posts[id] = entry
	}

	catalog := model.XProjectCatalog{
		Repositories:  make([]model.DiscoveryItem, 0),
		EvidenceIndex: make([]model.XProjectEvidenceIndex, 0),
		Accounts:      accounts,
	}
	sources, repositories, err := collector.resolve(ctx, posts, handles, cutoff, now.UTC())
	if err != nil {
		return model.XProjectCatalog{}, nil, err
	}
	for _, repository := range repositories {
		catalog.Repositories = append(catalog.Repositories, repository)
	}
	sort.Slice(catalog.Repositories, func(left, right int) bool {
		return catalog.Repositories[left].RepoID < catalog.Repositories[right].RepoID
	})
	for _, repository := range catalog.Repositories {
		for _, source := range sources[repository.RepoID] {
			catalog.EvidenceIndex = append(catalog.EvidenceIndex, source.XProjectEvidenceIndex)
		}
	}
	sort.Slice(catalog.Accounts, func(left, right int) bool { return catalog.Accounts[left].ID < catalog.Accounts[right].ID })
	catalog.Total = len(catalog.Repositories)
	return catalog, sources, nil
}

// resolve merges aliases by GitHub ID, then deduplicates each (repoID, postID)
// pair. An upstream metadata failure cannot convert a public repository to missing.
func (collector *Collector) resolve(
	ctx context.Context, posts map[string]post, handles map[string]string, cutoff, now time.Time,
) (map[int64][]model.XProjectSource, map[int64]model.DiscoveryItem, error) {
	metadata := make(map[string]github.Repository)
	repositories := make(map[int64]model.DiscoveryItem)
	sources := make(map[int64][]model.XProjectSource)
	for _, entry := range posts {
		if !entry.eligible() || entry.CreatedAt.Before(cutoff) {
			continue
		}
		links := repositoryLinks(entry.postText)
		if entry.NotePost != nil {
			for key, link := range repositoryLinks(*entry.NotePost) {
				if older, exists := links[key]; !exists || link.priority() < older.priority() {
					links[key] = link
				}
			}
		}
		matched := make(map[int64]repoLink)
		for key, link := range links {
			repository, cached := metadata[key]
			if !cached {
				var err error
				repository, err = collector.github.GetRepository(ctx, link.fullName)
				var apiErr *github.APIError
				if err != nil && (!errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound) {
					return nil, nil, err
				}
				if err == nil && (repository.ID <= 0 || repository.FullName == "" || repository.Owner.Login == "" || repository.Name == "") {
					return nil, nil, errors.New("incomplete GitHub repository metadata")
				}
				metadata[key] = repository
			}
			if repository.ID <= 0 || repository.Private {
				continue
			}
			if older, exists := matched[repository.ID]; !exists || link.priority() < older.priority() {
				matched[repository.ID] = link
			}
			repositories[repository.ID] = discoveryItem(repository)
		}
		handle := handles[entry.AuthorID]
		for repoID, link := range matched {
			sources[repoID] = append(sources[repoID], model.XProjectSource{
				XProjectEvidenceIndex: model.XProjectEvidenceIndex{
					RepoID: repoID, PostID: entry.ID, AuthorID: entry.AuthorID, PublishedAt: entry.CreatedAt.UTC(),
				},
				AuthorHandle: handle,
				URL:          "https://x.com/" + handle + "/status/" + entry.ID,
				LinkKind:     link.kind,
				VerifiedAt:   now,
			})
		}
	}
	for _, entries := range sources {
		sort.Slice(entries, func(left, right int) bool {
			if entries[left].PublishedAt.Equal(entries[right].PublishedAt) {
				return entries[left].PostID > entries[right].PostID
			}
			return entries[left].PublishedAt.After(entries[right].PublishedAt)
		})
	}
	return sources, repositories, nil
}

// discoveryItem projects the verified GitHub facts into the shared card shell.
func discoveryItem(repository github.Repository) model.DiscoveryItem {
	license := ""
	if repository.License != nil && !strings.EqualFold(repository.License.SPDXID, "NOASSERTION") {
		license = repository.License.SPDXID
	}
	return model.DiscoveryItem{
		RepoID: repository.ID, FullName: repository.FullName, Owner: repository.Owner.Login, Name: repository.Name,
		Description: repository.Description, Homepage: repository.Homepage, Language: repository.Language,
		Stars: repository.Stargazers, Forks: repository.Forks, Watchers: repository.Watchers,
		Subscribers: repository.Subscribers, OpenIssues: repository.OpenIssues, OwnerAvatar: repository.Owner.AvatarURL,
		DefaultBranch: repository.DefaultBranch, LicenseSpdx: license, Topics: append([]string{}, repository.Topics...),
		Platforms: []string{}, PushedAt: repository.PushedAt, UpdatedAt: repository.UpdatedAt, CreatedAt: repository.CreatedAt,
		IsArchived: repository.Archived, IsFork: repository.Fork, Reasons: []string{}, Signals: []model.Signal{},
		Categories: []string{}, CategoryRanks: map[string]int{},
	}
}
