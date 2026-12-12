package review

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/marker"
	"goodkind.io/pr-review-agent/internal/policytest"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

type fakeSynthesisModel struct {
	prompts  []string
	handler  func(call int, prompt string) (SynthesisCompletion, error)
	overhead int
}

func (model *fakeSynthesisModel) Orient(
	_ context.Context,
	_ string,
) (OrientCompletion, error) {
	return OrientCompletion{}, errors.New("unexpected Orient call")
}

func (model *fakeSynthesisModel) ReviewArea(
	_ context.Context,
	_ string,
) (AreaCompletion, error) {
	return AreaCompletion{}, errors.New("unexpected ReviewArea call")
}

func (model *fakeSynthesisModel) AuditProse(
	_ context.Context,
	_ string,
) (ProseCompletion, error) {
	return ProseCompletion{}, errors.New("unexpected AuditProse call")
}

func (model *fakeSynthesisModel) Synthesize(
	_ context.Context,
	prompt string,
) (SynthesisCompletion, error) {
	call := len(model.prompts) + 1
	model.prompts = append(model.prompts, prompt)

	return model.handler(call, prompt)
}

func (model *fakeSynthesisModel) OrientRequestBytes(prompt string) (int, error) {
	return len(prompt), nil
}

func (model *fakeSynthesisModel) AreaRequestBytes(prompt string) (int, error) {
	return len(prompt), nil
}

func (model *fakeSynthesisModel) ProseRequestBytes(prompt string) (int, error) {
	return len(prompt), nil
}

func (model *fakeSynthesisModel) SynthesisRequestBytes(prompt string) (int, error) {
	return len(prompt) + model.overhead, nil
}

type synthesisRecordingInspector struct {
	delegate Inspector
	requests []InspectionRequest
}

func (inspector *synthesisRecordingInspector) Inspect(
	ctx context.Context,
	request InspectionRequest,
) (string, error) {
	inspector.requests = append(inspector.requests, request)

	return inspector.delegate.Inspect(ctx, request)
}

type verdictGitHubDouble struct {
	GitHub
	threads     []githubapp.ReviewThread
	reviews     []githubapp.Review
	comments    []githubapp.IssueComment
	listCalls   int
	dismissedID []int64
}

func (github *verdictGitHubDouble) ListReviewThreads(
	context.Context,
	int64,
	domain.Repository,
	int,
) ([]githubapp.ReviewThread, error) {
	github.listCalls++

	return github.threads, nil
}

func (github *verdictGitHubDouble) ListReviews(
	context.Context,
	int64,
	domain.Repository,
	int,
) ([]githubapp.Review, error) {
	return github.reviews, nil
}

func (github *verdictGitHubDouble) ListIssueComments(
	context.Context,
	int64,
	domain.Repository,
	int,
) ([]githubapp.IssueComment, error) {
	return github.comments, nil
}

func (github *verdictGitHubDouble) DismissReview(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
	reviewID int64,
	_ string,
) (githubapp.Review, error) {
	github.dismissedID = append(github.dismissedID, reviewID)

	return githubapp.Review{ID: reviewID, State: reviewStateDismissed}, nil
}

