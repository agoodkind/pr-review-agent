package openai

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/review"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

const (
	orientSchemaName    = "orient_result"
	areaSchemaName      = "area_result"
	proseSchemaName     = "prose_result"
	synthesisSchemaName = "synthesis_result"

	schemaTypeObject  = "object"
	schemaTypeArray   = "array"
	schemaTypeString  = "string"
	schemaTypeInteger = "integer"

	schemaKeyInspectionRequests   = "inspection_requests"
	schemaKeyPlan                 = "plan"
	schemaKeyThesis               = "thesis"
	schemaKeyCrossCuttingRisks    = "cross_cutting_risks"
	schemaKeyAreas                = "areas"
	schemaKeyID                   = "id"
	schemaKeyTitle                = "title"
	schemaKeyPriority             = "priority"
	schemaKeyFiles                = "files"
	schemaKeyFocusQuestions       = "focus_questions"
	schemaKeyRationale            = "rationale"
	schemaKeyOperation            = "operation"
	schemaKeyTarget               = "target"
	schemaKeyQuery                = "query"
	schemaKeyRef                  = "ref"
	schemaKeyHunkIndex            = "hunk_index"
	schemaKeyStartLine            = "start_line"
	schemaKeyEndLine              = "end_line"
	schemaKeyReason               = "reason"
	schemaKeySummary              = "summary"
	schemaKeyCrossAreaNotes       = "cross_area_notes"
	schemaKeyFindings             = "findings"
	schemaKeyRuleID               = "rule_id"
	schemaKeySurface              = "surface"
	schemaKeyCommitSHA            = "commit_sha"
	schemaKeyCorrectionAction     = "correction_action"
	schemaKeyPath                 = "path"
	schemaKeyBody                 = "body"
	schemaKeyEvidence             = "evidence"
	schemaKeyClaim                = "claim"
	schemaKeySuggestion           = "suggestion"
	schemaKeyImportance           = "importance"
	schemaKeyKeepCandidateIDs     = "keep_candidate_ids"
	schemaKeyMergedFindings       = "merged_findings"
	schemaKeyNewFindings          = "new_findings"
	schemaKeyPRFindingAssessments = "pr_finding_assessments"
	schemaKeyFindingID            = "finding_id"
	schemaKeyResolution           = "resolution"
	schemaKeyScopeNote            = "scope_note"

	minimumFileLine        = 1
	minimumPullRequestLine = 0
	minimumCandidateID     = 1
	minimumNonNegative     = 0
)

var errHumanReviewRuleCatalogEmpty = errors.New(
	"human review schema requires at least one configured rule ID",
)

type jsonSchemaNode struct {
	Type                 string                    `json:"type"`
	Description          string                    `json:"description,omitempty"`
	Enum                 []string                  `json:"enum,omitempty"`
	Minimum              *int                      `json:"minimum,omitempty"`
	Maximum              *int                      `json:"maximum,omitempty"`
	MaxItems             *int                      `json:"maxItems,omitempty"`
	AdditionalProperties *bool                     `json:"additionalProperties,omitempty"`
	Properties           map[string]jsonSchemaNode `json:"properties,omitempty"`
	Required             []string                  `json:"required,omitempty"`
	Items                *jsonSchemaNode           `json:"items,omitempty"`
}

type findingFieldDescriptions struct {
	surface          string
	commitSHA        string
	correctionAction string
	path             string
	startLine        string
	endLine          string
}

type schemaEnumValue interface {
	reviewrules.ID |
		domain.FindingSurface |
		domain.AreaPriority |
		domain.CorrectionAction |
		domain.Resolution |
		review.InspectionOperation
}

// MarshalOrientSchema encodes the Stage 1 pull request orientation schema.
//
// The schema requires inspection_requests and a structured review plan with
// thesis, cross-cutting risks, and prioritized feature areas.
//
// Example:
//
//	schema, err := MarshalOrientSchema(policy)
//	if err != nil {
//		return err
//	}
//	fmt.Println(len(schema) > 0) // true
func MarshalOrientSchema(policy reviewrules.Policy) (json.RawMessage, error) {
	schema := schemaObject(map[string]jsonSchemaNode{
		schemaKeyInspectionRequests: humanInspectionRequestSchema(
			policy.HumanReview().MaxOrientRequests,
		),
		schemaKeyPlan: orientPlanSchema(),
	})

	return marshalHumanReviewSchema(orientSchemaName, schema)
}

