package githubapp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	udiff "github.com/aymanbagabas/go-udiff"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"

	"goodkind.io/pr-review-agent/internal/domain"
)

// FileStatusRemoved is the changed file status reported for deleted paths.
const FileStatusRemoved = "removed"

const (
	repositoryPatchBaseLabel = "base"
	repositoryPatchHeadLabel = "head"
	repositoryBinaryPatch    = "Binary files base and head differ\n"
	repositoryBinaryStatus   = "binary"
)

// CompareTrees computes local changes between base and head from Git cache.
//
// The comparison reads directly from the local go-git object store and does
// not enforce the GitHub REST 300-file comparison cap.
//
// Example:
//
//	comparison, err := client.CompareTrees(
//		ctx,
//		installationID,
//		repo,
//		base,
//		head,
//	)
//	if err != nil {
//		return err
//	}
//	_ = comparison.Files
func (client *Client) CompareTrees(
	ctx context.Context,
	installationID int64,
	repo domain.Repository,
	base domain.HeadSHA,
	head domain.HeadSHA,
) (Comparison, error) {
	_, err := client.repositorySnapshotScope(ctx, installationID, repo)
	if err != nil {
		return Comparison{}, err
	}

	return client.compareRepositoryCommits(ctx, installationID, repo, base, head, "")
}

func (client *Client) compareRepositoryCommits(
	ctx context.Context,
	installationID int64,
	repo domain.Repository,
	base domain.HeadSHA,
	head domain.HeadSHA,
	previous domain.HeadSHA,
) (Comparison, error) {
	var err error

	baseHash, err := immutableGitHash(base)
	if err != nil {
		return Comparison{}, repositoryAccessError("compareRepositoryCommits", err)
	}

	headHash, err := immutableGitHash(head)
	if err != nil {
		return Comparison{}, repositoryAccessError("compareRepositoryCommits", err)
	}

	key := repositoryCacheKey{installationID: installationID, repository: repo}

	cache := client.repositories

	err = cache.lock(ctx)
	if err != nil {
		return Comparison{}, repositoryAccessError("compareRepositoryCommits", err)
	}
	defer cache.unlock()

	entry, err := cache.open(key)
	if err != nil {
		return Comparison{}, repositoryAccessError("compareRepositoryCommits", err)
	}

	mergeBase, err := client.repositoryMergeBase(ctx, key, entry, baseHash, headHash)
	if err != nil {
		return Comparison{}, repositoryAccessError("compareRepositoryCommits", err)
	}

	if previous != "" {
		mergeBase, err = client.incrementalRepositoryBase(ctx, key, entry, previous, headHash)
		if err != nil {
			return Comparison{}, err
		}
	}

	baseTree, err := mergeBase.Tree()
	if err != nil {
		return Comparison{}, repositoryAccessError("compareRepositoryCommits", err)
	}

	headCommit, err := client.fetchRepositoryCommit(ctx, key, entry, headHash)
	if err != nil {
		return Comparison{}, repositoryAccessError("compareRepositoryCommits", err)
	}

	headTree, err := headCommit.Tree()
	if err != nil {
		return Comparison{}, repositoryAccessError("compareRepositoryCommits", err)
	}

	err = boundRepositoryTrees(ctx, baseTree, headTree)
	if err != nil {
		return Comparison{}, err
	}

	rawOptions := *object.DefaultDiffTreeOptions
	rawOptions.DetectRenames = false

	rawChanges, err := object.DiffTreeWithOptions(ctx, baseTree, headTree, &rawOptions)
	if err != nil {
		return Comparison{}, repositoryAccessError("compareRepositoryCommits", err)
	}

	neededBlobs := collectChangedBlobHashes(rawChanges)
	if err := client.fetchRepositoryBlobs(ctx, key, entry, neededBlobs); err != nil {
		return Comparison{}, repositoryAccessError("compareRepositoryCommits", err)
	}

	changes, err := object.DiffTreeWithOptions(
		ctx,
		baseTree,
		headTree,
		object.DefaultDiffTreeOptions,
	)
	if err != nil {
		return Comparison{}, repositoryAccessError("compareRepositoryCommits", err)
	}

	return collectRepositoryChanges(ctx, domain.HeadSHA(mergeBase.Hash.String()), head, changes)
}

func collectChangedBlobHashes(changes object.Changes) []plumbing.Hash {
	hashes := make([]plumbing.Hash, 0, len(changes))

	for _, change := range changes {
		for _, entry := range []object.ChangeEntry{change.From, change.To} {
			mode := entry.TreeEntry.Mode
			if mode == filemode.Regular || mode == filemode.Deprecated ||
				mode == filemode.Executable || mode == filemode.Symlink {
				if !entry.TreeEntry.Hash.IsZero() {
					hashes = append(hashes, entry.TreeEntry.Hash)
				}
			}
		}
	}

	return hashes
}

