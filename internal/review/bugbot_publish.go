package review

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"goodkind.io/gklog"
	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/marker"
)

const (
	bugbotCheckTitleComplete = "Review complete"
	bugbotCheckTitleAlready  = "Already reviewed"
)

var errDiffBatchManifestSourceRequired = errors.New(
	"github client does not implement ManifestSource",
)

// publishBugbotReview publishes filtered, deduplicated inline findings,
// persists minimal last_reviewed state on complete runs, and concludes the
// check run as informational success.
func (service *Service) publishBugbotReview(
	ctx context.Context,
	job domain.ReviewJob,
	checkRunID int64,
	manifest diff.Manifest,
	result batchReviewResult,
	existingThreads []githubapp.ReviewThread,
	minimumImportance int,
) error {
	selected := selectBugbotFindings(
		ctx,
		manifest,
		result.Findings,
		existingThreads,
		service.botLogin,
		minimumImportance,
	)

	postedCount := 0
	if len(selected) > 0 {
		count, err := service.postBugbotInlineFindings(ctx, job, selected)
		if err != nil {
			return err
		}

		postedCount = count
	}

	if !result.TimedOut {
		if err := service.saveBugbotState(ctx, job); err != nil {
			return err
		}
	}

	return service.succeed(
		ctx,
		job,
		checkRunID,
		bugbotCheckTitleComplete,
		formatBugbotCheckSummary(postedCount),
	)
}

func selectBugbotFindings(
	ctx context.Context,
	manifest diff.Manifest,
	findings []domain.Finding,
	existingThreads []githubapp.ReviewThread,
	botLogin string,
	minimumImportance int,
) []domain.Finding {
	valid := make([]domain.Finding, 0, len(findings))
	for _, finding := range findings {
		if finding.EffectiveSurface() != domain.FindingFile {
			continue
		}

		if finding.Validate() != nil {
			continue
		}

		valid = append(valid, finding)
	}

	if len(valid) == 0 {
		return nil
	}

	fileIndex, manifestDiffText := buildManifestGroundIndex(manifest)
	grounded := GroundedFindings(ctx, valid, fileIndex, nil, manifestDiffText)
	eligible := EligibleFindings(grounded, fileIndex, nil, minimumImportance)
	if len(eligible) == 0 {
		return nil
	}

	collapsed := collapseChunkCandidates(ctx, eligible)
	existingIDs, existingMemory := buildExistingThreadMemory(existingThreads, botLogin)

	selected := make([]domain.Finding, 0, len(collapsed))
	for _, finding := range collapsed {
		findingID := ""
		if id, err := marker.FindingID(finding); err == nil {
			findingID = id
		}

		if findingID != "" {
			if _, seen := existingIDs[findingID]; seen {
				logSuppressed(
					ctx,
					layerPriorReviews,
					finding,
					duplicateMatch{
						Sense:   senseIdentity,
						Detail:  shortClaimKey(findingID),
						Matched: "an existing bot review thread",
					},
				)

				continue
			}
		}

		keys := candidateKeys(finding)
		if match, seen := existingMemory.match(keys); seen {
			logSuppressed(ctx, layerOpenThreads, finding, match)

			continue
		}

		if findingID != "" {
			existingIDs[findingID] = struct{}{}
		}

		existingMemory.remember(keys, finding.Title)
		selected = append(selected, finding)
	}

	return selected
}

func buildManifestGroundIndex(manifest diff.Manifest) (map[string]diff.FileContext, string) {
	fileIndex := make(map[string]diff.FileContext, len(manifest.Files))
	patchParts := make([]string, 0, len(manifest.Files))

	for _, file := range manifest.Files {
		normalizedPath, err := marker.NormalizePath(file.Path)
		if err != nil {
			continue
		}

		var fileCtx diff.FileContext
		fileCtx.Path = normalizedPath
		fileCtx.ChangedRightLines = file.ChangedRightLines
		fileCtx.ChangedRightHunks = file.ChangedRightHunks
		fileIndex[normalizedPath] = fileCtx
		if file.Patch != "" {
			patchParts = append(patchParts, file.Patch)
		}
	}

	return fileIndex, strings.Join(patchParts, "\n")
}

