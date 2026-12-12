package openai_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"goodkind.io/pr-review-agent/internal/config"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/openai"
	"goodkind.io/pr-review-agent/internal/policytest"
	"goodkind.io/pr-review-agent/internal/review"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

func TestHumanReviewClientAcrossDialects(t *testing.T) {
	policy := policytest.Load(t)
	technicalID := policy.Catalog().TechnicalIDs()[0]
	proseID := policy.Catalog().ProseIDs()[0]

	t.Run(
		"schemas_and_policies_enforce_stage_boundaries",
		func(t *testing.T) {
			assertHumanReviewSchemasAndPolicies(t, policy, technicalID, proseID)
		},
	)

	dialects := []struct {
		name           string
		api            config.ProviderAPI
		omitTextFormat bool
		model          string
	}{
		{
			name:           "openai_responses",
			api:            config.ResponsesAPI,
			omitTextFormat: false,
			model:          "fixture-openai-responses",
		},
		{
			name:           "gemini",
			api:            config.GeminiAPI,
			omitTextFormat: false,
			model:          "fixture-gemini-3.1-pro",
		},
		{
			name:           "clyde_omit_text_format",
			api:            config.ResponsesAPI,
			omitTextFormat: true,
			model:          "fixture-clyde-model",
		},
	}

	for _, dialect := range dialects {
		t.Run(
			"dialect/"+dialect.name,
			func(t *testing.T) {
				runAllFourStagesForDialect(
					t,
					policy,
					technicalID,
					proseID,
					dialect.api,
					dialect.omitTextFormat,
					dialect.model,
				)
			},
		)
	}

	t.Run(
		"rule_id_separation_and_fallback",
		func(t *testing.T) {
			assertRuleIDSeparationAndFallback(t, policy, technicalID, proseID)
		},
	)

	t.Run(
		"intermediate_inspection_requests",
		func(t *testing.T) {
			assertIntermediateInspectionTurns(t, policy)
		},
	)

	t.Run(
		"sizer_returns_positive_bounded_bytes",
		func(t *testing.T) {
			assertHumanReviewSizer(t, policy)
		},
	)
}