func collectRepositoryChanges(
	ctx context.Context,
	base domain.HeadSHA,
	head domain.HeadSHA,
	changes object.Changes,
) (Comparison, error) {
	comparison := Comparison{
		MergeBase: base,
		Files:     make([]ChangedFile, 0, len(changes)),
	}
	for _, change := range changes {
		if err := ctx.Err(); err != nil {
			return Comparison{}, repositoryAccessError("compareRepositoryCommits", err)
		}

		file, err := localChangedFile(change)
		if err != nil {
			return Comparison{}, repositoryAccessError("compareRepositoryCommits", err)
		}

		if file.Oversized != nil {
			file.Oversized.Base = comparison.MergeBase
			file.Oversized.Head = head
			file.Oversized.PreviousPath = file.PreviousPath
		}

		comparison.Files = append(comparison.Files, file)
	}

	return comparison, nil
}

const (
	initialAncestryDepth    = 16
	ancestryDepthMultiplier = 4
)

type ancestryState struct {
	colors uint8
	stale  bool
}

func (client *Client) repositoryMergeBase(
	ctx context.Context,
	key repositoryCacheKey,
	entry *cachedRepository,
	base plumbing.Hash,
	head plumbing.Hash,
) (*object.Commit, error) {
	bases, err := client.repositoryMergeBases(ctx, key, entry, base, head)
	if err != nil {
		return nil, err
	}

	return bases[0], nil
}

func (client *Client) repositoryMergeBases(
	ctx context.Context,
	key repositoryCacheKey,
	entry *cachedRepository,
	base plumbing.Hash,
	head plumbing.Hash,
) ([]*object.Commit, error) {
	var err error

	const (
		baseColor  uint8 = 1
		headColor  uint8 = 2
		bothColors       = baseColor | headColor
	)

	states := map[plumbing.Hash]ancestryState{base: {colors: baseColor, stale: false}}
	headState := states[head]
	headState.colors |= headColor
	states[head] = headState
	queue := []plumbing.Hash{base, head}
	depth := 1

	for len(queue) > 0 {
		err = ctx.Err()
		if err != nil {
			return nil, repositoryAccessError("repositoryMergeBase", err)
		}

		hash := queue[0]
		queue = queue[1:]
		state := states[hash]

		commit, nextDepth, loadErr := client.loadAncestryCommit(
			ctx,
			key,
			entry,
			hash,
			queue,
			states,
			depth,
		)
		if loadErr != nil {
			return nil, loadErr
		}

		depth = nextDepth

		if commit == nil {
			continue
		}

		if len(states) > maximumSnapshotEntries {
			return nil, errRepositoryAncestryLimit
		}

		for _, parent := range commit.ParentHashes {
			before := states[parent]

			after := before
			if state.stale || state.colors == bothColors {
				after.stale = true
			} else {
				after.colors |= state.colors
			}

			if before != after {
				states[parent] = after
				queue = append(queue, parent)
			}
		}
	}

	candidates := make([]plumbing.Hash, 0, len(states))

	for hash, state := range states {
		if state.colors != bothColors || state.stale {
			continue
		}

		candidates = append(candidates, hash)
	}

	if len(candidates) == 0 {
		return nil, newAPIError(
			http.StatusUnprocessableEntity,
			"Git revisions do not share an ancestor",
		)
	}

	if len(candidates) == 1 {
		commit, fetchErr := client.fetchRepositoryCommit(ctx, key, entry, candidates[0])
		if fetchErr != nil {
			return nil, fetchErr
		}

		return []*object.Commit{commit}, nil
	}

	return client.selectRepositoryMergeBases(ctx, key, entry, base, head)
}

func localChangedFile(change *object.Change) (ChangedFile, error) {
	var err error

	file := ChangedFile{
		Path:              change.To.Name,
		Status:            "modified",
		PatchPresent:      true,
		ChangeCountsKnown: true,
		PreviousPath:      "",
		Oversized:         nil,
		Patch:             "",
		Additions:         0,
		Deletions:         0,
	}
	switch {
	case change.From.Name == "":
		file.Status = "added"
	case change.To.Name == "":
		file.Status, file.Path = FileStatusRemoved, change.From.Name
	case change.From.Name != change.To.Name:
		file.Status, file.PreviousPath = "renamed", change.From.Name
	}

	err = validateSnapshotPath(file.Path)
	if err != nil {
		return ChangedFile{}, repositoryAccessError("localChangedFile", err)
	}

	oversized, err := describeOversizedChange(change)
	if err != nil {
		return ChangedFile{}, repositoryAccessError("describe oversized change", err)
	}

	file.Oversized = oversized

	for _, entry := range []object.ChangeEntry{change.From, change.To} {
		binary, probeError := localChangeIsBinary(entry)
		if probeError != nil {
			return ChangedFile{}, probeError
		}

		if binary {
			file.Status, file.Patch = repositoryBinaryStatus, repositoryBinaryPatch

			return file, nil
		}
	}

	if oversized != nil {
		file.PatchPresent = false
		file.ChangeCountsKnown = false

		return file, nil
	}

	previous, err := localChangeContent(change.From)
	if err != nil {
		return ChangedFile{}, repositoryAccessError("localChangedFile", err)
	}

	current, err := localChangeContent(change.To)
	if err != nil {
		return ChangedFile{}, repositoryAccessError("localChangedFile", err)
	}

	previousIsText := utf8.ValidString(previous) && !strings.ContainsRune(previous, '\x00')

	currentIsText := utf8.ValidString(current) && !strings.ContainsRune(current, '\x00')
	if !previousIsText || !currentIsText {
		file.Status, file.Patch = repositoryBinaryStatus, repositoryBinaryPatch

		return file, nil
	}

	return renderRepositoryPatch(file, previous, udiff.Lines(previous, current))
}

