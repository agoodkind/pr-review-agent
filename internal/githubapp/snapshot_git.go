package githubapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"

	"goodkind.io/pr-review-agent/internal/domain"
)

const (
	maximumRepositoryTreeDepth = 1024
	symlinkMetadataNote        = "Symbolic link target text; the snapshot does not follow this link."
)

type codeSearchResponse struct {
	Items []struct {
		Path string `json:"path"`
	} `json:"items"`
}

func (client *Client) readPinnedTreeFile(
	ctx context.Context,
	installationID int64,
	repo domain.Repository,
	filePath string,
	ref domain.HeadSHA,
) (FileContent, error) {
	hash, err := immutableGitHash(ref)
	if err != nil {
		return FileContent{}, repositoryAccessError("readPinnedTreeFile", err)
	}

	cache := client.repositories
	if err := cache.lock(ctx); err != nil {
		return FileContent{}, repositoryAccessError("readPinnedTreeFile", err)
	}

	defer cache.unlock()

	key := repositoryCacheKey{installationID: installationID, repository: repo}

	entry, err := cache.open(key)
	if err != nil {
		return FileContent{}, repositoryAccessError("readPinnedTreeFile", err)
	}

	commit, err := client.fetchRepositoryCommit(ctx, key, entry, hash)
	if err != nil {
		return FileContent{}, repositoryAccessError("readPinnedTreeFile", err)
	}

	tree, err := commit.Tree()
	if err != nil {
		return FileContent{}, repositoryAccessError("readPinnedTreeFile", err)
	}

	treeEntry, err := tree.FindEntry(filePath)
	if errors.Is(err, object.ErrEntryNotFound) ||
		errors.Is(err, object.ErrDirectoryNotFound) ||
		errors.Is(err, object.ErrFileNotFound) {
		slog.WarnContext(ctx, "Pinned tree file not found", "path", filePath, "revision", ref)

		return FileContent{}, errors.Join(
			ErrSnapshotFileNotFound,
			newAPIError(http.StatusNotFound, ErrSnapshotFileNotFound.Error()),
		)
	}

	if err != nil {
		return FileContent{}, repositoryAccessError("readPinnedTreeFile", err)
	}

	switch treeEntry.Mode {
	case filemode.Dir:
		slog.WarnContext(ctx, "Pinned tree path is a directory", "path", filePath, "revision", ref)

		return FileContent{}, errors.Join(
			ErrSnapshotFileNotFound,
			newAPIError(http.StatusNotFound, ErrSnapshotFileNotFound.Error()),
		)
	case filemode.Submodule:
		return client.readSubmoduleTreeEntry(ctx, key, entry, tree, filePath, treeEntry.Hash)
	case filemode.Regular, filemode.Deprecated, filemode.Executable, filemode.Symlink:
		data, err := client.readPinnedBlob(ctx, key, entry, treeEntry.Hash)
		if err != nil {
			return FileContent{}, err
		}

		metadata := ""
		if treeEntry.Mode == filemode.Symlink {
			metadata = symlinkMetadataNote
		}

		return FileContent{Data: data, Metadata: metadata}, nil
	case filemode.Empty:
		return FileContent{}, errRepositoryFileMode
	default:
		return FileContent{}, errRepositoryFileMode
	}
}

func (client *Client) readSubmoduleTreeEntry(
	ctx context.Context,
	key repositoryCacheKey,
	entry *cachedRepository,
	tree *object.Tree,
	filePath string,
	submoduleHash plumbing.Hash,
) (FileContent, error) {
	content := FileContent{
		Data:     []byte("Subproject commit " + submoduleHash.String() + "\n"),
		Metadata: "",
	}

	modulesEntry, err := tree.FindEntry(".gitmodules")
	if errors.Is(err, object.ErrEntryNotFound) ||
		errors.Is(err, object.ErrDirectoryNotFound) ||
		errors.Is(err, object.ErrFileNotFound) {
		return content, nil
	}

	if err != nil {
		return FileContent{}, repositoryAccessError("read submodule metadata", err)
	}

	gitmodules, err := client.readPinnedBlob(ctx, key, entry, modulesEntry.Hash)
	if err != nil {
		return FileContent{}, repositoryAccessError("read submodule metadata", err)
	}

	metadata, err := parseSubmoduleURL(gitmodules, filePath)
	if err != nil {
		return FileContent{}, err
	}

	content.Metadata = metadata

	return content, nil
}

