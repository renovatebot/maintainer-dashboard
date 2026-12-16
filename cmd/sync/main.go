package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/jedib0t/go-pretty/v6/progress"
	"github.com/renovatebot/maintainer-dashboard/internal/db"
	"github.com/renovatebot/maintainer-dashboard/internal/github"
	"github.com/renovatebot/maintainer-dashboard/internal/progresswriter"
	"github.com/shurcooL/githubv4"
)

func main() {
	ctx := context.Background()
	logger := slog.Default()

	path := flag.String("db", "dashboard.sqlite", "Path to the SQLite database file")
	appId := flag.Int64("app-id", -1, "The App ID of the GitHub App to authenticate as")
	installationIds := flag.String("installation-ids", "", "Comma-separated list of installation IDs to rotate through based on rate limits (auto-discovers if not provided)")
	appKeyPath := flag.String("app-key", "", "Path to the GitHub App Private Key")

	flag.Parse()

	if path == nil {
		logger.Error("Missing -db parameter")
		os.Exit(1)
	}

	if appId == nil || *appId == -1 {
		logger.Error("Missing -app-id parameter")
		os.Exit(1)
	}

	if appKeyPath == nil {
		logger.Error("Missing -app-key parameter")
		os.Exit(1)
	}

	sqlDB, err := db.Open(*path)
	if err != nil {
		logger.Error(fmt.Sprintf("Failed to open database at %s: %v", *path, err), "err", err)
		os.Exit(1)
	}
	queries := db.New(sqlDB)

	// Parse or discover installation IDs
	installationIdList, err := github.ParseOrDiscoverInstallations(ctx, *installationIds, *appId, *appKeyPath, logger)
	if err != nil {
		logger.Error("Failed to get installation IDs", "err", err)
		os.Exit(1)
	}

	clientPool := github.NewClientPool(*appId, installationIdList, *appKeyPath, logger)

	pw := progresswriter.New()

	// failures are collected rather than aborting the run, so that every pass gets a chance to run, then reported by a non-zero exit code
	var failedDiscussions, failedIssues, failedPullRequests []int64
	listFailed := false

	lastDBUpdateVal, err := queries.FindMostRecentlyUpdatedDiscussion(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		lastDBUpdateVal = "1970-01-01T00:00:00Z"
	} else if err != nil {
		logger.Error(fmt.Sprintf("Failed to find most recently updated discussion in database: %v", err), "err", err)
		os.Exit(1)
	}

	lastDBUpdate, err := time.Parse(time.RFC3339, lastDBUpdateVal)
	if err != nil {
		logger.Error(fmt.Sprintf("Failed to parse last updated timestamp from database: %v", err), "err", err)
		os.Exit(1)
	}

	// Get a client for the initial check
	clientPair := clientPool.GetNextAvailableClient(ctx)
	lastUpdate, err := github.GetMostRecentlyUpdatedDiscussion(ctx, clientPair.RestClient, clientPair.GqlClient, "renovatebot", "renovate")
	if err != nil {
		logger.Error(fmt.Sprintf("Failed to get most recently updated discussion from GitHub: %v", err), "err", err)
		os.Exit(1)
	}

	if lastDBUpdate.Equal(lastUpdate) || lastDBUpdate.After(lastUpdate) {
		logger.Info("No new discussions to sync, database is up-to-date", "lastUpdateOnGitHub", lastUpdate, "lastUpdateInDatabase", lastDBUpdate)
	} else {
		finished := false

		updateExistingDiscussionsTracker := progress.Tracker{
			Message: "Updating existing Discussions (and comments)",
		}
		pw.AppendTracker(&updateExistingDiscussionsTracker)

		var nextCursor *githubv4.String
		for !finished {
			// Get next available client with rate limit management
			clientPair := clientPool.GetNextAvailableClient(ctx)

			var discussions []github.MostRecentlyUpdatedDiscussion
			discussions, nextCursor, err = github.ListMostRecentlyUpdatedDiscussions(ctx, clientPair.RestClient, clientPair.GqlClient, "renovatebot", "renovate", 10, nextCursor)
			if err != nil {
				logger.Error(fmt.Sprintf("Failed to query discussion numbers: %v", err), "err", err)
				listFailed = true
				break
			}

			if discussions == nil {
				finished = true
				continue
			}

			for _, discussion := range discussions {
				// TODO transaction
				if discussion.UpdatedAt.Before(lastDBUpdate) {
					finished = true
					break
				}

				if err := syncDiscussion(ctx, queries, clientPool, discussion.Number); err != nil {
					updateExistingDiscussionsTracker.IncrementWithError(1)
					logger.Error(err.Error(), "err", err)
					failedDiscussions = append(failedDiscussions, discussion.Number)
					continue
				}

				updateExistingDiscussionsTracker.Increment(1)
			}

			// there are no more pages, but only once we've processed the one we've just retrieved
			if nextCursor == nil {
				finished = true
			}
		}
		updateExistingDiscussionsTracker.MarkAsDone()
	}

	lastDBIssueUpdateVal, err := queries.FindMostRecentlyUpdatedIssue(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		lastDBIssueUpdateVal = "1970-01-01T00:00:00Z"
	} else if err != nil {
		logger.Error(fmt.Sprintf("Failed to find most recently updated issue in database: %v", err), "err", err)
		os.Exit(1)
	}

	lastDBIssueUpdate, err := time.Parse(time.RFC3339, lastDBIssueUpdateVal)
	if err != nil {
		logger.Error(fmt.Sprintf("Failed to parse last updated issue timestamp from database: %v", err), "err", err)
		os.Exit(1)
	}

	clientPair = clientPool.GetNextAvailableClient(ctx)
	lastIssueUpdate, err := github.GetMostRecentlyUpdatedIssue(ctx, clientPair.RestClient, clientPair.GqlClient, "renovatebot", "renovate")
	if err != nil {
		logger.Error(fmt.Sprintf("Failed to get most recently updated issue from GitHub: %v", err), "err", err)
		os.Exit(1)
	}

	if lastDBIssueUpdate.Equal(lastIssueUpdate) || lastDBIssueUpdate.After(lastIssueUpdate) {
		logger.Info("No new issues to sync, database is up-to-date", "lastUpdateOnGitHub", lastIssueUpdate, "lastUpdateInDatabase", lastDBIssueUpdate)
	} else {
		finished := false

		updateExistingIssuesTracker := progress.Tracker{
			Message: "Updating existing Issues (and comments)",
		}
		pw.AppendTracker(&updateExistingIssuesTracker)

		var nextIssueCursor *githubv4.String
		for !finished {
			clientPair := clientPool.GetNextAvailableClient(ctx)

			var issues []github.MostRecentlyUpdatedIssue
			issues, nextIssueCursor, err = github.ListMostRecentlyUpdatedIssues(ctx, clientPair.RestClient, clientPair.GqlClient, "renovatebot", "renovate", 10, nextIssueCursor)
			if err != nil {
				logger.Error(fmt.Sprintf("Failed to query issue numbers: %v", err), "err", err)
				listFailed = true
				break
			}

			if issues == nil {
				finished = true
				continue
			}

			for _, issue := range issues {
				if issue.UpdatedAt.Before(lastDBIssueUpdate) {
					finished = true
					break
				}

				if err := syncIssue(ctx, queries, clientPool, issue.Number); err != nil {
					updateExistingIssuesTracker.IncrementWithError(1)
					logger.Error(err.Error(), "err", err)
					failedIssues = append(failedIssues, issue.Number)
					continue
				}

				updateExistingIssuesTracker.Increment(1)
			}

			// there are no more pages, but only once we've processed the one we've just retrieved
			if nextIssueCursor == nil {
				finished = true
			}
		}
		updateExistingIssuesTracker.MarkAsDone()
	}

	lastDBPRUpdateVal, err := queries.FindMostRecentlyUpdatedPullRequest(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		lastDBPRUpdateVal = "1970-01-01T00:00:00Z"
	} else if err != nil {
		logger.Error(fmt.Sprintf("Failed to find most recently updated pull request in database: %v", err), "err", err)
		os.Exit(1)
	}

	lastDBPRUpdate, err := time.Parse(time.RFC3339, lastDBPRUpdateVal)
	if err != nil {
		logger.Error(fmt.Sprintf("Failed to parse last updated pull request timestamp from database: %v", err), "err", err)
		os.Exit(1)
	}

	clientPair = clientPool.GetNextAvailableClient(ctx)
	lastPRUpdate, err := github.GetMostRecentlyUpdatedPullRequest(ctx, clientPair.RestClient, clientPair.GqlClient, "renovatebot", "renovate")
	if err != nil {
		logger.Error(fmt.Sprintf("Failed to get most recently updated pull request from GitHub: %v", err), "err", err)
		os.Exit(1)
	}

	if lastDBPRUpdate.Equal(lastPRUpdate) || lastDBPRUpdate.After(lastPRUpdate) {
		logger.Info("No new pull requests to sync, database is up-to-date", "lastUpdateOnGitHub", lastPRUpdate, "lastUpdateInDatabase", lastDBPRUpdate)
	} else {
		finished := false

		updateExistingPRsTracker := progress.Tracker{
			Message: "Updating existing Pull Requests",
		}
		pw.AppendTracker(&updateExistingPRsTracker)

		var nextPRCursor *githubv4.String
		for !finished {
			clientPair := clientPool.GetNextAvailableClient(ctx)

			var prs []github.MostRecentlyUpdatedPullRequest
			prs, nextPRCursor, err = github.ListMostRecentlyUpdatedPullRequests(ctx, clientPair.RestClient, clientPair.GqlClient, "renovatebot", "renovate", 10, nextPRCursor)
			if err != nil {
				logger.Error(fmt.Sprintf("Failed to query pull request numbers: %v", err), "err", err)
				listFailed = true
				break
			}

			if prs == nil {
				finished = true
				continue
			}

			for _, pr := range prs {
				if pr.UpdatedAt.Before(lastDBPRUpdate) {
					finished = true
					break
				}

				if err := syncPullRequest(ctx, queries, clientPool, pr.Number); err != nil {
					updateExistingPRsTracker.IncrementWithError(1)
					logger.Error(err.Error(), "err", err)
					failedPullRequests = append(failedPullRequests, pr.Number)
					continue
				}

				updateExistingPRsTracker.Increment(1)
			}

			// there are no more pages, but only once we've processed the one we've just retrieved
			if nextPRCursor == nil {
				finished = true
			}
		}
		updateExistingPRsTracker.MarkAsDone()
	}

	// something that failed once is often fine on a second attempt, i.e. a transient GitHub error
	retry := func(numbers []int64, sync func(context.Context, *db.Queries, *github.ClientPool, int64) error) []int64 {
		var stillFailing []int64
		for _, number := range numbers {
			if err := sync(ctx, queries, clientPool, number); err != nil {
				logger.Error(err.Error(), "err", err)
				stillFailing = append(stillFailing, number)
			}
		}
		return stillFailing
	}
	stillFailingDiscussions := retry(failedDiscussions, syncDiscussion)
	stillFailingIssues := retry(failedIssues, syncIssue)
	stillFailingPullRequests := retry(failedPullRequests, syncPullRequest)

	// reconciling is independent of the incremental sync, so runs regardless of how that went
	clientPair = clientPool.GetNextAvailableClient(ctx)
	reconcileFailed, err := reconcilePullRequests(ctx, queries, sqlDB, clientPool, clientPair.GqlClient, logger)
	if err != nil {
		logger.Error(fmt.Sprintf("Failed to reconcile pull requests: %v", err), "err", err)
		listFailed = true
	}
	stillFailingPullRequests = append(stillFailingPullRequests, reconcileFailed...)

	if listFailed || len(stillFailingDiscussions) > 0 || len(stillFailingIssues) > 0 || len(stillFailingPullRequests) > 0 {
		logger.Error("Failed to sync everything", "failedDiscussions", stillFailingDiscussions, "failedIssues", stillFailingIssues, "failedPullRequests", stillFailingPullRequests, "listFailed", listFailed)
		os.Exit(1)
	}
}

