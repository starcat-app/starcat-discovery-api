// The X adapter reads only the official application-authenticated timeline and lookup APIs.
package xprojects

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const postFields = "created_at,entities,note_post,withheld"

var errAccountUnavailable = errors.New("X account unavailable")

// TimelineClient keeps X credentials and raw content out of the discovery data model.
type TimelineClient struct {
	baseURL string
	token   string
	client  *http.Client
}

// NewTimelineClient fixes the production host. Tests substitute a loopback transport.
func NewTimelineClient(token string) *TimelineClient {
	return &TimelineClient{
		baseURL: "https://api.x.com",
		token:   token,
		client: &http.Client{
			Timeout: 20 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

type postURL struct {
	URL         string `json:"url"`
	ExpandedURL string `json:"expanded_url"`
	UnwoundURL  string `json:"unwound_url"`
}

type postText struct {
	Text     string `json:"text"`
	Entities struct {
		URLs []postURL `json:"urls"`
	} `json:"entities"`
}

type postReference struct {
	Type string `json:"type"`
}

type post struct {
	postText
	ID               string          `json:"id"`
	AuthorID         string          `json:"author_id"`
	CreatedAt        time.Time       `json:"created_at"`
	NotePost         *postText       `json:"note_post"`
	Withheld         json.RawMessage `json:"withheld"`
	References       []postReference `json:"referenced_posts"`
	LegacyReferences []postReference `json:"referenced_tweets"`
}

func (entry post) eligible() bool {
	if len(entry.Withheld) > 0 && string(entry.Withheld) != "null" {
		return false
	}
	for _, references := range [][]postReference{entry.References, entry.LegacyReferences} {
		for _, reference := range references {
			if reference.Type == "retweeted" || reference.Type == "replied_to" {
				return false
			}
		}
	}
	return true
}

type account struct {
	ID        string `json:"id"`
	Username  string `json:"username"`
	Protected *bool  `json:"protected"`
}

type xProblem struct {
	Type         string `json:"type"`
	ResourceType string `json:"resource_type"`
	ResourceID   string `json:"resource_id"`
	Value        string `json:"value"`
}

func (problem xProblem) confirmsUnavailable(resourceType string) bool {
	if problem.ResourceType != resourceType && !(resourceType == "tweet" && problem.ResourceType == "post") {
		return false
	}
	for _, prefix := range []string{"https://api.x.com/2/problems/", "https://api.twitter.com/2/problems/"} {
		if problem.Type == prefix+"resource-not-found" || problem.Type == prefix+"not-authorized-for-resource" {
			return true
		}
	}
	return false
}

type xResponse[Value any] struct {
	Data   Value      `json:"data"`
	Errors []xProblem `json:"errors"`
	Meta   *struct {
		NextToken   string `json:"next_token"`
		ResultCount *int   `json:"result_count"`
	} `json:"meta"`
}

// lookupAccount rechecks current handle and visibility before any posts are published.
func (client *TimelineClient) lookupAccount(ctx context.Context, id string) (account, error) {
	var payload xResponse[*account]
	err := client.get(ctx, "/2/users/"+id, url.Values{"user.fields": {"protected"}}, &payload)
	if err != nil {
		return account{}, err
	}
	if payload.Data == nil && len(payload.Errors) == 1 && payload.Errors[0].confirmsUnavailable("user") &&
		(payload.Errors[0].ResourceID == id || payload.Errors[0].Value == id) {
		return account{}, errAccountUnavailable
	}
	if len(payload.Errors) != 0 || payload.Data == nil || payload.Data.ID != id ||
		payload.Data.Protected == nil || !handlePattern.MatchString(payload.Data.Username) {
		return account{}, errors.New("incomplete X user lookup")
	}
	return *payload.Data, nil
}

// timeline collects a complete bounded window. An unfinished page sequence is a
// failed run, so the page budget can never silently turn unknown posts into removals.
func (client *TimelineClient) timeline(ctx context.Context, id string, start time.Time, maxPages int) (map[string]post, error) {
	query := url.Values{
		"post.fields": {postFields},
		"exclude":     {"replies,retweets"},
		"max_results": {"100"},
		"start_time":  {start.Format(time.RFC3339)},
	}
	posts := make(map[string]post)
	for range maxPages {
		var payload xResponse[[]post]
		if err := client.get(ctx, "/2/users/"+id+"/tweets", query, &payload); err != nil {
			return nil, err
		}
		if len(payload.Errors) != 0 || payload.Meta == nil || payload.Meta.ResultCount == nil ||
			*payload.Meta.ResultCount != len(payload.Data) {
			return nil, errors.New("incomplete X timeline response")
		}
		for _, entry := range payload.Data {
			if err := validatePost(entry, id); err != nil {
				return nil, err
			}
			entry.AuthorID = id
			posts[entry.ID] = entry
		}
		if payload.Meta.NextToken == "" {
			return posts, nil
		}
		if payload.Meta.NextToken == query.Get("pagination_token") {
			return nil, errors.New("X timeline cursor repeated")
		}
		query.Set("pagination_token", payload.Meta.NextToken)
	}
	return nil, errors.New("X timeline exceeded configured page budget")
}

// lookupPosts distinguishes an explicit per-ID removal from an incomplete or
// temporarily unavailable lookup. The latter leaves the previous catalog in place.
func (client *TimelineClient) lookupPosts(ctx context.Context, expected map[string]string) (map[string]post, error) {
	ids := make([]string, 0, len(expected))
	for id := range expected {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	posts := make(map[string]post)
	for offset := 0; offset < len(ids); offset += 100 {
		batch := ids[offset:min(offset+100, len(ids))]
		// Unlike a user's timeline, an ID lookup does not establish authorship
		// or exclude replies and reposts. Request these relationships explicitly.
		query := url.Values{
			"ids":         {strings.Join(batch, ",")},
			"post.fields": {postFields},
			"expansions":  {"author_id,referenced_posts"},
		}
		var payload xResponse[[]post]
		if err := client.get(ctx, "/2/tweets", query, &payload); err != nil {
			return nil, err
		}
		remaining := make(map[string]string, len(batch))
		for _, id := range batch {
			remaining[id] = expected[id]
		}
		for _, entry := range payload.Data {
			authorID, ok := remaining[entry.ID]
			if !ok {
				return nil, errors.New("unexpected post in X lookup")
			}
			if entry.AuthorID == "" {
				return nil, errors.New("X post lookup omitted the author")
			}
			if err := validatePost(entry, authorID); err != nil {
				return nil, err
			}
			posts[entry.ID] = entry
			delete(remaining, entry.ID)
		}
		for _, problem := range payload.Errors {
			id := problem.ResourceID
			if id == "" {
				id = problem.Value
			}
			if _, ok := remaining[id]; !ok || !problem.confirmsUnavailable("tweet") {
				return nil, errors.New("unconfirmed X post lookup result")
			}
			delete(remaining, id)
		}
		if len(remaining) != 0 {
			return nil, errors.New("X post lookup omitted requested IDs")
		}
	}
	return posts, nil
}

func validatePost(entry post, expectedAuthor string) error {
	if !postIDPattern.MatchString(entry.ID) || entry.CreatedAt.IsZero() ||
		(entry.AuthorID != "" && entry.AuthorID != expectedAuthor) {
		return errors.New("invalid X post identity or timestamp")
	}
	return nil
}

// rateLimitError carries the documented reset without retaining the response body.
type rateLimitError struct{ until time.Time }

func (err *rateLimitError) Error() string { return "X API rate limited" }

func (client *TimelineClient) get(ctx context.Context, path string, parameters url.Values, result any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, client.baseURL+path+"?"+parameters.Encode(), nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+client.token)
	request.Header.Set("Accept", "application/json")
	response, err := client.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusTooManyRequests {
		now := time.Now()
		var until time.Time
		if epoch, err := strconv.ParseInt(response.Header.Get("X-Rate-Limit-Reset"), 10, 64); err == nil {
			until = time.Unix(epoch, 0)
		}
		retry := response.Header.Get("Retry-After")
		if seconds, err := strconv.ParseInt(retry, 10, 32); err == nil {
			until = later(until, now.Add(time.Duration(seconds)*time.Second))
		} else if date, err := http.ParseTime(retry); err == nil {
			until = later(until, date)
		}
		if !until.After(now) {
			until = now.Add(15 * time.Minute)
		}
		return &rateLimitError{until: until}
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("X API HTTP %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, (4<<20)+1))
	if err != nil || len(body) > 4<<20 {
		return errors.New("X response could not be read within size limit")
	}
	if err := json.Unmarshal(body, result); err != nil {
		return errors.New("invalid X API response")
	}
	return nil
}

func later(first, second time.Time) time.Time {
	if second.After(first) {
		return second
	}
	return first
}
