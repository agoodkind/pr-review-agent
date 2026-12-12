package review

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/policytest"
	"goodkind.io/pr-review-agent/internal/proseeval"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

type fakeProseAuditModel struct {
	prompts  []string
	overhead int
	handler  func(call int, prompt string) (ProseCompletion, error)
}

func (model *fakeProseAuditModel) Orient(
	_ context.Context,
	_ string,
) (OrientCompletion, error) {
	return OrientCompletion{Plan: domain.ReviewPlan{}, InspectionRequests: nil, Model: ""},
		errors.New("unexpected Orient call")
}

func (model *fakeProseAuditModel) ReviewArea(
	_ context.Context,
	_ string,
) (AreaCompletion, error) {
	return AreaCompletion{Result: domain.AreaResult{}, InspectionRequests: nil, Model: ""},
		errors.New("unexpected ReviewArea call")
}

func (model *fakeProseAuditModel) AuditProse(
	_ context.Context,
	prompt string,
) (ProseCompletion, error) {
	call := len(model.prompts) + 1
	model.prompts = append(model.prompts, prompt)

	return model.handler(call, prompt)
}

func (model *fakeProseAuditModel) Synthesize(
	_ context.Context,
	_ string,
) (SynthesisCompletion, error) {
	return SynthesisCompletion{
		Result:             domain.SynthesisResult{},
		InspectionRequests: nil,
		Model:              "",
	}, errors.New("unexpected Synthesize call")
}

func (model *fakeProseAuditModel) OrientRequestBytes(prompt string) (int, error) {
	return len(prompt), nil
}

func (model *fakeProseAuditModel) AreaRequestBytes(prompt string) (int, error) {
	return len(prompt), nil
}

func (model *fakeProseAuditModel) ProseRequestBytes(prompt string) (int, error) {
	return len(prompt) + model.overhead, nil
}

func (model *fakeProseAuditModel) SynthesisRequestBytes(prompt string) (int, error) {
	return len(prompt), nil
}

func TestExtractProseTargetsDetectsDocsTemplatesCommentsAndStrings(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	fixture := newOrientGitFixture(t)
	now := time.Date(2026, 12, 10, 16, 0, 0, 0, time.UTC)

	base := fixture.commit(
		t,
		map[string]string{
			"README.md":                 "# Sample\n\nOld text.\n",
			"templates/notice.tmpl":     "Old template.\n",
			"docs/architecture.yaml":    "summary: old\n",
			"internal/math/logic.go":    "package math\n\nfunc Add(a int, b int) int {\n\treturn a + b\n}\n",
			"internal/comment/doc.go":   "package comment\n\nfunc Run() int {\n\treturn 1\n}\n",
			"internal/errors/msg.go":    "package errors\n\nimport \"errors\"\n\nfunc Fail() error {\n\treturn errors.New(\"ok\")\n}\n",
			"deploy/config.yml":         "service: app\n",
			"db/schema.sql":             "SELECT 1;\n",
			"internal/old/unchanged.md": "# Prior\n",
			"go.sum":                    "example.com/mod v1.0.0 h1:abc=\n",
		},
		"Base commit",
		now,
	)

	lastReviewed := fixture.commit(
		t,
		map[string]string{
			"internal/old/unchanged.md": "# Prior updated before delta\n",
		},
		"Earlier commit before delta",
		now.Add(time.Minute),
	)

	head := fixture.commit(
		t,
		map[string]string{
			"README.md":              "# Sample\n\nUpdated documentation text.\n",
			"templates/notice.tmpl":  "Updated template output.\n",
			"docs/architecture.yaml": "summary: updated\n",
			"internal/math/logic.go": strings.Join(
				[]string{
					"package math",
					"",
					"import \"fmt\"",
					"",
					"type Pair struct {",
					"\tKey string `json:\"key,omitempty\"`",
					"}",
					"",
					"func Add(a int, b int) int {",
					"\ttotal := a + b",
					"\tif total < 0 {",
					"\t\t_ = fmt.Sprintf(\"%d:%d\", a, b)",
					"\t\treturn 0",
					"\t}",
					"\treturn total",
					"}",
					"",
				},
				"\n",
			),
			"internal/comment/doc.go": "package comment\n\n// Run calculates the current retry budget.\nfunc Run() int {\n\treturn 2\n}\n",
			"internal/errors/msg.go":  "package errors\n\nimport \"errors\"\n\nfunc Fail() error {\n\treturn errors.New(\"configuration file is missing required fields\")\n}\n",
			"deploy/config.yml":       "# Service deployment configuration.\nservice: app\n",
			"db/schema.sql":           "-- Select active users from the table.\nSELECT 1;\n",
			"go.sum":                  "example.com/mod v1.0.0 h1:abc=\nexample.com/mod v1.2.0 h1:def=\n",
		},
		"Update docs, comments, error string, and pure logic",
		now.Add(2*time.Minute),
	)

	manifest, _ := buildTestManifest(
		t,
		fixture,
		base,
		head,
		lastReviewed,
		"Refine docs and error messages",
		"Updates prose surfaces alongside pure logic.",
		policy,
	)

	inputs := extractProseTargets(manifest)

	gotPaths := make([]string, 0, len(inputs.Files))
	for _, file := range inputs.Files {
		gotPaths = append(gotPaths, file.Path)
	}

	wantPaths := []string{
		"README.md",
		"db/schema.sql",
		"deploy/config.yml",
		"docs/architecture.yaml",
		"internal/comment/doc.go",
		"internal/errors/msg.go",
		"templates/notice.tmpl",
	}

	if !slices.Equal(gotPaths, wantPaths) {
		t.Fatalf("extracted prose file paths = %v, want %v", gotPaths, wantPaths)
	}

	if len(inputs.Metadata) < 3 {
		t.Fatalf(
			"expected title, description, and commit metadata, got %d items",
			len(inputs.Metadata),
		)
	}
}

