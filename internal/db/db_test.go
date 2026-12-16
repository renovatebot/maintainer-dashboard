package db_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/renovatebot/maintainer-dashboard/internal/db"
)

func openMigrated(t *testing.T) *sql.DB {
	t.Helper()

	sqlDB, err := db.Open(filepath.Join(t.TempDir(), "dashboard.sqlite"))
	if err != nil {
		t.Fatalf("failed to open database: %v", err)
	}
	t.Cleanup(func() { sqlDB.Close() })

	if err := db.Migrate(sqlDB); err != nil {
		t.Fatalf("failed to migrate database: %v", err)
	}

	return sqlDB
}

func TestOpen_EnablesForeignKeys(t *testing.T) {
	sqlDB := openMigrated(t)

	var enabled int
	if err := sqlDB.QueryRow("pragma foreign_keys").Scan(&enabled); err != nil {
		t.Fatalf("failed to query pragma: %v", err)
	}

	if enabled != 1 {
		t.Errorf("expected foreign_keys to be enabled, but was %d", enabled)
	}
}

func TestMigrate_CanBeReapplied(t *testing.T) {
	sqlDB := openMigrated(t)

	// the schema's `alter table ... add column`s fail when they've already
	// been applied, which Migrate needs to skip
	if err := db.Migrate(sqlDB); err != nil {
		t.Fatalf("failed to re-apply migrations: %v", err)
	}

	var count int
	if err := sqlDB.QueryRow("select count(*) from collaborators").Scan(&count); err != nil {
		t.Fatalf("failed to count collaborators: %v", err)
	}

	if count == 0 {
		t.Error("expected collaborators to be populated, but there were none")
	}
}

func TestQueries_Discussions(t *testing.T) {
	ctx := t.Context()
	sqlDB := openMigrated(t)
	q := db.New(sqlDB)

	discussion := func(number int64, title, updatedAt string) db.InsertDiscussionParams {
		return db.InsertDiscussionParams{
			Number:       number,
			Title:        title,
			Url:          "https://github.com/renovatebot/renovate/discussions/1",
			State:        "OPEN",
			CreatedAt:    "2026-01-01T00:00:00Z",
			UpdatedAt:    updatedAt,
			Author:       "jamietanna",
			CategoryName: "Request Help",
			Labels:       []byte("[]"),
		}
	}

	for _, d := range []db.InsertDiscussionParams{
		discussion(1, "Original title", "2026-01-01T00:00:00Z"),
		discussion(2, "Another", "2026-02-01T00:00:00Z"),
		// an upsert, which should now be the most recently updated
		discussion(1, "Updated title", "2026-03-01T00:00:00Z"),
	} {
		if err := q.InsertDiscussion(ctx, d); err != nil {
			t.Fatalf("failed to insert Discussion %d: %v", d.Number, err)
		}
	}

	mostRecent, err := q.FindMostRecentlyUpdatedDiscussion(ctx)
	if err != nil {
		t.Fatalf("failed to find most recently updated Discussion: %v", err)
	}
	if mostRecent != "2026-03-01T00:00:00Z" {
		t.Errorf("expected the most recent update to be 2026-03-01T00:00:00Z, but was %q", mostRecent)
	}

	rows, err := q.FindUpdatedTimesForDiscussions(ctx, []int64{1, 3})
	if err != nil {
		t.Fatalf("failed to find updated times: %v", err)
	}
	if len(rows) != 1 || rows[0].Number != 1 || rows[0].UpdatedAt != "2026-03-01T00:00:00Z" {
		t.Errorf("expected only Discussion 1, updated at 2026-03-01T00:00:00Z, but got %+v", rows)
	}

	var title string
	if err := sqlDB.QueryRow("select title from discussions where number = 1").Scan(&title); err != nil {
		t.Fatalf("failed to query Discussion 1: %v", err)
	}
	if title != "Updated title" {
		t.Errorf("expected Discussion 1 to have been updated to %q, but was %q", "Updated title", title)
	}
}

func TestQueries_DeletePullRequest(t *testing.T) {
	ctx := t.Context()
	sqlDB := openMigrated(t)
	q := db.New(sqlDB)

	pr := func(number int64, state string) db.InsertPullRequestParams {
		return db.InsertPullRequestParams{
			Number:       number,
			Title:        "PR",
			Url:          "https://github.com/renovatebot/renovate/pull/1",
			State:        state,
			CreatedAt:    "2026-01-01T00:00:00Z",
			UpdatedAt:    "2026-01-01T00:00:00Z",
			Author:       "jamietanna",
			Labels:       []byte("[]"),
			HeadRefName:  "feature",
			BaseRefName:  "main",
			ChangedFiles: 1,
		}
	}

	for _, p := range []db.InsertPullRequestParams{pr(1, "OPEN"), pr(2, "MERGED"), pr(3, "OPEN")} {
		if err := q.InsertPullRequest(ctx, p); err != nil {
			t.Fatalf("failed to insert PR %d: %v", p.Number, err)
		}
	}
	for _, n := range []int64{1, 3} {
		if err := q.InsertPullRequestComment(ctx, db.InsertPullRequestCommentParams{PullRequestNumber: n, ID: fmt.Sprintf("comment-%d", n), CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z", Author: "someone"}); err != nil {
			t.Fatalf("failed to insert comment: %v", err)
		}
	}

	open, err := q.FindOpenPullRequests(ctx)
	if err != nil {
		t.Fatalf("failed to find open PRs: %v", err)
	}
	if !reflect.DeepEqual(open, []int64{1, 3}) {
		t.Errorf("expected open PRs [1 3], but got %v", open)
	}

	if err := q.DeletePullRequest(ctx, 1); err != nil {
		t.Fatalf("failed to delete PR: %v", err)
	}
	if err := q.DeletePullRequestComments(ctx, 1); err != nil {
		t.Fatalf("failed to delete PR comments: %v", err)
	}
	if err := q.DeletePullRequestReviews(ctx, 1); err != nil {
		t.Fatalf("failed to delete PR reviews: %v", err)
	}
	if err := q.DeletePullRequestReviewComments(ctx, 1); err != nil {
		t.Fatalf("failed to delete PR review comments: %v", err)
	}

	var prs, comments int
	if err := sqlDB.QueryRow("select (select count(*) from pull_requests), (select count(*) from pull_request_comments)").Scan(&prs, &comments); err != nil {
		t.Fatalf("failed to count rows: %v", err)
	}
	if prs != 2 || comments != 1 {
		t.Errorf("expected 2 PRs and 1 comment to remain, but got %d and %d", prs, comments)
	}
}