func TestSynthesisDeduplicatesAndFiltersContradictedCandidates(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	fixture := newOrientGitFixture(t)
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	base := fixture.commit(
		t,
		map[string]string{
			"internal/auth/token.go":  "package auth\n\nfunc Parse(raw string) (string, error) {\n\treturn raw, nil\n}\n",
			"internal/api/handler.go": "package api\n\nfunc Handle(raw string) string {\n\treturn raw\n}\n",
			"docs/guide.md":           "# Guide\n\nOld text.\n",
		},
		"Base commit",
		now,
	)
	head := fixture.commit(
		t,
		map[string]string{
			"internal/auth/token.go":  "package auth\n\nfunc Parse(raw string) (string, error) {\n\tif raw == \"\" {\n\t\treturn \"\", nil\n\t}\n\treturn raw, nil\n}\n",
			"internal/api/handler.go": "package api\n\nfunc Handle(raw string) string {\n\tif raw == \"debug\" {\n\t\treturn \"ok\"\n\t}\n\treturn raw\n}\n",
			"docs/guide.md":           "# Guide\n\nUpdated text.\n",
		},
		"Update token parsing and handler",
		now.Add(time.Minute),
	)

	manifest, _ := buildTestManifest(
		t,
		fixture,
		base,
		head,
		"",
		"Update token parsing and handler",
		"Adds empty token guard and debug branch.",
		policy,
	)

	plan := domain.ReviewPlan{
		Thesis:            "Adds empty token handling and a debug branch to the API handler.",
		CrossCuttingRisks: []string{"Empty tokens might bypass authentication checks."},
		Areas: []domain.ReviewArea{
			{
				ID:       "auth-core",
				Title:    "Authentication parser",
				Priority: domain.AreaPriorityDeep,
				Files:    []string{"internal/auth/token.go"},
			},
			{
				ID:       "api-layer",
				Title:    "API handler",
				Priority: domain.AreaPriorityDeep,
				Files:    []string{"internal/api/handler.go"},
			},
			{
				ID:       "docs-skim",
				Title:    "Guide updates",
				Priority: domain.AreaPrioritySkim,
				Files:    []string{"docs/guide.md"},
			},
		},
	}

	duplicateAuthLow := domain.Finding{
		Surface:    domain.FindingFile,
		RuleID:     reviewrules.ID("error-handling"),
		Path:       "internal/auth/token.go",
		StartLine:  4,
		EndLine:    5,
		Title:      "Return an error for empty tokens",
		Body:       "Parse returns nil error for empty tokens.",
		Evidence:   `return "", nil`,
		Claim:      "Empty tokens return a nil error instead of failing authentication",
		Importance: 8,
	}
	duplicateAuthHigh := domain.Finding{
		Surface:    domain.FindingFile,
		RuleID:     reviewrules.ID("error-handling"),
		Path:       "internal/auth/token.go",
		StartLine:  4,
		EndLine:    6,
		Title:      "Reject empty tokens with an explicit error",
		Body:       "Returning nil error lets callers treat empty tokens as authenticated.",
		Evidence:   `return "", nil`,
		Claim:      "Empty tokens return a nil error instead of failing authentication",
		Importance: 9,
	}
	contradictedDebug := domain.Finding{
		Surface:    domain.FindingFile,
		RuleID:     reviewrules.ID("security"),
		Path:       "internal/api/handler.go",
		StartLine:  4,
		EndLine:    5,
		Title:      "Remove debug branch",
		Body:       "The debug branch returns ok unconditionally.",
		Evidence:   `if raw == "debug" {`,
		Claim:      "Debug branch bypasses handler logic",
		Importance: 8,
	}
	titleProseFinding := domain.Finding{
		Surface:          domain.FindingPullRequestTitle,
		CorrectionAction: domain.CorrectionReplace,
		RuleID:           reviewrules.ID("prose-clarity"),
		StartLine:        1,
		EndLine:          1,
		Title:            "Clarify pull request title",
		Body:             "State the concrete error behavior in the title.",
		Evidence:         "Update token parsing and handler",
		Claim:            "Title lacks concrete behavior",
		Suggestion:       "Reject empty tokens and add debug handler branch",
		Importance:       8,
	}

	areaResults := []domain.AreaResult{
		{
			AreaID:         "auth-core",
			Summary:        "Reviewed token parsing logic.",
			Findings:       []domain.Finding{duplicateAuthLow},
			CrossAreaNotes: []string{"API handler relies on Parse returning an error."},
			FilesInspected: []string{"internal/auth/token.go"},
		},
		{
			AreaID:         "api-layer",
			Summary:        "Reviewed handler routing and debug path.",
			Findings:       []domain.Finding{duplicateAuthHigh, contradictedDebug},
			CrossAreaNotes: []string{"Debug mode is enabled only in local dev tests."},
			FilesInspected: []string{"internal/api/handler.go"},
		},
	}

	threads := []githubapp.ReviewThread{
		{
			NodeID:   "thread-debug-settled",
			Resolved: true,
			RootComment: domain.ReviewComment{
				Author:    "alice",
				Path:      "internal/api/handler.go",
				StartLine: 4,
				EndLine:   5,
				Body:      "The debug branch is intentionally kept for local health checks.",
			},
		},
	}

	model := &fakeSynthesisModel{
		handler: func(call int, prompt string) (SynthesisCompletion, error) {
			if call != 1 {
				t.Fatalf("unexpected synthesis call %d", call)
			}

			for _, want := range []string{
				plan.Thesis,
				"Empty tokens might bypass authentication checks.",
				"internal/auth/token.go",
				"docs-skim",
				"Reviewed token parsing logic.",
				"API handler relies on Parse returning an error.",
				"1. [area:auth-core]",
				"2. [area:api-layer]",
				"3. [area:api-layer]",
				"4. [prose-audit]",
				"The debug branch is intentionally kept for local health checks.",
			} {
				if !strings.Contains(prompt, want) {
					t.Fatalf("stage 3 prompt missing %q:\n%s", want, prompt)
				}
			}

			return SynthesisCompletion{
				Model: "synth-model",
				Result: domain.SynthesisResult{
					// Keep both duplicate auth candidates and the prose candidate; omit contradicted candidate #3.
					KeepCandidateIDs: []int{1, 2, 4},
					Summary:          "Empty tokens now return early in parsing. The handler also adds a debug response. This third sentence must be trimmed.",
					ScopeNote:        "Skimmed docs/guide.md because it only edits text. Reviewed auth and API code in detail. All findings were cross-checked.",
				},
			}, nil
		},
	}

	outcome, err := synthesizeReview(
		context.Background(),
		model,
		nil,
		manifest,
		plan,
		areaResults,
		[]domain.Finding{titleProseFinding},
		nil,
		threads,
		nil,
		summaryCommentTestBotLogin,
		policy,
		64*1024,
		7,
	)
	if err != nil {
		t.Fatalf("synthesizeReview failed: %v", err)
	}

	if outcome.Requests != 1 || len(outcome.Models) != 1 || outcome.Models[0] != "synth-model" {
		t.Fatalf(
			"unexpected model accounting: requests=%d models=%v",
			outcome.Requests,
			outcome.Models,
		)
	}

	if len(outcome.Findings) != 1 {
		t.Fatalf(
			"expected 1 deduplicated file finding, got %d: %+v",
			len(outcome.Findings),
			outcome.Findings,
		)
	}

	if outcome.Findings[0].Importance != 9 || outcome.Findings[0].Path != "internal/auth/token.go" {
		t.Fatalf(
			"expected highest-importance deduplicated auth finding, got %+v",
			outcome.Findings[0],
		)
	}

	if len(outcome.MetadataFindings) != 1 ||
		outcome.MetadataFindings[0].EffectiveSurface() != domain.FindingPullRequestTitle {
		t.Fatalf("expected 1 metadata finding, got %+v", outcome.MetadataFindings)
	}

	if strings.Contains(outcome.Summary.Summary, "third sentence") {
		t.Fatalf("summary exceeded two-sentence cap: %q", outcome.Summary.Summary)
	}

	if !strings.Contains(outcome.ScopeNote, "All findings were cross-checked.") {
		t.Fatalf("ScopeNote was truncated by summary sentence cap: %q", outcome.ScopeNote)
	}
}

