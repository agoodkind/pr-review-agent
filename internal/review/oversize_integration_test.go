package review_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/review"
)

type reviewabilityTestModel struct {
	sequenceModel
	manifest string
	answer   string
	bytes    int
	sized    int
	calls    int
}

func (model *reviewabilityTestModel) ReviewabilityRequestBytes(string) (int, error) {
	model.sized++

	return model.bytes, nil
}

func (model *reviewabilityTestModel) Reviewability(
	_ context.Context,
	manifest string,
	validate func([]byte) error,
) (string, error) {
	model.calls++
	model.manifest = manifest

	return "reviewability-model", validate([]byte(model.answer))
}

type reviewabilityFileCollector struct {
	count   int
	missing bool
}

func (collector reviewabilityFileCollector) CollectRange(
	_ context.Context,
	_ domain.PullRequestRef,
	pr githubapp.PullRequest,
	_ domain.HeadSHA,
) (diff.ReviewInput, error) {
	const patch = "@@ -1 +1 @@\n-var sample = 0\n+var sample = 1\n"

	files := make([]diff.FileContext, 0, collector.count)
	for index := range collector.count {
		file := diff.FileContext{
			Path:              fmt.Sprintf("example-%03d.go", index),
			Status:            "modified",
			Patch:             patch,
			CurrentContent:    "var sample = 1\n",
			Attributes:        nil,
			ChangedRightLines: map[int]struct{}{1: {}},
			ChangedRightHunks: map[int]int{1: 0},
			CoverageComplete:  true,
			Gap:               diff.CoverageGapNone,
		}
		if collector.missing && index == 0 {
			file.Patch = ""
			file.CoverageComplete = false
			file.Gap = diff.CoverageGapPatchAbsent
		}

		files = append(files, file)
	}

	return diff.ReviewInput{PullRequest: pr, Files: files, Metadata: nil, MergeBase: ""}, nil
}

func TestReviewabilityOnlyRunsAfterAnOrdinaryCap(t *testing.T) {
	for _, scenario := range []struct {
		name      string
		collector review.Collector
		files     int
		chunks    int
		wantCalls int
		declined  bool
	}{
		{"Below file cap", reviewabilityFileCollector{count: 2, missing: false}, 3, 10, 0, false},
		{"At file cap", reviewabilityFileCollector{count: 2, missing: false}, 2, 10, 0, false},
		{
			"Above file cap",
			reviewabilityFileCollector{count: 300, missing: false},
			150,
			60,
			1,
			false,
		},
		{
			"Above file ceiling",
			reviewabilityFileCollector{count: 300, missing: false},
			149,
			60,
			0,
			true,
		},
		{"At chunk cap", twoChunkCollector{}, 10, 2, 0, false},
		{"Above chunk cap", twoChunkCollector{}, 10, 1, 1, false},
	} {
		t.Run(
			scenario.name,
			func(t *testing.T) {
				model := &reviewabilityTestModel{answer: `{"reviewable":true,"skip":[]}`}
				model.results = make([]domain.ReviewResult, 60)
				fixture := newServiceFixture(
					t,
					serviceFixtureOptions{
						collector:       scenario.collector,
						model:           model,
						reviewMaxFiles:  scenario.files,
						reviewMaxChunks: scenario.chunks,
						assessmentLimit: 67000,
					},
				)
				if err := fixture.run(t.Context(), fixture.job()); err != nil {
					t.Fatal(err)
				}

				if model.calls != scenario.wantCalls || model.sized != scenario.wantCalls {
					t.Fatalf(
						"Reviewability request count = %d, sizing count = %d, want %d",
						model.calls,
						model.sized,
						scenario.wantCalls,
					)
				}

				if scenario.declined {
					assertDeclinedCheckDoesNotPass(t, fixture)

					return
				}

				if fixture.state.lastUpdateCheckRun["conclusion"] != "success" {
					t.Fatalf(
						"The agent did not complete the required review: %v",
						fixture.state.lastUpdateCheckRun,
					)
				}

				if scenario.files == 150 {
					assertRepeatedReviewManifest(t, model)
				}
			},
		)
	}
}