// reconcilePullRequests fixes up pull requests that the database thinks are open, but GitHub doesn't.
//
// The incremental sync can permanently skip a pull request if it fails while newer pull requests succeed, which leaves it `OPEN` indefinitely.
// Pull requests that are closed and have been skipped will have stale comments, reviews and labels, which is acceptable as they're no longer actionable.
func reconcilePullRequests(ctx context.Context, queries *db.Queries, sqlDB *sql.DB, clientPool *github.ClientPool, gqlClient *githubv4.Client, logger *slog.Logger) ([]int64, error) {
	// this must be the complete set, as comparing against a partial one would re-fetch (or worse, delete) pull requests that are still open
	githubOpen, err := github.ListOpenPullRequestNumbers(ctx, gqlClient, "renovatebot", "renovate")
	if err != nil {
		return nil, err
	}

	dbOpen, err := queries.FindOpenPullRequests(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to find open pull requests in database: %w", err)
	}

	stale := pullRequestsToReconcile(dbOpen, githubOpen)
	if len(stale) == 0 {
		logger.Info("No pull requests to reconcile", "openOnGitHub", len(githubOpen))
		return nil, nil
	}

	logger.Info("Reconciling pull requests that are no longer open on GitHub", "count", len(stale))

	var failed []int64
	for _, number := range stale {
		err := syncPullRequest(ctx, queries, clientPool, number)
		if errors.Is(err, github.ErrNotFound) {
			logger.Warn("Pull request no longer exists on GitHub, removing it from the database", "number", number)
			err = deletePullRequest(ctx, queries, sqlDB, number)
		}
		if err != nil {
			logger.Error(err.Error(), "err", err)
			failed = append(failed, number)
		}
	}

	return failed, nil
}