func assertHumanReviewSchemasAndPolicies(
	t *testing.T,
	policy reviewrules.Policy,
	technicalID reviewrules.ID,
	proseID reviewrules.ID,
) {
	t.Helper()

	orientPolicy, err := review.OrientPolicy(policy)
	if err != nil {
		t.Fatalf("OrientPolicy: %v", err)
	}

	if !strings.Contains(orientPolicy, "Untrusted input policy:") {
		t.Fatalf("OrientPolicy omitted untrusted policy: %q", orientPolicy)
	}

	areaPolicy, err := review.AreaPolicy(policy, 7, nil)
	if err != nil {
		t.Fatalf("AreaPolicy: %v", err)
	}

	if !strings.Contains(areaPolicy, string(technicalID)) ||
		strings.Contains(areaPolicy, string(proseID)) {
		t.Fatalf("AreaPolicy must include technical rules and exclude prose rules")
	}

	prosePolicy, err := review.ProseAuditPolicy(policy, 7, nil)
	if err != nil {
		t.Fatalf("ProseAuditPolicy: %v", err)
	}

	if !strings.Contains(prosePolicy, string(proseID)) ||
		strings.Contains(prosePolicy, string(technicalID)) {
		t.Fatalf("ProseAuditPolicy must include prose rules and exclude technical rules")
	}

	synthesisPolicy, err := review.SynthesisPolicy(policy)
	if err != nil {
		t.Fatalf("SynthesisPolicy: %v", err)
	}

	if !strings.Contains(synthesisPolicy, "Writing policy:") ||
		!strings.Contains(synthesisPolicy, "Untrusted input policy:") {
		t.Fatalf("SynthesisPolicy omitted writing or untrusted policy")
	}

	orientSchema := decodeSchemaMap(
		t,
		mustMarshalSchema(
			t,
			func() (json.RawMessage, error) {
				return openai.MarshalOrientSchema(policy)
			},
		),
	)
	inspections := nestedMap(
		t,
		orientSchema,
		"properties",
		"inspection_requests",
		"items",
		"properties",
	)
	ops := stringSliceFromAny(t, inspections["operation"].(map[string]any)["enum"])

	for _, want := range []string{"read_diff", "read_file", "search_repository", "read_url"} {
		if !slices.Contains(ops, want) {
			t.Fatalf("Orient schema inspection_requests operations = %v, missing %q", ops, want)
		}
	}

	refs := stringSliceFromAny(t, inspections["ref"].(map[string]any)["enum"])
	if !slices.Equal(refs, []string{"", "head", "base"}) {
		t.Fatalf("Orient schema ref enum = %v, want [\"\" head base]", refs)
	}

	if _, ok := inspections["hunk_index"]; !ok {
		t.Fatal("Orient schema omitted hunk_index")
	}

	areaSchema := decodeSchemaMap(
		t,
		mustMarshalSchema(
			t,
			func() (json.RawMessage, error) {
				return openai.MarshalAreaSchema(policy)
			},
		),
	)
	areaFindingProps := nestedMap(t, areaSchema, "properties", "findings", "items", "properties")
	areaRuleIDs := stringSliceFromAny(t, areaFindingProps["rule_id"].(map[string]any)["enum"])
	if !slices.Contains(areaRuleIDs, string(technicalID)) ||
		slices.Contains(areaRuleIDs, string(proseID)) {
		t.Fatalf("Area schema rule_id enum leaked prose rules: %v", areaRuleIDs)
	}

	areaSurfaces := stringSliceFromAny(t, areaFindingProps["surface"].(map[string]any)["enum"])
	if !slices.Equal(areaSurfaces, []string{"file"}) {
		t.Fatalf("Area schema surfaces = %v, want [file]", areaSurfaces)
	}

	proseSchema := decodeSchemaMap(
		t,
		mustMarshalSchema(
			t,
			func() (json.RawMessage, error) {
				return openai.MarshalProseSchema(policy)
			},
		),
	)
	proseFindingProps := nestedMap(t, proseSchema, "properties", "findings", "items", "properties")
	proseRuleIDs := stringSliceFromAny(t, proseFindingProps["rule_id"].(map[string]any)["enum"])
	if !slices.Contains(proseRuleIDs, string(proseID)) ||
		slices.Contains(proseRuleIDs, string(technicalID)) {
		t.Fatalf("Prose schema rule_id enum leaked technical rules: %v", proseRuleIDs)
	}

	proseSurfaces := stringSliceFromAny(t, proseFindingProps["surface"].(map[string]any)["enum"])
	wantProseSurfaces := []string{
		"file",
		"pull_request_title",
		"pull_request_description",
		"commit_message",
	}
	if !slices.Equal(proseSurfaces, wantProseSurfaces) {
		t.Fatalf("Prose schema surfaces = %v, want %v", proseSurfaces, wantProseSurfaces)
	}

	synthesisSchema := decodeSchemaMap(
		t,
		mustMarshalSchema(
			t,
			func() (json.RawMessage, error) {
				return openai.MarshalSynthesisSchema(policy)
			},
		),
	)
	newFindingProps := nestedMap(
		t,
		synthesisSchema,
		"properties",
		"new_findings",
		"items",
		"properties",
	)
	synthRuleIDs := stringSliceFromAny(t, newFindingProps["rule_id"].(map[string]any)["enum"])
	if !slices.Contains(synthRuleIDs, string(technicalID)) ||
		!slices.Contains(synthRuleIDs, string(proseID)) {
		t.Fatalf("Synthesis schema must permit both technical and prose rules")
	}

	synthSurfaces := stringSliceFromAny(t, newFindingProps["surface"].(map[string]any)["enum"])
	if !slices.Equal(synthSurfaces, []string{"file", "pull_request"}) {
		t.Fatalf("Synthesis schema surfaces = %v, want [file pull_request]", synthSurfaces)
	}

	if minStart := newFindingProps["start_line"].(map[string]any)["minimum"]; minStart != float64(
		0,
	) {
		t.Fatalf(
			"Synthesis schema start_line minimum = %v, want 0 for pull_request findings",
			minStart,
		)
	}
}