func TestSynthesisAttachesCrossFileDefectInlineAndFallsBackToPRFinding(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	fixture := newOrientGitFixture(t)
	now := time.Date(2026, 12, 11, 11, 0, 0, 0, time.UTC)

	base := fixture.commit(
		t,
		map[string]string{
			"internal/service/api.go":   "package service\n\nfunc Charge(amount int) error {\n\treturn nil\n}\n",
			"internal/worker/runner.go": "package worker\n\nimport \"example.com/service\"\n\nfunc Run() error {\n\treturn service.Charge(10)\n}\n",
			"config/schema_version.txt": "schema_version=1\n",
		},
		"Base commit",
		now,
	)
	head := fixture.commit(
		t,
		map[string]string{
			"internal/service/api.go": "package service\n\nfunc Charge(amount int, currency string) error {\n\treturn nil\n}\n",
		},
		"Add currency parameter to Charge",
		now.Add(time.Minute),
	)

	manifest, ref := buildTestManifest(
		t,
		fixture,
		base,
		head,
		"",
		"Add currency parameter to Charge",
		"Updates Charge signature for multi-currency billing.",
		policy,
	)

	baseInspector, err := NewManifestInspector(fixture, ref, manifest, policy, 64*1024, 10)
	if err != nil {
		t.Fatalf("NewManifestInspector failed: %v", err)
	}

	recording := &synthesisRecordingInspector{delegate: baseInspector}
	plan := domain.ReviewPlan{
		Thesis:            "Adds currency parameter to Charge.",
		CrossCuttingRisks: []string{"Unedited callers may fail to compile."},
		Areas: []domain.ReviewArea{
			{
				ID:       "service-api",
				Title:    "Billing service API",
				Priority: domain.AreaPriorityDeep,
				Files:    []string{"internal/service/api.go"},
			},
		},
	}
	areaResults := []domain.AreaResult{
		{
			AreaID:         "service-api",
			Summary:        "Charge signature changed to require currency.",
			CrossAreaNotes: []string{"Check internal/worker/runner.go for stale Charge call."},
			FilesInspected: []string{"internal/service/api.go"},
		},
	}

	model := &fakeSynthesisModel{
		handler: func(call int, prompt string) (SynthesisCompletion, error) {
			if call == 1 {
				return SynthesisCompletion{
					Model: "synth-model",
					InspectionRequests: []InspectionRequest{
						{
							Operation: InspectionReadFile,
							Target:    "internal/worker/runner.go",
							Ref:       "head",
							StartLine: 1,
							EndLine:   10,
							Reason:    "Verify whether runner.go updated its Charge call",
						},
						{
							Operation: InspectionReadFile,
							Target:    "config/schema_version.txt",
							Ref:       "head",
							StartLine: 1,
							EndLine:   5,
							Reason:    "Verify whether schema_version.txt needs a migration",
						},
					},
				}, nil
			}

			if call != 2 {
				t.Fatalf("stage 3 must allow at most 1 verification turn, got call %d", call)
			}

			if !strings.Contains(prompt, "return service.Charge(10)") {
				t.Fatalf("follow-up synthesis prompt omitted verified runner.go read:\n%s", prompt)
			}

			return SynthesisCompletion{
				Model: "synth-model",
				Result: domain.SynthesisResult{
					NewFindings: []domain.Finding{
						// Valid cross-file defect attached inline to the edited file api.go.
						{
							Surface:    domain.FindingFile,
							RuleID:     reviewrules.ID("contract"),
							Path:       "internal/service/api.go",
							StartLine:  3,
							EndLine:    3,
							Title:      "Update runner.go for the new Charge currency argument",
							Body:       "`internal/worker/runner.go` still calls `service.Charge(10)` without the new `currency` argument.",
							Evidence:   "func Charge(amount int, currency string) error {",
							Claim:      "Caller runner.go passes only one argument to Charge",
							Importance: 9,
						},
						// Invalid file finding targeting an unedited file (must be dropped by grounding/anchoring).
						{
							Surface:    domain.FindingFile,
							RuleID:     reviewrules.ID("contract"),
							Path:       "internal/worker/runner.go",
							StartLine:  6,
							EndLine:    6,
							Title:      "Unanchored unedited file finding",
							Body:       "Cannot anchor inline on an unedited file.",
							Evidence:   "return service.Charge(10)",
							Importance: 9,
						},
						// Valid PR-level fallback finding grounded against a snapshot file read.
						{
							Surface:          domain.FindingPullRequest,
							CorrectionAction: domain.CorrectionNone,
							RuleID:           reviewrules.ID("migration"),
							Title:            "Add billing schema migration file",
							Body:             "`config/schema_version.txt` remains at version 1 while multi-currency billing expects a migration file.",
							Evidence:         "schema_version=1",
							Claim:            "Missing multi-currency schema migration",
							Importance:       8,
						},
						// Invalid PR-level finding with hallucinated evidence (must be dropped).
						{
							Surface:          domain.FindingPullRequest,
							CorrectionAction: domain.CorrectionNone,
							RuleID:           reviewrules.ID("migration"),
							Title:            "Hallucinated migration defect",
							Body:             "Claims an ungrounded line exists.",
							Evidence:         "totally fabricated evidence line",
							Importance:       8,
						},
					},
					Summary: "Adds a required currency argument to Charge.",
				},
			}, nil
		},
	}

	outcome, err := synthesizeReview(
		context.Background(),
		model,
		recording,
		manifest,
		plan,
		areaResults,
		nil,
		nil,
		nil,
		nil,
		"custom-review-bot[bot]",
		policy,
		48*1024,
		8,
	)
	if err != nil {
		t.Fatalf("synthesizeReview failed: %v", err)
	}

	if outcome.Requests != 2 {
		t.Fatalf(
			"requests = %d, want 2 (1 initial + 1 post-verification finalization)",
			outcome.Requests,
		)
	}

	if len(recording.requests) != 2 {
		t.Fatalf("inspection calls = %d, want 2", len(recording.requests))
	}

	if len(outcome.Findings) != 1 {
		t.Fatalf(
			"expected 1 grounded inline finding on edited file, got %d: %+v",
			len(outcome.Findings),
			outcome.Findings,
		)
	}

	if outcome.Findings[0].Path != "internal/service/api.go" || outcome.Findings[0].StartLine != 3 {
		t.Fatalf("unexpected inline cross-file finding: %+v", outcome.Findings[0])
	}

	if len(outcome.PRFindings) != 1 {
		t.Fatalf(
			"expected 1 grounded PR fallback finding, got %d: %+v",
			len(outcome.PRFindings),
			outcome.PRFindings,
		)
	}

	if outcome.PRFindings[0].Title != "Add billing schema migration file" {
		t.Fatalf("unexpected PR fallback finding: %+v", outcome.PRFindings[0])
	}
}