// pullRequestsToReconcile returns the pull requests which are open in the database, but not on GitHub
func pullRequestsToReconcile(dbOpen, githubOpen []int64) []int64 {
	onGitHub := make(map[int64]struct{}, len(githubOpen))
	for _, number := range githubOpen {
		onGitHub[number] = struct{}{}
	}

	var stale []int64
	for _, number := range dbOpen {
		if _, ok := onGitHub[number]; !ok {
			stale = append(stale, number)
		}
	}
	return stale
}

// deletePullRequest removes a pull request and everything stored for it, as there are no foreign keys to cascade
func deletePullRequest(ctx context.Context, queries *db.Queries, sqlDB *sql.DB, number int64) error {
	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin transaction to delete pull request #%d: %w", number, err)
	}
	defer func() { _ = tx.Rollback() }()

	q := queries.WithTx(tx)
	for _, del := range []func(context.Context, int64) error{
		q.DeletePullRequestReviewComments,
		q.DeletePullRequestReviews,
		q.DeletePullRequestComments,
		q.DeletePullRequest,
	} {
		if err := del(ctx, number); err != nil {
			return fmt.Errorf("failed to delete pull request #%d: %w", number, err)
		}
	}

	return tx.Commit()
}

// syncPullRequest retrieves a pull request, and its comments and reviews, from GitHub and stores them in the database
func syncPullRequest(ctx context.Context, queries *db.Queries, clientPool *github.ClientPool, number int64) error {
	clientPair := clientPool.GetNextAvailableClient(ctx)
	p, comments, reviews, reviewComments, err := github.RetrievePullRequestAndComments(ctx, clientPair.RestClient, clientPair.GqlClient, "renovatebot", "renovate", number)
	if err != nil {
		return fmt.Errorf("failed to retrieve pull request #%d: %w", number, err)
	}

	err = queries.InsertPullRequest(ctx, p)
	if err != nil {
		return fmt.Errorf("failed to insert pull request #%d: %w", number, err)
	}

	for _, comment := range comments {
		err = queries.InsertPullRequestComment(ctx, comment)
		if err != nil {
			return fmt.Errorf("failed to insert comment for pull request #%d: %w", number, err)
		}
	}

	for _, review := range reviews {
		err = queries.InsertPullRequestReview(ctx, review)
		if err != nil {
			return fmt.Errorf("failed to insert review for pull request #%d: %w", number, err)
		}
	}

	for _, reviewComment := range reviewComments {
		err = queries.InsertPullRequestReviewComment(ctx, reviewComment)
		if err != nil {
			return fmt.Errorf("failed to insert review comment for pull request #%d: %w", number, err)
		}
	}

	return nil
}

