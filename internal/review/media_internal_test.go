package review

import (
	"context"
	"encoding/json"
	"testing"

	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/policytest"
)

type existingVideoGitHub struct {
	GitHub
	base []byte
	head []byte
}

func (github existingVideoGitHub) GetFile(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ string,
	revision domain.HeadSHA,
) ([]byte, error) {
	if revision == "head" {
		return github.head, nil
	}

	return github.base, nil
}

const videoSignature = "\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"

type reviewabilityVideoModel struct {
	Model
	manifest reviewabilityManifest
}

func (model *reviewabilityVideoModel) ReviewabilityRequestBytes(manifest string) (int, error) {
	return len(manifest), nil
}

func (model *reviewabilityVideoModel) Reviewability(
	_ context.Context,
	manifest string,
	validate func([]byte) error,
) (string, error) {
	if err := json.Unmarshal([]byte(manifest), &model.manifest); err != nil {
		return "", err
	}

	return "reviewability-model", validate([]byte(`{"reviewable":true,"skip":["V1"]}`))
}

func TestReviewabilityRecordsEvidenceForAnExistingVideo(t *testing.T) {
	const videoPath = "docs/videos/setup.mp4"

	video := diff.FileContext{Path: videoPath, Status: "modified", Gap: diff.CoverageGapBinary}
	guide := diff.FileContext{
		Path:             "docs/setup.md",
		Status:           "modified",
		CoverageComplete: true,
		Patch:            "@@ -1 +1 @@\n-Setup demo\n+Setup walkthrough\n",
		CurrentContent:   "Setup walkthrough\n",
	}
	input := diff.ReviewInput{
		PullRequest: githubapp.PullRequest{Base: "base", Head: "head"},
		Files:       []diff.FileContext{guide, video},
	}
	model := &reviewabilityVideoModel{}
	service := Service{
		github: existingVideoGitHub{
			base: []byte(videoSignature),
			head: []byte(videoSignature),
		},
		model:        model,
		reviewPolicy: policytest.Load(t),
	}
	settings := reviewSettings{
		maxFiles:           1,
		maxChunks:          2,
		maximumPromptBytes: 32768,
		minimumImportance:  5,
	}
	work := deltaWork{PullRequest: input.PullRequest, Files: input.Files}
	selected, verdict, err := service.tryReviewability(
		t.Context(),
		domain.ReviewJob{},
		input,
		work,
		AdmissionVerdict{Skip: true},
		settings,
	)
	if err != nil || verdict.Skip {
		t.Fatalf("The video exclusion did not admit the guide: %v, %+v", err, verdict)
	}

	if len(
		model.manifest.SkipCandidates,
	) != 1 || model.manifest.SkipCandidates[0].Path != videoPath ||
		model.manifest.SkipCandidates[0].RepositoryEvidence == "" ||
		len(model.manifest.MissingRequiredDiffs) > 0 {
		t.Fatalf("The model did not receive the existing video evidence: %+v", model.manifest)
	}

	if len(selected.FileAssessments) != 1 || selected.FileAssessments[0].Path != videoPath ||
		selected.FileAssessments[0].Action != domain.FileActionExclude ||
		len(selected.FileAssessments[0].Evidence) == 0 {
		t.Fatalf(
			"The selected plan did not preserve the video evidence: %+v",
			selected.FileAssessments,
		)
	}

	if len(selected.Chunks) != 1 || len(selected.Chunks[0].Paths) != 1 ||
		selected.Chunks[0].Paths[0] != guide.Path {
		t.Fatalf("The selected chunks must review the guide: %+v", selected.Chunks)
	}
}

func TestReviewabilityKeepsTextReplacingAnExistingVideo(t *testing.T) {
	service := Service{
		github: existingVideoGitHub{
			base: []byte(videoSignature),
			head: []byte("new text at the old video path"),
		},
		reviewPolicy: policytest.Load(t),
	}
	file := diff.FileContext{
		Path:   "docs/videos/setup.mp4",
		Status: "modified",
		Gap:    diff.CoverageGapBinary,
	}
	input := diff.ReviewInput{
		PullRequest: githubapp.PullRequest{Base: "base", Head: "head"},
		Files:       []diff.FileContext{file},
	}
	candidates := service.reviewabilityCandidates(
		t.Context(),
		domain.ReviewJob{},
		input,
		input.Files,
	)
	if len(candidates) != 0 {
		t.Fatalf("The changed text must remain required for review: %+v", candidates)
	}
}