func TestRunProseAuditGroundsFindingsAndSkipsWhenEmpty(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)

	proseSystemPrompt, err := ProseAuditPolicy(policy, 7, nil)
	if err != nil {
		t.Fatalf("ProseAuditPolicy failed: %v", err)
	}

	proseRules := policy.Catalog().ProseIDs()
	technicalRules := policy.Catalog().TechnicalIDs()

	for _, proseID := range proseRules {
		if !strings.Contains(proseSystemPrompt, string(proseID)) {
			t.Fatalf("ProseAuditPolicy missing prose rule %q", proseID)
		}
	}

	for _, techID := range technicalRules {
		marker := "[" + string(techID) + "]"
		if strings.Contains(proseSystemPrompt, marker) {
			t.Fatalf("ProseAuditPolicy must exclude technical rule %s", marker)
		}
	}

	// Pure-logic manifest with no metadata must return immediately with zero requests.
	emptyManifest := diff.Manifest{
		PullRequest:  diff.Manifest{}.PullRequest,
		MergeBase:    "",
		LastReviewed: "",
		Files: []diff.ManifestFile{
			{
				Path:              "internal/logic/calc.go",
				PreviousPath:      "",
				Status:            "modified",
				Additions:         1,
				Deletions:         1,
				PatchBytes:        80,
				InDelta:           true,
				IsBinary:          false,
				IsSubmodule:       false,
				Attributes:        nil,
				AutoSkip:          false,
				AutoSkipReason:    "",
				Patch:             "@@ -1,3 +1,3 @@\n package logic\n-func Inc(n int) int { return n }\n+func Inc(n int) int { return n + 1 }\n",
				ChangedRightLines: map[int]struct{}{2: {}},
				ChangedRightHunks: map[int]int{2: 0},
				Hunks:             nil,
			},
		},
		Commits:      nil,
		Metadata:     nil,
		RepoGuidance: "",
	}

	unusedModel := &fakeProseAuditModel{
		prompts:  nil,
		overhead: 0,
		handler: func(_ int, _ string) (ProseCompletion, error) {
			t.Fatalf("AuditProse must not be called when prose targets are empty")

			return ProseCompletion{Findings: nil, Model: ""}, nil
		},
	}

	emptyFindings, emptyModels, emptyRequests, err := runProseAudit(
		t.Context(),
		unusedModel,
		emptyManifest,
		"Increment value by one.",
		"",
		policy,
		64*1024,
		7,
	)
	if err != nil {
		t.Fatalf("runProseAudit on empty targets failed: %v", err)
	}

	if len(emptyFindings) != 0 || len(emptyModels) != 0 || emptyRequests != 0 {
		t.Fatalf(
			"expected zero findings/models/requests, got findings=%d models=%v requests=%d",
			len(emptyFindings),
			emptyModels,
			emptyRequests,
		)
	}

	fixture := newOrientGitFixture(t)
	now := time.Date(2026, 12, 10, 17, 0, 0, 0, time.UTC)

	base := fixture.commit(
		t,
		map[string]string{
			"docs/guide.md":          "# Guide\n\nExisting line.\n",
			"internal/logic/math.go": "package logic\n\nfunc Sub(a int, b int) int { return a - b }\n",
		},
		"Base commit",
		now,
	)

	head := fixture.commit(
		t,
		map[string]string{
			"docs/guide.md":          "# Guide\n\nExisting line.\nThe database that the backup reads.\n",
			"internal/logic/math.go": "package logic\n\nfunc Sub(a int, b int) int { return a - b - 1 }\n",
		},
		"Add guide line and tweak math",
		now.Add(time.Minute),
	)

	manifest, _ := buildTestManifest(
		t,
		fixture,
		base,
		head,
		"",
		"Update guide — clarify backup",
		"Adds one sentence to the guide.",
		policy,
	)

	proseRule := proseRules[0]

	model := &fakeProseAuditModel{
		prompts:  nil,
		overhead: 256,
		handler: func(_ int, prompt string) (ProseCompletion, error) {
			for _, expected := range []string{
				"Adds a backup guide sentence.",
				"Open prose thread on guide.md",
				"docs/guide.md",
				"The database that the backup reads.",
				"Update guide — clarify backup",
				"Changed source rows:",
			} {
				if !strings.Contains(prompt, expected) {
					t.Fatalf("prose audit prompt missing %q", expected)
				}
			}

			if strings.Contains(prompt, "internal/logic/math.go") {
				t.Fatalf("prose audit prompt must exclude pure-logic Go file")
			}

			return ProseCompletion{
				Findings: []domain.Finding{
					{
						Surface:          domain.FindingFile,
						CommitSHA:        "",
						Path:             "docs/guide.md",
						StartLine:        4,
						EndLine:          4,
						Title:            "Sentence fragment in guide",
						Body:             "Line 4 lacks a main predicate.",
						Evidence:         "The database that the backup reads.",
						Claim:            "Line 4 is a sentence fragment.",
						RuleID:           proseRule,
						Importance:       8,
						Deduplication:    reviewrules.DeduplicateLocation,
						CorrectionAction: domain.CorrectionNone,
						Suggestion:       "",
					},
					{
						Surface:          domain.FindingFile,
						CommitSHA:        "",
						Path:             "docs/guide.md",
						StartLine:        99,
						EndLine:          99,
						Title:            "Hallucinated file anchor",
						Body:             "Invalid line coordinate.",
						Evidence:         "The database that the backup reads.",
						Claim:            "Invalid line.",
						RuleID:           proseRule,
						Importance:       8,
						Deduplication:    reviewrules.DeduplicateLocation,
						CorrectionAction: domain.CorrectionNone,
						Suggestion:       "",
					},
					{
						Surface:          domain.FindingPullRequestTitle,
						CommitSHA:        "",
						Path:             "",
						StartLine:        1,
						EndLine:          1,
						Title:            "Typographic dash in title",
						Body:             "Replace the em dash in the pull request title.",
						Evidence:         "Update guide — clarify backup",
						Claim:            "Pull request title uses an em dash.",
						RuleID:           proseRule,
						Importance:       8,
						Deduplication:    reviewrules.DeduplicateLocation,
						CorrectionAction: domain.CorrectionReplace,
						Suggestion:       "Update guide to clarify backup",
					},
					{
						Surface:          domain.FindingPullRequestTitle,
						CommitSHA:        "",
						Path:             "",
						StartLine:        1,
						EndLine:          1,
						Title:            "Ungrounded metadata quote",
						Body:             "Quotes text that is absent from title.",
						Evidence:         "Fabricated title text",
						Claim:            "Fabricated claim.",
						RuleID:           proseRule,
						Importance:       8,
						Deduplication:    reviewrules.DeduplicateLocation,
						CorrectionAction: domain.CorrectionNone,
						Suggestion:       "",
					},
				},
				Model: "test-prose-model",
			}, nil
		},
	}

	findings, models, requests, err := runProseAudit(
		t.Context(),
		model,
		manifest,
		"Adds a backup guide sentence.",
		"Open prose thread on guide.md: check fragment.",
		policy,
		64*1024,
		7,
	)
	if err != nil {
		t.Fatalf("runProseAudit failed: %v", err)
	}

	if requests != 1 {
		t.Fatalf("requests = %d, want 1", requests)
	}

	if !slices.Equal(models, []string{"test-prose-model"}) {
		t.Fatalf("models = %v, want [test-prose-model]", models)
	}

	if len(findings) != 2 {
		t.Fatalf("got %d grounded findings, want 2: %+v", len(findings), findings)
	}

	if findings[0].Path != "docs/guide.md" ||
		findings[1].EffectiveSurface() != domain.FindingPullRequestTitle {
		t.Fatalf("unexpected grounded findings: %+v", findings)
	}
}

