package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"goodkind.io/gklog"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/review"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

var (
	_ review.HumanReviewModel = (*Client)(nil)
	_ review.HumanReviewSizer = (*Client)(nil)

	errOrientPlanRequired  = errors.New("orient response requires a plan object")
	errOrientArrayRequired = errors.New(
		"orient plan requires explicit cross_cutting_risks, areas, and focus_questions arrays",
	)
	errAreaArrayRequired = errors.New(
		"area response requires explicit findings and cross_area_notes arrays",
	)
	errProseFindingsRequired = errors.New(
		"prose audit response requires an explicit findings array",
	)
	errProseInspectionDisallowed = errors.New(
		"prose audit response cannot request supporting inspection",
	)
	errSynthesisArrayRequired = errors.New(
		"synthesis response requires explicit candidate, finding, and assessment arrays",
	)
	errFindingRuleIDDisallowed  = errors.New("finding rule_id is not allowed for this stage")
	errFindingSurfaceDisallowed = errors.New("finding surface is not allowed for this stage")
)

type humanReviewArrayElement interface {
	int | string | domain.Finding | domain.PullRequestFindingAssessment
}

type orientResponseEnvelope struct {
	Plan json.RawMessage `json:"plan"`
}

type areaResponseEnvelope struct {
	Summary        string          `json:"summary"`
	CrossAreaNotes json.RawMessage `json:"cross_area_notes"`
	Findings       json.RawMessage `json:"findings"`
}

type proseResponseEnvelope struct {
	Findings           json.RawMessage `json:"findings"`
	InspectionRequests json.RawMessage `json:"inspection_requests"`
}

type synthesisResponseEnvelope struct {
	KeepCandidateIDs     json.RawMessage `json:"keep_candidate_ids"`
	MergedFindings       json.RawMessage `json:"merged_findings"`
	NewFindings          json.RawMessage `json:"new_findings"`
	PRFindingAssessments json.RawMessage `json:"pr_finding_assessments"`
	Summary              string          `json:"summary"`
	ScopeNote            string          `json:"scope_note"`
}

// Orient requests one Stage 1 pull request orientation completion.
//
// The client routes the request through the configured provider chain, allows
// an empty plan during intermediate inspection turns, and validates the final
// review plan before accepting a completion.
//
// Example:
//
//	completion, err := client.Orient(ctx, prompt)
//	if err != nil {
//		return err
//	}
//	fmt.Println(completion.Model)
func (client *Client) Orient(
	ctx context.Context,
	prompt string,
) (review.OrientCompletion, error) {
	var empty review.OrientCompletion

	schema, err := MarshalOrientSchema(client.reviewPolicy)
	if err != nil {
		return empty, err
	}

	policy, err := review.OrientPolicy(client.reviewPolicy)
	if err != nil {
		logger := gklog.L(ctx)
		logger.WarnContext(ctx, "Orient policy rendering failed", "err", err)

		return empty, fmt.Errorf("render orient policy: %w", err)
	}

	var (
		plan     domain.ReviewPlan
		requests []review.InspectionRequest
	)

	model, err := client.complete(
		ctx,
		prompt,
		policy,
		orientSchemaName,
		schema,
		func(content string) error {
			decodedPlan, decodedRequests, decodeErr := decodeOrientResult(ctx, []byte(content))
			if decodeErr != nil {
				return decodeErr
			}

			plan = decodedPlan
			requests = decodedRequests

			return nil
		},
	)
	if err != nil {
		return empty, err
	}

	return review.OrientCompletion{
		Plan:               plan,
		InspectionRequests: requests,
		Model:              model,
	}, nil
}