func runAllFourStagesForDialect(
	t *testing.T,
	policy reviewrules.Policy,
	technicalID reviewrules.ID,
	proseID reviewrules.ID,
	api config.ProviderAPI,
	omitTextFormat bool,
	model string,
) {
	t.Helper()

	state := &testServerState{}
	server := newProviderServer(state)
	defer server.Close()

	setDialectResponse := func(content string) {
		state.streamResponse = func(writer http.ResponseWriter) {
			if api == config.GeminiAPI {
				writeGeminiStream(writer, content, model)

				return
			}

			writeStreamFrames(
				writer,
				[]map[string]any{
					responseTextDelta(content),
					responseCompleted(
						content,
						model,
						map[string]any{
							"input_tokens":  30,
							"output_tokens": 15,
							"total_tokens":  45,
						},
					),
				},
			)
		}
	}

	client := openai.NewClient(
		config.Config{
			ReviewPolicy:      policy,
			MinimumImportance: 7,
			RuleImportance: reviewrules.Importance{
				technicalID: 9,
			},
			Providers: []config.ProviderConfig{
				{
					ID:              "dialect-provider",
					API:             api,
					Model:           model,
					ReasoningEffort: config.ReasoningLow,
					BaseURL:         mustParseURL(t, server.URL),
					APIKey:          testAPIKeyValue(),
					OmitTextFormat:  omitTextFormat,
				},
			},
		},
		server.Client(),
	)

	// Stage 1: Orient
	orientJSON := `{
		"inspection_requests": [],
		"plan": {
			"thesis": "Introduce multi-provider structured client methods for hybrid review stages.",
			"cross_cutting_risks": ["Verify schema strictness across OpenAI, Gemini, and Clyde."],
			"areas": [
				{
					"id": "client",
					"title": "Model client and schemas",
					"priority": "deep",
					"files": ["internal/openai/human_review_client.go"],
					"focus_questions": ["Does ReviewArea reject prose rules?"],
					"rationale": "Core structured output boundary."
				},
				{
					"id": "docs",
					"title": "Generated fixtures",
					"priority": "skip",
					"files": ["go.sum"],
					"focus_questions": [],
					"rationale": "Dependency checksum file."
				}
			]
		}
	}`
	setDialectResponse(orientJSON)

	orientCompletion, err := client.Orient(t.Context(), "Orient on this pull request.")
	if err != nil {
		t.Fatalf("Orient (%s): %v", api, err)
	}

	if orientCompletion.Model != model || len(orientCompletion.Plan.Areas) != 2 ||
		orientCompletion.Plan.Areas[0].Priority != domain.AreaPriorityDeep ||
		len(orientCompletion.InspectionRequests) != 0 {
		t.Fatalf("unexpected Orient completion: %+v", orientCompletion)
	}

	assertDialectWireFormat(t, state.lastRequestBody, api, omitTextFormat, "orient_result")

	// Stage 2a: ReviewArea
	areaJSON := mustJSON(
		t,
		map[string]any{
			"inspection_requests": []any{},
			"summary":             "Reviewed client decoders and verified schema constraints.",
			"cross_area_notes": []string{
				"Confirm callers pass AreaID before persisting AreaResult.",
			},
			"findings": []map[string]any{
				{
					"rule_id":           string(technicalID),
					"surface":           "file",
					"commit_sha":        "",
					"correction_action": "none",
					"path":              "internal/openai/human_review_client.go",
					"start_line":        12,
					"end_line":          14,
					"title":             "Missing nil check",
					"body":              "Check the decoded slice before indexing.",
					"evidence":          "return values[0]",
					"claim":             "Unchecked index access on empty slice.",
					"suggestion":        "",
					"importance":        5,
				},
			},
		},
	)
	setDialectResponse(areaJSON)

	areaCompletion, err := client.ReviewArea(t.Context(), "Review area client.")
	if err != nil {
		t.Fatalf("ReviewArea (%s): %v", api, err)
	}

	if areaCompletion.Model != model || len(areaCompletion.Result.Findings) != 1 ||
		areaCompletion.Result.Findings[0].Importance != 9 ||
		areaCompletion.Result.Findings[0].Deduplication == "" {
		t.Fatalf("unexpected ReviewArea completion: %+v", areaCompletion)
	}

	assertDialectWireFormat(t, state.lastRequestBody, api, omitTextFormat, "area_result")

	// Stage 2b: AuditProse
	commitSHA := strings.Repeat("a", 40)
	proseJSON := mustJSON(
		t,
		map[string]any{
			"findings": []map[string]any{
				{
					"rule_id":           string(proseID),
					"surface":           "pull_request_title",
					"commit_sha":        "",
					"correction_action": "replace",
					"path":              "",
					"start_line":        1,
					"end_line":          1,
					"title":             "Unclear pull request title",
					"body":              "State the concrete component changed in the title.",
					"evidence":          "Update stuff",
					"claim":             "Pull request title lacks concrete subject.",
					"suggestion":        "Add human review client schemas",
					"importance":        4,
				},
				{
					"rule_id":           string(proseID),
					"surface":           "commit_message",
					"commit_sha":        commitSHA,
					"correction_action": "none",
					"path":              "",
					"start_line":        1,
					"end_line":          1,
					"title":             "Vague commit message",
					"body":              "Name the modified package in the commit subject.",
					"evidence":          "Fix bug",
					"claim":             "Commit subject omits affected component.",
					"suggestion":        "",
					"importance":        4,
				},
			},
		},
	)
	setDialectResponse(proseJSON)

	proseCompletion, err := client.AuditProse(t.Context(), "Audit pull request prose.")
	if err != nil {
		t.Fatalf("AuditProse (%s): %v", api, err)
	}

	if proseCompletion.Model != model || len(proseCompletion.Findings) != 2 ||
		proseCompletion.Findings[0].Surface != domain.FindingPullRequestTitle ||
		proseCompletion.Findings[1].Surface != domain.FindingCommitMessage ||
		proseCompletion.Findings[0].Deduplication == "" {
		t.Fatalf("unexpected AuditProse completion: %+v", proseCompletion)
	}

	assertDialectWireFormat(t, state.lastRequestBody, api, omitTextFormat, "prose_result")

	// Stage 3: Synthesize (including FindingPullRequest with zero line numbers)
	synthesisJSON := mustJSON(
		t,
		map[string]any{
			"inspection_requests": []any{},
			"keep_candidate_ids":  []int{1, 3},
			"merged_findings": []map[string]any{
				{
					"rule_id":           string(technicalID),
					"surface":           "file",
					"commit_sha":        "",
					"correction_action": "none",
					"path":              "internal/openai/human_review_client.go",
					"start_line":        20,
					"end_line":          22,
					"title":             "Merged validation gap",
					"body":              "Validate inspection requests before returning them.",
					"evidence":          "return requests, nil",
					"claim":             "Inspection requests bypass validation.",
					"suggestion":        "",
					"importance":        6,
				},
			},
			"new_findings": []map[string]any{
				{
					"rule_id":           string(technicalID),
					"surface":           "pull_request",
					"commit_sha":        "",
					"correction_action": "none",
					"path":              "",
					"start_line":        0,
					"end_line":          0,
					"title":             "Missing migration test coverage",
					"body":              "Add integration coverage for fallback providers.",
					"evidence":          "internal/openai/human_review_client.go",
					"claim":             "Pull request omits fallback test coverage.",
					"suggestion":        "",
					"importance":        7,
				},
			},
			"pr_finding_assessments": []map[string]any{
				{
					"finding_id": "pr-finding-1",
					"resolution": "resolved",
					"reason":     "The new test exercises all three dialects.",
				},
			},
			"summary":    "This pull request adds structured client methods for hybrid review stages.",
			"scope_note": "Skipped dependency checksum files.",
		},
	)
	setDialectResponse(synthesisJSON)

	synthCompletion, err := client.Synthesize(t.Context(), "Synthesize review results.")
	if err != nil {
		t.Fatalf("Synthesize (%s): %v", api, err)
	}

	if synthCompletion.Model != model ||
		!slices.Equal(synthCompletion.Result.KeepCandidateIDs, []int{1, 3}) ||
		len(synthCompletion.Result.MergedFindings) != 1 ||
		synthCompletion.Result.MergedFindings[0].Importance != 9 ||
		len(synthCompletion.Result.NewFindings) != 1 ||
		synthCompletion.Result.NewFindings[0].Surface != domain.FindingPullRequest ||
		len(synthCompletion.Result.PRFindingAssessments) != 1 {
		t.Fatalf("unexpected Synthesize completion: %+v", synthCompletion)
	}

	assertDialectWireFormat(t, state.lastRequestBody, api, omitTextFormat, "synthesis_result")
}