func TestRunProseAuditBatchesLargeDocsWithinPromptBudget(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	fixture := newOrientGitFixture(t)
	now := time.Date(2026, 12, 10, 18, 0, 0, 0, time.UTC)

	base := fixture.commit(
		t,
		map[string]string{
			"docs/one.md": "# One\n",
			"docs/two.md": "# Two\n",
		},
		"Base commit",
		now,
	)

	head := fixture.commit(
		t,
		map[string]string{
			"docs/one.md": "# One\n" + strings.Repeat(
				"First document sentence explaining behavior.\n",
				40,
			),
			"docs/two.md": "# Two\n" + strings.Repeat(
				"Second document sentence explaining behavior.\n",
				40,
			),
		},
		"Add documentation across two files",
		now.Add(time.Minute),
	)

	manifest, _ := buildTestManifest(
		t,
		fixture,
		base,
		head,
		"",
		"Add documentation",
		"Adds two guide files.",
		policy,
	)

	const (
		overheadBytes = 1024
		batchBudget   = 6500
	)

	model := &fakeProseAuditModel{
		prompts:  nil,
		overhead: overheadBytes,
		handler: func(_ int, prompt string) (ProseCompletion, error) {
			if len(prompt)+overheadBytes > batchBudget {
				t.Fatalf("batch size %d exceeds budget %d", len(prompt)+overheadBytes, batchBudget)
			}

			return ProseCompletion{Findings: nil, Model: "test-prose-batch-model"}, nil
		},
	}

	_, _, requests, err := runProseAudit(
		t.Context(),
		model,
		manifest,
		"Adds two documentation files.",
		"",
		policy,
		batchBudget,
		7,
	)
	if err != nil {
		t.Fatalf("runProseAudit batching failed: %v", err)
	}

	if requests < 2 {
		t.Fatalf("requests = %d, want at least 2 batches under tight budget", requests)
	}
}