// ReviewArea requests one Stage 2 technical area review completion.
//
// The client sends only technical catalog rules, rejects prose rule IDs and
// non-file surfaces at the decode boundary, applies configured rule importance
// and deduplication, and permits an empty summary on intermediate inspection
// turns.
//
// Example:
//
//	completion, err := client.ReviewArea(ctx, prompt)
//	if err != nil {
//		return err
//	}
//	fmt.Println(completion.Model)
func (client *Client) ReviewArea(
	ctx context.Context,
	prompt string,
) (review.AreaCompletion, error) {
	var empty review.AreaCompletion

	schema, err := MarshalAreaSchema(client.reviewPolicy)
	if err != nil {
		return empty, err
	}

	policy, err := review.AreaPolicy(
		client.reviewPolicy,
		client.minimumImportance,
		client.ruleImportance,
	)
	if err != nil {
		logger := gklog.L(ctx)
		logger.WarnContext(ctx, "Area policy rendering failed", "err", err)

		return empty, fmt.Errorf("render area policy: %w", err)
	}

	var (
		result   domain.AreaResult
		requests []review.InspectionRequest
	)

	model, err := client.complete(
		ctx,
		prompt,
		policy,
		areaSchemaName,
		schema,
		func(content string) error {
			decodedResult, decodedRequests, decodeErr := decodeAreaResult(
				ctx,
				[]byte(content),
				client.reviewPolicy.Catalog(),
				client.ruleImportance,
			)
			if decodeErr != nil {
				return decodeErr
			}

			result = decodedResult
			requests = decodedRequests

			return nil
		},
	)
	if err != nil {
		return empty, err
	}

	return review.AreaCompletion{
		Result:             result,
		InspectionRequests: requests,
		Model:              model,
	}, nil
}

// AuditProse requests one Stage 2 dedicated prose audit completion.
//
// The client sends only prose catalog rules, rejects technical rule IDs and
// unsupported surfaces at the decode boundary, and applies configured rule
// importance and deduplication before returning validated findings.
//
// Example:
//
//	completion, err := client.AuditProse(ctx, prompt)
//	if err != nil {
//		return err
//	}
//	fmt.Println(completion.Model)
func (client *Client) AuditProse(
	ctx context.Context,
	prompt string,
) (review.ProseCompletion, error) {
	var empty review.ProseCompletion

	schema, err := MarshalProseSchema(client.reviewPolicy)
	if err != nil {
		return empty, err
	}

	policy, err := review.ProseAuditPolicy(
		client.reviewPolicy,
		client.minimumImportance,
		client.ruleImportance,
	)
	if err != nil {
		logger := gklog.L(ctx)
		logger.WarnContext(ctx, "Prose audit policy rendering failed", "err", err)

		return empty, fmt.Errorf("render prose audit policy: %w", err)
	}

	var findings []domain.Finding

	model, err := client.complete(
		ctx,
		prompt,
		policy,
		proseSchemaName,
		schema,
		func(content string) error {
			decodedFindings, decodeErr := decodeProseFindings(
				ctx,
				[]byte(content),
				client.reviewPolicy.Catalog(),
				client.ruleImportance,
			)
			if decodeErr != nil {
				return decodeErr
			}

			findings = decodedFindings

			return nil
		},
	)
	if err != nil {
		return empty, err
	}

	return review.ProseCompletion{
		Findings: findings,
		Model:    model,
	}, nil
}

// Synthesize requests one Stage 3 holistic review synthesis completion.
//
// The client validates candidate selections, merged and new findings across
// file and pull_request surfaces, pull request finding assessments, and
// inspection requests while allowing an empty summary on intermediate turns.
//
// Example:
//
//	completion, err := client.Synthesize(ctx, prompt)
//	if err != nil {
//		return err
//	}
//	fmt.Println(completion.Model)
func (client *Client) Synthesize(
	ctx context.Context,
	prompt string,
) (review.SynthesisCompletion, error) {
	var empty review.SynthesisCompletion

	schema, err := MarshalSynthesisSchema(client.reviewPolicy)
	if err != nil {
		return empty, err
	}

	policy, err := review.SynthesisPolicy(client.reviewPolicy)
	if err != nil {
		logger := gklog.L(ctx)
		logger.WarnContext(ctx, "Synthesis policy rendering failed", "err", err)

		return empty, fmt.Errorf("render synthesis policy: %w", err)
	}

	var (
		result   domain.SynthesisResult
		requests []review.InspectionRequest
	)

	model, err := client.complete(
		ctx,
		prompt,
		policy,
		synthesisSchemaName,
		schema,
		func(content string) error {
			decodedResult, decodedRequests, decodeErr := decodeSynthesisResult(
				ctx,
				[]byte(content),
				client.reviewPolicy.Catalog(),
				client.ruleImportance,
			)
			if decodeErr != nil {
				return decodeErr
			}

			result = decodedResult
			requests = decodedRequests

			return nil
		},
	)
	if err != nil {
		return empty, err
	}

	return review.SynthesisCompletion{
		Result:             result,
		InspectionRequests: requests,
		Model:              model,
	}, nil
}

