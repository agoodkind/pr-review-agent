package review

import "goodkind.io/pr-review-agent/internal/diff"

func (service *Service) boundMetadataChunks(
	input diff.ReviewInput,
	chunks []diff.Chunk,
	support string,
	settings reviewSettings,
) ([]diff.Chunk, string, error) {
	bounded, err := BoundModelReviewChunks(
		service.model,
		chunks,
		nil,
		settings.minimumImportance,
		support,
		service.reviewPolicy,
		settings.maximumPromptBytes,
	)
	if err != nil {
		return nil, "", err
	}

	contextText, err := BuildPullRequestContext(input.PullRequest, nil, service.reviewPolicy)
	if err != nil {
		return nil, "", err
	}

	return bounded, contextText, nil
}