func buildExistingThreadMemory(
	existingThreads []githubapp.ReviewThread,
	botLogin string,
) (map[string]struct{}, *claimMemory) {
	existingIDs := make(map[string]struct{})
	memory := newClaimMemory()

	for _, thread := range existingThreads {
		comment := thread.RootComment
		if !strings.EqualFold(comment.Author, botLogin) {
			continue
		}

		if comment.StartLine < 1 && comment.EndLine >= 1 {
			comment.StartLine = comment.EndLine
		}

		label := comment.Path
		if findingMarker, ok := marker.FindFinding(comment.Body); ok {
			if findingMarker.ID != "" {
				existingIDs[findingMarker.ID] = struct{}{}
			}

			memory.remember(threadKeys(findingMarker, comment), label)

			continue
		}

		keys := keysFrom("", "", comment.Path, comment.StartLine, comment.EndLine)
		memory.remember(keys, label)
	}

	return existingIDs, memory
}

func (service *Service) postBugbotInlineFindings(
	ctx context.Context,
	job domain.ReviewJob,
	findings []domain.Finding,
) (int, error) {
	comments, err := RenderInline(job.Head, findings)
	if err != nil {
		return 0, err
	}

	if len(comments) == 0 {
		return 0, nil
	}

	_, submitErr := service.github.SubmitReview(
		ctx,
		job.InstallationID,
		job.Repository,
		job.Number,
		githubapp.SubmitReviewRequest{
			CommitID: job.Head,
			Body:     "",
			Event:    domain.ReviewDecisionComment,
			Comments: comments,
		},
	)
	if submitErr == nil {
		return len(comments), nil
	}

	if errors.Is(submitErr, context.Canceled) || errors.Is(submitErr, context.DeadlineExceeded) {
		return 0, fmt.Errorf("submit inline review: %w", submitErr)
	}

	logger := gklog.L(ctx)
	logger.WarnContext(
		ctx,
		"submit inline review failed; falling back to individual comments",
		slog.String("err", submitErr.Error()),
	)

	posted := 0

	for _, comment := range comments {
		if err := service.github.CreateReviewComment(
			ctx,
			job.InstallationID,
			job.Repository,
			job.Number,
			job.Head,
			comment,
		); err != nil {
			var apiErr githubapp.APIError
			if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnprocessableEntity {
				logger.WarnContext(
					ctx,
					"skip unanchored inline finding",
					slog.String("path", comment.Path),
					slog.Int("line", comment.Line),
					slog.String("err", err.Error()),
				)

				continue
			}

			return posted, fmt.Errorf("publish inline finding: %w", err)
		}

		posted++
	}

	return posted, nil
}

func (service *Service) saveBugbotState(ctx context.Context, job domain.ReviewJob) error {
	logger := gklog.L(ctx)

	comments, err := service.github.ListIssueComments(
		ctx,
		job.InstallationID,
		job.Repository,
		job.Number,
	)
	if err != nil {
		logger.ErrorContext(ctx, "list issue comments", slog.String("err", err.Error()))

		return fmt.Errorf("list issue comments: %w", err)
	}

	runID := strings.TrimSpace(job.DeliveryID)
	if runID == "" {
		runID = string(job.Head)
	}

	forcedBy := ""
	if job.Forced {
		forcedBy = runID
	}

	body := marker.EncodeState(marker.State{
		PolicyRevision: "",
		LastReviewed:   job.Head,
		RunID:          runID,
		Status:         marker.StateDone,
		Pending:        nil,
		Completed:      nil,
		ForcedBy:       forcedBy,
		Unread:         nil,
	})

	if existing, found := findSummaryComment(comments, service.botLogin); found {
		if _, err := service.github.UpdateIssueComment(
			ctx,
			job.InstallationID,
			job.Repository,
			existing.ID,
			body,
		); err != nil {
			logger.ErrorContext(ctx, "update review state comment", slog.String("err", err.Error()))

			return fmt.Errorf("update review state comment: %w", err)
		}

		return nil
	}

	if _, err := service.github.CreateIssueComment(
		ctx,
		job.InstallationID,
		job.Repository,
		job.Number,
		body,
	); err != nil {
		logger.ErrorContext(ctx, "create review state comment", slog.String("err", err.Error()))

		return fmt.Errorf("create review state comment: %w", err)
	}

	return nil
}

func formatBugbotCheckSummary(postedCount int) string {
	switch postedCount {
	case 0:
		return "0 findings"
	case 1:
		return "1 finding posted"
	default:
		return fmt.Sprintf("%d findings posted", postedCount)
	}
}
