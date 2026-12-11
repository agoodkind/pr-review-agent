package review

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/policytest"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

func buildLargeTwoHunkGoSource(hunk1Body string, hunk2Body string) string {
	var builder strings.Builder

	builder.WriteString("package engine\n\n")
	builder.WriteString("func ProcessBatch(items []string) int {\n")
	builder.WriteString(hunk1Body)
	builder.WriteString("}\n\n")

	for index := range 100 {
		fmt.Fprintf(&builder, "func helperPadding%03d(v int) int { return v + %d }\n", index, index)
	}

	builder.WriteString("\nfunc FinalizeBatch(count int) int {\n")
	builder.WriteString(hunk2Body)
	builder.WriteString("}\n")

	return builder.String()
}

func repeatPaddingLines(prefix string, count int) string {
	var builder strings.Builder

	filler := strings.Repeat("x", 900)
	for index := range count {
		fmt.Fprintf(&builder, "\t// %s line %03d %s\n", prefix, index, filler)
	}

	return builder.String()
}

func TestAreaAgentPullsDiffsAndCompactsAcrossTurns(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	fixture := newOrientGitFixture(t)
	now := time.Date(2026, 12, 10, 14, 0, 0, 0, time.UTC)

	baseSource := buildLargeTwoHunkGoSource("\treturn len(items)\n", "\treturn count\n")
	headHunk1 := "\tif len(items) == 0 {\n\t\treturn -1\n\t}\n" +
		repeatPaddingLines("hunk1", 20) +
		"\treturn len(items)\n"
	headHunk2 := "\tif count < 0 {\n\t\treturn 0\n\t}\n" +
		repeatPaddingLines("hunk2", 20) +
		"\treturn count + 1\n"
	headSource := buildLargeTwoHunkGoSource(headHunk1, headHunk2)

	base := fixture.commit(
		t,
		map[string]string{
			"AGENTS.md":                    "Never return negative counts from ProcessBatch.\n",
			"internal/engine/processor.go": baseSource,
			"internal/caller/consumer.go":  "package caller\n\nimport \"example.com/engine\"\n\nfunc Run(items []string) int {\n\treturn engine.ProcessBatch(items)\n}\n",
		},
		"Base commit",
		now,
	)

	head := fixture.commit(
		t,
		map[string]string{
			"internal/engine/processor.go": headSource,
		},
		"Expand ProcessBatch and FinalizeBatch validation",
		now.Add(time.Minute),
	)

	manifest, ref := buildTestManifest(
		t,
		fixture,
		base,
		head,
		"",
		"Expand batch processor validation",
		"Adds guards to ProcessBatch and FinalizeBatch.",
		policy,
	)

	if len(manifest.Files) != 1 || manifest.Files[0].PatchBytes <= defaultInlineAreaDiffBytes {
		t.Fatalf(
			"expected processor.go patch > %d bytes, got files=%d patchBytes=%d",
			defaultInlineAreaDiffBytes,
			len(manifest.Files),
			manifest.Files[0].PatchBytes,
		)
	}

	if len(manifest.Files[0].Hunks) != 2 {
		t.Fatalf("expected 2 hunks in processor.go, got %d", len(manifest.Files[0].Hunks))
	}

	inspector, err := NewManifestInspector(fixture, ref, manifest, policy, 64*1024, 10)
	if err != nil {
		t.Fatalf("NewManifestInspector failed: %v", err)
	}

	plan := domain.ReviewPlan{
		Thesis:            "Updates ProcessBatch and FinalizeBatch guard clauses.",
		CrossCuttingRisks: []string{"Callers may not expect negative returns from ProcessBatch."},
		Areas: []domain.ReviewArea{
			{
				ID:             "engine-batch",
				Title:          "Batch processing engine",
				Priority:       domain.AreaPriorityDeep,
				Files:          []string{"internal/engine/processor.go"},
				FocusQuestions: []string{"Verify ProcessBatch return contract with callers."},
				Rationale:      "Core batching implementation.",
			},
		},
	}

	technicalRule := policy.Catalog().TechnicalIDs()[0]

	const (
		areaOverheadBytes = 2048
		tightBudgetBytes  = 45000
	)

	model := &fakeHumanReviewModel{
		orientPrompts:  nil,
		areaPrompts:    nil,
		orientOverhead: 0,
		areaOverhead:   areaOverheadBytes,
		orientHandler:  nil,
		areaHandler: func(call int, prompt string) (AreaCompletion, error) {
			if len(prompt)+areaOverheadBytes > tightBudgetBytes {
				t.Fatalf(
					"turn %d request bytes %d exceeds budget %d",
					call,
					len(prompt)+areaOverheadBytes,
					tightBudgetBytes,
				)
			}

			switch call {
			case 1:
				for _, expected := range []string{
					plan.Thesis,
					plan.CrossCuttingRisks[0],
					"Never return negative counts from ProcessBatch.",
					"Batch processing engine",
					"Verify ProcessBatch return contract with callers.",
					"Open thread on ProcessBatch",
					"hunk 1:",
					"hunk 2:",
					"ProcessBatch",
					"FinalizeBatch",
					"exceed the inline budget",
				} {
					if !strings.Contains(prompt, expected) {
						t.Fatalf("turn 1 prompt missing %q", expected)
					}
				}

				if strings.Contains(prompt, "hunk1 line 010") {
					t.Fatalf("turn 1 prompt must not inline large area diff")
				}

				return AreaCompletion{
					Result: domain.AreaResult{
						AreaID:         "",
						Summary:        "",
						Findings:       nil,
						CrossAreaNotes: nil,
						FilesInspected: nil,
					},
					InspectionRequests: []InspectionRequest{
						{
							Operation: InspectionReadDiff,
							Target:    "internal/engine/processor.go",
							Query:     "",
							Ref:       "",
							HunkIndex: 1,
							StartLine: 0,
							EndLine:   0,
							Reason:    "Inspect ProcessBatch diff in hunk 1.",
						},
					},
					Model: "test-area-model",
				}, nil
			case 2:
				if !strings.Contains(prompt, "return -1") {
					t.Fatalf("turn 2 prompt missing hunk 1 read_diff output")
				}

				return AreaCompletion{
					Result: domain.AreaResult{
						AreaID:         "",
						Summary:        "",
						Findings:       nil,
						CrossAreaNotes: nil,
						FilesInspected: nil,
					},
					InspectionRequests: []InspectionRequest{
						{
							Operation: InspectionReadDiff,
							Target:    "internal/engine/processor.go",
							Query:     "",
							Ref:       "",
							HunkIndex: 2,
							StartLine: 0,
							EndLine:   0,
							Reason:    "Inspect FinalizeBatch diff in hunk 2.",
						},
					},
					Model: "test-area-model",
				}, nil
			case 3:
				if !strings.Contains(prompt, "return count + 1") {
					t.Fatalf("turn 3 prompt missing hunk 2 read_diff output")
				}

				return AreaCompletion{
					Result: domain.AreaResult{
						AreaID:         "",
						Summary:        "",
						Findings:       nil,
						CrossAreaNotes: nil,
						FilesInspected: nil,
					},
					InspectionRequests: []InspectionRequest{
						{
							Operation: InspectionSearchRepository,
							Target:    "",
							Query:     "ProcessBatch",
							Ref:       "",
							HunkIndex: 0,
							StartLine: 0,
							EndLine:   0,
							Reason:    "Check callers of ProcessBatch.",
						},
					},
					Model: "test-area-model",
				}, nil
			default:
				if !strings.Contains(
					prompt,
					"[inspected read_diff internal/engine/processor.go hunk=1]",
				) {
					t.Fatalf("turn 4 prompt missing compacted receipt for hunk 1")
				}

				if strings.Contains(prompt, "hunk1 line 010") {
					t.Fatalf("turn 4 prompt did not compact older hunk 1 raw diff output")
				}

				if !strings.Contains(prompt, "internal/caller/consumer.go") {
					t.Fatalf("turn 4 prompt missing latest search_repository caller excerpt")
				}

				if !strings.Contains(prompt, plan.Thesis) {
					t.Fatalf("turn 4 prompt lost stable prefix thesis during compaction")
				}

				return AreaCompletion{
					Result: domain.AreaResult{
						AreaID:  "wrong-model-area-id",
						Summary: "ProcessBatch returns a negative sentinel for empty slices and FinalizeBatch increments non-negative counts.",
						CrossAreaNotes: []string{
							"Caller consumer.go passes ProcessBatch return value directly.",
						},
						FilesInspected: []string{"hallucinated/self_reported.go"},
						Findings: []domain.Finding{
							{
								Surface:          domain.FindingFile,
								CommitSHA:        "",
								Path:             "internal/engine/processor.go",
								StartLine:        5,
								EndLine:          5,
								Title:            "Negative sentinel breaks caller contract",
								Body:             "`ProcessBatch` returns `-1` when `items` is empty, violating `AGENTS.md`.",
								Evidence:         "return -1",
								Claim:            "ProcessBatch returns -1 on empty input.",
								RuleID:           technicalRule,
								Importance:       9,
								Deduplication:    reviewrules.DeduplicateDefect,
								CorrectionAction: domain.CorrectionNone,
								Suggestion:       "",
							},
							{
								Surface:          domain.FindingFile,
								CommitSHA:        "",
								Path:             "internal/engine/processor.go",
								StartLine:        60,
								EndLine:          60,
								Title:            "Hallucinated line number in unchanged region",
								Body:             "Claims an unedited line number.",
								Evidence:         "return count + 1",
								Claim:            "Line coordinate does not exist in changed rows.",
								RuleID:           technicalRule,
								Importance:       8,
								Deduplication:    reviewrules.DeduplicateDefect,
								CorrectionAction: domain.CorrectionNone,
								Suggestion:       "",
							},
						},
					},
					InspectionRequests: nil,
					Model:              "test-area-model",
				}, nil
			}
		},
	}

	result, models, requests, err := runAreaAgent(
		t.Context(),
		model,
		inspector,
		manifest,
		plan,
		plan.Areas[0],
		"Open thread on ProcessBatch: avoid breaking callers.",
		policy,
		tightBudgetBytes,
		7,
	)
	if err != nil {
		t.Fatalf("runAreaAgent failed: %v", err)
	}

	if requests != 4 {
		t.Fatalf("requests = %d, want 4", requests)
	}

	if !slices.Equal(models, []string{"test-area-model"}) {
		t.Fatalf("models = %v, want [test-area-model]", models)
	}

	if result.AreaID != "engine-batch" {
		t.Fatalf("AreaID = %q, want engine-batch", result.AreaID)
	}

	wantInspected := []string{"internal/engine/processor.go"}
	if !slices.Equal(result.FilesInspected, wantInspected) {
		t.Fatalf("FilesInspected = %v, want %v", result.FilesInspected, wantInspected)
	}

	if !slices.Equal(inspector.InspectedDiffPaths(), wantInspected) {
		t.Fatalf(
			"inspector.InspectedDiffPaths() = %v, want %v",
			inspector.InspectedDiffPaths(),
			wantInspected,
		)
	}

	if len(
		result.Findings,
	) != 1 || result.Findings[0].Title != "Negative sentinel breaks caller contract" {
		t.Fatalf("Findings = %+v, want only grounded finding", result.Findings)
	}

	if len(result.CrossAreaNotes) != 1 {
		t.Fatalf("CrossAreaNotes = %v, want 1 note", result.CrossAreaNotes)
	}
}

