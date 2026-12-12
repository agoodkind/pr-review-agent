package review

import (
	"context"
	"fmt"
	"log/slog"

	"goodkind.io/gklog"
	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
)

func (service *Service) reviewCurrentMetadata(
	ctx context.Context,
	job domain.ReviewJob,
	pullRequest githubapp.PullRequest,
	settings reviewSettings,
	prior []domain.Finding,
) (metadataReviewRecord, error) {
	var empty metadataReviewRecord

	if humanModel, ok := service.model.(HumanReviewModel); ok {
		metadata, err := service.collectCurrentMetadataSources(ctx, job, pullRequest)
		if err != nil {
			return empty, err
		}

		return service.reviewCurrentMetadataHuman(
			ctx,
			job,
			pullRequest,
			settings,
			prior,
			metadata,
			humanModel,
		)
	}

	input, err := service.collector.CollectRange(ctx, job.PullRequestRef, pullRequest, "")
	if err != nil {
		logger := gklog.L(ctx)
		logger.WarnContext(ctx, "Collect current pull request prose failed", "err", err)

		return empty, fmt.Errorf("collect current pull request prose: %w", err)
	}

	if input.Metadata == nil && pullRequest.CommitCount == 0 {
		input.Metadata = diff.PullRequestMetadata(pullRequest, nil)
	}

	metadataInput := diff.ReviewInput{
		PullRequest: pullRequest,
		Files:       nil,
		Metadata:    input.Metadata,
		MergeBase:   "",
	}

	support, err := BuildPullRequestContext(pullRequest, input.Files, service.reviewPolicy)
	if err != nil {
		gklog.L(ctx).WarnContext(ctx, "Build pull request prose context failed", "err", err)
		return empty, err
	}

	chunks, err := diff.ChunkInput(metadataInput, settings.maximumPromptBytes-len(support))
	if err != nil {
		gklog.L(ctx).WarnContext(ctx, "Split current pull request prose failed", "err", err)
		return empty, fmt.Errorf("split current pull request prose: %w", err)
	}

	chunks, support, err = service.boundMetadataChunks(metadataInput, chunks, support, settings)
	if err != nil {
		return empty, err
	}

	record := metadataReviewRecord{
		Head:              pullRequest.Head,
		Revision:          diff.PullRequestRevision(pullRequest),
		Findings:          nil,
		Checkpoint:        nil,
		Omissions:         classifyMetadataShortfall(chunks),
		OmissionsAccepted: true,
		DecisionReason:    "",
	}
	seen := make(map[string]struct{})

	if err := service.reviewMetadataChunks(
		ctx,
		chunks,
		support,
		settings,
		input,
		&record,
		seen,
	); err != nil {
		return empty, err
	}

	retained, err := service.reassessMetadataFindings(
		ctx,
		job,
		prior,
		input.Metadata,
		pullRequest,
		settings,
	)
	if err != nil {
		return empty, err
	}

	record.appendRetainedFindings(retained, seen)

	return record, nil
}

func (service *Service) collectCurrentMetadataSources(
	ctx context.Context,
	job domain.ReviewJob,
	pullRequest githubapp.PullRequest,
) ([]diff.MetadataSource, error) {
	var commits []githubapp.PullRequestCommit

	if pullRequest.CommitCount > 0 {
		if reader, supported := service.github.(metadataCommitReader); supported {
			listed, err := reader.ListPullRequestCommits(
				ctx,
				job.InstallationID,
				job.Repository,
				job.Number,
			)
			if err != nil {
				slog.WarnContext(ctx, "Collect current pull request prose failed", "err", err)

				return nil, fmt.Errorf("collect current pull request prose: %w", err)
			}

			commits = listed
		}
	}

	return diff.PullRequestMetadata(pullRequest, commits), nil
}

func (service *Service) reviewCurrentMetadataHuman(
	ctx context.Context,
	job domain.ReviewJob,
	pullRequest githubapp.PullRequest,
	settings reviewSettings,
	prior []domain.Finding,
	metadata []diff.MetadataSource,
	humanModel HumanReviewModel,
) (metadataReviewRecord, error) {
	var empty metadataReviewRecord

	manifest := diff.Manifest{
		PullRequest:  pullRequest,
		MergeBase:    "",
		LastReviewed: "",
		Files:        nil,
		Commits:      nil,
		Metadata:     metadata,
		RepoGuidance: "",
	}

	thesis := "Re-audit pull request metadata."
	if pullRequest.Title != "" {
		thesis = "Re-audit pull request metadata: " + pullRequest.Title
	}

	proseFindings, _, _, err := runProseAudit(
		ctx,
		humanModel,
		manifest,
		thesis,
		"",
		service.reviewPolicy,
		settings.maximumPromptBytes,
		settings.minimumImportance,
	)
	if err != nil {
		return empty, err
	}

	record := metadataReviewRecord{
		Head:              pullRequest.Head,
		Revision:          diff.PullRequestRevision(pullRequest),
		Findings:          nil,
		Checkpoint:        nil,
		Omissions:         nil,
		OmissionsAccepted: true,
		DecisionReason:    "",
	}
	seen := make(map[string]struct{})

	for _, finding := range proseFindings {
		if finding.Importance < settings.minimumImportance {
			continue
		}

		key := metadataFindingKey(finding)
		if _, found := seen[key]; found {
			continue
		}

		seen[key] = struct{}{}
		record.Findings = append(record.Findings, finding)
	}

	retained, err := service.reassessMetadataFindings(
		ctx,
		job,
		prior,
		metadata,
		pullRequest,
		settings,
	)
	if err != nil {
		return empty, err
	}

	record.appendRetainedFindings(retained, seen)

	return record, nil
}

func (record *metadataReviewRecord) appendRetainedFindings(
	retained []domain.Finding,
	seen map[string]struct{},
) {
	observed := record.Findings

	for _, finding := range retained {
		key := metadataFindingKey(finding)
		if _, found := seen[key]; found || containsReassessedMetadataFinding(observed, finding) {
			continue
		}

		seen[key] = struct{}{}

		if record.Checkpoint == nil {
			record.Checkpoint = &findingCheckpoint{Prior: nil}
		}

		record.Checkpoint.Prior = append(record.Checkpoint.Prior, len(record.Findings))
		record.Findings = append(record.Findings, finding)
	}
}
