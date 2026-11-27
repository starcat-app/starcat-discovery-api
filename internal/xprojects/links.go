// Package xprojects implements the X timeline adapter and builds verified discovery snapshots.
package xprojects

import (
	"net/url"
	"regexp"
	"strings"
)

var (
	postIDPattern   = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
	handlePattern   = regexp.MustCompile(`^[A-Za-z0-9_]{1,15}$`)
	ownerPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
	repoNamePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)
	textLinks       = regexp.MustCompile(`(?i)https?://[^\s<>"'，。；！）】]+`)
)

// repoLink collapses deep links to an owner/name while retaining a small classification.
type repoLink struct {
	fullName string
	kind     string
}

// repositoryLinks only examines the author's own text and X's expanded URL fields.
// A t.co link without a GitHub entity is never dereferenced by the collector.
func repositoryLinks(post postText) map[string]repoLink {
	links := make(map[string]repoLink)
	record := func(raw string) {
		link, ok := normalizeRepoLink(raw)
		if !ok {
			return
		}
		key := strings.ToLower(link.fullName)
		if older, found := links[key]; !found || link.priority() < older.priority() {
			links[key] = link
		}
	}
	for _, entity := range post.Entities.URLs {
		record(entity.UnwoundURL)
		record(entity.ExpandedURL)
		record(entity.URL)
	}
	for _, raw := range textLinks.FindAllString(post.Text, -1) {
		record(raw)
	}
	return links
}

// normalizeRepoLink parses a literal GitHub origin. Query, fragment and child paths
// never enter the public evidence store or become a request target.
func normalizeRepoLink(raw string) (repoLink, bool) {
	parsed, err := url.Parse(strings.TrimRight(strings.TrimSpace(raw), ".,;:!?)]}"))
	if err != nil || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return repoLink{}, false
	}
	host := strings.ToLower(parsed.Host)
	if host != "github.com" && host != "www.github.com" {
		return repoLink{}, false
	}
	rawParts := strings.Split(strings.Trim(parsed.EscapedPath(), "/"), "/")
	if len(rawParts) < 2 {
		return repoLink{}, false
	}
	owner, ownerErr := url.PathUnescape(rawParts[0])
	name, nameErr := url.PathUnescape(rawParts[1])
	if strings.HasSuffix(strings.ToLower(name), ".git") {
		name = name[:len(name)-4]
	}
	if ownerErr != nil || nameErr != nil || !ownerPattern.MatchString(owner) ||
		!repoNamePattern.MatchString(name) || name == "." || name == ".." {
		return repoLink{}, false
	}
	switch strings.ToLower(owner) {
	case "about", "apps", "collections", "codespaces", "discussions", "events", "explore", "features", "marketplace",
		"new", "notifications", "orgs", "search", "settings", "sponsors", "topics", "trending", "users":
		return repoLink{}, false
	}
	link := repoLink{fullName: owner + "/" + name, kind: "repository"}
	if len(rawParts) > 2 {
		link.kind = "subpage"
		last, _ := url.PathUnescape(rawParts[len(rawParts)-1])
		switch {
		case strings.EqualFold(rawParts[2], "releases"):
			link.kind = "release"
		case strings.EqualFold(last, "readme") || strings.HasPrefix(strings.ToLower(last), "readme."):
			link.kind = "readme"
		}
	}
	return link, true
}

// priority chooses one predictable label when a post links to the same repository several ways.
func (link repoLink) priority() int {
	switch link.kind {
	case "repository":
		return 0
	case "readme":
		return 1
	case "release":
		return 2
	default:
		return 3
	}
}
