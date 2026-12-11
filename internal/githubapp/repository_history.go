package githubapp

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"goodkind.io/pr-review-agent/internal/domain"
)

const defaultLocalCommitLimit = 500

// ListLocalCommits walks cached Git history from head back to merge base.
//
// Commits return newest-first up to limit, defaulting to 500 when limit is
// non-positive, without calling the GitHub REST commits endpoint.
//
// Example:
//
//	commits, err := client.ListLocalCommits(
//		ctx,
//		installationID,
//		repo,
//		base,
//		head,
//		500,
//	)
func (client *Client) ListLocalCommits(
	ctx context.Context,
	installationID int64,
	repo domain.Repository,
	base domain.HeadSHA,
	head domain.HeadSHA,
	limit int,
) ([]PullRequestCommit, error) {
	_, err := client.repositorySnapshotScope(ctx, installationID, repo)
	if err != nil {
		return nil, err
	}

	baseHash, err := immutableGitHash(base)
	if err != nil {
		return nil, repositoryAccessError("ListLocalCommits", err)
	}

	headHash, err := immutableGitHash(head)
	if err != nil {
		return nil, repositoryAccessError("ListLocalCommits", err)
	}

	if limit <= 0 {
		limit = defaultLocalCommitLimit
	}

	key := repositoryCacheKey{installationID: installationID, repository: repo}
	cache := client.repositories

	err = cache.lock(ctx)
	if err != nil {
		return nil, repositoryAccessError("ListLocalCommits", err)
	}

	defer cache.unlock()

	entry, err := cache.open(key)
	if err != nil {
		return nil, repositoryAccessError("ListLocalCommits", err)
	}

	mergeBase, err := client.repositoryMergeBase(ctx, key, entry, baseHash, headHash)
	if err != nil {
		return nil, repositoryAccessError("ListLocalCommits", err)
	}

	excluded, err := localAncestorSet(ctx, entry, []plumbing.Hash{mergeBase.Hash, baseHash})
	if err != nil {
		return nil, err
	}

	if excluded[headHash] {
		return []PullRequestCommit{}, nil
	}

	headCommit, err := client.fetchRepositoryCommit(ctx, key, entry, headHash)
	if err != nil {
		return nil, repositoryAccessError("ListLocalCommits", err)
	}

	return client.collectLocalCommits(ctx, key, entry, headCommit, excluded, limit)
}

func localAncestorSet(
	ctx context.Context,
	entry *cachedRepository,
	roots []plumbing.Hash,
) (map[plumbing.Hash]bool, error) {
	pending := slices.Clone(roots)
	visited := make(map[plumbing.Hash]bool, len(roots))

	for len(pending) > 0 {
		contextError := ctx.Err()
		if contextError != nil {
			return nil, repositoryAccessError("walk local Git ancestors", contextError)
		}

		hash := pending[0]
		pending = pending[1:]

		if visited[hash] {
			continue
		}

		visited[hash] = true
		if len(visited) > maximumSnapshotEntries {
			return nil, errRepositoryAncestryLimit
		}

		commit, err := object.GetCommit(entry.repository, hash)
		if errors.Is(err, plumbing.ErrObjectNotFound) {
			continue
		}

		if err != nil {
			return nil, repositoryAccessError("walk local Git ancestors", err)
		}

		pending = append(pending, commit.ParentHashes...)
	}

	return visited, nil
}

func (client *Client) collectLocalCommits(
	ctx context.Context,
	key repositoryCacheKey,
	entry *cachedRepository,
	headCommit *object.Commit,
	excluded map[plumbing.Hash]bool,
	limit int,
) ([]PullRequestCommit, error) {
	pending := []*object.Commit{headCommit}
	visited := map[plumbing.Hash]bool{headCommit.Hash: true}
	commits := make([]PullRequestCommit, 0)

	for len(pending) > 0 && len(commits) < limit {
		contextError := ctx.Err()
		if contextError != nil {
			return nil, repositoryAccessError("collect local Git commits", contextError)
		}

		selectedIndex := latestCommitIndex(pending)
		current := pending[selectedIndex]
		pending = slices.Delete(pending, selectedIndex, selectedIndex+1)

		commits = append(
			commits,
			PullRequestCommit{
				SHA:     domain.HeadSHA(current.Hash.String()),
				Message: current.Message,
			},
		)

		if len(commits) >= limit {
			break
		}

		for _, parentHash := range current.ParentHashes {
			if excluded[parentHash] || visited[parentHash] {
				continue
			}

			parentCommit, err := client.fetchRepositoryCommit(ctx, key, entry, parentHash)
			if err != nil {
				return nil, repositoryAccessError("collect local Git commits", err)
			}

			visited[parentHash] = true
			pending = append(pending, parentCommit)
		}
	}

	return commits, nil
}

func latestCommitIndex(commits []*object.Commit) int {
	selectedIndex := 0

	for index := 1; index < len(commits); index++ {
		if commits[index].Committer.When.After(commits[selectedIndex].Committer.When) {
			selectedIndex = index
		}
	}

	return selectedIndex
}

func (client *Client) selectRepositoryMergeBase(
	ctx context.Context,
	key repositoryCacheKey,
	entry *cachedRepository,
	base plumbing.Hash,
	head plumbing.Hash,
) (*object.Commit, error) {
	roots := []plumbing.Hash{base, head}
	depth := initialAncestryDepth

	for {
		missing, err := missingCompleteAncestors(ctx, entry, roots)
		if err != nil {
			return nil, err
		}

		if len(missing) == 0 {
			break
		}

		err = client.fetchRepositoryAncestry(ctx, key, entry, missing, depth)
		if err != nil {
			return nil, err
		}

		depth = min(depth*ancestryDepthMultiplier, maximumSnapshotEntries)
	}

	baseCommit, err := object.GetCommit(entry.repository, base)
	if err != nil {
		return nil, repositoryAccessError("read comparison base commit", err)
	}

	headCommit, err := object.GetCommit(entry.repository, head)
	if err != nil {
		return nil, repositoryAccessError("read comparison head commit", err)
	}

	bestBases, err := baseCommit.MergeBase(headCommit)
	if err != nil {
		return nil, repositoryAccessError("compute Git merge bases", err)
	}

	if len(bestBases) == 0 {
		return nil, newAPIError(
			http.StatusUnprocessableEntity,
			"Git revisions do not share an ancestor",
		)
	}

	slices.SortFunc(
		bestBases,
		func(left *object.Commit, right *object.Commit) int {
			return bytes.Compare(left.Hash[:], right.Hash[:])
		},
	)

	return bestBases[0], nil
}

func missingCompleteAncestors(
	ctx context.Context,
	entry *cachedRepository,
	roots []plumbing.Hash,
) ([]plumbing.Hash, error) {
	pending := slices.Clone(roots)
	visited := make(map[plumbing.Hash]bool)
	missing := make([]plumbing.Hash, 0)

	for len(pending) > 0 {
		contextError := ctx.Err()
		if contextError != nil {
			return nil, repositoryAccessError("read Git ancestry", contextError)
		}

		hash := pending[0]
		pending = pending[1:]

		if visited[hash] {
			continue
		}

		visited[hash] = true
		if len(visited) > maximumSnapshotEntries {
			return nil, errRepositoryAncestryLimit
		}

		commit, err := object.GetCommit(entry.repository, hash)
		if errors.Is(err, plumbing.ErrObjectNotFound) {
			missing = append(missing, hash)

			continue
		}

		if err != nil {
			return nil, repositoryAccessError("read Git ancestry", err)
		}

		pending = append(pending, commit.ParentHashes...)
	}

	return missing, nil
}