func TestAreaAgentPromptExcludesProseCatalog(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	fixture := newOrientGitFixture(t)
	now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)

	base := fixture.commit(
		t,
		map[string]string{
			"internal/auth/token.go": "package auth\n\nfunc Valid(token string) bool {\n\treturn token != \"\"\n}\n",
		},
		"Base commit",
		now,
	)

	head := fixture.commit(
		t,
		map[string]string{
			"internal/auth/token.go": "package auth\n\nfunc Valid(token string) bool {\n\treturn len(token) > 3\n}\n",
		},
		"Require minimum token length",
		now.Add(time.Minute),
	)

	manifest, ref := buildTestManifest(
		t,
		fixture,
		base,
		head,
		"",
		"Enforce token length",
		"Requires tokens longer than three characters.",
		policy,
	)

	inspector, err := NewManifestInspector(fixture, ref, manifest, policy, 64*1024, 10)
	if err != nil {
		t.Fatalf("NewManifestInspector failed: %v", err)
	}

	areaSystemPrompt, err := AreaPolicy(policy, 7, nil)
	if err != nil {
		t.Fatalf("AreaPolicy failed: %v", err)
	}

	technicalRules := policy.Catalog().TechnicalIDs()
	proseRules := policy.Catalog().ProseIDs()
	if len(technicalRules) == 0 || len(proseRules) == 0 {
		t.Fatalf(
			"expected non-empty technical (%d) and prose (%d) rule sets",
			len(technicalRules),
			len(proseRules),
		)
	}

	for _, technicalID := range technicalRules {
		if !strings.Contains(areaSystemPrompt, string(technicalID)) {
			t.Fatalf("AreaPolicy missing technical rule %q", technicalID)
		}
	}

	for _, proseID := range proseRules {
		if strings.Contains(areaSystemPrompt, string(proseID)) {
			t.Fatalf("AreaPolicy must exclude prose rule %q", proseID)
		}
	}

	plan := domain.ReviewPlan{
		Thesis:            "Enforces a minimum token length of four characters.",
		CrossCuttingRisks: []string{"Short test tokens may fail validation."},
		Areas: []domain.ReviewArea{
			{
				ID:             "auth-token",
				Title:          "Token validation",
				Priority:       domain.AreaPrioritySkim,
				Files:          []string{"internal/auth/token.go"},
				FocusQuestions: []string{"Check length threshold."},
				Rationale:      "Small validation edit.",
			},
		},
	}

	model := &fakeHumanReviewModel{
		orientPrompts:  nil,
		areaPrompts:    nil,
		orientOverhead: 0,
		areaOverhead:   0,
		orientHandler:  nil,
		areaHandler: func(call int, prompt string) (AreaCompletion, error) {
			if call != 1 {
				t.Fatalf("expected 1 turn for small inlined area, got call %d", call)
			}

			for _, expected := range []string{
				plan.Thesis,
				"Token validation",
				"Check length threshold.",
				"Inlined area diffs:",
				"Changed source rows:",
				"len(token) > 3",
				"Turn 1 of 2.",
			} {
				if !strings.Contains(prompt, expected) {
					t.Fatalf("area prompt missing %q", expected)
				}
			}

			for _, proseID := range proseRules {
				if strings.Contains(prompt, string(proseID)) {
					t.Fatalf("area prompt must exclude prose rule %q", proseID)
				}
			}

			return AreaCompletion{
				Result: domain.AreaResult{
					AreaID:         "auth-token",
					Summary:        "Valid now requires tokens longer than three bytes.",
					Findings:       nil,
					CrossAreaNotes: nil,
					FilesInspected: nil,
				},
				InspectionRequests: nil,
				Model:              "test-area-model",
			}, nil
		},
	}

	result, _, requests, err := runAreaAgent(
		t.Context(),
		model,
		inspector,
		manifest,
		plan,
		plan.Areas[0],
		"",
		policy,
		64*1024,
		7,
	)
	if err != nil {
		t.Fatalf("runAreaAgent failed: %v", err)
	}

	if requests != 1 {
		t.Fatalf("requests = %d, want 1", requests)
	}

	wantInspected := []string{"internal/auth/token.go"}
	if !slices.Equal(result.FilesInspected, wantInspected) {
		t.Fatalf("FilesInspected = %v, want %v", result.FilesInspected, wantInspected)
	}
}
