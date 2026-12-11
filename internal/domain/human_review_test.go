package domain_test

import (
	"testing"

	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

func TestFindingPullRequestValidation(t *testing.T) {
	valid := domain.Finding{
		Surface:          domain.FindingPullRequest,
		CorrectionAction: domain.CorrectionNone,
		RuleID:           reviewrules.ID("functional_correctness"),
		Title:            "Missing migration for new column",
		Body:             "The repository writes the new column, while the migration directory omits the DDL change.",
		Evidence:         "INSERT INTO reviews (scope_note) VALUES (?)",
		Importance:       8,
	}

	if err := valid.Validate(); err != nil {
		t.Fatalf("valid pull request finding with CorrectionNone failed: %v", err)
	}

	emptyAction := valid
	emptyAction.CorrectionAction = ""
	if err := emptyAction.Validate(); err != nil {
		t.Fatalf("valid pull request finding with empty CorrectionAction failed: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*domain.Finding)
	}{
		{
			name: "non-empty path",
			mutate: func(finding *domain.Finding) {
				finding.Path = "internal/review/run.go"
			},
		},
		{
			name: "non-empty commit sha",
			mutate: func(finding *domain.Finding) {
				finding.CommitSHA = "a3c4f1cac7f595bc824704b9d2a1f1191630dc32"
			},
		},
		{
			name: "non-zero start line",
			mutate: func(finding *domain.Finding) {
				finding.StartLine = 10
			},
		},
		{
			name: "non-zero end line",
			mutate: func(finding *domain.Finding) {
				finding.EndLine = 12
			},
		},
		{
			name: "replace correction with suggestion",
			mutate: func(finding *domain.Finding) {
				finding.CorrectionAction = domain.CorrectionReplace
				finding.Suggestion = "ALTER TABLE reviews ADD COLUMN scope_note TEXT;"
			},
		},
		{
			name: "delete correction",
			mutate: func(finding *domain.Finding) {
				finding.CorrectionAction = domain.CorrectionDelete
			},
		},
		{
			name: "non-empty suggestion with CorrectionNone",
			mutate: func(finding *domain.Finding) {
				finding.Suggestion = "unexpected text"
			},
		},
		{
			name: "empty evidence",
			mutate: func(finding *domain.Finding) {
				finding.Evidence = "   "
			},
		},
		{
			name: "empty rule id",
			mutate: func(finding *domain.Finding) {
				finding.RuleID = ""
			},
		},
		{
			name: "empty title",
			mutate: func(finding *domain.Finding) {
				finding.Title = ""
			},
		},
		{
			name: "empty body",
			mutate: func(finding *domain.Finding) {
				finding.Body = ""
			},
		},
		{
			name: "importance below range",
			mutate: func(finding *domain.Finding) {
				finding.Importance = 0
			},
		},
		{
			name: "importance above range",
			mutate: func(finding *domain.Finding) {
				finding.Importance = 11
			},
		},
	}

	for _, testCase := range cases {
		t.Run(
			testCase.name,
			func(t *testing.T) {
				candidate := valid
				testCase.mutate(&candidate)

				if err := candidate.Validate(); err == nil {
					t.Fatalf("Validate() returned nil for invalid case %q", testCase.name)
				}
			},
		)
	}
}

func TestReviewPlanValidation(t *testing.T) {
	if priority, err := domain.ParseAreaPriority("deep"); err != nil ||
		priority != domain.AreaPriorityDeep {
		t.Fatalf(
			"ParseAreaPriority(deep) = (%q, %v), want (%q, nil)",
			priority,
			err,
			domain.AreaPriorityDeep,
		)
	}

	if _, err := domain.ParseAreaPriority("urgent"); err == nil {
		t.Fatal("ParseAreaPriority(urgent) returned nil, want error")
	}

	validPlan := domain.ReviewPlan{
		Thesis: "Move review orchestration to staged orientation, area review, and synthesis.",
		CrossCuttingRisks: []string{
			"Checkpoint state must match the active review policy fingerprint.",
		},
		Areas: []domain.ReviewArea{
			{
				ID:       "domain-contracts",
				Title:    "Domain contracts",
				Priority: domain.AreaPriorityDeep,
				Files: []string{
					"internal/domain/review.go",
					"internal/domain/human_review.go",
				},
				FocusQuestions: []string{
					"Does Finding.Validate enforce zero coordinates for pull_request findings?",
				},
				Rationale: "Core types govern all downstream stages.",
			},
			{
				ID:        "service-settings",
				Title:     "Service settings",
				Priority:  domain.AreaPrioritySkim,
				Files:     []string{"config/review-service.json"},
				Rationale: "Budget defaults require positive values.",
			},
		},
	}

	if err := validPlan.Validate(); err != nil {
		t.Fatalf("valid plan failed validation: %v", err)
	}

	invalidPlans := []struct {
		name string
		plan domain.ReviewPlan
	}{
		{
			name: "empty thesis",
			plan: domain.ReviewPlan{
				Thesis: "   ",
				Areas:  validPlan.Areas,
			},
		},
		{
			name: "unknown priority",
			plan: domain.ReviewPlan{
				Thesis: validPlan.Thesis,
				Areas: []domain.ReviewArea{
					{
						ID:       "bad-priority",
						Title:    "Bad priority",
						Priority: domain.AreaPriority("critical"),
						Files:    []string{"main.go"},
					},
				},
			},
		},
		{
			name: "duplicate area id",
			plan: domain.ReviewPlan{
				Thesis: validPlan.Thesis,
				Areas: []domain.ReviewArea{
					validPlan.Areas[0],
					{
						ID:       "domain-contracts",
						Title:    "Duplicate area",
						Priority: domain.AreaPrioritySkip,
						Files:    []string{"README.md"},
					},
				},
			},
		},
		{
			name: "area without files",
			plan: domain.ReviewPlan{
				Thesis: validPlan.Thesis,
				Areas: []domain.ReviewArea{
					{
						ID:       "empty-files",
						Title:    "Empty files",
						Priority: domain.AreaPriorityDeep,
					},
				},
			},
		},
	}

	for _, testCase := range invalidPlans {
		t.Run(
			testCase.name,
			func(t *testing.T) {
				if err := testCase.plan.Validate(); err == nil {
					t.Fatalf("ReviewPlan.Validate() returned nil for %q", testCase.name)
				}
			},
		)
	}

	validFileFinding := domain.Finding{
		Surface:          domain.FindingFile,
		CorrectionAction: domain.CorrectionNone,
		RuleID:           reviewrules.ID("functional_correctness"),
		Path:             "internal/domain/review.go",
		StartLine:        210,
		EndLine:          215,
		Title:            "Check nil guard",
		Body:             "Validate the surface before returning.",
		Evidence:         "if err := finding.validateSurface(); err != nil {",
		Importance:       7,
	}

	validPRFinding := domain.Finding{
		Surface:          domain.FindingPullRequest,
		CorrectionAction: domain.CorrectionNone,
		RuleID:           reviewrules.ID("functional_correctness"),
		Title:            "Missing caller update",
		Body:             "The worker still sends the removed field.",
		Evidence:         "MaxChunks: 60",
		Importance:       8,
	}

	validAreaResult := domain.AreaResult{
		AreaID:         "domain-contracts",
		Summary:        "Reviewed domain validation rules and pull request finding checks.",
		Findings:       []domain.Finding{validFileFinding},
		CrossAreaNotes: []string{"Check switch statements in internal/diff/metadata.go."},
		FilesInspected: []string{"internal/domain/review.go"},
	}

	if err := validAreaResult.Validate(); err != nil {
		t.Fatalf("valid AreaResult failed validation: %v", err)
	}

	invalidAreaResult := validAreaResult
	invalidAreaResult.Summary = ""
	if err := invalidAreaResult.Validate(); err == nil {
		t.Fatal("AreaResult with empty summary returned nil, want error")
	}

	validSynthesis := domain.SynthesisResult{
		KeepCandidateIDs: []int{1, 3},
		MergedFindings:   []domain.Finding{validFileFinding},
		NewFindings:      []domain.Finding{validPRFinding},
		PRFindingAssessments: []domain.PullRequestFindingAssessment{
			{
				FindingID:  "pr-finding-1",
				Resolution: domain.ResolutionResolved,
				Reason:     "The latest commit adds the missing database migration.",
			},
		},
		Summary:   "The pull request introduces the new domain types and validates every required field.",
		ScopeNote: "Skipped generated lockfiles.",
	}

	if err := validSynthesis.Validate(); err != nil {
		t.Fatalf("valid SynthesisResult failed validation: %v", err)
	}

	invalidSyntheses := []struct {
		name   string
		mutate func(*domain.SynthesisResult)
	}{
		{
			name: "empty summary",
			mutate: func(result *domain.SynthesisResult) {
				result.Summary = ""
			},
		},
		{
			name: "zero candidate id",
			mutate: func(result *domain.SynthesisResult) {
				result.KeepCandidateIDs = []int{0}
			},
		},
		{
			name: "negative candidate id",
			mutate: func(result *domain.SynthesisResult) {
				result.KeepCandidateIDs = []int{-2}
			},
		},
		{
			name: "duplicate candidate id",
			mutate: func(result *domain.SynthesisResult) {
				result.KeepCandidateIDs = []int{1, 1}
			},
		},
		{
			name: "invalid assessment resolution",
			mutate: func(result *domain.SynthesisResult) {
				result.PRFindingAssessments = []domain.PullRequestFindingAssessment{
					{
						FindingID:  "pr-finding-1",
						Resolution: domain.Resolution("unknown"),
						Reason:     "Invalid resolution value.",
					},
				}
			},
		},
		{
			name: "duplicate assessment id",
			mutate: func(result *domain.SynthesisResult) {
				result.PRFindingAssessments = []domain.PullRequestFindingAssessment{
					{
						FindingID:  "pr-finding-1",
						Resolution: domain.ResolutionOpen,
						Reason:     "Still open.",
					},
					{
						FindingID:  "pr-finding-1",
						Resolution: domain.ResolutionResolved,
						Reason:     "Duplicate id.",
					},
				}
			},
		},
	}

	for _, testCase := range invalidSyntheses {
		t.Run(
			"synthesis/"+testCase.name,
			func(t *testing.T) {
				candidate := validSynthesis
				testCase.mutate(&candidate)

				if err := candidate.Validate(); err == nil {
					t.Fatalf("SynthesisResult.Validate() returned nil for %q", testCase.name)
				}
			},
		)
	}
}