func TestSynthesisResolvesPriorPRFindingAfterHumanReplyOrFix(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	fixture := newOrientGitFixture(t)
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	base := fixture.commit(
		t,
		map[string]string{"README.md": "# Demo\n"},
		"Base commit",
		now,
	)
	head := fixture.commit(
		t,
		map[string]string{"README.md": "# Demo\n\nUpdated.\n"},
		"Update README",
		now.Add(time.Minute),
	)

	manifest, _ := buildTestManifest(
		t,
		fixture,
		base,
		head,
		"",
		"Update README",
		"Documents the release workflow.",
		policy,
	)

	priorResolved := domain.Finding{
		Surface:          domain.FindingPullRequest,
		CorrectionAction: domain.CorrectionNone,
		RuleID:           reviewrules.ID("release-notes"),
		Title:            "Missing changelog entry",
		Body:             "Add a changelog entry for the release workflow change.",
		Evidence:         "Documents the release workflow.",
		Claim:            "Changelog entry missing",
		Importance:       8,
	}
	priorStillOpen := domain.Finding{
		Surface:          domain.FindingPullRequest,
		CorrectionAction: domain.CorrectionNone,
		RuleID:           reviewrules.ID("migration"),
		Title:            "Missing rollback documentation",
		Body:             "Document how to roll back the workflow update.",
		Evidence:         "Update README",
		Claim:            "Rollback instructions missing",
		Importance:       8,
	}
	priorUncertain := domain.Finding{
		Surface:          domain.FindingPullRequest,
		CorrectionAction: domain.CorrectionNone,
		RuleID:           reviewrules.ID("ops"),
		Title:            "Confirm deployment window",
		Body:             "Clarify whether the workflow change needs a maintenance window.",
		Evidence:         "Documents the release workflow.",
		Claim:            "Deployment window unclear",
		Importance:       7,
	}
	priorUnassessed := domain.Finding{
		Surface:          domain.FindingPullRequest,
		CorrectionAction: domain.CorrectionNone,
		RuleID:           reviewrules.ID("security"),
		Title:            "Verify token permissions",
		Body:             "Confirm whether the workflow token needs write access.",
		Evidence:         "Update README",
		Claim:            "Token permissions unverified",
		Importance:       7,
	}

	resolvedID := prFindingID(priorResolved)
	openID := prFindingID(priorStillOpen)
	uncertainID := prFindingID(priorUncertain)
	unassessedID := prFindingID(priorUnassessed)

	prComments := []githubapp.IssueComment{
		{
			ID:     1,
			Author: summaryCommentTestBotLogin,
			Body:   "## Review\n\nBot summary.\n" + marker.Summary(),
		},
		{
			ID:     2,
			Author: "author-human",
			Body:   "Changelog entries are auto-generated during release tagging, so no manual changelog file is needed.",
		},
	}

	model := &fakeSynthesisModel{
		handler: func(_ int, prompt string) (SynthesisCompletion, error) {
			for _, want := range []string{
				resolvedID,
				openID,
				uncertainID,
				unassessedID,
				"author-human: Changelog entries are auto-generated during release tagging",
			} {
				if !strings.Contains(prompt, want) {
					t.Fatalf("stage 3 prompt missing %q:\n%s", want, prompt)
				}
			}

			if strings.Contains(prompt, "Bot summary.") {
				t.Fatalf("stage 3 prompt must exclude bot summary comments:\n%s", prompt)
			}

			return SynthesisCompletion{
				Model: "synth-model",
				Result: domain.SynthesisResult{
					PRFindingAssessments: []domain.PullRequestFindingAssessment{
						{
							FindingID:  resolvedID,
							Resolution: domain.ResolutionResolved,
							Reason:     "Author confirmed changelogs are generated automatically at release time.",
						},
						{
							FindingID:  openID,
							Resolution: domain.ResolutionOpen,
							Reason:     "Rollback steps are still absent.",
						},
						{
							FindingID:  uncertainID,
							Resolution: domain.ResolutionUncertain,
							Reason:     "No deployment window reply was provided.",
						},
						// Intentionally omit unassessedID to verify partial responses never silently drop items.
					},
					Summary: "Updates the README to document the release workflow.",
				},
			}, nil
		},
	}

	outcome, err := synthesizeReview(
		context.Background(),
		model,
		nil,
		manifest,
		domain.ReviewPlan{Thesis: "Updates README documentation."},
		nil,
		nil,
		[]domain.Finding{priorResolved, priorStillOpen, priorUncertain, priorUnassessed},
		nil,
		prComments,
		summaryCommentTestBotLogin,
		policy,
		64*1024,
		7,
	)
	if err != nil {
		t.Fatalf("synthesizeReview failed: %v", err)
	}

	if len(outcome.PRFindings) != 3 {
		t.Fatalf(
			"expected 3 retained PR findings (open, uncertain, unassessed), got %d: %+v",
			len(outcome.PRFindings),
			outcome.PRFindings,
		)
	}

	for _, finding := range outcome.PRFindings {
		if finding.Title == priorResolved.Title {
			t.Fatalf("resolved prior PR finding was not dropped: %+v", finding)
		}
	}
}