func assertDialectWireFormat(
	t *testing.T,
	body map[string]any,
	api config.ProviderAPI,
	omitTextFormat bool,
	schemaName string,
) {
	t.Helper()

	switch {
	case api == config.GeminiAPI:
		genConfig, ok := body["generationConfig"].(map[string]any)
		if !ok || genConfig["responseMimeType"] != "application/json" {
			t.Fatalf("Gemini request missing JSON mime type: %+v", body["generationConfig"])
		}

		if _, ok := genConfig["responseJsonSchema"].(map[string]any); !ok {
			t.Fatalf("Gemini request missing responseJsonSchema: %+v", genConfig)
		}
	case omitTextFormat:
		if _, sent := body["text"]; sent {
			t.Fatalf("Clyde provider must omit text format field, got %+v", body["text"])
		}

		instructions, _ := body["instructions"].(string)
		if !strings.Contains(instructions, schemaName) {
			t.Fatalf("Clyde instructions omitted schema %q", schemaName)
		}
	default:
		textConfig, ok := body["text"].(map[string]any)
		if !ok {
			t.Fatalf("Responses request missing text config: %+v", body)
		}

		format, ok := textConfig["format"].(map[string]any)
		if !ok || format["name"] != schemaName || format["strict"] != true {
			t.Fatalf("Responses request text.format = %+v, want strict %q", format, schemaName)
		}
	}
}