func TestReviewabilityAfterAssessmentStorageAllowance(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		files      int
		answer     string
		wantCalls  int
		conclusion string
	}{
		{"Within allowance", 100, `{"reviewable":true,"skip":[]}`, 0, "success"},
		{"Above allowance", 160, `{"reviewable":true,"skip":[]}`, 1, "success"},
		{"Declined", 160, `{"reviewable":false,"skip":[]}`, 1, "action_required"},
		{"Above doubled allowance", 300, `{"reviewable":true,"skip":[]}`, 0, "failure"},
	} {
		t.Run(
			scenario.name,
			func(t *testing.T) {
				model := &reviewabilityTestModel{answer: scenario.answer}
				model.results = make([]domain.ReviewResult, 60)
				fixture := newServiceFixture(
					t,
					serviceFixtureOptions{
						collector: reviewabilityFileCollector{
							count:   scenario.files,
							missing: false,
						},
						model:           model,
						reviewMaxFiles:  300,
						reviewMaxChunks: 60,
					},
				)
				err := fixture.run(t.Context(), fixture.job())
				if (err != nil) != (scenario.conclusion == "failure") {
					t.Fatalf("Review error = %v, want conclusion %s", err, scenario.conclusion)
				}

				if model.sized != scenario.wantCalls || model.calls != scenario.wantCalls ||
					fixture.state.lastUpdateCheckRun["conclusion"] != scenario.conclusion {
					t.Fatalf(
						"Reviewability calls = %d, sizing calls = %d, check = %v",
						model.calls,
						model.sized,
						fixture.state.lastUpdateCheckRun,
					)
				}

				if (model.callCount > 0) != (scenario.conclusion == "success") {
					t.Fatalf(
						"Code review calls = %d, want code review only after admission",
						model.callCount,
					)
				}
			},
		)
	}
}

func assertRepeatedReviewManifest(t *testing.T, model *reviewabilityTestModel) {
	t.Helper()

	var manifest struct {
		ChangedFiles int `json:"changed_files"`
		Groups       []struct {
			Paths      []string `json:"paths"`
			SampleDiff string   `json:"sample_diff"`
		} `json:"groups"`
	}
	if err := json.Unmarshal([]byte(model.manifest), &manifest); err != nil {
		t.Fatal(err)
	}

	if manifest.ChangedFiles != 300 || len(manifest.Groups) != 1 ||
		len(manifest.Groups[0].Paths) != 300 ||
		manifest.Groups[0].SampleDiff != "-var sample = 0\n+var sample = 1" {
		t.Fatal("The reviewability request must include all 300 files and their shared edit")
	}

	reviewed := strings.Join(model.prompts, "\n")

	for _, path := range manifest.Groups[0].Paths {
		if !strings.Contains(reviewed, path) {
			t.Fatalf("The review did not inspect %s", path)
		}
	}
}

func TestReviewabilityDeclinesWhenTheReviewCannotProceed(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		answer  string
		missing bool
		bytes   int
		failed  bool
	}{
		{"Declined by model", `{"reviewable":false,"skip":[]}`, false, 1, false},
		{"Missing required diff", `{"reviewable":true,"skip":[]}`, true, 1, false},
		{
			"Manifest too large",
			`{"reviewable":true,"skip":[]}`,
			false,
			testChunkPromptBytes + 1,
			false,
		},
		{"Unknown skip", `{"reviewable":true,"skip":["V1"]}`, false, 1, true},
		{"Skips on decline", `{"reviewable":false,"skip":["V1"]}`, false, 1, true},
	} {
		t.Run(
			scenario.name,
			func(t *testing.T) {
				model := &reviewabilityTestModel{answer: scenario.answer, bytes: scenario.bytes}
				fixture := newServiceFixture(
					t,
					serviceFixtureOptions{
						collector: reviewabilityFileCollector{
							count:   2,
							missing: scenario.missing,
						},
						model:          model,
						reviewMaxFiles: 1,
					},
				)
				err := fixture.run(t.Context(), fixture.job())
				if (err != nil) != scenario.failed || model.callCount != 0 ||
					fixture.state.lastSubmitReview != nil {
					t.Fatalf(
						"The agent reviewed a declined plan or returned the wrong error: %v",
						err,
					)
				}

				if !scenario.failed {
					assertDeclinedCheckDoesNotPass(t, fixture)
				}
			},
		)
	}
}