func TestValidateInlineVerdictAcceptsValidPRFindings(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	job := summaryCommentTestJob()

	validPRFinding := domain.Finding{
		Surface:          domain.FindingPullRequest,
		CorrectionAction: domain.CorrectionNone,
		RuleID:           reviewrules.ID("migration"),
		Title:            "Add schema migration file",
		Body:             "The binary schema update requires a companion SQL migration.",
		Evidence:         "Updates schema for v2.",
		Importance:       9,
	}

	t.Run(
		"accepts REQUEST_CHANGES with valid PRFinding and no inline threads",
		func(t *testing.T) {
			t.Parallel()

			gh := &verdictGitHubDouble{
				comments: []githubapp.IssueComment{
					{
						ID:     11,
						Author: summaryCommentTestBotLogin,
						Body:   "## Review\n\n" + marker.Summary(),
					},
				},
			}
			service := &Service{
				github:       gh,
				botLogin:     summaryCommentTestBotLogin,
				reviewPolicy: policy,
			}
			summary := Summary{
				Head:       job.Head,
				Decision:   domain.ReviewDecisionRequestChanges,
				PRFindings: []domain.Finding{validPRFinding},
			}

			if err := service.validateInlineVerdict(
				context.Background(),
				job,
				summary,
			); err != nil {
				t.Fatalf("validateInlineVerdict rejected valid PRFindings: %v", err)
			}

			if gh.listCalls != 0 {
				t.Fatalf(
					"expected validateInlineVerdict to short-circuit on valid PRFindings without listing threads, got %d calls",
					gh.listCalls,
				)
			}

			body, err := RenderBody(summary)
			if err != nil {
				t.Fatalf("RenderBody failed: %v", err)
			}

			for _, want := range []string{
				"Resolve the open pull request findings.",
				"#### Pull request findings",
				"##### Add schema migration file",
				"The binary schema update requires a companion SQL migration.",
			} {
				if !strings.Contains(body, want) {
					t.Fatalf("rendered summary comment missing %q:\n%s", want, body)
				}
			}

			nativeBody, err := service.nativeVerdictBody(context.Background(), job, summary)
			if err != nil {
				t.Fatalf("nativeVerdictBody failed for PRFinding rejection: %v", err)
			}

			if !strings.Contains(nativeBody, "Add schema migration file") {
				t.Fatalf("native rejection body omitted PRFinding label:\n%s", nativeBody)
			}
		},
	)

	t.Run(
		"rejects invalid surface in PRFindings",
		func(t *testing.T) {
			t.Parallel()

			service := &Service{
				github:       &verdictGitHubDouble{},
				botLogin:     summaryCommentTestBotLogin,
				reviewPolicy: policy,
			}
			invalidSurface := domain.Finding{
				Surface:    domain.FindingFile,
				RuleID:     reviewrules.ID("bug"),
				Path:       "main.go",
				StartLine:  1,
				EndLine:    1,
				Title:      "Wrong surface",
				Body:       "File findings do not belong in PRFindings.",
				Evidence:   "package main",
				Importance: 9,
			}
			summary := Summary{
				Head:       job.Head,
				Decision:   domain.ReviewDecisionRequestChanges,
				PRFindings: []domain.Finding{invalidSurface},
			}

			if err := service.validateInlineVerdict(
				context.Background(),
				job,
				summary,
			); err == nil {
				t.Fatal("validateInlineVerdict accepted non-pull_request surface in PRFindings")
			}
		},
	)

	t.Run(
		"rejects invalid FindingPullRequest payload in PRFindings",
		func(t *testing.T) {
			t.Parallel()

			service := &Service{
				github:       &verdictGitHubDouble{},
				botLogin:     summaryCommentTestBotLogin,
				reviewPolicy: policy,
			}
			invalidPayload := validPRFinding
			invalidPayload.StartLine = 5
			invalidPayload.EndLine = 5

			summary := Summary{
				Head:       job.Head,
				Decision:   domain.ReviewDecisionRequestChanges,
				PRFindings: []domain.Finding{invalidPayload},
			}

			if err := service.validateInlineVerdict(
				context.Background(),
				job,
				summary,
			); err == nil {
				t.Fatal(
					"validateInlineVerdict accepted invalid FindingPullRequest with non-zero lines",
				)
			}
		},
	)

	t.Run(
		"rejects REQUEST_CHANGES when threads metadata and PRFindings are all empty",
		func(t *testing.T) {
			t.Parallel()

			service := &Service{
				github:       &verdictGitHubDouble{},
				botLogin:     summaryCommentTestBotLogin,
				reviewPolicy: policy,
			}
			summary := Summary{
				Head:     job.Head,
				Decision: domain.ReviewDecisionRequestChanges,
			}

			if err := service.validateInlineVerdict(
				context.Background(),
				job,
				summary,
			); err == nil {
				t.Fatal(
					"validateInlineVerdict accepted REQUEST_CHANGES without any actionable finding",
				)
			}
		},
	)
}

