package githubapp

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"goodkind.io/pr-review-agent/internal/domain"
)

const defaultLocalCommitLimit = 500

type commitWalkState uint8

const (
	commitWalkUnseen        commitWalkState = 0
	commitWalkInteresting   commitWalkState = 1
	commitWalkUninteresting commitWalkState = 2
)

type frontierEntry struct {
	hash     plumbing.Hash
	hopDepth int
}

type localCommitWalk struct {
	client                *Client
	key                   repositoryCacheKey
	entry                 *cachedRepository
	limit                 int
	fetchDepth            int
	pending               []frontierEntry
	state                 map[plumbing.Hash]commitWalkState
	expanded              map[plumbing.Hash]bool
	loaded                map[plumbing.Hash]*object.Commit
	emittedOrder          []plumbing.Hash
	emittedSet            map[plumbing.Hash]bool
	interestingInPending  int
	uninterestingExpanded int
}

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
//	if err != nil {
//		return err
//	}
//	_ = commits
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

	mergeBases, err := client.repositoryMergeBases(ctx, key, entry, baseHash, headHash)
	if err != nil {
		return nil, repositoryAccessError("ListLocalCommits", err)
	}

	walk := newLocalCommitWalk(client, key, entry, limit)

	for _, mergeBase := range mergeBases {
		walk.seedUninteresting(mergeBase)
	}

	if walk.state[headHash] == commitWalkUninteresting {
		return []PullRequestCommit{}, nil
	}

	walk.seedInteresting(headHash)

	return walk.run(ctx)
}

func newLocalCommitWalk(
	client *Client,
	key repositoryCacheKey,
	entry *cachedRepository,
	limit int,
) *localCommitWalk {
	return &localCommitWalk{
		client:                client,
		key:                   key,
		entry:                 entry,
		limit:                 limit,
		fetchDepth:            initialAncestryDepth,
		pending:               make([]frontierEntry, 0),
		state:                 make(map[plumbing.Hash]commitWalkState),
		expanded:              make(map[plumbing.Hash]bool),
		loaded:                make(map[plumbing.Hash]*object.Commit),
		emittedOrder:          make([]plumbing.Hash, 0),
		emittedSet:            make(map[plumbing.Hash]bool),
		interestingInPending:  0,
		uninterestingExpanded: 0,
	}
}

func (walk *localCommitWalk) seedUninteresting(commit *object.Commit) {
	if walk.state[commit.Hash] == commitWalkUninteresting {
		return
	}

	walk.state[commit.Hash] = commitWalkUninteresting
	walk.loaded[commit.Hash] = commit
	walk.pending = append(walk.pending, frontierEntry{hash: commit.Hash, hopDepth: 0})
}

func (walk *localCommitWalk) seedInteresting(hash plumbing.Hash) {
	walk.state[hash] = commitWalkInteresting
	walk.pending = append(walk.pending, frontierEntry{hash: hash, hopDepth: 0})
	walk.interestingInPending++
}

func (walk *localCommitWalk) run(ctx context.Context) ([]PullRequestCommit, error) {
	for walk.interestingInPending > 0 {
		contextError := ctx.Err()
		if contextError != nil {
			return nil, repositoryAccessError("collect local Git commits", contextError)
		}

		if err := walk.ensureFrontierLoaded(ctx); err != nil {
			return nil, err
		}

		if walk.canStopAtLimit() {
			break
		}

		selectedIndex := walk.selectNextPendingIndex()
		currentEntry := walk.pending[selectedIndex]
		walk.pending = slices.Delete(walk.pending, selectedIndex, selectedIndex+1)
		walk.expanded[currentEntry.hash] = true

		currentState := walk.state[currentEntry.hash]
		commit := walk.loaded[currentEntry.hash]

		if currentState == commitWalkUninteresting {
			walk.expandUninteresting(commit, currentEntry.hopDepth)
		} else {
			walk.interestingInPending--
			walk.expandInteresting(commit, currentEntry.hopDepth)
		}

		if len(walk.state) > maximumSnapshotEntries {
			return nil, errRepositoryAncestryLimit
		}
	}

	return walk.buildResult(), nil
}

func (walk *localCommitWalk) ensureFrontierLoaded(ctx context.Context) error {
	missing := make([]plumbing.Hash, 0)

	for _, item := range walk.pending {
		if _, ok := walk.loaded[item.hash]; ok {
			continue
		}

		commit, err := object.GetCommit(walk.entry.repository, item.hash)
		if err == nil {
			walk.loaded[item.hash] = commit

			continue
		}

		if !errors.Is(err, plumbing.ErrObjectNotFound) {
			return repositoryAccessError("load local Git commit", err)
		}

		if !slices.Contains(missing, item.hash) {
			missing = append(missing, item.hash)
		}
	}

	if len(missing) == 0 {
		return nil
	}

	err := walk.client.fetchRepositoryAncestry(ctx, walk.key, walk.entry, missing, walk.fetchDepth)
	if err != nil {
		return repositoryAccessError("fetch local Git commit frontier", err)
	}

	walk.fetchDepth = min(walk.fetchDepth*ancestryDepthMultiplier, maximumSnapshotEntries)

	for _, hash := range missing {
		commit, getErr := object.GetCommit(walk.entry.repository, hash)
		if getErr != nil {
			return repositoryAccessError("load fetched local Git commit", getErr)
		}

		walk.loaded[hash] = commit
	}

	return nil
}