func (client *Client) readPinnedBlob(
	ctx context.Context,
	key repositoryCacheKey,
	entry *cachedRepository,
	blobHash plumbing.Hash,
) ([]byte, error) {
	if err := client.fetchRepositoryBlobs(ctx, key, entry, []plumbing.Hash{blobHash}); err != nil {
		return nil, repositoryAccessError("readPinnedBlob", err)
	}

	blob, err := object.GetBlob(entry.repository, blobHash)
	if err != nil {
		return nil, repositoryAccessError("readPinnedBlob", err)
	}

	if blob.Size > maxResponseBytes {
		return nil, errRepositoryContentLimit
	}

	reader, err := blob.Reader()
	if err != nil {
		return nil, repositoryAccessError("readPinnedBlob", err)
	}

	data, readErr := io.ReadAll(io.LimitReader(reader, maxResponseBytes+1))
	closeErr := reader.Close()

	if err := errors.Join(readErr, closeErr); err != nil {
		return nil, repositoryAccessError("readPinnedBlob", err)
	}

	if int64(len(data)) != blob.Size {
		return nil, errRepositoryBlobSize
	}

	return data, nil
}

func (client *Client) searchPinnedRepository(
	ctx context.Context,
	installationID int64,
	repo domain.Repository,
	head domain.HeadSHA,
	query string,
) ([]string, error) {
	hash, err := immutableGitHash(head)
	if err != nil {
		return nil, repositoryAccessError("searchPinnedRepository", err)
	}

	localMatches, localChecked, headPaths, hasOmittedBlobs, err := client.scanLocalCachedBlobs(
		ctx,
		installationID,
		repo,
		hash,
		query,
	)
	if err != nil {
		return nil, err
	}

	matchedSet := make(map[string]struct{}, len(localMatches))
	for _, filePath := range localMatches {
		matchedSet[filePath] = struct{}{}
	}

	if hasOmittedBlobs {
		apiPaths, apiErr := client.searchCodeAPI(ctx, installationID, repo, query)
		if apiErr != nil {
			slog.WarnContext(ctx, "GitHub code search API failed", "err", apiErr)

			return nil, fmt.Errorf("search repository via GitHub code search API: %w", apiErr)
		}

		for _, filePath := range apiPaths {
			if _, checkedLocally := localChecked[filePath]; checkedLocally {
				continue
			}

			if _, existsAtHead := headPaths[filePath]; !existsAtHead {
				continue
			}

			matchedSet[filePath] = struct{}{}
		}
	}

	matches := make([]string, 0, len(matchedSet))
	for filePath := range matchedSet {
		matches = append(matches, filePath)
	}

	slices.Sort(matches)

	return matches, nil
}

func (client *Client) scanLocalCachedBlobs(
	ctx context.Context,
	installationID int64,
	repo domain.Repository,
	hash plumbing.Hash,
	query string,
) ([]string, map[string]struct{}, map[string]struct{}, bool, error) {
	cache := client.repositories
	if err := cache.lock(ctx); err != nil {
		return nil, nil, nil, false, repositoryAccessError("scanLocalCachedBlobs", err)
	}

	defer cache.unlock()

	key := repositoryCacheKey{installationID: installationID, repository: repo}

	entry, err := cache.open(key)
	if err != nil {
		return nil, nil, nil, false, repositoryAccessError("scanLocalCachedBlobs", err)
	}

	commit, err := client.fetchRepositoryCommit(ctx, key, entry, hash)
	if err != nil {
		return nil, nil, nil, false, repositoryAccessError("scanLocalCachedBlobs", err)
	}

	tree, err := commit.Tree()
	if err != nil {
		return nil, nil, nil, false, repositoryAccessError("scanLocalCachedBlobs", err)
	}

	scanner := &localTreeScanner{
		needle:       []byte(query),
		entries:      0,
		matches:      nil,
		localChecked: make(map[string]struct{}),
		headPaths:    make(map[string]struct{}),
		hasOmitted:   false,
	}

	if err := scanner.walk(ctx, tree, "", 0); err != nil {
		return nil, nil, nil, false, err
	}

	return scanner.matches, scanner.localChecked, scanner.headPaths, scanner.hasOmitted, nil
}