// OrientRequestBytes measures Stage 1 orientation requests for providers.
//
// The measurement uses the same policy template, structured schema prompt, and
// provider request serializer that Orient sends.
//
// Example:
//
//	size, err := client.OrientRequestBytes(prompt)
//	if err != nil {
//		return err
//	}
//	fmt.Println(size > 0) // true
func (client *Client) OrientRequestBytes(prompt string) (int, error) {
	schema, err := MarshalOrientSchema(client.reviewPolicy)
	if err != nil {
		return 0, err
	}

	payloads, err := client.stageRequestPayloads(
		prompt,
		review.OrientPolicy,
		orientSchemaName,
		schema,
	)

	return maximumPayloadBytes(payloads, err)
}

// AreaRequestBytes measures Stage 2 area review requests for providers.
//
// The measurement uses the same technical policy, structured schema prompt,
// and provider request serializer that ReviewArea sends.
//
// Example:
//
//	size, err := client.AreaRequestBytes(prompt)
//	if err != nil {
//		return err
//	}
//	fmt.Println(size > 0) // true
func (client *Client) AreaRequestBytes(prompt string) (int, error) {
	schema, err := MarshalAreaSchema(client.reviewPolicy)
	if err != nil {
		return 0, err
	}

	payloads, err := client.stageRequestPayloads(
		prompt,
		func(policy reviewrules.Policy) (string, error) {
			return review.AreaPolicy(policy, client.minimumImportance, client.ruleImportance)
		},
		areaSchemaName,
		schema,
	)

	return maximumPayloadBytes(payloads, err)
}

// ProseRequestBytes measures Stage 2 prose audit requests for providers.
//
// The measurement uses the same prose policy, structured schema prompt, and
// provider request serializer that AuditProse sends.
//
// Example:
//
//	size, err := client.ProseRequestBytes(prompt)
//	if err != nil {
//		return err
//	}
//	fmt.Println(size > 0) // true
func (client *Client) ProseRequestBytes(prompt string) (int, error) {
	schema, err := MarshalProseSchema(client.reviewPolicy)
	if err != nil {
		return 0, err
	}

	payloads, err := client.stageRequestPayloads(
		prompt,
		func(policy reviewrules.Policy) (string, error) {
			return review.ProseAuditPolicy(policy, client.minimumImportance, client.ruleImportance)
		},
		proseSchemaName,
		schema,
	)

	return maximumPayloadBytes(payloads, err)
}

// SynthesisRequestBytes measures Stage 3 synthesis requests for providers.
//
// The measurement uses the same synthesis policy, structured schema prompt,
// and provider request serializer that Synthesize sends.
//
// Example:
//
//	size, err := client.SynthesisRequestBytes(prompt)
//	if err != nil {
//		return err
//	}
//	fmt.Println(size > 0) // true
func (client *Client) SynthesisRequestBytes(prompt string) (int, error) {
	schema, err := MarshalSynthesisSchema(client.reviewPolicy)
	if err != nil {
		return 0, err
	}

	payloads, err := client.stageRequestPayloads(
		prompt,
		review.SynthesisPolicy,
		synthesisSchemaName,
		schema,
	)

	return maximumPayloadBytes(payloads, err)
}