func renderRepositoryPatch(
	file ChangedFile,
	previous string,
	edits []udiff.Edit,
) (ChangedFile, error) {
	patch, err := udiff.ToUnified(
		repositoryPatchBaseLabel,
		repositoryPatchHeadLabel,
		previous,
		edits,
		udiff.DefaultContextLines,
	)
	if err != nil {
		return ChangedFile{}, repositoryAccessError("localChangedFile", err)
	}

	return summarizeRepositoryPatch(file, patch), nil
}

func summarizeRepositoryPatch(file ChangedFile, patch string) ChangedFile {
	file.Patch = patch
	inHunk := false

	for line := range strings.SplitSeq(patch, "\n") {
		if strings.HasPrefix(line, "@@ ") {
			inHunk = true

			continue
		}

		if !inHunk {
			continue
		}

		if strings.HasPrefix(line, "+") {
			file.Additions++
		}

		if strings.HasPrefix(line, "-") {
			file.Deletions++
		}
	}

	return file
}

func localChangeContent(entry object.ChangeEntry) (string, error) {
	if entry.Name == "" {
		return "", nil
	}

	if entry.TreeEntry.Mode == filemode.Submodule {
		return "Subproject commit " + entry.TreeEntry.Hash.String() + "\n", nil
	}

	file, err := entry.Tree.TreeEntryFile(&entry.TreeEntry)
	if err != nil {
		return "", repositoryAccessError("localChangeContent", err)
	}

	if file.Size > maxResponseBytes {
		return "", errRepositoryContentLimit
	}

	reader, err := file.Reader()
	if err != nil {
		return "", repositoryAccessError("localChangeContent", err)
	}

	defer func() { _ = reader.Close() }()

	data, err := io.ReadAll(io.LimitReader(reader, maxResponseBytes+1))
	if err != nil {
		return "", repositoryAccessError("localChangeContent", err)
	}

	if len(data) > maxResponseBytes {
		return "", errRepositoryContentLimit
	}

	return string(data), nil
}

func missingRepositoryAncestors(
	entry *cachedRepository,
	states map[plumbing.Hash]ancestryState,
	hash plumbing.Hash,
	queue []plumbing.Hash,
) ([]plumbing.Hash, error) {
	var err error

	missing := []plumbing.Hash{hash}

	seen := map[plumbing.Hash]bool{hash: true}

	for _, pending := range queue {
		if seen[pending] || states[pending].stale {
			continue
		}

		_, err = object.GetCommit(entry.repository, pending)
		if errors.Is(err, plumbing.ErrObjectNotFound) {
			missing = append(missing, pending)
			seen[pending] = true
		} else if err != nil {
			return nil, repositoryAccessError("repositoryMergeBase", err)
		}
	}

	return missing, nil
}

func (client *Client) loadAncestryCommit(
	ctx context.Context,
	key repositoryCacheKey,
	entry *cachedRepository,
	hash plumbing.Hash,
	queue []plumbing.Hash,
	states map[plumbing.Hash]ancestryState,
	depth int,
) (*object.Commit, int, error) {
	commit, err := object.GetCommit(entry.repository, hash)
	if states[hash].stale && errors.Is(err, plumbing.ErrObjectNotFound) {
		return nil, depth, nil
	}

	if err == nil {
		return commit, depth, nil
	}

	if !errors.Is(err, plumbing.ErrObjectNotFound) {
		return nil, depth, repositoryAccessError("load Git ancestry", err)
	}

	missing, err := missingRepositoryAncestors(entry, states, hash, queue)
	if err != nil {
		return nil, depth, err
	}

	err = client.fetchRepositoryAncestry(ctx, key, entry, missing, depth)
	if err != nil {
		return nil, depth, err
	}

	if depth == 1 {
		depth = initialAncestryDepth
	} else {
		depth = min(depth*ancestryDepthMultiplier, maximumSnapshotEntries)
	}

	commit, err = object.GetCommit(entry.repository, hash)
	if err != nil {
		return nil, depth, repositoryAccessError("load fetched Git ancestry", err)
	}

	return commit, depth, nil
}
