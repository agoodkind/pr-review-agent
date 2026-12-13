package diff

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

// BuildIncrementalDiff builds a manifest containing only the files to review.
//
// When lastReviewed is an ancestor of pullRequest.Head, this compares the
// incremental delta. Otherwise it falls back to the full pull request diff.
//
// Example:
//
//	manifest, err := BuildIncrementalDiff(
//		ctx,
//		source,
//		ref,
//		pullRequest,
//		lastReviewed,
//		policy,
//	)
//	if err != nil {
//		return err
//	}
//	_ = manifest.Files
func BuildIncrementalDiff(
	ctx context.Context,
	source ManifestSource,
	ref domain.PullRequestRef,
	pullRequest githubapp.PullRequest,
	lastReviewed domain.HeadSHA,
	policy reviewrules.Policy,
) (Manifest, error) {
	var empty Manifest

	if source == nil {
		return empty, errManifestSourceRequired
	}

	if pullRequest.Base == "" {
		return empty, errManifestBaseRequired
	}

	if pullRequest.Head == "" {
		return empty, errManifestHeadRequired
	}

	comparison, useIncremental, err := compareIncrementalOrFull(
		ctx,
		source,
		ref,
		pullRequest,
		lastReviewed,
	)
	if err != nil {
		return empty, err
	}

	mergeBase := comparison.MergeBase
	if mergeBase == "" {
		if useIncremental {
			mergeBase = lastReviewed
		} else {
			mergeBase = pullRequest.Base
		}
	}

	builder := &manifestBuilder{
		source:      source,
		ref:         ref,
		pullRequest: pullRequest,
		mergeBase:   mergeBase,
		attrCache:   newManifestAttributeCache(source, ref),
		policy:      policy,
	}

	commits, err := builder.loadCommits(ctx)
	if err != nil {
		return empty, err
	}

	sortedFiles := slices.Clone(comparison.Files)
	slices.SortFunc(
		sortedFiles,
		func(left githubapp.ChangedFile, right githubapp.ChangedFile) int {
			return strings.Compare(left.Path, right.Path)
		},
	)

	manifestFiles := make([]ManifestFile, 0, len(sortedFiles))

	for _, changedFile := range sortedFiles {
		manifestFile, buildErr := builder.buildFile(ctx, changedFile, true)
		if buildErr != nil {
			return empty, buildErr
		}

		manifestFiles = append(manifestFiles, manifestFile)
	}

	repoGuidance, err := builder.loadRepoGuidance(ctx)
	if err != nil {
		return empty, err
	}

	return Manifest{
		PullRequest:  pullRequest,
		MergeBase:    mergeBase,
		LastReviewed: lastReviewed,
		Files:        manifestFiles,
		Commits:      commits,
		Metadata:     PullRequestMetadata(pullRequest, commits),
		RepoGuidance: repoGuidance,
	}, nil
}

func compareIncrementalOrFull(
	ctx context.Context,
	source ManifestSource,
	ref domain.PullRequestRef,
	pullRequest githubapp.PullRequest,
	lastReviewed domain.HeadSHA,
) (githubapp.Comparison, bool, error) {
	if lastReviewed != "" {
		delta, ok, err := tryIncrementalComparison(ctx, source, ref, pullRequest, lastReviewed)
		if err != nil {
			return githubapp.Comparison{}, false, err
		}

		if ok {
			return delta, true, nil
		}
	}

	comparison, err := source.CompareTrees(
		ctx,
		ref.InstallationID,
		ref.Repository,
		pullRequest.Base,
		pullRequest.Head,
	)
	if err != nil {
		slog.WarnContext(ctx, "Compare pull request trees failed", "err", err)

		return githubapp.Comparison{}, false, fmt.Errorf("compare pull request trees: %w", err)
	}

	return comparison, false, nil
}

func tryIncrementalComparison(
	ctx context.Context,
	source ManifestSource,
	ref domain.PullRequestRef,
	pullRequest githubapp.PullRequest,
	lastReviewed domain.HeadSHA,
) (githubapp.Comparison, bool, error) {
	var emptyComparison githubapp.Comparison

	delta, err := compareDelta(ctx, source, ref, pullRequest, lastReviewed)
	if err == nil {
		if delta.MergeBase == lastReviewed {
			return delta, true, nil
		}

		slog.WarnContext(
			ctx,
			"Previous reviewed commit diverged from head; falling back to full pull request diff",
			slog.String("last_reviewed", string(lastReviewed)),
			slog.String("merge_base", string(delta.MergeBase)),
		)

		return emptyComparison, false, nil
	}

	if ctx.Err() != nil || !manifestBaseUnreachable(err) {
		slog.WarnContext(ctx, "Compare incremental delta failed", "err", err)

		return emptyComparison, false, fmt.Errorf("compare incremental delta: %w", err)
	}

	slog.WarnContext(
		ctx,
		"Previous reviewed commit is unreachable; falling back to full pull request diff",
		slog.String("last_reviewed", string(lastReviewed)),
		slog.String("err", err.Error()),
	)

	return emptyComparison, false, nil
}

func compareDelta(
	ctx context.Context,
	source ManifestSource,
	ref domain.PullRequestRef,
	pullRequest githubapp.PullRequest,
	lastReviewed domain.HeadSHA,
) (githubapp.Comparison, error) {
	if incremental, available := source.(incrementalSource); available {
		delta, err := incremental.CompareIncremental(
			ctx,
			ref.InstallationID,
			ref.Repository,
			lastReviewed,
			pullRequest,
		)
		if err != nil {
			slog.WarnContext(ctx, "Incremental compare failed", "err", err)

			return githubapp.Comparison{}, fmt.Errorf("compare incremental: %w", err)
		}

		return delta, nil
	}

	delta, err := source.CompareTrees(
		ctx,
		ref.InstallationID,
		ref.Repository,
		lastReviewed,
		pullRequest.Head,
	)
	if err != nil {
		slog.WarnContext(ctx, "Compare trees for incremental delta failed", "err", err)

		return githubapp.Comparison{}, fmt.Errorf("compare trees: %w", err)
	}

	return delta, nil
}
