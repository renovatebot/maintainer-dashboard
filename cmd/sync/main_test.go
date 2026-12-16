package main

import (
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/renovatebot/maintainer-dashboard/internal/db"
)

func TestPullRequestsToReconcile(t *testing.T) {
	tests := []struct {
		name       string
		dbOpen     []int64
		githubOpen []int64
		expected   []int64
	}{
		{"in sync", []int64{1, 2}, []int64{1, 2}, nil},
		{"closed on GitHub", []int64{1, 2, 3}, []int64{1, 3}, []int64{2}},
		{"missing from the database is not reconciled", []int64{1}, []int64{1, 2}, nil},
		{"nothing open on GitHub", []int64{1, 2}, nil, []int64{1, 2}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual := pullRequestsToReconcile(tt.dbOpen, tt.githubOpen)
			if !reflect.DeepEqual(actual, tt.expected) {
				t.Errorf("expected %v, but got %v", tt.expected, actual)
			}
		})
	}
}

func TestDeletePullRequest(t *testing.T) {
	ctx := t.Context()

	sqlDB, err := db.Open(filepath.Join(t.TempDir(), "dashboard.sqlite"))
	if err != nil {
		t.Fatalf("failed to open database: %v", err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	if err := db.Migrate(sqlDB); err != nil {
		t.Fatalf("failed to migrate database: %v", err)
	}
	queries := db.New(sqlDB)

	for _, number := range []int64{1, 2} {
		err := queries.InsertPullRequest(ctx, db.InsertPullRequestParams{
			Number:      number,
			Title:       "PR",
			Url:         "https://github.com/renovatebot/renovate/pull/1",
			State:       "OPEN",
			CreatedAt:   "2026-01-01T00:00:00Z",
			UpdatedAt:   "2026-01-01T00:00:00Z",
			Author:      "jamietanna",
			Labels:      []byte("[]"),
			HeadRefName: "feature",
			BaseRefName: "main",
		})
		if err != nil {
			t.Fatalf("failed to insert PR %d: %v", number, err)
		}

		err = queries.InsertPullRequestComment(ctx, db.InsertPullRequestCommentParams{PullRequestNumber: number, ID: fmt.Sprintf("comment-%d", number), CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z", Author: "someone"})
		if err != nil {
			t.Fatalf("failed to insert comment: %v", err)
		}
	}

	if err := deletePullRequest(ctx, queries, sqlDB, 1); err != nil {
		t.Fatalf("failed to delete PR: %v", err)
	}

	var prs, comments int
	if err := sqlDB.QueryRow("select (select count(*) from pull_requests), (select count(*) from pull_request_comments)").Scan(&prs, &comments); err != nil {
		t.Fatalf("failed to count rows: %v", err)
	}
	if prs != 1 || comments != 1 {
		t.Errorf("expected 1 PR and 1 comment to remain, but got %d and %d", prs, comments)
	}

	remaining, err := queries.FindOpenPullRequests(ctx)
	if err != nil || !reflect.DeepEqual(remaining, []int64{2}) {
		t.Errorf("expected only PR 2 to remain, but got %v (err: %v)", remaining, err)
	}
}
