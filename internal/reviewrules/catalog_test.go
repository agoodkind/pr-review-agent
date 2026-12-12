package reviewrules_test

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"goodkind.io/pr-review-agent/internal/reviewrules"
)

func loadRepositoryPolicy(t *testing.T) reviewrules.Policy {
	t.Helper()

	configDir := filepath.Join("..", "..", "config")
	policy, err := reviewrules.LoadPolicy(
		filepath.Join(configDir, "review-rules.json"),
		filepath.Join(configDir, "review-prompts.json"),
		filepath.Join(configDir, "review-service.json"),
		filepath.Join(configDir, "templates"),
	)
	if err != nil {
		t.Fatalf("LoadPolicy(config): %v", err)
	}

	return policy
}

func TestCatalogSplitsTechnicalAndProseRules(t *testing.T) {
	policy := loadRepositoryPolicy(t)
	catalog := policy.Catalog()

	technicalIDs := catalog.TechnicalIDs()
	proseIDs := catalog.ProseIDs()
	allIDs := catalog.IDs()

	if len(technicalIDs) != 21 {
		t.Fatalf("len(TechnicalIDs()) = %d, want 21", len(technicalIDs))
	}

	if len(proseIDs) != 33 {
		t.Fatalf("len(ProseIDs()) = %d, want 33", len(proseIDs))
	}

	if len(allIDs) != len(technicalIDs)+len(proseIDs) {
		t.Fatalf("len(IDs()) = %d, want %d", len(allIDs), len(technicalIDs)+len(proseIDs))
	}

	if slices.Contains(technicalIDs, reviewrules.ID("necessary_coverage")) ||
		slices.Contains(allIDs, reviewrules.ID("necessary_coverage")) {
		t.Fatal("catalog still contains necessary_coverage")
	}

	technicalPrompt, err := catalog.TechnicalPrompt(nil)
	if err != nil {
		t.Fatalf("TechnicalPrompt(nil): %v", err)
	}

	assertTechnicalPromptSplit(t, technicalPrompt, technicalIDs, proseIDs)

	prosePrompt, err := catalog.ProsePrompt(nil)
	if err != nil {
		t.Fatalf("ProsePrompt(nil): %v", err)
	}

	assertProsePromptSplit(t, prosePrompt, technicalIDs, proseIDs)

	technicalOverride, err := catalog.TechnicalPrompt(reviewrules.Importance{
		"functional_correctness": 8,
	})
	if err != nil {
		t.Fatalf("TechnicalPrompt(override): %v", err)
	}

	if !strings.Contains(technicalOverride, "Fixed importance: 8.") {
		t.Fatal("TechnicalPrompt did not render the importance override")
	}

	proseOverride, err := catalog.ProsePrompt(reviewrules.Importance{"complete_sentences": 8})
	if err != nil {
		t.Fatalf("ProsePrompt(override): %v", err)
	}

	if !strings.Contains(proseOverride, "Fixed importance: 8.") {
		t.Fatal("ProsePrompt did not render the importance override")
	}
}

func assertTechnicalPromptSplit(
	t *testing.T,
	prompt string,
	technicalIDs []reviewrules.ID,
	proseIDs []reviewrules.ID,
) {
	t.Helper()

	if strings.Contains(prompt, "necessary_coverage") {
		t.Fatal("TechnicalPrompt contains removed rule necessary_coverage")
	}

	if strings.Contains(prompt, "Review changed documentation") {
		t.Fatal("TechnicalPrompt contains prose preamble instructions")
	}

	for _, id := range technicalIDs {
		marker := "[" + string(id) + "]"
		if !strings.Contains(prompt, marker) {
			t.Fatalf("TechnicalPrompt omits technical rule %s", marker)
		}
	}

	for _, id := range proseIDs {
		if strings.Contains(prompt, string(id)) {
			t.Fatalf("TechnicalPrompt contains prose rule ID %q", id)
		}
	}
}