func decodeHumanInspectionRequests(
	ctx context.Context,
	content []byte,
	schemaName string,
) ([]review.InspectionRequest, error) {
	requests, err := inspectionRequests(ctx, content, schemaName)
	if err != nil {
		return nil, err
	}

	for index, request := range requests {
		if err := request.Validate(); err != nil {
			logger := gklog.L(ctx)
			logger.WarnContext(
				ctx,
				"Model returned an invalid inspection request",
				"schema_name",
				schemaName,
				"index",
				index,
				"err",
				err,
			)

			return nil, fmt.Errorf("validate inspection request %d: %w", index, err)
		}
	}

	return requests, nil
}

func decodeOrientResult(
	ctx context.Context,
	content []byte,
) (domain.ReviewPlan, []review.InspectionRequest, error) {
	var empty domain.ReviewPlan

	requests, err := decodeHumanInspectionRequests(ctx, content, orientSchemaName)
	if err != nil {
		return empty, nil, err
	}

	logger := gklog.L(ctx)

	var envelope orientResponseEnvelope
	if err := json.Unmarshal(content, &envelope); err != nil {
		logger.WarnContext(ctx, "Orient response decoding failed", "err", err)

		return empty, nil, fmt.Errorf("decode orient response: %w", err)
	}

	if isRawJSONNullOrEmpty(envelope.Plan) {
		if len(requests) > 0 {
			return empty, requests, nil
		}

		return empty, nil, errOrientPlanRequired
	}

	var plan domain.ReviewPlan
	if err := json.Unmarshal(envelope.Plan, &plan); err != nil {
		logger.WarnContext(ctx, "Orient plan decoding failed", "err", err)

		return empty, nil, fmt.Errorf("decode orient plan: %w", err)
	}

	if len(requests) == 0 {
		if err := validateExplicitOrientArrays(plan); err != nil {
			logger.WarnContext(ctx, "Orient plan missing explicit arrays", "err", err)

			return empty, nil, err
		}

		if err := plan.Validate(); err != nil {
			logger.WarnContext(ctx, "Orient plan validation failed", "err", err)

			return empty, nil, fmt.Errorf("validate orient plan: %w", err)
		}
	}

	return plan, requests, nil
}

func validateExplicitOrientArrays(plan domain.ReviewPlan) error {
	if plan.CrossCuttingRisks == nil || plan.Areas == nil {
		return errOrientArrayRequired
	}

	for _, area := range plan.Areas {
		if area.FocusQuestions == nil {
			return errOrientArrayRequired
		}
	}

	return nil
}

func decodeAreaResult(
	ctx context.Context,
	content []byte,
	catalog reviewrules.Catalog,
	overrides reviewrules.Importance,
) (domain.AreaResult, []review.InspectionRequest, error) {
	var empty domain.AreaResult

	requests, err := decodeHumanInspectionRequests(ctx, content, areaSchemaName)
	if err != nil {
		return empty, nil, err
	}

	logger := gklog.L(ctx)

	var envelope areaResponseEnvelope
	if err := json.Unmarshal(content, &envelope); err != nil {
		logger.WarnContext(ctx, "Area response decoding failed", "err", err)

		return empty, nil, fmt.Errorf("decode area response: %w", err)
	}

	finalTurn := len(requests) == 0

	rawFindings, err := decodeJSONArray[domain.Finding](
		ctx,
		envelope.Findings,
		finalTurn,
		errAreaArrayRequired,
		schemaKeyFindings,
	)
	if err != nil {
		return empty, nil, err
	}

	crossAreaNotes, err := decodeJSONArray[string](
		ctx,
		envelope.CrossAreaNotes,
		finalTurn,
		errAreaArrayRequired,
		schemaKeyCrossAreaNotes,
	)
	if err != nil {
		return empty, nil, err
	}

	findings, err := validateStageFindings(
		ctx,
		rawFindings,
		catalog,
		overrides,
		catalog.TechnicalIDs(),
		[]domain.FindingSurface{domain.FindingFile},
	)
	if err != nil {
		return empty, nil, err
	}

	result := domain.AreaResult{
		AreaID:         "",
		Summary:        envelope.Summary,
		Findings:       findings,
		CrossAreaNotes: crossAreaNotes,
		FilesInspected: nil,
	}

	validationCopy := result
	if strings.TrimSpace(validationCopy.AreaID) == "" {
		validationCopy.AreaID = "area"
	}

	if !finalTurn && strings.TrimSpace(validationCopy.Summary) == "" {
		validationCopy.Summary = "intermediate"
	}

	if err := validationCopy.Validate(); err != nil {
		logger.WarnContext(ctx, "Area result validation failed", "err", err)

		return empty, nil, fmt.Errorf("validate area result: %w", err)
	}

	return result, requests, nil
}

