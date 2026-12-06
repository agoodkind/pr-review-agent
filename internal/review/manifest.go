package review

import (
	"context"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"

	"goodkind.io/gklog"
	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

type reviewabilityGroup struct {
	FileType       string   `json:"file_type"`
	Paths          []string `json:"paths"`
	FileCount      int      `json:"file_count"`
	IdenticalEdits bool     `json:"identical_edits"`
	SampleDiff     string   `json:"sample_diff"`
}

type reviewabilityCandidate struct {
	ID                 string                  `json:"id"`
	Path               string                  `json:"path"`
	Status             string                  `json:"status"`
	FileBytes          *int                    `json:"file_bytes"`
	ContentKind        reviewrules.ContentKind `json:"content_kind"`
	RepositoryEvidence string                  `json:"repository_evidence"`
}

type reviewabilityManifest struct {
	ChangedFiles         int                      `json:"changed_files"`
	TextLinesAdded       *int                     `json:"text_lines_added"`
	TextLinesDeleted     *int                     `json:"text_lines_deleted"`
	MissingRequiredDiffs []string                 `json:"missing_required_diffs"`
	Groups               []reviewabilityGroup     `json:"groups"`
	SkipCandidates       []reviewabilityCandidate `json:"skip_candidates"`
	ExcludedFiles        []string                 `json:"excluded_files,omitempty"`
}

func makeReviewabilityManifest(
	input diff.ReviewInput,
	required diff.ReviewInput,
	candidates []reviewabilityCandidate,
	previewBytes int,
) reviewabilityManifest {
	manifest := reviewabilityManifest{
		ChangedFiles:         len(input.Files),
		TextLinesAdded:       nil,
		TextLinesDeleted:     nil,
		MissingRequiredDiffs: []string{},
		Groups:               []reviewabilityGroup{},
		SkipCandidates:       candidates,
		ExcludedFiles:        nil,
	}
	requiredFiles := BuildFileIndex(required.Files)

	candidatePaths := make(map[string]bool, len(candidates))
	for _, candidate := range candidates {
		candidatePaths[candidate.Path] = true
	}

	type groupKey struct{ fileType, edits string }

	groupIndexes := make(map[groupKey]int)
	additions, deletions := 0, 0

	for _, file := range input.Files {
		if candidatePaths[file.Path] {
			continue
		}

		if _, included := requiredFiles[file.Path]; !included {
			manifest.ExcludedFiles = append(manifest.ExcludedFiles, file.Path)

			continue
		}

		edits, complete := diff.TextEdits(file.Patch)
		if !complete || !file.CoverageComplete || file.Gap != diff.CoverageGapNone {
			manifest.MissingRequiredDiffs = append(manifest.MissingRequiredDiffs, file.Path)

			continue
		}

		for _, line := range edits {
			if strings.HasPrefix(line, "+") {
				additions++
			}

			if strings.HasPrefix(line, "-") {
				deletions++
			}
		}

		key := groupKey{
			fileType: strings.TrimPrefix(path.Ext(file.Path), "."),
			edits:    strings.Join(edits, "\n"),
		}
		if index, found := groupIndexes[key]; found {
			group := &manifest.Groups[index]
			group.Paths = append(group.Paths, file.Path)
			group.FileCount++
			group.IdenticalEdits = true

			continue
		}

		groupIndexes[key] = len(manifest.Groups)
		manifest.Groups = append(
			manifest.Groups,
			reviewabilityGroup{
				FileType:       key.fileType,
				Paths:          []string{file.Path},
				FileCount:      1,
				IdenticalEdits: false,
				SampleDiff:     truncateUTF8(key.edits, previewBytes),
			},
		)
	}

	if len(manifest.MissingRequiredDiffs) == 0 {
		manifest.TextLinesAdded, manifest.TextLinesDeleted = &additions, &deletions
	}

	return manifest
}

type reviewabilityAssetReader interface {
	GetFile(
		ctx context.Context,
		installationID int64,
		repo domain.Repository,
		path string,
		ref domain.HeadSHA,
	) ([]byte, error)
}

func (service *Service) reviewabilityCandidates(
	ctx context.Context,
	job domain.ReviewJob,
	input diff.ReviewInput,
	required []diff.FileContext,
) []reviewabilityCandidate {
	candidates := []reviewabilityCandidate{}
	reader, available := service.github.(reviewabilityAssetReader)
	if !available || !service.reviewPolicy.AllowsContentExclusion(reviewrules.ContentBinary) {
		return candidates
	}

	base := input.MergeBase
	head := input.PullRequest.Head
	if base == "" || head == "" {
		base = input.PullRequest.Base
	}

	if base == "" {
		return candidates
	}

	for _, file := range required {
		if file.Gap != diff.CoverageGapBinary || file.Status != "modified" ||
			file.IsSubmodule() || service.reviewPolicy.RequiresFileContentReview(file.Path) {
			continue
		}

		old, err := reader.GetFile(ctx, job.InstallationID, job.Repository, file.Path, base)
		if err != nil {
			gklog.L(ctx).InfoContext(
				ctx,
				"Could not confirm the existing binary asset",
				"path",
				file.Path,
				"err",
				err,
			)

			continue
		}

		mediaType := http.DetectContentType(old)
		category, _, _ := strings.Cut(mediaType, "/")
		if !slices.Contains([]string{"audio", "image", "video"}, category) {
			continue
		}

		current := []byte(file.CurrentContent)
		if len(current) == 0 {
			current, err = reader.GetFile(ctx, job.InstallationID, job.Repository, file.Path, head)
			if err != nil {
				gklog.L(ctx).InfoContext(
					ctx,
					"Could not confirm the changed binary asset",
					"path",
					file.Path,
					"err",
					err,
				)

				continue
			}
		}

		if http.DetectContentType(current) != mediaType {
			continue
		}

		size := len(current)
		candidates = append(
			candidates,
			reviewabilityCandidate{
				ID:          fmt.Sprintf("V%d", len(candidates)+1),
				Path:        file.Path,
				Status:      file.Status,
				FileBytes:   &size,
				ContentKind: reviewrules.ContentBinary,
				RepositoryEvidence: fmt.Sprintf(
					"The base and head commits both contain a %s asset at the same path.",
					mediaType,
				),
			},
		)
	}

	return candidates
}
