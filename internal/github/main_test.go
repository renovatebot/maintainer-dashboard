package github_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/renovatebot/maintainer-dashboard/internal/db"
	"github.com/renovatebot/maintainer-dashboard/internal/github"
	"github.com/shurcooL/githubv4"
)

const discussionResponse = `{
  "data": {
    "repository": {
      "discussion": {
        "title": "How do I configure X?",
        "url": "https://github.com/renovatebot/renovate/discussions/123",
        "stateReason": "RESOLVED",
        "createdAt": "2026-01-02T03:04:05Z",
        "updatedAt": "2026-01-03T03:04:05Z",
        "closedAt": "2026-01-04T03:04:05Z",
        "author": { "login": "someone" },
        "category": { "name": "Request Help" },
        "labels": {
          "edges": [
            { "node": { "name": "manager:npm" } },
            { "node": { "name": "status:requirements" } }
          ]
        },
        "answerChosenAt": "2026-01-04T00:00:00Z",
        "answer": { "author": { "login": "jamietanna" } },
        "body": "How do I configure X?",
        "upvoteCount": 3,
        "answerChosenBy": { "login": "someone" }
      }
    }
  }
}`

const firstCommentsPageResponse = `{
  "data": {
    "repository": {
      "discussion": {
        "comments": {
          "pageInfo": { "hasNextPage": true, "endCursor": "page-2" },
          "nodes": [
            {
              "id": "comment-1",
              "createdAt": "2026-01-02T04:00:00Z",
              "updatedAt": "2026-01-02T04:30:00Z",
              "author": { "__typename": "Bot", "login": "renovate" },
              "body": "Have you read the docs?",
              "upvoteCount": 0,
              "replies": {
                "pageInfo": { "hasNextPage": false },
                "nodes": [
                  {
                    "id": "reply-1",
                    "createdAt": "2026-01-02T05:00:00Z",
                    "updatedAt": "2026-01-02T05:00:00Z",
                    "author": { "__typename": "User", "login": "jamietanna" },
                    "replyTo": { "id": "comment-1" },
                    "body": "You can use Y",
                    "upvoteCount": 2
                  }
                ]
              }
            }
          ]
        }
      }
    }
  }
}`

const secondCommentsPageResponse = `{
  "data": {
    "repository": {
      "discussion": {
        "comments": {
          "pageInfo": { "hasNextPage": false, "endCursor": "" },
          "nodes": [
            {
              "id": "comment-2",
              "createdAt": "2026-01-03T03:04:05Z",
              "updatedAt": "2026-01-03T03:04:05Z",
              "author": { "__typename": "User", "login": "someone" },
              "body": "Thanks!",
              "upvoteCount": 1,
              "replies": { "pageInfo": { "hasNextPage": false }, "nodes": [] }
            }
          ]
        }
      }
    }
  }
}`

func TestRetrieveDiscussionAndComments(t *testing.T) {
	seenFirstPage := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("failed to decode GraphQL request: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		if req.Variables["owner"] != "renovatebot" || req.Variables["name"] != "renovate" || req.Variables["number"] != float64(123) {
			t.Errorf("unexpected variables: %v", req.Variables)
			http.Error(w, "unexpected variables", http.StatusBadRequest)
			return
		}

		var resp string
		switch {
		case !strings.Contains(req.Query, "comments("):
			resp = discussionResponse
		case req.Variables["cursor"] == nil && !seenFirstPage:
			// so if we don't follow the cursor, we fail rather than loop forever
			seenFirstPage = true
			resp = firstCommentsPageResponse
		case req.Variables["cursor"] == "page-2":
			resp = secondCommentsPageResponse
		default:
			t.Errorf("unexpected cursor: %v", req.Variables["cursor"])
			http.Error(w, "unexpected cursor", http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(resp))
	}))
	t.Cleanup(srv.Close)

	gqlClient := githubv4.NewEnterpriseClient(srv.URL, srv.Client())

	discussion, comments, err := github.RetrieveDiscussionAndComments(t.Context(), nil, gqlClient, "renovatebot", "renovate", 123)
	if err != nil {
		t.Fatalf("failed to retrieve Discussion: %v", err)
	}

	expectedDiscussion := db.InsertDiscussionParams{
		Number:         123,
		Title:          "How do I configure X?",
		Url:            "https://github.com/renovatebot/renovate/discussions/123",
		State:          "RESOLVED",
		CreatedAt:      "2026-01-02T03:04:05Z",
		UpdatedAt:      "2026-01-03T03:04:05Z",
		ClosedAt:       sql.NullString{String: "2026-01-04T03:04:05Z", Valid: true},
		Author:         "someone",
		CategoryName:   "Request Help",
		AnswerChosenAt: sql.NullString{String: "2026-01-04T00:00:00Z", Valid: true},
		AnswerChosenBy: sql.NullString{String: "someone", Valid: true},
		AnsweredBy:     sql.NullString{String: "jamietanna", Valid: true},
		Labels:         []byte(`["manager:npm","status:requirements"]`),
		Body:           sql.NullString{String: "How do I configure X?", Valid: true},
		UpvoteCount:    sql.NullInt64{Int64: 3, Valid: true},
	}
	if !reflect.DeepEqual(discussion, expectedDiscussion) {
		t.Errorf("expected Discussion:\n%+v\nbut got:\n%+v", expectedDiscussion, discussion)
	}

	expectedComments := []db.InsertDiscussionCommentParams{
		{
			DiscussionNumber: 123,
			ID:               "comment-1",
			CreatedAt:        "2026-01-02T04:00:00Z",
			UpdatedAt:        "2026-01-02T04:30:00Z",
			Author:           "renovate[bot]",
			Body:             sql.NullString{String: "Have you read the docs?", Valid: true},
			UpvoteCount:      sql.NullInt64{Int64: 0, Valid: true},
		},
		{
			DiscussionNumber: 123,
			ID:               "reply-1",
			CreatedAt:        "2026-01-02T05:00:00Z",
			UpdatedAt:        "2026-01-02T05:00:00Z",
			Author:           "jamietanna",
			ReplyTo:          sql.NullString{String: "comment-1", Valid: true},
			Body:             sql.NullString{String: "You can use Y", Valid: true},
			UpvoteCount:      sql.NullInt64{Int64: 2, Valid: true},
		},
		{
			DiscussionNumber: 123,
			ID:               "comment-2",
			CreatedAt:        "2026-01-03T03:04:05Z",
			UpdatedAt:        "2026-01-03T03:04:05Z",
			Author:           "someone",
			Body:             sql.NullString{String: "Thanks!", Valid: true},
			UpvoteCount:      sql.NullInt64{Int64: 1, Valid: true},
		},
	}
	if !reflect.DeepEqual(comments, expectedComments) {
		t.Errorf("expected comments:\n%+v\nbut got:\n%+v", expectedComments, comments)
	}
}