func TestBuildProseAuditPromptCompatibleWithEvalDataset(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)

	raw, err := os.ReadFile("../../testdata/prose-eval.json")
	if err != nil {
		t.Fatalf("read testdata/prose-eval.json: %v", err)
	}

	var dataset struct {
		Cases []struct {
			ID       string               `json:"id"`
			Files    []proseeval.File     `json:"files"`
			Metadata []proseeval.Metadata `json:"metadata"`
		} `json:"cases"`
	}

	if err := json.Unmarshal(raw, &dataset); err != nil {
		t.Fatalf("unmarshal prose-eval.json: %v", err)
	}

	if len(dataset.Cases) == 0 {
		t.Fatalf("expected non-empty prose-eval.json dataset")
	}

	for _, scenario := range dataset.Cases {
		input, _, buildErr := proseeval.BuildInput(scenario.Files, scenario.Metadata)
		if buildErr != nil {
			t.Fatalf("case %s BuildInput failed: %v", scenario.ID, buildErr)
		}

		chunks, chunkErr := diff.ChunkInput(input, 262144)
		if chunkErr != nil {
			t.Fatalf("case %s ChunkInput failed: %v", scenario.ID, chunkErr)
		}

		bounded, boundErr := BoundProseAuditChunks(
			chunks,
			input.Files,
			"",
			7,
			"",
			policy,
			262144,
			nil,
		)
		if boundErr != nil {
			t.Fatalf("case %s BoundProseAuditChunks failed: %v", scenario.ID, boundErr)
		}

		for _, chunk := range bounded {
			prompt, promptErr := BuildProseAuditPrompt(chunk, "", 7, "", policy, 262144)
			if promptErr != nil {
				t.Fatalf("case %s BuildProseAuditPrompt failed: %v", scenario.ID, promptErr)
			}

			if !strings.Contains(prompt, "Changed source rows:") {
				t.Fatalf("case %s prompt missing Changed source rows", scenario.ID)
			}
		}
	}
}