func (walk *localCommitWalk) canStopAtLimit() bool {
	if len(walk.emittedSet) < walk.limit {
		return false
	}

	if walk.uninterestingExpanded >= walk.limit {
		return true
	}

	oldestEmitted, ok := walk.oldestEmittedTime()
	if !ok {
		return false
	}

	for _, item := range walk.pending {
		if walk.state[item.hash] != commitWalkUninteresting {
			continue
		}

		commit := walk.loaded[item.hash]
		if !commit.Committer.When.Before(oldestEmitted) {
			return false
		}
	}

	return true
}

func (walk *localCommitWalk) oldestEmittedTime() (time.Time, bool) {
	var (
		oldest time.Time
		found  bool
	)

	for hash := range walk.emittedSet {
		commit, ok := walk.loaded[hash]
		if !ok {
			continue
		}

		if !found || commit.Committer.When.Before(oldest) {
			oldest = commit.Committer.When
			found = true
		}
	}

	return oldest, found
}

func (walk *localCommitWalk) selectNextPendingIndex() int {
	selectedIndex := 0

	for index := 1; index < len(walk.pending); index++ {
		if walk.frontierBefore(walk.pending[index], walk.pending[selectedIndex]) {
			selectedIndex = index
		}
	}

	return selectedIndex
}

func (walk *localCommitWalk) frontierBefore(left frontierEntry, right frontierEntry) bool {
	leftTime := walk.loaded[left.hash].Committer.When
	rightTime := walk.loaded[right.hash].Committer.When

	if !leftTime.Equal(rightTime) {
		return leftTime.After(rightTime)
	}

	if left.hopDepth != right.hopDepth {
		return left.hopDepth < right.hopDepth
	}

	leftState := walk.state[left.hash]
	rightState := walk.state[right.hash]
	if leftState != rightState {
		return leftState == commitWalkUninteresting
	}

	return bytes.Compare(left.hash[:], right.hash[:]) < 0
}

func (walk *localCommitWalk) expandInteresting(commit *object.Commit, hopDepth int) {
	walk.emittedOrder = append(walk.emittedOrder, commit.Hash)
	walk.emittedSet[commit.Hash] = true

	for _, parentHash := range commit.ParentHashes {
		if walk.state[parentHash] != commitWalkUnseen {
			continue
		}

		walk.state[parentHash] = commitWalkInteresting
		walk.pending = append(
			walk.pending,
			frontierEntry{
				hash:     parentHash,
				hopDepth: hopDepth + 1,
			},
		)
		walk.interestingInPending++
	}
}

func (walk *localCommitWalk) expandUninteresting(commit *object.Commit, hopDepth int) {
	walk.uninterestingExpanded++

	for _, parentHash := range commit.ParentHashes {
		walk.markUninteresting(parentHash, hopDepth+1)
	}
}

func (walk *localCommitWalk) markUninteresting(hash plumbing.Hash, hopDepth int) {
	previous := walk.state[hash]
	if previous == commitWalkUninteresting {
		return
	}

	walk.state[hash] = commitWalkUninteresting
	if previous == commitWalkUnseen {
		walk.pending = append(walk.pending, frontierEntry{hash: hash, hopDepth: hopDepth})

		return
	}

	delete(walk.emittedSet, hash)

	if !walk.expanded[hash] {
		walk.interestingInPending--

		return
	}

	stack := []plumbing.Hash{hash}
	for len(stack) > 0 {
		currentHash := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		commit, ok := walk.loaded[currentHash]
		if !ok {
			continue
		}

		for _, parentHash := range commit.ParentHashes {
			if walk.state[parentHash] != commitWalkInteresting {
				continue
			}

			walk.state[parentHash] = commitWalkUninteresting
			delete(walk.emittedSet, parentHash)

			if !walk.expanded[parentHash] {
				walk.interestingInPending--
			} else {
				stack = append(stack, parentHash)
			}
		}
	}
}

func (walk *localCommitWalk) buildResult() []PullRequestCommit {
	commits := make([]PullRequestCommit, 0, min(len(walk.emittedSet), walk.limit))

	for _, hash := range walk.emittedOrder {
		if !walk.emittedSet[hash] {
			continue
		}

		commit := walk.loaded[hash]
		commits = append(
			commits,
			PullRequestCommit{
				SHA:     domain.HeadSHA(commit.Hash.String()),
				Message: commit.Message,
			},
		)

		if len(commits) >= walk.limit {
			break
		}
	}

	return commits
}

func (client *Client) selectRepositoryMergeBases(
	ctx context.Context,
	key repositoryCacheKey,
	entry *cachedRepository,
	base plumbing.Hash,
	head plumbing.Hash,
) ([]*object.Commit, error) {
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

	return bestBases, nil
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