func TestVerdictApprovesCleanPRWithSkippedLedgerFile(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	fixture := newOrientGitFixture(t)
	now := time.Date(2026, 12, 11, 13, 0, 0, 0, time.UTC)

	base := fixture.commit(
		t,
		map[string]string{
			"internal/math/add.go":   "package math\n\nfunc Add(a, b int) int { return a + b }\n",
			".go-mk-applied-notices": "notice-001\n",
		},
		"Base commit",
		now,
	)
	head := fixture.commit(
		t,
		map[string]string{
			"internal/math/add.go":   "package math\n\nfunc Add(left, right int) int { return left + right }\n",
			".go-mk-applied-notices": "notice-001\nnotice-002\n",
		},
		"Rename Add parameters and update ledger",
		now.Add(time.Minute),
	)

	manifest, ref := buildTestManifest(
		t,
		fixture,
		base,
		head,
		"",
		"Rename Add parameters",
		"Improves parameter readability and updates the go-mk ledger.",
		policy,
	)

	// Ensure .go-mk-applied-notices is marked AutoSkip in the manifest.
	foundLedger := false

	for index := range manifest.Files {
		if manifest.Files[index].Path == ".go-mk-applied-notices" {
			manifest.Files[index].AutoSkip = true
			manifest.Files[index].AutoSkipReason = "generated ledger file"
			foundLedger = true
		}
	}

	if !foundLedger {
		t.Fatal("expected .go-mk-applied-notices in manifest")
	}

	plan := domain.ReviewPlan{
		Thesis: "Renames parameters in Add and records a go-mk notice entry.",
		Areas: []domain.ReviewArea{
			{
				ID:       "math-core",
				Title:    "Math helpers",
				Priority: domain.AreaPriorityDeep,
				Files:    []string{"internal/math/add.go"},
			},
			{
				ID:        autoSkipAreaID,
				Title:     "Skipped ledger files",
				Priority:  domain.AreaPrioritySkip,
				Files:     []string{".go-mk-applied-notices"},
				Rationale: "Generated notice ledger file.",
			},
		},
	}
	areaResults := []domain.AreaResult{
		{
			AreaID:         "math-core",
			Summary:        "Reviewed parameter rename in Add with no defects.",
			FilesInspected: []string{"internal/math/add.go"},
		},
	}

	scopeNoteThreeSentences := "Reviewed internal/math/add.go in full detail. " +
		"Skipped .go-mk-applied-notices as a generated ledger file. " +
		"No other files required inspection on this pull request."

	model := &fakeSynthesisModel{
		handler: func(_ int, prompt string) (SynthesisCompletion, error) {
			if !strings.Contains(prompt, ".go-mk-applied-notices") {
				t.Fatalf("stage 3 prompt omitted skipped ledger file:\n%s", prompt)
			}

			return SynthesisCompletion{
				Model: "synth-model",
				Result: domain.SynthesisResult{
					Summary:   "Renames the Add parameters for clarity. Behavior stays identical. Extra third sentence should be dropped.",
					ScopeNote: scopeNoteThreeSentences,
				},
			}, nil
		},
	}

	outcome, err := synthesizeReview(
		context.Background(),
		model,
		nil,
		manifest,
		plan,
		areaResults,
		nil,
		nil,
		nil,
		nil,
		summaryCommentTestBotLogin,
		policy,
		64*1024,
		7,
	)
	if err != nil {
		t.Fatalf("synthesizeReview failed: %v", err)
	}

	service := &Service{
		github:       &verdictGitHubDouble{},
		botLogin:     summaryCommentTestBotLogin,
		reviewPolicy: policy,
		now:          func() time.Time { return now.Add(2 * time.Minute) },
	}
	job := domain.ReviewJob{
		DeliveryID:     "delivery-clean-ledger",
		PullRequestRef: ref,
	}

	summary, err := service.decideHumanReviewPublication(
		context.Background(),
		job,
		humanPublicationInputs{
			head:          head,
			published:     outcome.Findings,
			metadata:      outcome.MetadataFindings,
			prFindings:    outcome.PRFindings,
			report:        outcome.Summary,
			scopeNote:     outcome.ScopeNote,
			models:        outcome.Models,
			filesReviewed: 1,
			requests:      outcome.Requests,
			metadataRev:   diff.PullRequestRevision(manifest.PullRequest),
			allStagesDone: true,
			startedAt:     now,
			minImportance: 7,
		},
	)
	if err != nil {
		t.Fatalf("decideHumanReviewPublication failed: %v", err)
	}

	if summary.Decision != domain.ReviewDecisionApprove {
		t.Fatalf("decision = %q, want %q", summary.Decision, domain.ReviewDecisionApprove)
	}

	if summary.ApprovalWithheld {
		t.Fatal("ApprovalWithheld = true, want false for skipped ledger file")
	}

	nativeBody, err := service.nativeVerdictBody(context.Background(), job, summary)
	if err != nil {
		t.Fatalf("nativeVerdictBody failed: %v", err)
	}

	if nativeBody != "" {
		t.Fatalf("APPROVE native review body = %q, want empty string", nativeBody)
	}

	if strings.Contains(summary.Report.Summary, "Extra third sentence") {
		t.Fatalf("summary prose was not capped at two sentences: %q", summary.Report.Summary)
	}

	if summary.ScopeNote != scopeNoteThreeSentences {
		t.Fatalf(
			"ScopeNote = %q, want full 3-sentence note %q",
			summary.ScopeNote,
			scopeNoteThreeSentences,
		)
	}

	renderedBody, err := RenderBody(summary)
	if err != nil {
		t.Fatalf("RenderBody failed: %v", err)
	}

	if !strings.Contains(renderedBody, "### Review scope") ||
		!strings.Contains(renderedBody, scopeNoteThreeSentences) {
		t.Fatalf("rendered body omitted full ScopeNote:\n%s", renderedBody)
	}

	for _, unwanted := range []string{
		approvalWithheldMarker,
		"### Omissions",
		"Extra third sentence",
	} {
		if strings.Contains(renderedBody, unwanted) {
			t.Fatalf("clean approval body must not contain %q:\n%s", unwanted, renderedBody)
		}
	}
}