func TestProseAuditHandlesPatchEdgeCasesAndSkipsIncompleteBatches(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	proseID := policy.Catalog().ProseIDs()[0]

	logicPatch := strings.Join(
		[]string{
			"diff --git a/internal/math/calc.go b/internal/math/calc.go",
			"--- a/internal/math/calc.go",
			"+++ b/internal/math/calc.go",
			"@@ -1,2 +1,3 @@",
			" package math",
			"+count := 0",
			"+++count",
		},
		"\n",
	)
	if patchHasAddedProse(logicPatch) {
		t.Fatal("patchHasAddedProse flagged pure logic ++count diff as prose")
	}

	if isPatchHeaderOrDeletion("+++count") {
		t.Fatal("isPatchHeaderOrDeletion treated added line +++count as a diff header")
	}

	if !isPatchHeaderOrDeletion("+++ b/internal/math/calc.go") {
		t.Fatal("isPatchHeaderOrDeletion failed to recognize file header")
	}

	backtickCommentPatch := strings.Join(
		[]string{
			"diff --git a/internal/raw/template.go b/internal/raw/template.go",
			"--- a/internal/raw/template.go",
			"+++ b/internal/raw/template.go",
			"@@ -1,3 +1,4 @@",
			" package raw",
			" var x = `line1",
			"+end` // Documents how closing delimiter behavior works.",
		},
		"\n",
	)
	if !patchHasAddedProse(backtickCommentPatch) {
		t.Fatal("patchHasAddedProse missed trailing comment after closing multiline backtick")
	}

	prosePatch := strings.Join(
		[]string{
			"diff --git a/docs/guide.md b/docs/guide.md",
			"--- a/docs/guide.md",
			"+++ b/docs/guide.md",
			"@@ -1,1 +1,2 @@",
			" # Guide",
			"+The worker handles one queue item.",
		},
		"\n",
	)
	manifest := diff.Manifest{
		Files: []diff.ManifestFile{
			{
				Path:              "internal/math/calc.go",
				Status:            "modified",
				InDelta:           true,
				Patch:             logicPatch,
				ChangedRightLines: map[int]struct{}{2: {}, 3: {}},
			},
			{
				Path:              "docs/guide.md",
				Status:            "modified",
				InDelta:           true,
				Patch:             prosePatch,
				ChangedRightLines: map[int]struct{}{2: {}},
			},
		},
	}

	reviewInput := proseReviewInput(t.Context(), manifest, extractProseTargets(manifest))
	if len(reviewInput.Files) != 1 || reviewInput.Files[0].Path != "docs/guide.md" {
		t.Fatalf("reviewInput.Files = %+v, want only docs/guide.md", reviewInput.Files)
	}

	chunks := []diff.Chunk{
		{
			Index:            1,
			Total:            2,
			CoverageComplete: false,
			Paths:            []string{"docs/guide.md"},
			Pieces: []diff.Piece{
				{
					Path:             "docs/guide.md",
					Text:             "--- oversized placeholder ---",
					Oversized:        true,
					CoverageComplete: false,
				},
			},
			Text: "--- oversized placeholder ---",
		},
		{
			Index:            2,
			Total:            2,
			CoverageComplete: true,
			Paths:            []string{"docs/guide.md"},
			Pieces: []diff.Piece{
				{
					Path:             "docs/guide.md",
					Patch:            prosePatch,
					Text:             prosePatch,
					CoverageComplete: true,
				},
			},
			Text: prosePatch + "\n+++count",
		},
	}

	model := &fakeProseAuditModel{
		handler: func(_ int, prompt string) (ProseCompletion, error) {
			if strings.Contains(prompt, "oversized placeholder") {
				t.Fatal("executeProseAuditBatches called model on incomplete placeholder chunk")
			}

			return ProseCompletion{
				Findings: []domain.Finding{
					{
						Surface:          domain.FindingFile,
						RuleID:           proseID,
						Path:             "internal/math/calc.go",
						StartLine:        3,
						EndLine:          3,
						Title:            "Off-target logic finding",
						Body:             "Non-prose file outside prose scope must be rejected.",
						Evidence:         "++count",
						Claim:            "Off-target claim.",
						CorrectionAction: domain.CorrectionNone,
						Importance:       10,
					},
					{
						Surface:          domain.FindingFile,
						RuleID:           proseID,
						Path:             "docs/guide.md",
						StartLine:        2,
						EndLine:          2,
						Title:            "Clarify queue worker wording",
						Body:             "State whether the worker stops on failure.",
						Evidence:         "The worker handles one queue item.",
						Claim:            "Worker prose omission.",
						CorrectionAction: domain.CorrectionNone,
						Importance:       9,
					},
				},
				Model: "test-prose-model",
			}, nil
		},
	}

	findings, _, requests, err := executeProseAuditBatches(
		t.Context(),
		model,
		nil,
		reviewInput.Files,
		nil,
		chunks,
		"Clarify guide.",
		"",
		policy,
		64*1024,
		7,
	)
	if err != nil {
		t.Fatalf("executeProseAuditBatches failed: %v", err)
	}

	if requests != 1 {
		t.Fatalf("requests = %d, want 1 (skipped incomplete placeholder chunk)", requests)
	}

	if len(findings) != 1 || findings[0].Path != "docs/guide.md" {
		t.Fatalf("findings = %+v, want only docs/guide.md finding", findings)
	}
}