func decodeProseFindings(
	ctx context.Context,
	content []byte,
	catalog reviewrules.Catalog,
	overrides reviewrules.Importance,
) ([]domain.Finding, error) {
	var envelope proseResponseEnvelope
	if err := json.Unmarshal(content, &envelope); err != nil {
		logger := gklog.L(ctx)
		logger.WarnContext(ctx, "Prose audit response decoding failed", "err", err)

		return nil, fmt.Errorf("decode prose audit response: %w", err)
	}

	if !isRawJSONNullOrEmpty(envelope.InspectionRequests) {
		var pending []json.RawMessage
		if unmarshalErr := json.Unmarshal(
			envelope.InspectionRequests,
			&pending,
		); unmarshalErr != nil ||
			len(pending) > 0 {
			return nil, errProseInspectionDisallowed
		}
	}

	rawFindings, err := decodeJSONArray[domain.Finding](
		ctx,
		envelope.Findings,
		true,
		errProseFindingsRequired,
		schemaKeyFindings,
	)
	if err != nil {
		return nil, err
	}

	return validateStageFindings(
		ctx,
		rawFindings,
		catalog,
		overrides,
		catalog.ProseIDs(),
		proseFindingSurfaces(),
	)
}

func decodeSynthesisResult(
	ctx context.Context,
	content []byte,
	catalog reviewrules.Catalog,
	overrides reviewrules.Importance,
) (domain.SynthesisResult, []review.InspectionRequest, error) {
	var empty domain.SynthesisResult

	requests, err := decodeHumanInspectionRequests(ctx, content, synthesisSchemaName)
	if err != nil {
		return empty, nil, err
	}

	logger := gklog.L(ctx)

	var envelope synthesisResponseEnvelope
	if err := json.Unmarshal(content, &envelope); err != nil {
		logger.WarnContext(ctx, "Synthesis response decoding failed", "err", err)

		return empty, nil, fmt.Errorf("decode synthesis response: %w", err)
	}

	finalTurn := len(requests) == 0

	result, err := buildSynthesisResult(ctx, envelope, finalTurn, catalog, overrides)
	if err != nil {
		return empty, nil, err
	}

	validationCopy := result
	if !finalTurn && strings.TrimSpace(validationCopy.Summary) == "" {
		validationCopy.Summary = "intermediate"
	}

	if err := validationCopy.Validate(); err != nil {
		logger.WarnContext(ctx, "Synthesis result validation failed", "err", err)

		return empty, nil, fmt.Errorf("validate synthesis result: %w", err)
	}

	return result, requests, nil
}