// MarshalAreaSchema encodes the Stage 2 technical area review schema.
//
// The schema restricts findings to technical rule IDs from the loaded catalog
// and permits only the file surface.
//
// Example:
//
//	schema, err := MarshalAreaSchema(policy)
//	if err != nil {
//		return err
//	}
//	fmt.Println(len(schema) > 0) // true
func MarshalAreaSchema(policy reviewrules.Policy) (json.RawMessage, error) {
	ruleIDs := policy.Catalog().TechnicalIDs()
	if len(ruleIDs) == 0 {
		return nil, errHumanReviewRuleCatalogEmpty
	}

	descriptions, err := areaFindingDescriptions(policy)
	if err != nil {
		return nil, err
	}

	schema := schemaObject(map[string]jsonSchemaNode{
		schemaKeyInspectionRequests: humanInspectionRequestSchema(areaInspectionLimit(policy)),
		schemaKeySummary:            schemaString(""),
		schemaKeyCrossAreaNotes:     schemaArray(schemaString(""), nil),
		schemaKeyFindings: findingArraySchema(
			ruleIDs,
			[]domain.FindingSurface{domain.FindingFile},
			descriptions,
			minimumFileLine,
		),
	})

	return marshalHumanReviewSchema(areaSchemaName, schema)
}

// MarshalProseSchema encodes the Stage 2 dedicated prose audit schema.
//
// The schema restricts findings to prose rule IDs from the loaded catalog and
// allows file, pull request title, pull request description, and commit
// message surfaces.
//
// Example:
//
//	schema, err := MarshalProseSchema(policy)
//	if err != nil {
//		return err
//	}
//	fmt.Println(len(schema) > 0) // true
func MarshalProseSchema(policy reviewrules.Policy) (json.RawMessage, error) {
	ruleIDs := policy.Catalog().ProseIDs()
	if len(ruleIDs) == 0 {
		return nil, errHumanReviewRuleCatalogEmpty
	}

	descriptions, err := proseFindingDescriptions(policy)
	if err != nil {
		return nil, err
	}

	schema := schemaObject(map[string]jsonSchemaNode{
		schemaKeyFindings: findingArraySchema(
			ruleIDs,
			proseFindingSurfaces(),
			descriptions,
			minimumFileLine,
		),
	})

	return marshalHumanReviewSchema(proseSchemaName, schema)
}

// MarshalSynthesisSchema encodes the Stage 3 holistic review synthesis schema.
//
// The schema accepts every configured catalog rule ID on merged and new
// findings across file and pull_request surfaces alongside candidate
// selections, pull request finding assessments, summary prose, and scope note.
//
// Example:
//
//	schema, err := MarshalSynthesisSchema(policy)
//	if err != nil {
//		return err
//	}
//	fmt.Println(len(schema) > 0) // true
func MarshalSynthesisSchema(policy reviewrules.Policy) (json.RawMessage, error) {
	ruleIDs := policy.Catalog().IDs()
	if len(ruleIDs) == 0 {
		return nil, errHumanReviewRuleCatalogEmpty
	}

	descriptions, err := synthesisFindingDescriptions(policy)
	if err != nil {
		return nil, err
	}

	findingsSchema := findingArraySchema(
		ruleIDs,
		synthesisFindingSurfaces(),
		descriptions,
		minimumPullRequestLine,
	)

	minCandidate := minimumCandidateID

	schema := schemaObject(map[string]jsonSchemaNode{
		schemaKeyInspectionRequests: humanInspectionRequestSchema(
			policy.HumanReview().MaxSynthesisRequests,
		),
		schemaKeyKeepCandidateIDs:     schemaArray(schemaInteger(&minCandidate, nil, ""), nil),
		schemaKeyMergedFindings:       findingsSchema,
		schemaKeyNewFindings:          findingsSchema,
		schemaKeyPRFindingAssessments: prFindingAssessmentArraySchema(),
		schemaKeySummary:              schemaString(""),
		schemaKeyScopeNote:            schemaString(""),
	})

	return marshalHumanReviewSchema(synthesisSchemaName, schema)
}

func orientPlanSchema() jsonSchemaNode {
	priorities := enumStrings([]domain.AreaPriority{
		domain.AreaPriorityDeep,
		domain.AreaPrioritySkim,
		domain.AreaPrioritySkip,
	})

	areaItem := schemaObject(map[string]jsonSchemaNode{
		schemaKeyID:             schemaString(""),
		schemaKeyTitle:          schemaString(""),
		schemaKeyPriority:       schemaEnum(priorities, ""),
		schemaKeyFiles:          schemaArray(schemaString(""), nil),
		schemaKeyFocusQuestions: schemaArray(schemaString(""), nil),
		schemaKeyRationale:      schemaString(""),
	})

	return schemaObject(map[string]jsonSchemaNode{
		schemaKeyThesis:            schemaString(""),
		schemaKeyCrossCuttingRisks: schemaArray(schemaString(""), nil),
		schemaKeyAreas:             schemaArray(areaItem, nil),
	})
}