func assertProsePromptSplit(
	t *testing.T,
	prompt string,
	technicalIDs []reviewrules.ID,
	proseIDs []reviewrules.ID,
) {
	t.Helper()

	if strings.Contains(prompt, "necessary_coverage") {
		t.Fatal("ProsePrompt contains removed rule necessary_coverage")
	}

	if strings.Contains(prompt, "Review changed code for functional correctness") {
		t.Fatal("ProsePrompt contains technical preamble instructions")
	}

	for _, id := range proseIDs {
		marker := "[" + string(id) + "]"
		if !strings.Contains(prompt, marker) {
			t.Fatalf("ProsePrompt omits prose rule %s", marker)
		}
	}

	for _, id := range technicalIDs {
		marker := "[" + string(id) + "]"
		if strings.Contains(prompt, marker) {
			t.Fatalf("ProsePrompt contains technical rule %s", marker)
		}
	}
}

func TestCatalogValidationRejectsInvalidSplit(t *testing.T) {
	scenarios := []struct {
		name   string
		mutate func(t *testing.T, catalog map[string]json.RawMessage)
	}{
		{
			name: "missing technical_preamble",
			mutate: func(_ *testing.T, catalog map[string]json.RawMessage) {
				delete(catalog, "technical_preamble")
			},
		},
		{
			name: "missing prose_preamble",
			mutate: func(_ *testing.T, catalog map[string]json.RawMessage) {
				delete(catalog, "prose_preamble")
			},
		},
		{
			name: "unsupported rule category",
			mutate: func(t *testing.T, catalog map[string]json.RawMessage) {
				t.Helper()

				var categories map[string]json.RawMessage
				decodeTextPartValue(t, catalog["category_settings"], &categories)
				categories["security"] = encodeTextPartValue(
					t,
					map[string]any{"fixed_importance": 0, "output_policy": false},
				)
				catalog["category_settings"] = encodeTextPartValue(t, categories)

				var rules []map[string]json.RawMessage
				decodeTextPartValue(t, catalog["rules"], &rules)
				rules[0]["category"] = encodeTextPartValue(t, "security")
				catalog["rules"] = encodeTextPartValue(t, rules)
			},
		},
		{
			name: "zero technical rules",
			mutate: func(t *testing.T, catalog map[string]json.RawMessage) {
				t.Helper()
				filterCatalogRulesByCategory(t, catalog, "prose")
			},
		},
		{
			name: "zero prose rules",
			mutate: func(t *testing.T, catalog map[string]json.RawMessage) {
				t.Helper()
				filterCatalogRulesByCategory(t, catalog, "technical")
			},
		},
	}

	for _, scenario := range scenarios {
		t.Run(
			scenario.name,
			func(t *testing.T) {
				catalog, prompts := readTextPartConfiguration(t)
				scenario.mutate(t, catalog)
				catalogPath, promptsPath := writeTextPartConfiguration(t, catalog, prompts)
				if _, err := loadTextPartPolicy(catalogPath, promptsPath); err == nil {
					t.Fatalf("LoadPolicy accepted invalid catalog scenario %q", scenario.name)
				}
			},
		)
	}
}

func filterCatalogRulesByCategory(
	t *testing.T,
	catalog map[string]json.RawMessage,
	keepCategory string,
) {
	t.Helper()

	var rules []map[string]json.RawMessage
	decodeTextPartValue(t, catalog["rules"], &rules)

	filtered := make([]map[string]json.RawMessage, 0, len(rules))
	for _, entry := range rules {
		var category string
		decodeTextPartValue(t, entry["category"], &category)

		if category == keepCategory {
			filtered = append(filtered, entry)
		}
	}

	catalog["rules"] = encodeTextPartValue(t, filtered)
}

