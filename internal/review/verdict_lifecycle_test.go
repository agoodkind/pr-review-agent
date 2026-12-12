package review_test

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/testgit"
)

func TestStandingRejectionAcrossCommits(t *testing.T) {
	for _, approveEachCommit := range []bool{false, true} {
		t.Run(
			strconv.FormatBool(approveEachCommit),
			func(t *testing.T) {
				t.Parallel()
				verifyStandingRejectionAcrossCommits(t, approveEachCommit)
			},
		)
	}
}

func verifyStandingRejectionAcrossCommits(t *testing.T, approveEachCommit bool) {
	t.Helper()
	const mockPlan = "The mock plan and tofu validate passed."
	const fixedDescription = "The service preserves the original review."
	const newInlineEvidence = "newInlineDefect"
	const laterInlineEvidence = "laterInlineDefect"

	testingFinding := domain.Finding{
		Surface:          domain.FindingPullRequestDescription,
		RuleID:           "pr_material_verification",
		StartLine:        1,
		EndLine:          2,
		Title:            "Remove the Testing section",
		Body:             "The mock plan does not verify the changed behavior. Remove the Testing section.",
		Evidence:         mockPlan,
		Claim:            "The Testing section lists only nonmaterial checks.",
		CorrectionAction: domain.CorrectionDelete,
		Importance:       10,
	}
	rephrased := testingFinding
	rephrased.Title = "Remove checks that do not verify the change"
	rephrased.Body = "The listed checks do not exercise the changed behavior. Delete this section."
	rephrased.Evidence = "### Testing"
	rephrased.StartLine, rephrased.EndLine = 3, 4

	inline := severeFinding()
	inline.StartLine, inline.EndLine = 3, 3
	inline.Evidence = newInlineEvidence
	laterInline := inline
	laterInline.Title = "Handle the later change"
	laterInline.Body = "The new statement uses a resource after releasing it."
	laterInline.StartLine, laterInline.EndLine = 4, 4
	laterInline.Evidence = laterInlineEvidence
	newProse := metadataPresentationFinding()

	open := metadataDecision("1", domain.ResolutionOpen, mockPlan)
	open[0].StartLine, open[0].EndLine = 4, 4
	model := &sequenceModel{
		results: []domain.ReviewResult{
			{Findings: []domain.Finding{testingFinding}},
			{Findings: []domain.Finding{rephrased}},
			{Findings: []domain.Finding{rephrased, inline}},
			{Findings: []domain.Finding{newProse}},
			{},
			{},
			{Findings: []domain.Finding{laterInline}},
		},
		metadataAssessments: [][]domain.MetadataFindingAssessment{
			open,
			open,
			metadataDecision("1", domain.ResolutionResolved, newProse.Evidence),
			metadataDecision("1", domain.ResolutionResolved, fixedDescription),
		},
	}

	description := "### Testing\n" + mockPlan
	var heads []domain.HeadSHA
	fixture, _ := newContentCollectionFixture(
		t,
		model,
		contentCollectionOptions{
			currentDescription: func() string { return description },
			prepareRepository: func(directory string) {
				modules := "[submodule \"zinit\"]\npath = \"" + collectionSubmodulePath + "\"\nurl = " + collectionSubmoduleURL + "\n"
				gitlinks := map[string]string{collectionSubmodulePath: collectionSubmoduleNew}

				for index, source := range []string{
					"package main\nadded\n" + newInlineEvidence + "\n",
					"package main\nadded\n" + newInlineEvidence + "\nchanged\n",
					"package main\nadded\n",
					"package main\nadded\nclean\n",
					"package main\nadded\nclean\n" + laterInlineEvidence + "\n",
				} {
					head := testgit.Commit(
						t,
						directory,
						fmt.Sprintf("Update source %d", index+1),
						map[string]string{"main.go": source, ".gitmodules": modules},
						gitlinks,
					)
					heads = append(heads, domain.HeadSHA(head))
				}
			},
		},
	)
	fixture.service.SetApproveEachCommit(approveEachCommit)
	job := fixture.job()
	if err := fixture.run(t.Context(), job); err != nil {
		t.Fatal(err)
	}

	assertNativeReviewSequence(t, fixture, domain.ReviewDecisionRequestChanges)
	original := fixture.state.submittedReviews[0]
	originalBody := original["body"]

	description = "Review notes.\n\n" + description
	job.DeliveryID = "rephrase-standing-finding"
	job.MetadataOnly = true
	if err := fixture.run(t.Context(), job); err != nil {
		t.Fatal(err)
	}

	if original["body"] != originalBody || fixture.state.lastUpdateReview != nil {
		t.Fatal("The rephrased finding changed the original review.")
	}

	advance := func(index int) {
		t.Helper()
		job := fixture.job()
		job.DeliveryID = fmt.Sprintf("review-commit-%d", index+1)
		job.Head = heads[index]
		fixture.state.headSHA = string(job.Head)
		fixture.head = job.Head
		if err := fixture.run(t.Context(), job); err != nil {
			t.Fatal(err)
		}
	}
	advance(0)
	assertNativeReviewSequence(t, fixture, domain.ReviewDecisionRequestChanges)
	if original["body"] != originalBody || fixture.state.lastUpdateReview != nil ||
		strings.Contains(failureSummaryComment(t, fixture), rephrased.Body) ||
		len(fixture.state.streamedComments) != 1 {
		t.Fatalf(
			"Original review edited: %t. Repeated prose: %t. Inline comments: %d.",
			original["body"] != originalBody || fixture.state.lastUpdateReview != nil,
			strings.Contains(failureSummaryComment(t, fixture), rephrased.Body),
			len(fixture.state.streamedComments),
		)
	}

	description = newProse.Evidence
	advance(1)
	assertNativeReviewSequence(t, fixture, domain.ReviewDecisionRequestChanges)
	if !strings.Contains(failureSummaryComment(t, fixture), newProse.Body) ||
		len(fixture.state.streamedComments) != 1 {
		t.Fatal("The new blocker must appear in the summary without repeating the inline finding.")
	}

	description = fixedDescription
	fixture.state.threadNodes[0]["isResolved"] = true
	advance(2)
	want := []domain.ReviewDecision{
		domain.ReviewDecisionRequestChanges,
		domain.ReviewDecisionApprove,
	}
	assertNativeReviewSequence(t, fixture, want...)
	advance(3)
	if approveEachCommit {
		want = append(want, domain.ReviewDecisionApprove)
	}

	assertNativeReviewSequence(t, fixture, want...)

	job = fixture.job()
	job.DeliveryID = "repeat-clean-commit"
	if err := fixture.run(t.Context(), job); err != nil {
		t.Fatal(err)
	}

	assertNativeReviewSequence(t, fixture, want...)

	advance(4)
	want = append(want, domain.ReviewDecisionRequestChanges)
	assertNativeReviewSequence(t, fixture, want...)
	if original["body"] != originalBody || len(fixture.state.streamedComments) != 2 {
		t.Fatal("The approval must allow a new rejection and preserve the original review.")
	}
}

func assertNativeReviewSequence(
	t *testing.T,
	fixture *serviceFixture,
	want ...domain.ReviewDecision,
) {
	t.Helper()
	decisions := make([]domain.ReviewDecision, 0, len(fixture.state.submittedReviews))

	for _, submission := range fixture.state.submittedReviews {
		switch submission["state"] {
		case "CHANGES_REQUESTED":
			decisions = append(decisions, domain.ReviewDecisionRequestChanges)
		case "APPROVED":
			decisions = append(decisions, domain.ReviewDecisionApprove)
		default:
			t.Fatalf("Unexpected top level review state %v.", submission["state"])
		}
	}

	if !slices.Equal(decisions, want) {
		t.Fatalf("Submitted reviews = %v, want %v.", decisions, want)
	}
}