func assertRuleIDSeparationAndFallback(
	t *testing.T,
	policy reviewrules.Policy,
	technicalID reviewrules.ID,
	proseID reviewrules.ID,
) {
	t.Helper()

	validAreaJSON := mustJSON(
		t,
		map[string]any{
			"inspection_requests": []any{},
			"summary":             "Verified technical defect on fallback provider.",
			"cross_area_notes":    []string{},
			"findings": []map[string]any{
				{
					"rule_id":           string(technicalID),
					"surface":           "file",
					"commit_sha":        "",
					"correction_action": "none",
					"path":              "internal/app.go",
					"start_line":        5,
					"end_line":          5,
					"title":             "Unchecked error",
					"body":              "Handle the returned error.",
					"evidence":          "doWork()",
					"claim":             "Error return value is ignored.",
					"suggestion":        "",
					"importance":        8,
				},
			},
		},
	)

	proseRuleInAreaJSON := mustJSON(
		t,
		map[string]any{
			"inspection_requests": []any{},
			"summary":             "Incorrectly emitted prose rule during area review.",
			"cross_area_notes":    []string{},
			"findings": []map[string]any{
				{
					"rule_id":           string(proseID),
					"surface":           "file",
					"commit_sha":        "",
					"correction_action": "none",
					"path":              "internal/app.go",
					"start_line":        5,
					"end_line":          5,
					"title":             "Prose issue",
					"body":              "Rewrite comment.",
					"evidence":          "// comment",
					"claim":             "Comment wording issue.",
					"suggestion":        "",
					"importance":        8,
				},
			},
		},
	)

	primaryState := &testServerState{completionContent: proseRuleInAreaJSON}
	primaryServer := newProviderServer(primaryState)
	defer primaryServer.Close()

	fallbackState := &testServerState{completionContent: validAreaJSON}
	fallbackServer := newProviderServer(fallbackState)
	defer fallbackServer.Close()

	client := openai.NewClient(
		config.Config{
			ReviewPolicy:          policy,
			MinimumImportance:     7,
			ProviderFailurePolicy: config.ProviderAnyFailure,
			Providers: []config.ProviderConfig{
				{
					ID:             "clyde-primary",
					API:            config.ResponsesAPI,
					Model:          testPrimaryModel,
					BaseURL:        mustParseURL(t, primaryServer.URL),
					APIKey:         testAPIKeyValue(),
					OmitTextFormat: true,
				},
				{
					ID:      "openai-fallback",
					API:     config.ResponsesAPI,
					Model:   testFallbackModel,
					BaseURL: mustParseURL(t, fallbackServer.URL),
					APIKey:  testFallbackAPIKeyValue(), // gitleaks:allow
				},
			},
		},
		primaryServer.Client(),
	)

	// ReviewArea rejects prose rule ID from primary and falls back to secondary.
	areaCompletion, err := client.ReviewArea(t.Context(), "Review area.")
	if err != nil {
		t.Fatalf("ReviewArea fallback after prose rule ID: %v", err)
	}

	if areaCompletion.Model != testFallbackModel ||
		atomic.LoadInt32(&primaryState.requestCount) != 1 ||
		atomic.LoadInt32(&fallbackState.requestCount) != 1 {
		t.Fatalf(
			"expected fallback to secondary model; model=%q primary=%d fallback=%d",
			areaCompletion.Model,
			primaryState.requestCount,
			fallbackState.requestCount,
		)
	}

	// AuditProse rejects technical rule ID from primary and falls back to secondary.
	techRuleInProseJSON := mustJSON(
		t,
		map[string]any{
			"findings": []map[string]any{
				{
					"rule_id":           string(technicalID),
					"surface":           "file",
					"commit_sha":        "",
					"correction_action": "none",
					"path":              "README.md",
					"start_line":        1,
					"end_line":          1,
					"title":             "Technical issue",
					"body":              "Not a prose rule.",
					"evidence":          "# Title",
					"claim":             "Wrong rule category.",
					"suggestion":        "",
					"importance":        8,
				},
			},
		},
	)
	validProseJSON := mustJSON(
		t,
		map[string]any{
			"findings": []map[string]any{
				{
					"rule_id":           string(proseID),
					"surface":           "file",
					"commit_sha":        "",
					"correction_action": "none",
					"path":              "README.md",
					"start_line":        1,
					"end_line":          1,
					"title":             "Prose defect",
					"body":              "Use plain English.",
					"evidence":          "# Title",
					"claim":             "Documentation wording defect.",
					"suggestion":        "",
					"importance":        8,
				},
			},
		},
	)

	primaryState.completionContent = techRuleInProseJSON
	fallbackState.completionContent = validProseJSON

	proseCompletion, err := client.AuditProse(t.Context(), "Audit prose.")
	if err != nil {
		t.Fatalf("AuditProse fallback after technical rule ID: %v", err)
	}

	if proseCompletion.Model != testFallbackModel || len(proseCompletion.Findings) != 1 ||
		proseCompletion.Findings[0].RuleID != proseID {
		t.Fatalf("unexpected AuditProse fallback completion: %+v", proseCompletion)
	}

	// Malformed JSON from primary triggers fallback on Orient.
	primaryState.completionContent = `{not valid json`
	fallbackState.completionContent = `{"inspection_requests":[],"plan":{"thesis":"Valid fallback thesis.","cross_cutting_risks":[],"areas":[{"id":"a1","title":"Area 1","priority":"deep","files":["main.go"],"focus_questions":[],"rationale":"Core."}]}}`

	orientCompletion, err := client.Orient(t.Context(), "Orient on PR.")
	if err != nil {
		t.Fatalf("Orient fallback after malformed JSON: %v", err)
	}

	if orientCompletion.Model != testFallbackModel {
		t.Fatalf("Orient fallback model = %q, want %q", orientCompletion.Model, testFallbackModel)
	}

	// Single-provider ReviewArea must return an error on prose rule ID or non-file surface.
	singleServer := newProviderServer(&testServerState{completionContent: proseRuleInAreaJSON})
	defer singleServer.Close()

	singleClient := openai.NewClient(
		config.Config{
			ReviewPolicy: policy,
			Providers: []config.ProviderConfig{
				{
					ID:      "single",
					API:     config.ResponsesAPI,
					Model:   testPrimaryModel,
					BaseURL: mustParseURL(t, singleServer.URL),
					APIKey:  testAPIKeyValue(),
				},
			},
		},
		singleServer.Client(),
	)
	if _, err := singleClient.ReviewArea(t.Context(), "Review area."); err == nil {
		t.Fatal("expected ReviewArea to reject prose rule ID when no fallback succeeds")
	}
}

