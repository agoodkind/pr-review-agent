package githubapp

import (
	"context"
	"errors"
	"strings"

	"goodkind.io/pr-review-agent/internal/domain"
)

// SnapshotDiffSource reads pinned comparisons, local commits, and files.
type SnapshotDiffSource interface {
	CompareTrees(
		ctx context.Context,
		installationID int64,
		repo domain.Repository,
		base domain.HeadSHA,
		head domain.HeadSHA,
	) (Comparison, error)
	ListLocalCommits(
		ctx context.Context,
		installationID int64,
		repo domain.Repository,
		base domain.HeadSHA,
		head domain.HeadSHA,
		limit int,
	) ([]PullRequestCommit, error)
	ReadFileAtRef(
		ctx context.Context,
		installationID int64,
		repo domain.Repository,
		filePath string,
		ref domain.HeadSHA,
	) (FileContent, error)
}

var _ SnapshotDiffSource = (*Client)(nil)

// ReadFileAtRef loads pinned file bytes and metadata at any commit SHA.
//
// The client validates the path and commit SHA and reads from the pinned
// repository snapshot cache without making content API requests.
//
// Example:
//
//	content, err := client.ReadFileAtRef(
//		ctx,
//		installationID,
//		repo,
//		"main.go",
//		mergeBase,
//	)
//	if err != nil {
//		return err
//	}
//	_ = content.Data
func (client *Client) ReadFileAtRef(
	ctx context.Context,
	installationID int64,
	repo domain.Repository,
	filePath string,
	ref domain.HeadSHA,
) (FileContent, error) {
	return client.GetFileContent(ctx, installationID, repo, filePath, ref)
}

// SearchRepository finds literal matches in the reviewed snapshot.
//
// The client requires an active snapshot and rejects empty or multiline
// queries.
//
// For example:
//
//	matches, err := client.SearchRepository(
//		ctx,
//		installationID,
//		repo,
//		"OpenRoot",
//	)
//	if err != nil {
//		return err
//	}
//	fmt.Println(matches) // ["internal/githubapp/snapshot_git.go"]
func (client *Client) SearchRepository(
	ctx context.Context,
	installationID int64,
	repo domain.Repository,
	query string,
) ([]string, error) {
	if strings.TrimSpace(query) == "" || strings.ContainsAny(query, "\r\n\x00") {
		return nil, errors.New("repository search requires a nonempty literal query")
	}

	scope, err := client.repositorySnapshotScope(ctx, installationID, repo)
	if err != nil {
		return nil, err
	}

	if scope == nil {
		return nil, errors.New("repository search requires an active repository snapshot scope")
	}

	return scope.search(ctx, query)
}