func TestListOpenPullRequestNumbers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("failed to decode request: %v", err)
		}

		var resp string
		switch req.Variables["cursor"] {
		case nil:
			resp = `{"data":{"repository":{"pullRequests":{"pageInfo":{"hasNextPage":true,"endCursor":"page-2"},"nodes":[{"number":1},{"number":2}]}}}}`
		case "page-2":
			resp = `{"data":{"repository":{"pullRequests":{"pageInfo":{"hasNextPage":false,"endCursor":"page-3"},"nodes":[{"number":3}]}}}}`
		default:
			t.Errorf("unexpected cursor %v", req.Variables["cursor"])
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(resp))
	}))
	t.Cleanup(srv.Close)

	gqlClient := githubv4.NewEnterpriseClient(srv.URL, srv.Client())

	numbers, err := github.ListOpenPullRequestNumbers(t.Context(), gqlClient, "renovatebot", "renovate")
	if err != nil {
		t.Fatalf("failed to list open pull requests: %v", err)
	}

	if !reflect.DeepEqual(numbers, []int64{1, 2, 3}) {
		t.Errorf("expected [1 2 3], but got %v", numbers)
	}
}

func TestRetrievePullRequestAndComments_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":null}},"errors":[{"type":"NOT_FOUND","path":["repository","pullRequest"],"message":"Could not resolve to a PullRequest with the number of 46782."}]}`))
	}))
	t.Cleanup(srv.Close)

	gqlClient := githubv4.NewEnterpriseClient(srv.URL, srv.Client())

	_, _, _, _, err := github.RetrievePullRequestAndComments(t.Context(), nil, gqlClient, "renovatebot", "renovate", 46782)
	if !errors.Is(err, github.ErrNotFound) {
		t.Errorf("expected ErrNotFound, but got %v", err)
	}
}

func TestRetrievePullRequestAndComments_OtherErrorIsNotNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	gqlClient := githubv4.NewEnterpriseClient(srv.URL, srv.Client())

	_, _, _, _, err := github.RetrievePullRequestAndComments(t.Context(), nil, gqlClient, "renovatebot", "renovate", 1)
	if err == nil || errors.Is(err, github.ErrNotFound) {
		t.Errorf("expected a non-NotFound error, but got %v", err)
	}
}

func TestListMostRecentlyUpdated_Cursor(t *testing.T) {
	pageResponse := func(field string, hasNextPage bool) string {
		return fmt.Sprintf(`{"data":{"repository":{%q:{"pageInfo":{"hasNextPage":%t,"endCursor":"next"},"edges":[{"node":{"number":1,"updatedAt":"2026-01-02T03:04:05Z"}}]}}}}`, field, hasNextPage)
	}

	list := map[string]func(*githubv4.Client) (int, *githubv4.String, error){
		"discussions": func(c *githubv4.Client) (int, *githubv4.String, error) {
			r, cursor, err := github.ListMostRecentlyUpdatedDiscussions(t.Context(), nil, c, "renovatebot", "renovate", 10, nil)
			return len(r), cursor, err
		},
		"issues": func(c *githubv4.Client) (int, *githubv4.String, error) {
			r, cursor, err := github.ListMostRecentlyUpdatedIssues(t.Context(), nil, c, "renovatebot", "renovate", 10, nil)
			return len(r), cursor, err
		},
		"pullRequests": func(c *githubv4.Client) (int, *githubv4.String, error) {
			r, cursor, err := github.ListMostRecentlyUpdatedPullRequests(t.Context(), nil, c, "renovatebot", "renovate", 10, nil)
			return len(r), cursor, err
		},
	}

	for field, fn := range list {
		for _, hasNextPage := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s hasNextPage=%t", field, hasNextPage), func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(pageResponse(field, hasNextPage)))
				}))
				t.Cleanup(srv.Close)

				count, cursor, err := fn(githubv4.NewEnterpriseClient(srv.URL, srv.Client()))
				if err != nil {
					t.Fatalf("failed to list: %v", err)
				}

				// the final page's results must still be returned
				if count != 1 {
					t.Errorf("expected 1 result, but got %d", count)
				}

				if hasNextPage && (cursor == nil || *cursor != "next") {
					t.Errorf("expected a cursor of %q, but got %v", "next", cursor)
				}
				if !hasNextPage && cursor != nil {
					t.Errorf("expected no cursor on the last page, but got %q", *cursor)
				}
			})
		}
	}
}
