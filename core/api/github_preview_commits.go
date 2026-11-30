package main

import (
	"context"
	"errors"
	"strings"
	"time"
)

// pullRequestContainsCommit verifies membership in the observed version of
// the PR. Start with its newest commits so a recent selection takes one read.
func (c *AppClient) pullRequestContainsCommit(ctx context.Context, ref PreviewRef, expectedHead string, approvedAt time.Time) (bool, error) {
	owner, repo, ok := splitRepo(ref.Repo)
	if !ok || ref.PR <= 0 {
		return false, errors.New("invalid pull request")
	}
	const query = `query($owner: String!, $repo: String!, $number: Int!, $before: String) {
		repository(owner: $owner, name: $repo) {
			pullRequest(number: $number) {
				state headRefOid headRepository { nameWithOwner }
				timelineItems(last: 1, itemTypes: [CLOSED_EVENT, REOPENED_EVENT]) {
					nodes { ... on ClosedEvent { createdAt } ... on ReopenedEvent { createdAt } }
				}
				commits(last: 100, before: $before) {
					nodes { commit { oid } }
					pageInfo { hasPreviousPage startCursor }
				}
			}
		}
	}`
	var before *string
	for {
		var data struct {
			Repository struct {
				PullRequest *struct {
					State, HeadRefOid string
					HeadRepository    struct{ NameWithOwner string }
					TimelineItems     *pullRequestTimeline
					Commits           *struct {
						Nodes    []struct{ Commit struct{ OID string } }
						PageInfo *struct {
							HasPreviousPage bool
							StartCursor     string
						}
					}
				}
			}
		}
		variables := map[string]any{"owner": owner, "repo": repo, "number": ref.PR, "before": before}
		if err := c.queryGraphQL(ctx, ref.InstallationID, query, variables, &data); err != nil {
			return false, err
		}
		pr := data.Repository.PullRequest
		if pr == nil || pr.Commits == nil || pr.Commits.Nodes == nil || pr.Commits.PageInfo == nil {
			return false, errors.New("GitHub returned an incomplete list of PR commits")
		}
		if pr.State != "OPEN" || pr.HeadRefOid != expectedHead || !strings.EqualFold(pr.HeadRepository.NameWithOwner, ref.Repo) {
			return false, errStaleOwnerApproval
		}
		if !approvedAt.IsZero() {
			if err := pr.TimelineItems.checkApproval(approvedAt); err != nil {
				return false, err
			}
		}
		for _, node := range pr.Commits.Nodes {
			if node.Commit.OID == ref.SHA {
				return true, nil
			}
		}
		page := pr.Commits.PageInfo
		if !page.HasPreviousPage {
			return false, nil
		}
		if page.StartCursor == "" || (before != nil && page.StartCursor == *before) {
			return false, errors.New("GitHub returned an invalid PR commit cursor")
		}
		before = &page.StartCursor
	}
}