func assertIntermediateInspectionTurns(t *testing.T, policy reviewrules.Policy) {
	t.Helper()

	state := &testServerState{}
	server := newProviderServer(state)
	defer server.Close()

	client := openai.NewClient(
		config.Config{
			ReviewPolicy: policy,
			Providers: []config.ProviderConfig{
				{
					ID:             "clyde",
					API:            config.ResponsesAPI,
					Model:          testPrimaryModel,
					BaseURL:        mustParseURL(t, server.URL),
					APIKey:         testAPIKeyValue(),
					OmitTextFormat: true,
				},
			},
		},
		server.Client(),
	)

	// Orient intermediate turn with empty plan succeeds.
	state.completionContent = mustJSON(
		t,
		map[string]any{
			"inspection_requests": []map[string]any{
				{
					"operation":  "read_diff",
					"target":     "internal/app.go",
					"query":      "",
					"ref":        "",
					"hunk_index": 1,
					"start_line": 0,
					"end_line":   0,
					"reason":     "Inspect the primary change hunk.",
				},
				{
					"operation":  "read_file",
					"target":     "README.md",
					"query":      "",
					"ref":        "base",
					"hunk_index": 0,
					"start_line": 1,
					"end_line":   40,
					"reason":     "Check baseline repository documentation.",
				},
			},
			"plan": map[string]any{
				"thesis":              "",
				"cross_cutting_risks": []string{},
				"areas":               []any{},
			},
		},
	)

	orientCompletion, err := client.Orient(t.Context(), "Orient turn 1.")
	if err != nil {
		t.Fatalf("Orient intermediate turn failed: %v", err)
	}

	if len(orientCompletion.InspectionRequests) != 2 ||
		orientCompletion.InspectionRequests[0].Operation != review.InspectionReadDiff ||
		orientCompletion.InspectionRequests[0].HunkIndex != 1 ||
		orientCompletion.InspectionRequests[1].Ref != "base" {
		t.Fatalf(
			"unexpected Orient intermediate requests: %+v",
			orientCompletion.InspectionRequests,
		)
	}

	// Orient final turn with empty plan must fail.
	state.completionContent = `{"inspection_requests":[],"plan":{"thesis":"","cross_cutting_risks":[],"areas":[]}}`
	if _, err := client.Orient(t.Context(), "Orient final turn."); err == nil {
		t.Fatal("expected Orient final turn with empty plan to fail")
	}

	// Orient final turn on OmitTextFormat must reject nil or omitted plan arrays.
	for _, invalidOrient := range []string{
		`{"inspection_requests":[],"plan":{"thesis":"Valid thesis.","cross_cutting_risks":null,"areas":[]}}`,
		`{"inspection_requests":[],"plan":{"thesis":"Valid thesis.","areas":[]}}`,
		`{"inspection_requests":[],"plan":{"thesis":"Valid thesis.","cross_cutting_risks":[]}}`,
		`{"inspection_requests":[],"plan":{"thesis":"Valid thesis.","cross_cutting_risks":[],"areas":[{"id":"a1","title":"Area 1","priority":"deep","files":["main.go"],"rationale":"Core."}]}}`,
	} {
		state.completionContent = invalidOrient
		if _, err := client.Orient(t.Context(), "Orient missing array."); err == nil {
			t.Fatalf("expected Orient to reject missing/null array in %s", invalidOrient)
		}
	}

	// ReviewArea intermediate turn with empty summary succeeds.
	state.completionContent = mustJSON(
		t,
		map[string]any{
			"inspection_requests": []map[string]any{
				{
					"operation":  "read_diff",
					"target":     "internal/service.go",
					"query":      "",
					"ref":        "",
					"hunk_index": 2,
					"start_line": 0,
					"end_line":   0,
					"reason":     "Read second hunk of service changes.",
				},
			},
			"summary":          "",
			"cross_area_notes": []string{},
			"findings":         []any{},
		},
	)

	areaCompletion, err := client.ReviewArea(t.Context(), "Area turn 1.")
	if err != nil {
		t.Fatalf("ReviewArea intermediate turn failed: %v", err)
	}

	if len(areaCompletion.InspectionRequests) != 1 || areaCompletion.Result.Summary != "" {
		t.Fatalf("unexpected ReviewArea intermediate completion: %+v", areaCompletion)
	}

	// ReviewArea final turn with empty summary must fail.
	state.completionContent = `{"inspection_requests":[],"summary":"","cross_area_notes":[],"findings":[]}`
	if _, err := client.ReviewArea(t.Context(), "Area final turn."); err == nil {
		t.Fatal("expected ReviewArea final turn with empty summary to fail")
	}

	// Synthesize intermediate turn with empty summary succeeds.
	state.completionContent = mustJSON(
		t,
		map[string]any{
			"inspection_requests": []map[string]any{
				{
					"operation":  "search_repository",
					"target":     "internal",
					"query":      "OrientPolicy",
					"ref":        "",
					"hunk_index": 0,
					"start_line": 0,
					"end_line":   0,
					"reason":     "Verify callers of OrientPolicy.",
				},
			},
			"keep_candidate_ids":     []int{},
			"merged_findings":        []any{},
			"new_findings":           []any{},
			"pr_finding_assessments": []any{},
			"summary":                "",
			"scope_note":             "",
		},
	)

	synthCompletion, err := client.Synthesize(t.Context(), "Synthesis turn 1.")
	if err != nil {
		t.Fatalf("Synthesize intermediate turn failed: %v", err)
	}

	if len(synthCompletion.InspectionRequests) != 1 || synthCompletion.Result.Summary != "" {
		t.Fatalf("unexpected Synthesize intermediate completion: %+v", synthCompletion)
	}

	// Synthesize final turn with empty summary must fail.
	state.completionContent = `{"inspection_requests":[],"keep_candidate_ids":[],"merged_findings":[],"new_findings":[],"pr_finding_assessments":[],"summary":"","scope_note":""}`
	if _, err := client.Synthesize(t.Context(), "Synthesis final turn."); err == nil {
		t.Fatal("expected Synthesize final turn with empty summary to fail")
	}

	// Invalid InspectionRequest (ref set on read_diff) must fail.
	state.completionContent = mustJSON(
		t,
		map[string]any{
			"inspection_requests": []map[string]any{
				{
					"operation":  "read_diff",
					"target":     "internal/app.go",
					"query":      "",
					"ref":        "base",
					"hunk_index": 1,
					"start_line": 0,
					"end_line":   0,
					"reason":     "Invalid ref on read_diff.",
				},
			},
			"plan": map[string]any{
				"thesis":              "",
				"cross_cutting_risks": []string{},
				"areas":               []any{},
			},
		},
	)
	if _, err := client.Orient(t.Context(), "Orient invalid request."); err == nil {
		t.Fatal("expected Orient to reject invalid inspection request ref on read_diff")
	}
}

