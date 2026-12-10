package githubapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"unicode/utf8"

	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"

	"goodkind.io/pr-review-agent/internal/domain"
)

const (
	maximumOversizedBlobBytes    = 32 * 1024 * 1024
	maximumOversizedPreviewBytes = 4 * 1024
)

// ErrOversizedDiffLimit identifies a file beyond the bounded large diff path.
var ErrOversizedDiffLimit = errors.New("file exceeds the large comparison byte or line limit")

var errOversizedBlobChanged = errors.New("oversized file does not match its pinned blob")

// ChangedBlob describes one side of a Git file change.
type ChangedBlob struct {
	ID    string
	Bytes int64
}

// OversizedChange identifies a file whose diff waits for scope assessment.
type OversizedChange struct {
	Base         domain.HeadSHA
	Head         domain.HeadSHA
	PreviousPath string
	Before       ChangedBlob
	After        ChangedBlob
}

func describeOversizedChange(change *object.Change) (*OversizedChange, error) {
	before, err := describeChangedBlob(change.From)
	if err != nil {
		return nil, err
	}

	after, err := describeChangedBlob(change.To)
	if err != nil {
		return nil, err
	}

	if before.Bytes <= maxResponseBytes && after.Bytes <= maxResponseBytes {
		return nil, nil
	}

	return &OversizedChange{Base: "", Head: "", PreviousPath: "", Before: before, After: after}, nil
}

func describeChangedBlob(entry object.ChangeEntry) (ChangedBlob, error) {
	var empty ChangedBlob

	if entry.Name == "" || entry.TreeEntry.Mode == filemode.Submodule {
		return empty, nil
	}

	size, err := entry.Tree.Size(entry.TreeEntry.Name)
	if err != nil {
		return empty, repositoryAccessError("read changed Git blob size", err)
	}

	return ChangedBlob{ID: entry.TreeEntry.Hash.String(), Bytes: size}, nil
}

// ReadOversizedPreview reads a bounded prefix from the pinned Git revision.
//
// A removed file uses the base revision.
//
// Example
//
//	preview, err := client.ReadOversizedPreview(ctx, ref, change, limit)
//	if err != nil {
//		return err
//	}
//	fmt.Println(len(preview))
func (client *Client) ReadOversizedPreview(
	ctx context.Context,
	ref domain.PullRequestRef,
	change ChangedFile,
	maximumBytes int,
) (string, error) {
	var preview string

	err := client.withOversizedBlobs(
		ctx,
		ref,
		change,
		func(before, after *object.File) error {
			file := after
			if file == nil {
				file = before
			}

			limit := min(maximumBytes, maximumOversizedPreviewBytes)
			content, err := readOversizedBlob(file, int64(limit))
			if err != nil {
				return err
			}

			if file != nil && file.Size > int64(len(content)) {
				for removed := 0; len(
					content,
				) > 0 && removed < utf8.UTFMax-1 && !utf8.ValidString(content); removed++ {
					content = content[:len(content)-1]
				}
			}

			if blobText(content) {
				preview = content
			}

			return nil
		},
	)

	return preview, err
}

// ReadOversizedDiff computes a patch after assessment requests review.
//
// Both full blobs stay inside the Git reader.
//
// Example
//
//	patch, err := client.ReadOversizedDiff(ctx, ref, change)
//	if err != nil {
//		return err
//	}
//	fmt.Println(patch.Patch)
func (client *Client) ReadOversizedDiff(
	ctx context.Context,
	ref domain.PullRequestRef,
	change ChangedFile,
) (ChangedFile, error) {
	metadata := change.Oversized
	if metadata == nil {
		return ChangedFile{}, errOversizedBlobChanged
	}

	if metadata.Before.Bytes > maximumOversizedBlobBytes ||
		metadata.After.Bytes > maximumOversizedBlobBytes {
		return ChangedFile{}, ErrOversizedDiffLimit
	}

	var patch ChangedFile

	err := client.withOversizedBlobs(
		ctx,
		ref,
		change,
		func(before, after *object.File) error {
			previous, err := readOversizedBlob(before, maximumOversizedBlobBytes)
			if err != nil {
				return err
			}

			current, err := readOversizedBlob(after, maximumOversizedBlobBytes)
			if err != nil {
				return err
			}

			if !blobText(previous) || !blobText(current) {
				change.Status = repositoryBinaryStatus
				change.Patch = repositoryBinaryPatch
				change.PatchPresent = true
				patch = change

				return nil
			}

			edits, err := oversizedLineEdits(ctx, previous, current)
			if err != nil {
				return err
			}

			change.PatchPresent = true
			change.ChangeCountsKnown = true
			patch, err = renderOversizedPatch(change, previous, current, edits)

			return err
		},
	)

	return patch, err
}