type localTreeScanner struct {
	needle       []byte
	entries      int
	matches      []string
	localChecked map[string]struct{}
	headPaths    map[string]struct{}
	hasOmitted   bool
}

func (scanner *localTreeScanner) walk(
	ctx context.Context,
	tree *object.Tree,
	prefix string,
	depth int,
) error {
	if depth > maximumRepositoryTreeDepth {
		return errRepositoryTreeDepth
	}

	for _, entry := range tree.Entries {
		name, err := validateGitTreeEntry(ctx, entry, prefix, &scanner.entries)
		if err != nil {
			return err
		}

		switch entry.Mode {
		case filemode.Dir:
			child, err := tree.Tree(entry.Name)
			if err != nil {
				return repositoryAccessError("scanLocalCachedBlobs", err)
			}

			if err := scanner.walk(ctx, child, name+"/", depth+1); err != nil {
				return err
			}
		case filemode.Regular, filemode.Deprecated, filemode.Executable, filemode.Symlink:
			scanner.headPaths[name] = struct{}{}

			blob, err := tree.TreeEntryFile(&entry)
			if errors.Is(err, plumbing.ErrObjectNotFound) {
				scanner.hasOmitted = true

				continue
			}

			if err != nil {
				return repositoryAccessError("scanLocalCachedBlobs", err)
			}

			scanner.localChecked[name] = struct{}{}
			if blob.Size > maxResponseBytes {
				continue
			}

			matched, err := blobContainsLiteral(blob, scanner.needle)
			if err != nil {
				return repositoryAccessError("scanLocalCachedBlobs", err)
			}

			if matched {
				scanner.matches = append(scanner.matches, name)
			}
		case filemode.Submodule:
		case filemode.Empty:
			return errRepositoryFileMode
		default:
			return errRepositoryFileMode
		}
	}

	return nil
}

func blobContainsLiteral(blob *object.File, needle []byte) (bool, error) {
	reader, err := blob.Reader()
	if err != nil {
		return false, repositoryAccessError("open cached blob", err)
	}

	data, readErr := io.ReadAll(io.LimitReader(reader, maxResponseBytes+1))
	closeErr := reader.Close()

	if err := errors.Join(readErr, closeErr); err != nil {
		return false, err
	}

	return bytes.Contains(data, needle), nil
}

func (client *Client) searchCodeAPI(
	ctx context.Context,
	installationID int64,
	repo domain.Repository,
	query string,
) ([]string, error) {
	searchQuery := strconv.Quote(query) + " repo:" + repo.Owner + "/" + repo.Name
	requestPath := "/search/code?q=" + url.QueryEscape(searchQuery) + "&per_page=100"

	body, err := client.doREST(ctx, installationID, http.MethodGet, requestPath, nil)
	if err != nil {
		return nil, err
	}

	var response codeSearchResponse
	if err := json.Unmarshal(body, &response); err != nil {
		slog.WarnContext(ctx, "Decode GitHub code search response failed", "err", err)

		return nil, fmt.Errorf("decode GitHub code search response: %w", err)
	}

	paths := make([]string, 0, len(response.Items))
	for _, item := range response.Items {
		if strings.TrimSpace(item.Path) == "" {
			continue
		}

		paths = append(paths, item.Path)
	}

	return paths, nil
}

func validateGitTreeEntry(
	ctx context.Context,
	entry object.TreeEntry,
	prefix string,
	entries *int,
) (string, error) {
	err := ctx.Err()
	if err != nil {
		return "", repositoryAccessError("validateGitTreeEntry", err)
	}

	*entries++
	if *entries > maximumSnapshotEntries {
		return "", errRepositoryTreeEntries
	}

	if strings.Contains(entry.Name, "/") {
		return "", errRepositoryTreePath
	}

	name := prefix + entry.Name

	err = validateSnapshotPath(name)
	if err != nil {
		return "", repositoryAccessError("validateGitTreeEntry", err)
	}

	return name, nil
}