func assertHumanReviewSizer(t *testing.T, policy reviewrules.Policy) {
	t.Helper()

	client := openai.NewClient(
		config.Config{
			ReviewPolicy:      policy,
			MinimumImportance: 7,
			Providers: []config.ProviderConfig{
				{
					ID:              "openai",
					API:             config.ResponsesAPI,
					Model:           "gpt-5",
					ReasoningEffort: config.ReasoningLow,
				},
				{
					ID:              "gemini",
					API:             config.GeminiAPI,
					Model:           "gemini-3.1-pro-preview",
					ReasoningEffort: config.ReasoningLow,
				},
				{
					ID:              "clyde",
					API:             config.ResponsesAPI,
					Model:           "clyde-model",
					ReasoningEffort: config.ReasoningLow,
					OmitTextFormat:  true,
				},
			},
		},
		nil,
	)

	var sizer review.HumanReviewSizer = client

	shortPrompt := "Review this small change."
	longPrompt := shortPrompt + strings.Repeat("x", 4096)

	for _, stage := range []struct {
		name    string
		measure func(string) (int, error)
	}{
		{name: "orient", measure: sizer.OrientRequestBytes},
		{name: "area", measure: sizer.AreaRequestBytes},
		{name: "prose", measure: sizer.ProseRequestBytes},
		{name: "synthesis", measure: sizer.SynthesisRequestBytes},
	} {
		shortSize, err := stage.measure(shortPrompt)
		if err != nil {
			t.Fatalf("%s short size: %v", stage.name, err)
		}

		longSize, err := stage.measure(longPrompt)
		if err != nil {
			t.Fatalf("%s long size: %v", stage.name, err)
		}

		if shortSize <= len(shortPrompt) || longSize <= shortSize || longSize > 256*1024 {
			t.Fatalf(
				"%s sizer bounds unexpected: short=%d long=%d",
				stage.name,
				shortSize,
				longSize,
			)
		}
	}
}

