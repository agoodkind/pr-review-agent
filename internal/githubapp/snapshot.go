package githubapp

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"goodkind.io/pr-review-agent/internal/domain"
)

type repositorySnapshotKey struct{}

// ErrSnapshotFileNotFound identifies a path absent from a loaded snapshot.
var ErrSnapshotFileNotFound = errors.New("file does not exist in the pinned repository snapshot")

type snapshotFileKey struct {
	ref  domain.HeadSHA
	path string
}

type repositorySnapshotScope struct {
	client         *Client
	installationID int64
	repository     domain.Repository
	head           domain.HeadSHA
	gate           chan struct{}
	files          map[snapshotFileKey]FileContent
	closed         bool
	pullRequest    *PullRequest
}

// OpenRepositorySnapshot registers private, lazy snapshots for one repository review.
func (client *Client) OpenRepositorySnapshot(
	ctx context.Context,
	installationID int64,
	repo domain.Repository,
	head domain.HeadSHA,
) (context.Context, func() error, error) {
	if _, err := domain.ParseHeadSHA(string(head)); err != nil {
		client.logger.WarnContext(ctx, "Validate repository snapshot head", "err", err)

		return nil, nil, fmt.Errorf("repository snapshot requires an immutable head: %w", err)
	}

	if installationID <= 0 || repo.Owner == "" || repo.Name == "" {
		return nil, nil, errors.New("repository snapshot requires an installation and repository")
	}

	if ctx.Value(repositorySnapshotKey{}) != nil {
		return nil, nil, errors.New("repository snapshot scope already exists")
	}

	scope := &repositorySnapshotScope{
		client:         client,
		installationID: installationID,
		repository:     repo,
		head:           head,
		gate:           make(chan struct{}, 1),
		files:          make(map[snapshotFileKey]FileContent),
		closed:         false,
		pullRequest:    nil,
	}
	scope.gate <- struct{}{}

	return context.WithValue(ctx, repositorySnapshotKey{}, scope), scope.close, nil
}

func (client *Client) repositorySnapshotScope(
	ctx context.Context,
	installationID int64,
	repo domain.Repository,
) (*repositorySnapshotScope, error) {
	scope, ok := ctx.Value(repositorySnapshotKey{}).(*repositorySnapshotScope)
	if !ok {
		return nil, nil
	}

	if scope.client != client || scope.installationID != installationID ||
		scope.repository != repo {
		return nil, errors.New(
			"repository snapshot does not match the client, installation, and repository",
		)
	}

	return scope, nil
}

func (scope *repositorySnapshotScope) lock(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		scope.client.logger.WarnContext(ctx, "Cancel repository snapshot access", "err", err)

		return fmt.Errorf("cancel repository snapshot access: %w", err)
	}

	select {
	case <-ctx.Done():
		err := ctx.Err()
		scope.client.logger.WarnContext(ctx, "Cancel repository snapshot wait", "err", err)

		return fmt.Errorf("cancel repository snapshot wait: %w", err)
	case <-scope.gate:
		if scope.closed {
			scope.gate <- struct{}{}

			return errors.New("repository snapshot scope is closed")
		}

		return nil
	}
}

func (scope *repositorySnapshotScope) unlock() { scope.gate <- struct{}{} }

func (scope *repositorySnapshotScope) close() error {
	<-scope.gate
	defer scope.unlock()

	scope.closed = true

	return nil
}

func validateSnapshotPath(filePath string) error {
	if filePath == "" || filePath == "." || path.IsAbs(filePath) ||
		path.Clean(filePath) != filePath ||
		strings.HasPrefix(filePath, "../") ||
		strings.ContainsAny(filePath, "\\\x00") {
		return errors.New("repository snapshot requires an exact relative path")
	}

	return nil
}

func (scope *repositorySnapshotScope) read(
	ctx context.Context,
	filePath string,
	ref domain.HeadSHA,
) (FileContent, error) {
	if err := validateSnapshotPath(filePath); err != nil {
		return FileContent{}, err
	}

	if err := scope.lock(ctx); err != nil {
		return FileContent{}, err
	}

	defer scope.unlock()

	key := snapshotFileKey{ref: ref, path: filePath}
	if cached, present := scope.files[key]; present {
		return cached, nil
	}

	content, err := scope.client.readPinnedTreeFile(
		ctx,
		scope.installationID,
		scope.repository,
		filePath,
		ref,
	)
	if err != nil {
		return FileContent{}, err
	}

	scope.files[key] = content

	return content, nil
}

func (scope *repositorySnapshotScope) search(ctx context.Context, query string) ([]string, error) {
	if err := scope.lock(ctx); err != nil {
		return nil, err
	}

	defer scope.unlock()

	return scope.client.searchPinnedRepository(
		ctx,
		scope.installationID,
		scope.repository,
		scope.head,
		query,
	)
}