func humanInspectionRequestSchema(maxItems int) jsonSchemaNode {
	operations := enumStrings([]review.InspectionOperation{
		review.InspectionReadDiff,
		review.InspectionReadFile,
		review.InspectionSearchRepository,
		review.InspectionReadURL,
	})
	zero := minimumNonNegative

	item := schemaObject(map[string]jsonSchemaNode{
		schemaKeyOperation: schemaEnum(operations, ""),
		schemaKeyTarget:    schemaString(""),
		schemaKeyQuery:     schemaString(""),
		schemaKeyRef:       schemaEnum([]string{"", "head", "base"}, ""),
		schemaKeyHunkIndex: schemaInteger(&zero, nil, ""),
		schemaKeyStartLine: schemaInteger(&zero, nil, ""),
		schemaKeyEndLine:   schemaInteger(&zero, nil, ""),
		schemaKeyReason:    schemaString(""),
	})

	return schemaArray(item, &maxItems)
}

func findingArraySchema(
	ruleIDs []reviewrules.ID,
	surfaces []domain.FindingSurface,
	descriptions findingFieldDescriptions,
	minimumLine int,
) jsonSchemaNode {
	actions := enumStrings([]domain.CorrectionAction{
		domain.CorrectionNone,
		domain.CorrectionReplace,
		domain.CorrectionDelete,
	})
	minImportance := domain.MinimumFindingImportance
	maxImportance := domain.MaximumFindingImportance

	item := schemaObject(map[string]jsonSchemaNode{
		schemaKeyRuleID:           schemaEnum(enumStrings(ruleIDs), ""),
		schemaKeySurface:          schemaEnum(enumStrings(surfaces), descriptions.surface),
		schemaKeyCommitSHA:        schemaString(descriptions.commitSHA),
		schemaKeyCorrectionAction: schemaEnum(actions, descriptions.correctionAction),
		schemaKeyPath:             schemaString(descriptions.path),
		schemaKeyStartLine:        schemaInteger(&minimumLine, nil, descriptions.startLine),
		schemaKeyEndLine:          schemaInteger(&minimumLine, nil, descriptions.endLine),
		schemaKeyTitle:            schemaString(""),
		schemaKeyBody:             schemaString(""),
		schemaKeyEvidence:         schemaString(""),
		schemaKeyClaim:            schemaString(""),
		schemaKeySuggestion:       schemaString(""),
		schemaKeyImportance:       schemaInteger(&minImportance, &maxImportance, ""),
	})

	return schemaArray(item, nil)
}

func prFindingAssessmentArraySchema() jsonSchemaNode {
	resolutions := enumStrings([]domain.Resolution{
		domain.ResolutionResolved,
		domain.ResolutionOpen,
		domain.ResolutionUncertain,
	})

	item := schemaObject(map[string]jsonSchemaNode{
		schemaKeyFindingID:  schemaString(""),
		schemaKeyResolution: schemaEnum(resolutions, ""),
		schemaKeyReason:     schemaString(""),
	})

	return schemaArray(item, nil)
}

func schemaObject(properties map[string]jsonSchemaNode) jsonSchemaNode {
	required := make([]string, 0, len(properties))
	for key := range properties {
		required = append(required, key)
	}

	slices.Sort(required)

	additionalProperties := false

	return jsonSchemaNode{
		Type:                 schemaTypeObject,
		Description:          "",
		Enum:                 nil,
		Minimum:              nil,
		Maximum:              nil,
		MaxItems:             nil,
		AdditionalProperties: &additionalProperties,
		Properties:           properties,
		Required:             required,
		Items:                nil,
	}
}

func schemaArray(item jsonSchemaNode, maxItems *int) jsonSchemaNode {
	return jsonSchemaNode{
		Type:                 schemaTypeArray,
		Description:          "",
		Enum:                 nil,
		Minimum:              nil,
		Maximum:              nil,
		MaxItems:             maxItems,
		AdditionalProperties: nil,
		Properties:           nil,
		Required:             nil,
		Items:                &item,
	}
}

func schemaString(description string) jsonSchemaNode {
	return jsonSchemaNode{
		Type:                 schemaTypeString,
		Description:          description,
		Enum:                 nil,
		Minimum:              nil,
		Maximum:              nil,
		MaxItems:             nil,
		AdditionalProperties: nil,
		Properties:           nil,
		Required:             nil,
		Items:                nil,
	}
}