func TestPolicyRendersHumanReviewTemplates(t *testing.T) {
	policy := loadRepositoryPolicy(t)
	catalog := policy.Catalog()

	technicalRules, err := catalog.TechnicalPrompt(nil)
	if err != nil {
		t.Fatalf("TechnicalPrompt(nil): %v", err)
	}

	proseRules, err := catalog.ProsePrompt(nil)
	if err != nil {
		t.Fatalf("ProsePrompt(nil): %v", err)
	}

	writingPolicy, err := catalog.OutputPolicy()
	if err != nil {
		t.Fatalf("OutputPolicy(): %v", err)
	}

	var emptyData reviewrules.PromptData

	untrustedPolicy, err := policy.Render("untrusted.policy", emptyData)
	if err != nil {
		t.Fatalf("Render(untrusted.policy): %v", err)
	}

	cases := []struct {
		name      string
		buildData func() reviewrules.PromptData
		expect    []string
	}{
		{
			name: "orient.system",
			buildData: func() reviewrules.PromptData {
				var data reviewrules.PromptData
				data.Total = 6
				data.UntrustedPolicy = untrustedPolicy

				return data
			},
			expect: []string{
				"thesis",
				"cross_cutting_risks",
				"6 inspection requests",
				untrustedPolicy,
			},
		},
		{
			name: "orient.input",
			buildData: func() reviewrules.PromptData {
				var data reviewrules.PromptData
				data.Disputes = "Open thread context.\n"
				data.Input = "PR manifest body"

				return data
			},
			expect: []string{"Open thread context.", "ReviewPlan", "PR manifest body"},
		},
		{
			name: "area.system",
			buildData: func() reviewrules.PromptData {
				var data reviewrules.PromptData
				data.Rules = technicalRules
				data.UntrustedPolicy = untrustedPolicy

				return data
			},
			expect: []string{"cross_area_notes", "[functional_correctness]", untrustedPolicy},
		},
		{
			name: "area.input",
			buildData: func() reviewrules.PromptData {
				var data reviewrules.PromptData
				data.MinimumImportance = 7
				data.Index = 1
				data.Total = 6
				data.ContentBytes = 160000
				data.Anchors = "internal/review/orient.go:10:+return nil"
				data.Input = "Area diff body"

				return data
			},
			expect: []string{
				"importance 7",
				"Turn 1 of 6",
				"160000 bytes",
				"internal/review/orient.go:10:+return nil",
				"Area diff body",
			},
		},
		{
			name: "prose.system",
			buildData: func() reviewrules.PromptData {
				var data reviewrules.PromptData
				data.Rules = proseRules
				data.UntrustedPolicy = untrustedPolicy

				return data
			},
			expect: []string{"pull_request_title", "[complete_sentences]", untrustedPolicy},
		},
		{
			name: "prose.input",
			buildData: func() reviewrules.PromptData {
				var data reviewrules.PromptData
				data.MinimumImportance = 7
				data.Anchors = "README.md:4:+Service overview"
				data.Input = "Prose audit payload"

				return data
			},
			expect: []string{
				"importance 7",
				"README.md:4:+Service overview",
				"Prose audit payload",
			},
		},
		{
			name: "synthesis.system",
			buildData: func() reviewrules.PromptData {
				var data reviewrules.PromptData
				data.Total = 4
				data.WritingPolicy = writingPolicy
				data.UntrustedPolicy = untrustedPolicy

				return data
			},
			expect: []string{
				"4 verification inspection requests",
				"pull_request",
				"pr_finding_assessments",
				"scope_note",
				"2 short plain sentences",
				untrustedPolicy,
			},
		},
		{
			name: "synthesis.input",
			buildData: func() reviewrules.PromptData {
				var data reviewrules.PromptData
				data.Disputes = "Top-level replies.\n"
				data.Input = "Candidates and area summaries"

				return data
			},
			expect: []string{
				"Top-level replies.",
				"keep_candidate_ids",
				"2 sentences",
				"Candidates and area summaries",
			},
		},
	}

	for _, testCase := range cases {
		t.Run(
			testCase.name,
			func(t *testing.T) {
				rendered, renderErr := policy.Render(testCase.name, testCase.buildData())
				if renderErr != nil {
					t.Fatalf("Render(%q): %v", testCase.name, renderErr)
				}

				if strings.TrimSpace(rendered) == "" {
					t.Fatalf("Render(%q) returned empty output", testCase.name)
				}

				for _, expected := range testCase.expect {
					if !strings.Contains(rendered, expected) {
						t.Fatalf("Render(%q) omitted expected fragment %q", testCase.name, expected)
					}
				}
			},
		)
	}

	for _, testCase := range cases {
		t.Run(
			"missing/"+testCase.name,
			func(t *testing.T) {
				sources := copyPolicySources(t)
				prompts := readTextPartFile(t, "review-prompts.json")

				var templates map[string][]string
				decodeTextPartValue(t, prompts["templates"], &templates)
				delete(templates, testCase.name)
				prompts["templates"] = encodeTextPartValue(t, templates)
				writePolicyFile(t, sources.prompts, encodeTextPartValue(t, prompts))

				_, loadErr := sources.load()
				if loadErr == nil || !strings.Contains(loadErr.Error(), testCase.name) {
					t.Fatalf(
						"LoadPolicy with missing %q returned %v, want error naming template",
						testCase.name,
						loadErr,
					)
				}
			},
		)
	}
}