func buildSynthesisResult(
	ctx context.Context,
	envelope synthesisResponseEnvelope,
	finalTurn bool,
	catalog reviewrules.Catalog,
	overrides reviewrules.Importance,
) (domain.SynthesisResult, error) {
	var empty domain.SynthesisResult

	keepIDs, err := decodeJSONArray[int](
		ctx,
		envelope.KeepCandidateIDs,
		finalTurn,
		errSynthesisArrayRequired,
		schemaKeyKeepCandidateIDs,
	)
	if err != nil {
		return empty, err
	}

	rawMerged, err := decodeJSONArray[domain.Finding](
		ctx,
		envelope.MergedFindings,
		finalTurn,
		errSynthesisArrayRequired,
		schemaKeyMergedFindings,
	)
	if err != nil {
		return empty, err
	}

	rawNew, err := decodeJSONArray[domain.Finding](
		ctx,
		envelope.NewFindings,
		finalTurn,
		errSynthesisArrayRequired,
		schemaKeyNewFindings,
	)
	if err != nil {
		return empty, err
	}

	assessments, err := decodeJSONArray[domain.PullRequestFindingAssessment](
		ctx,
		envelope.PRFindingAssessments,
		finalTurn,
		errSynthesisArrayRequired,
		schemaKeyPRFindingAssessments,
	)
	if err != nil {
		return empty, err
	}

	allRules := catalog.IDs()
	allowedSurfaces := synthesisFindingSurfaces()

	merged, err := validateStageFindings(
		ctx,
		rawMerged,
		catalog,
		overrides,
		allRules,
		allowedSurfaces,
	)
	if err != nil {
		return empty, err
	}

	newFindings, err := validateStageFindings(
		ctx,
		rawNew,
		catalog,
		overrides,
		allRules,
		allowedSurfaces,
	)
	if err != nil {
		return empty, err
	}

	return domain.SynthesisResult{
		KeepCandidateIDs:     keepIDs,
		MergedFindings:       merged,
		NewFindings:          newFindings,
		PRFindingAssessments: assessments,
		Summary:              envelope.Summary,
		ScopeNote:            envelope.ScopeNote,
	}, nil
}

func validateStageFindings(
	ctx context.Context,
	findings []domain.Finding,
	catalog reviewrules.Catalog,
	overrides reviewrules.Importance,
	allowedRules []reviewrules.ID,
	allowedSurfaces []domain.FindingSurface,
) ([]domain.Finding, error) {
	if len(findings) == 0 {
		return findings, nil
	}

	logger := gklog.L(ctx)

	validated := make([]domain.Finding, len(findings))
	for index, finding := range findings {
		if !slices.Contains(allowedRules, finding.RuleID) {
			logger.WarnContext(
				ctx,
				"Finding rule ID is not permitted in this stage",
				"rule_id",
				finding.RuleID,
			)

			return nil, fmt.Errorf(
				"validate finding rule %q: %w",
				finding.RuleID,
				errFindingRuleIDDisallowed,
			)
		}

		surface := finding.EffectiveSurface()
		if !slices.Contains(allowedSurfaces, surface) {
			logger.WarnContext(
				ctx,
				"Finding surface is not permitted in this stage",
				"surface",
				surface,
			)

			return nil, fmt.Errorf(
				"validate finding surface %q: %w",
				surface,
				errFindingSurfaceDisallowed,
			)
		}

		score, err := catalog.FindingImportance(finding.RuleID, finding.Importance, overrides)
		if err != nil {
			logger.WarnContext(
				ctx,
				"Finding importance resolution failed",
				"rule_id",
				finding.RuleID,
				"err",
				err,
			)

			return nil, fmt.Errorf("apply finding importance: %w", err)
		}

		deduplication, err := catalog.FindingDeduplication(finding.RuleID)
		if err != nil {
			logger.WarnContext(
				ctx,
				"Finding deduplication resolution failed",
				"rule_id",
				finding.RuleID,
				"err",
				err,
			)

			return nil, fmt.Errorf("apply finding deduplication: %w", err)
		}

		finding.Importance = score
		finding.Deduplication = deduplication

		if err := finding.Validate(); err != nil {
			logger.WarnContext(
				ctx,
				"Finding validation failed",
				"rule_id",
				finding.RuleID,
				"err",
				err,
			)

			return nil, fmt.Errorf("validate finding: %w", err)
		}

		validated[index] = finding
	}

	return validated, nil
}

func isRawJSONNullOrEmpty(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)

	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func decodeJSONArray[T humanReviewArrayElement](
	ctx context.Context,
	raw json.RawMessage,
	required bool,
	missingErr error,
	fieldName string,
) ([]T, error) {
	if isRawJSONNullOrEmpty(raw) {
		if required {
			return nil, missingErr
		}

		return nil, nil
	}

	var values []T
	if err := json.Unmarshal(raw, &values); err != nil {
		logger := gklog.L(ctx)
		logger.WarnContext(ctx, "Model array field decoding failed", "field", fieldName, "err", err)

		return nil, fmt.Errorf("decode %s: %w", fieldName, err)
	}

	return values, nil
}
