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
	var failedPullRequests []int64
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
				break
			}

			if discussions == nil {
				finished = true
				continue
			}

			if nextCursor == nil {
				finished = true
				continue
			}

			for _, discussion := range discussions {
				// TODO transaction
				if discussion.UpdatedAt.Before(lastDBUpdate) {
					finished = true
					break
				}

				// Get next available client for each discussion fetch
				clientPair = clientPool.GetNextAvailableClient(ctx)
				d, comments, err := github.RetrieveDiscussionAndComments(ctx, clientPair.RestClient, clientPair.GqlClient, "renovatebot", "renovate", discussion.Number)
				if err != nil {
					updateExistingDiscussionsTracker.IncrementWithError(1)
					logger.Error(fmt.Sprintf("Failed to retrieve discussion and comments for #%d: %v", discussion.Number, err), "err", err)
					continue
				}

				err = queries.InsertDiscussion(ctx, d)
				if err != nil {
					updateExistingDiscussionsTracker.IncrementWithError(1)
					logger.Error(fmt.Sprintf("Failed to insert discussion #%d: %v", discussion.Number, err), "err", err)
					continue
				}

				for _, comment := range comments {
					err = queries.InsertDiscussionComment(ctx, comment)
					if err != nil {
						updateExistingDiscussionsTracker.IncrementWithError(1)
						logger.Error(fmt.Sprintf("Failed to insert comment for discussion #%d: %v", discussion.Number, err), "err", err)
						continue
					}
				}

				updateExistingDiscussionsTracker.Increment(1)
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
				break
			}

			if issues == nil {
				finished = true
				continue
			}

			if nextIssueCursor == nil {
				finished = true
				continue
			}

			for _, issue := range issues {
				if issue.UpdatedAt.Before(lastDBIssueUpdate) {
					finished = true
					break
				}

				clientPair = clientPool.GetNextAvailableClient(ctx)
				i, comments, err := github.RetrieveIssueAndComments(ctx, clientPair.RestClient, clientPair.GqlClient, "renovatebot", "renovate", issue.Number)
				if err != nil {
					updateExistingIssuesTracker.IncrementWithError(1)
					logger.Error(fmt.Sprintf("Failed to retrieve issue and comments for #%d: %v", issue.Number, err), "err", err)
					continue
				}

				err = queries.InsertIssue(ctx, i)
				if err != nil {
					updateExistingIssuesTracker.IncrementWithError(1)
					logger.Error(fmt.Sprintf("Failed to insert issue #%d: %v", issue.Number, err), "err", err)
					continue
				}

				for _, comment := range comments {
					err = queries.InsertIssueComment(ctx, comment)
					if err != nil {
						updateExistingIssuesTracker.IncrementWithError(1)
						logger.Error(fmt.Sprintf("Failed to insert comment for issue #%d: %v", issue.Number, err), "err", err)
						continue
					}
				}

				updateExistingIssuesTracker.Increment(1)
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

			if nextPRCursor == nil {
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
		}
		updateExistingPRsTracker.MarkAsDone()
	}

	// a pull request that failed once is often fine on a second attempt, i.e. a transient GitHub error
	var stillFailing []int64
	for _, number := range failedPullRequests {
		if err := syncPullRequest(ctx, queries, clientPool, number); err != nil {
			logger.Error(err.Error(), "err", err)
			stillFailing = append(stillFailing, number)
		}
	}

	if listFailed || len(stillFailing) > 0 {
		logger.Error("Failed to sync all pull requests", "failedPullRequests", stillFailing, "listFailed", listFailed)
		os.Exit(1)
	}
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