func TestFilterCodePatchForProseIsolatesCommentsAndStringsWithExactLines(t *testing.T) {
	t.Parallel()

	patch := strings.Join(
		[]string{
			"@@ -1,4 +1,9 @@",
			" package sample",
			" ",
			"+func helper(value int) int {",
			"+	return value + 1",
			"+}",
			"+",
			"+// Explain how the helper handles overflow values.",
			"+func message() string {",
			`+	return "Cannot save an empty account record."`,
			"+}",
			"@@ -20,2 +25,5 @@",
			" func untouched() int {",
			"+	total := 42",
			"+	return total",
			" }",
		},
		"\n",
	)

	filtered := filterCodePatchForProse(patch)
	if strings.Contains(filtered, "value + 1") || strings.Contains(filtered, "total := 42") {
		t.Fatalf("filtered patch kept non-prose code lines:\n%s", filtered)
	}

	if !strings.Contains(filtered, "// Explain how the helper handles overflow values.") {
		t.Fatalf("filtered patch dropped added comment:\n%s", filtered)
	}

	if !strings.Contains(filtered, `return "Cannot save an empty account record."`) {
		t.Fatalf("filtered patch dropped user-facing string literal:\n%s", filtered)
	}

	rows, err := diff.ChangedSourceRows(diff.Chunk{
		Pieces: []diff.Piece{
			{
				Path:             "internal/sample/sample.go",
				Patch:            filtered,
				CoverageComplete: true,
			},
		},
	})
	if err != nil {
		t.Fatalf("ChangedSourceRows failed on filtered patch: %v", err)
	}

	if len(rows) != 2 {
		t.Fatalf("len(rows) = %d, want 2: %+v", len(rows), rows)
	}

	if rows[0].RightLine != 7 || rows[1].RightLine != 9 {
		t.Fatalf("rows right lines = [%d, %d], want [7, 9]", rows[0].RightLine, rows[1].RightLine)
	}
}