func schemaEnum(values []string, description string) jsonSchemaNode {
	return jsonSchemaNode{
		Type:                 schemaTypeString,
		Description:          description,
		Enum:                 values,
		Minimum:              nil,
		Maximum:              nil,
		MaxItems:             nil,
		AdditionalProperties: nil,
		Properties:           nil,
		Required:             nil,
		Items:                nil,
	}
}

func schemaInteger(minimum, maximum *int, description string) jsonSchemaNode {
	return jsonSchemaNode{
		Type:                 schemaTypeInteger,
		Description:          description,
		Enum:                 nil,
		Minimum:              minimum,
		Maximum:              maximum,
		MaxItems:             nil,
		AdditionalProperties: nil,
		Properties:           nil,
		Required:             nil,
		Items:                nil,
	}
}

func enumStrings[T schemaEnumValue](values []T) []string {
	out := make([]string, len(values))
	for index, value := range values {
		out[index] = string(value)
	}

	return out
}

func areaInspectionLimit(policy reviewrules.Policy) int {
	if limit := policy.Limits().InspectionRequests; limit > 0 {
		return limit
	}

	return policy.HumanReview().MaxOrientRequests
}

func proseFindingSurfaces() []domain.FindingSurface {
	return []domain.FindingSurface{
		domain.FindingFile,
		domain.FindingPullRequestTitle,
		domain.FindingPullRequestDescription,
		domain.FindingCommitMessage,
	}
}

func synthesisFindingSurfaces() []domain.FindingSurface {
	return []domain.FindingSurface{
		domain.FindingFile,
		domain.FindingPullRequest,
	}
}

func areaFindingDescriptions(policy reviewrules.Policy) (findingFieldDescriptions, error) {
	base, err := baseFindingDescriptions(policy)
	if err != nil {
		var empty findingFieldDescriptions

		return empty, err
	}

	base.surface = "Use file for changed repository files."
	base.commitSHA = "Use an empty string."
	base.path = "Use the exact changed repository path for the finding."

	return base, nil
}

func proseFindingDescriptions(policy reviewrules.Policy) (findingFieldDescriptions, error) {
	base, err := baseFindingDescriptions(policy)
	if err != nil {
		var empty findingFieldDescriptions

		return empty, err
	}

	base.surface = "Select the supplied prose source surface: file, pull_request_title, " +
		"pull_request_description, or commit_message."
	base.commitSHA = "Use the commit SHA for commit_message findings and an empty string " +
		"for all other surfaces."
	base.path = "Use the exact changed repository path for file findings and an empty string " +
		"for pull request metadata or commit messages."

	return base, nil
}

func synthesisFindingDescriptions(policy reviewrules.Policy) (findingFieldDescriptions, error) {
	base, err := baseFindingDescriptions(policy)
	if err != nil {
		var empty findingFieldDescriptions

		return empty, err
	}

	base.surface = "Use file for changed repository files and pull_request only when " +
		"an edited file cannot host the finding."
	base.commitSHA = "Use an empty string."
	base.path = "Use the exact changed repository path for file findings and an empty string " +
		"for pull_request findings."
	base.startLine = "Use the first positive right-side line number for file findings " +
		"and 0 for pull_request findings."
	base.endLine = "Use the last positive right-side line number for file findings " +
		"and 0 for pull_request findings."

	return base, nil
}

func baseFindingDescriptions(policy reviewrules.Policy) (findingFieldDescriptions, error) {
	var (
		data  reviewrules.PromptData
		empty findingFieldDescriptions
	)

	correctionAction, err := policy.Render("schema.finding.correction_action", data)
	if err != nil {
		slog.Warn("Finding schema correction_action description rendering failed", "err", err)

		return empty, fmt.Errorf("render finding schema correction_action description: %w", err)
	}

	startLine, err := policy.Render("schema.finding.start_line", data)
	if err != nil {
		slog.Warn("Finding schema start_line description rendering failed", "err", err)

		return empty, fmt.Errorf("render finding schema start_line description: %w", err)
	}

	endLine, err := policy.Render("schema.finding.end_line", data)
	if err != nil {
		slog.Warn("Finding schema end_line description rendering failed", "err", err)

		return empty, fmt.Errorf("render finding schema end_line description: %w", err)
	}

	return findingFieldDescriptions{
		surface:          "",
		commitSHA:        "",
		correctionAction: correctionAction,
		path:             "",
		startLine:        startLine,
		endLine:          endLine,
	}, nil
}

func marshalHumanReviewSchema(name string, schema jsonSchemaNode) (json.RawMessage, error) {
	encoded, err := json.Marshal(schema)
	if err != nil {
		slog.Warn("Human review schema encoding failed", "schema_name", name, "err", err)

		return nil, fmt.Errorf("encode %s schema: %w", name, err)
	}

	return json.RawMessage(encoded), nil
}