// syncDiscussion retrieves a discussion, and its comments, from GitHub and stores them in the database
func syncDiscussion(ctx context.Context, queries *db.Queries, clientPool *github.ClientPool, number int64) error {
	clientPair := clientPool.GetNextAvailableClient(ctx)
	d, comments, err := github.RetrieveDiscussionAndComments(ctx, clientPair.RestClient, clientPair.GqlClient, "renovatebot", "renovate", number)
	if err != nil {
		return fmt.Errorf("failed to retrieve discussion and comments for #%d: %w", number, err)
	}

	err = queries.InsertDiscussion(ctx, d)
	if err != nil {
		return fmt.Errorf("failed to insert discussion #%d: %w", number, err)
	}

	for _, comment := range comments {
		err = queries.InsertDiscussionComment(ctx, comment)
		if err != nil {
			return fmt.Errorf("failed to insert comment for discussion #%d: %w", number, err)
		}
	}

	return nil
}

// syncIssue retrieves an issue, and its comments, from GitHub and stores them in the database
func syncIssue(ctx context.Context, queries *db.Queries, clientPool *github.ClientPool, number int64) error {
	clientPair := clientPool.GetNextAvailableClient(ctx)
	i, comments, err := github.RetrieveIssueAndComments(ctx, clientPair.RestClient, clientPair.GqlClient, "renovatebot", "renovate", number)
	if err != nil {
		return fmt.Errorf("failed to retrieve issue and comments for #%d: %w", number, err)
	}

	err = queries.InsertIssue(ctx, i)
	if err != nil {
		return fmt.Errorf("failed to insert issue #%d: %w", number, err)
	}

	for _, comment := range comments {
		err = queries.InsertIssueComment(ctx, comment)
		if err != nil {
			return fmt.Errorf("failed to insert comment for issue #%d: %w", number, err)
		}
	}

	return nil
}