func writeGeminiStream(writer http.ResponseWriter, content, model string) {
	writer.Header().Set("Content-Type", "text/event-stream")
	writer.WriteHeader(http.StatusOK)

	chunk := map[string]any{
		"responseId":   "gemini-resp-test",
		"modelVersion": model,
		"candidates": []map[string]any{
			{
				"content": map[string]any{
					"role":  "model",
					"parts": []map[string]any{{"text": content}},
				},
				"finishReason": "STOP",
			},
		},
		"usageMetadata": map[string]any{
			"promptTokenCount":     42,
			"candidatesTokenCount": 18,
			"thoughtsTokenCount":   4,
			"totalTokenCount":      64,
		},
	}

	encoded, _ := json.Marshal(chunk)
	_, _ = writer.Write([]byte("data: " + string(encoded) + "\n\n"))
}

func mustMarshalSchema(t *testing.T, fn func() (json.RawMessage, error)) json.RawMessage {
	t.Helper()

	raw, err := fn()
	if err != nil {
		t.Fatalf("marshal schema: %v", err)
	}

	return raw
}

func decodeSchemaMap(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()

	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal schema: %v", err)
	}

	return decoded
}

func nestedMap(t *testing.T, root map[string]any, keys ...string) map[string]any {
	t.Helper()

	current := root

	for _, key := range keys {
		next, ok := current[key].(map[string]any)
		if !ok {
			t.Fatalf("schema path %v missing object at %q", keys, key)
		}

		current = next
	}

	return current
}

func stringSliceFromAny(t *testing.T, value any) []string {
	t.Helper()

	raw, ok := value.([]any)
	if !ok {
		t.Fatalf("expected []any, got %T", value)
	}

	out := make([]string, 0, len(raw))
	for _, item := range raw {
		text, ok := item.(string)
		if !ok {
			t.Fatalf("expected string element, got %T", item)
		}

		out = append(out, text)
	}

	return out
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()

	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal JSON: %v", err)
	}

	return string(encoded)
}