func blobText(content string) bool {
	return utf8.ValidString(content) && !strings.ContainsRune(content, 0)
}

func readOversizedBlob(file *object.File, maximumBytes int64) (string, error) {
	if file == nil {
		return "", nil
	}

	reader, err := file.Reader()
	if err != nil {
		return "", repositoryAccessError("open oversized blob", err)
	}

	defer func() { _ = reader.Close() }()

	content, err := io.ReadAll(io.LimitReader(reader, maximumBytes))
	if err != nil {
		return "", repositoryAccessError("read bounded oversized blob", err)
	}

	if int64(len(content)) != min(file.Size, maximumBytes) {
		return "", errRepositoryBlobSize
	}

	return string(content), nil
}

func (client *Client) withOversizedBlobs(
	ctx context.Context,
	ref domain.PullRequestRef,
	change ChangedFile,
	read func(before, after *object.File) error,
) error {
	metadata := change.Oversized
	if metadata == nil || metadata.Head != ref.Head {
		return errOversizedBlobChanged
	}

	if _, err := client.repositorySnapshotScope(
		ctx,
		ref.InstallationID,
		ref.Repository,
	); err != nil {
		return err
	}

	cache := client.repositories
	if err := cache.lock(ctx); err != nil {
		return err
	}

	defer cache.unlock()

	key := repositoryCacheKey{installationID: ref.InstallationID, repository: ref.Repository}
	entry, err := cache.open(key)
	if err != nil {
		return repositoryAccessError("open repository for oversized blob", err)
	}

	basePath := change.PreviousPath
	if basePath == "" {
		basePath = change.Path
	}

	before, err := client.pinnedOversizedBlob(
		ctx,
		key,
		entry,
		metadata.Base,
		basePath,
		metadata.Before,
	)
	if err != nil {
		return err
	}

	after, err := client.pinnedOversizedBlob(
		ctx,
		key,
		entry,
		metadata.Head,
		change.Path,
		metadata.After,
	)
	if err != nil {
		return err
	}

	return read(before, after)
}

func (client *Client) pinnedOversizedBlob(
	ctx context.Context,
	key repositoryCacheKey,
	entry *cachedRepository,
	revision domain.HeadSHA,
	filePath string,
	expected ChangedBlob,
) (*object.File, error) {
	if expected.ID == "" {
		return nil, nil
	}

	if err := validateSnapshotPath(filePath); err != nil {
		return nil, repositoryAccessError("validate oversized blob path", err)
	}

	hash, err := immutableGitHash(revision)
	if err != nil {
		return nil, repositoryAccessError("validate oversized blob revision", err)
	}

	commit, err := client.fetchRepositoryCommit(ctx, key, entry, hash)
	if err != nil {
		return nil, err
	}

	file, err := commit.File(filePath)
	if err != nil {
		return nil, repositoryAccessError("load pinned oversized blob", err)
	}

	if file.Hash.String() != expected.ID || file.Size != expected.Bytes {
		slog.WarnContext(
			ctx,
			"Verify oversized blob identity",
			"path",
			filePath,
			"err",
			errOversizedBlobChanged,
		)

		return nil, fmt.Errorf("%s: %w", filePath, errOversizedBlobChanged)
	}

	return file, nil
}