func TestValidatePullRequestFindingSplitsDiffAndNonDiffGrounding(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	ruleID := policy.Catalog().TechnicalIDs()[0]

	unprefixed := domain.Finding{
		Surface:    domain.FindingPullRequest,
		RuleID:     ruleID,
		Title:      "Reject unprefixed non-diff match",
		Body:       "Evidence stripping must not match unprefixed text against Markdown bullets.",
		Evidence:   "list item",
		Claim:      "Distinct claim for bullet test.",
		Importance: 9,
	}
	if _, ok := validatePullRequestFinding(t.Context(), unprefixed, "", "- list item", 7); ok {
		t.Fatal("validatePullRequestFinding stripped '-' from non-diff pull request text")
	}

	exactBullet := unprefixed
	exactBullet.Evidence = "- list item"
	if _, ok := validatePullRequestFinding(t.Context(), exactBullet, "", "- list item", 7); !ok {
		t.Fatal("validatePullRequestFinding rejected exact non-diff Markdown bullet match")
	}

	addedCode := unprefixed
	addedCode.Evidence = "return err"
	if _, ok := validatePullRequestFinding(t.Context(), addedCode, "+return err", "", 7); !ok {
		t.Fatal("validatePullRequestFinding rejected unprefixed evidence matching diff line")
	}
}

func TestSamePRFindingPreservesDistinctClaimsWithSharedEvidence(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	ruleID := policy.Catalog().TechnicalIDs()[0]

	first := domain.Finding{
		Surface:    domain.FindingPullRequest,
		RuleID:     ruleID,
		Title:      "Add caller validation",
		Body:       "The pull request skips caller validation across entry points.",
		Evidence:   "Update workers and endpoints",
		Claim:      "Entry points omit caller validation.",
		Importance: 9,
	}
	second := domain.Finding{
		Surface:    domain.FindingPullRequest,
		RuleID:     ruleID,
		Title:      "Add schema migration",
		Body:       "The pull request omits the migration script referenced by the title.",
		Evidence:   "Update workers and endpoints",
		Claim:      "Schema migration file is missing.",
		Importance: 9,
	}

	if samePRFinding(first, second) {
		t.Fatal("samePRFinding collapsed distinct PR findings with differing claims")
	}

	deduped := dedupeFindingsBy([]domain.Finding{first, second}, samePRFinding)
	if len(deduped) != 2 {
		t.Fatalf("len(deduped) = %d, want 2", len(deduped))
	}
}
