// Package reviewrules loads editorial policy and prompt templates at runtime.
package reviewrules

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strings"
	"text/template"
)

type (
	// ID identifies a configured rule across source revisions.
	ID string
	// Importance selects publication scores for categories without a fixed score.
	Importance map[ID]int
	// FailureCode identifies an API error code allowed in public diagnostics.
	FailureCode string
)

const (
	// MinimumImportance is the lower bound of the public finding contract.
	MinimumImportance = 1
	// MaximumImportance is the upper bound of the public finding contract.
	MaximumImportance = 10

	categoryTechnical = "technical"
	categoryProse     = "prose"
)

var (
	errCatalogIncomplete = errors.New(
		"rule catalog requires preambles, categories, and rules",
	)
	errCategoryImportance      = errors.New("rule category has invalid importance")
	errRuleDeduplication       = errors.New("review rule deduplication must be defect or location")
	errRuleIncomplete          = errors.New("review rule requires an ID, title, and instructions")
	errUnsupportedRuleCategory = errors.New("rule category must be technical or prose")
	errUnknownRuleCategory     = errors.New("review rule has unknown category")
	errDuplicateRuleID         = errors.New("duplicate review rule ID")
	errTechnicalRuleRequired   = errors.New("rule catalog requires at least one technical rule")
	errProseRuleRequired       = errors.New("rule catalog requires at least one prose rule")
)

type categorySettings struct {
	FixedImportance int  `json:"fixed_importance"`
	OutputPolicy    bool `json:"output_policy"`
}

type rule struct {
	ID            ID            `json:"id"`
	Deduplication Deduplication `json:"deduplication,omitempty"`
	Category      string        `json:"category"`
	Title         string        `json:"title"`
	Instructions  TextParts     `json:"instructions"`
}

type catalogFile struct {
	Preamble          TextParts                   `json:"preamble"`
	TechnicalPreamble TextParts                   `json:"technical_preamble"`
	ProsePreamble     TextParts                   `json:"prose_preamble"`
	OutputPreamble    TextParts                   `json:"output_preamble"`
	CategorySettings  map[string]categorySettings `json:"category_settings"`
	Rules             []rule                      `json:"rules"`
}

type untrustedMarkers struct {
	Begin        string `json:"begin"`
	End          string `json:"end"`
	EscapedBegin string `json:"escaped_begin"`
	EscapedEnd   string `json:"escaped_end"`
}

type promptsFile struct {
	UntrustedMarkers   untrustedMarkers      `json:"untrusted_markers"`
	Templates          map[string]TextParts  `json:"templates"`
	FileClassification classificationPrompts `json:"file_classification"`
}

type classificationPrompts struct {
	Instructions     TextParts            `json:"instructions"`
	PathInstructions map[string]TextParts `json:"path_instructions"`
}

type settingsFile struct {
	RelationshipReview      RelationshipReviewPolicy `json:"relationship_review"`
	HumanReview             HumanReviewSettings      `json:"human_review"`
	FileAssessmentsDisplay  FindingDisplay           `json:"file_assessments_display"`
	FileClassification      classificationSettings   `json:"file_classification"`
	MetadataFindingsDisplay FindingDisplay           `json:"metadata_findings_display"`
	Limits                  FormattingLimits         `json:"limits"`
	ProviderDetails         []ProviderDetailColumn   `json:"provider_details"`
	FailureCodes            []FailureCode            `json:"failure_codes"`
}

// FormattingLimits bounds generated reports and supporting evidence.
type FormattingLimits struct {
	SummarySentences   int `json:"summary_sentences"`
	InspectionRequests int `json:"inspection_requests"`
	InspectionBytes    int `json:"inspection_bytes"`
}

// PromptData is the concrete interpolation contract for configured templates.
type PromptData struct {
	Identity          string
	EvidenceID        string
	Status            string
	ContentBytes      int
	Attributes        string
	Path              string
	Relationship      string
	SummaryURL        string
	Provider          string
	Model             string
	FailureClass      string
	FailureStatus     string
	FailureCode       string
	MinimumImportance int
	Rules             string
	WritingPolicy     string
	UntrustedPolicy   string
	Input             string
	Index             int
	Total             int
	Disputes          string
	SchemaName        string
	Schema            string
	Anchors           string
	SummarySentences  int
}

// Catalog uses immutable configuration shared by concurrent reviews.
type Catalog struct {
	configuration catalogFile
	templates     map[string]*template.Template
	limits        FormattingLimits
}

// Policy stores one loaded catalog and its configured prompt templates.
type Policy struct {
	fileClassificationHeaders []*regexp.Regexp
	relationshipReview        RelationshipReviewPolicy
	humanReview               HumanReviewSettings
	fingerprint               string
	fileAssessmentsDisplay    FindingDisplay
	fileClassification        FileClassificationPolicy
	metadataFindingsDisplay   FindingDisplay
	catalog                   Catalog
	templates                 map[string]*template.Template
	untrustedMarkers          untrustedMarkers
	limits                    FormattingLimits
	providerDetails           []ProviderDetailColumn
	failureCodes              []FailureCode
}

// LoadPolicy validates rules, prompts, service settings, and output templates.
//
// Any missing file or invalid configuration stops loading with an error.
//
// For example:
//
//	policy, err := LoadPolicy(rules, prompts, settings, templates)
//	if err != nil {
//		return err
//	}
//	fmt.Println(len(policy.Catalog().IDs()))
func LoadPolicy(catalogPath, promptsPath, settingsPath, templatesDirectory string) (Policy, error) {
	rules, err := decodeFile[catalogFile](catalogPath)
	if err != nil {
		return Policy{}, err
	}

	if err := validateCatalog(rules); err != nil {
		return Policy{}, err
	}

	prompts, err := decodeFile[promptsFile](promptsPath)
	if err != nil {
		return Policy{}, err
	}

	settings, err := decodeFile[settingsFile](settingsPath)
	if err != nil {
		return Policy{}, err
	}

	classification := settings.FileClassification.policy(prompts.FileClassification)
	if err := validatePromptSettings(prompts, settings, classification); err != nil {
		return Policy{}, err
	}

	headerPatterns, err := compileClassificationHeaders(classification.HeaderPatterns)
	if err != nil {
		return Policy{}, err
	}

	outputTemplates, err := readOutputTemplates(templatesDirectory)
	if err != nil {
		return Policy{}, err
	}

	compiled, err := compilePolicyTemplates(rules, prompts, outputTemplates)
	if err != nil {
		return Policy{}, err
	}

	for _, name := range []string{
		"metadata.reassess.system",
		"metadata.reassess.input",
		"schema.file_assessment.reason",
		"classification.system",
		"classification.file_evidence",
	} {
		if _, exists := compiled[name]; !exists {
			return Policy{}, fmt.Errorf("required prompt template %q is missing", name)
		}
	}

	if err := validateRelationshipTemplates(settings.RelationshipReview, compiled); err != nil {
		return Policy{}, err
	}

	if settings.Limits.InspectionRequests > 0 {
		for _, name := range []string{"inspection.instructions", "inspection.input"} {
			if _, exists := compiled[name]; !exists {
				return Policy{}, fmt.Errorf("required prompt template %q is missing", name)
			}
		}
	}

	if err := requirePolicyTemplates(compiled); err != nil {
		return Policy{}, err
	}

	fingerprint, err := policyFingerprint(rules, prompts, settings, outputTemplates)
	if err != nil {
		return Policy{}, err
	}

	return Policy{
		fileClassificationHeaders: headerPatterns,
		relationshipReview:        settings.RelationshipReview,
		humanReview:               settings.HumanReview,
		fingerprint:               fingerprint,
		fileAssessmentsDisplay:    settings.FileAssessmentsDisplay,
		fileClassification:        classification,
		metadataFindingsDisplay:   settings.MetadataFindingsDisplay,
		catalog: Catalog{
			configuration: rules,
			templates:     compiled,
			limits:        settings.Limits,
		},
		templates:        compiled,
		untrustedMarkers: prompts.UntrustedMarkers,
		limits:           settings.Limits,
		providerDetails:  settings.ProviderDetails,
		failureCodes:     settings.FailureCodes,
	}, nil
}

func policyFingerprint(
	rules catalogFile,
	prompts promptsFile,
	settings settingsFile,
	outputTemplates map[string]string,
) (string, error) {
	encoded, err := json.Marshal(
		struct {
			Rules           catalogFile       `json:"rules"`
			Prompts         promptsFile       `json:"prompts"`
			Settings        settingsFile      `json:"settings"`
			OutputTemplates map[string]string `json:"output_templates"`
		}{
			rules,
			prompts,
			settings,
			outputTemplates,
		},
	)
	if err != nil {
		slog.Warn("Review policy identity encoding failed", "err", err)
		return "", fmt.Errorf("encode review policy identity: %w", err)
	}

	return fmt.Sprintf("%x", sha256.Sum256(encoded)), nil
}

// Fingerprint returns the loaded configuration identity.
//
// The fingerprint includes all configuration and exact output template text.
//
// For example:
//
//	fingerprint := policy.Fingerprint()
//	fmt.Println(fingerprint)
func (policy Policy) Fingerprint() string { return policy.fingerprint }

// FileAssessmentsDisplay returns the file assessment display setting.
//
// The setting controls whether the review summary expands, collapses, or
// hides file assessment details.
//
// For example:
//
//	display := policy.FileAssessmentsDisplay()
//	fmt.Println(display)
func (policy Policy) FileAssessmentsDisplay() FindingDisplay { return policy.fileAssessmentsDisplay }

func validatePromptSettings(
	prompts promptsFile,
	settings settingsFile,
	classification FileClassificationPolicy,
) error {
	if err := validateFindingDisplay(settings.MetadataFindingsDisplay); err != nil {
		return err
	}

	if settings.FileAssessmentsDisplay != FindingsExpanded &&
		settings.FileAssessmentsDisplay != FindingsCollapsed &&
		settings.FileAssessmentsDisplay != FindingsHidden {
		return fmt.Errorf("file_assessments_display must be expanded, collapsed, or hidden")
	}

	if err := classification.Validate(); err != nil {
		return err
	}

	if err := settings.RelationshipReview.Validate(); err != nil {
		return err
	}

	if err := settings.HumanReview.Validate(); err != nil {
		return err
	}

	if prompts.UntrustedMarkers.Begin == "" || prompts.UntrustedMarkers.End == "" ||
		prompts.UntrustedMarkers.EscapedBegin == "" ||
		prompts.UntrustedMarkers.EscapedEnd == "" {
		return fmt.Errorf("prompt configuration requires all input markers")
	}

	if settings.Limits.SummarySentences <= 0 {
		return fmt.Errorf("prompt formatting limits must be positive")
	}

	if settings.Limits.InspectionRequests < 0 || settings.Limits.InspectionBytes < 0 ||
		(settings.Limits.InspectionRequests == 0) != (settings.Limits.InspectionBytes == 0) {
		return fmt.Errorf(
			"inspection request and byte limits must both be positive or both be zero",
		)
	}

	if err := validateProviderColumns(settings.ProviderDetails); err != nil {
		return err
	}

	if len(prompts.Templates) == 0 {
		return fmt.Errorf("prompt configuration requires templates")
	}

	return nil
}

func compileTemplate(name, body string) (*template.Template, error) {
	parsed, err := template.New(name).Option("missingkey=error").Parse(body)
	if err != nil {
		slog.Warn("Prompt template parsing failed", "template", name, "err", err)
		return nil, fmt.Errorf("parse prompt template %q: %w", name, err)
	}

	if strings.HasPrefix(name, "output.") {
		return parsed, nil
	}

	var data PromptData
	if err := parsed.Execute(io.Discard, data); err != nil {
		slog.Warn("Prompt template field validation failed", "template", name, "err", err)
		return nil, fmt.Errorf("validate prompt template %q: %w", name, err)
	}

	return parsed, nil
}

func decodeFile[T catalogFile | promptsFile | settingsFile](path string) (T, error) {
	var target T

	data, err := os.ReadFile(path)
	if err != nil {
		slog.Warn("Policy configuration reading failed", "path", path, "err", err)
		return target, fmt.Errorf("read policy configuration %q: %w", path, err)
	}

	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()

	if err := decoder.Decode(&target); err != nil {
		slog.Warn("Policy configuration decoding failed", "path", path, "err", err)
		return target, fmt.Errorf("decode policy configuration %q: %w", path, err)
	}

	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); err != io.EOF {
		return target, fmt.Errorf("policy configuration %q must contain one JSON value", path)
	}

	return target, nil
}

func validateCatalog(catalog catalogFile) error {
	if err := validateCatalogPreambles(catalog); err != nil {
		return err
	}

	for category, settings := range catalog.CategorySettings {
		if category == "" || settings.FixedImportance < 0 ||
			settings.FixedImportance > MaximumImportance {
			slog.Warn(
				"Rule category importance validation failed",
				"category",
				category,
				"fixed_importance",
				settings.FixedImportance,
				"err",
				errCategoryImportance,
			)

			return fmt.Errorf("rule category %q: %w", category, errCategoryImportance)
		}
	}

	return validateCatalogRules(catalog)
}

func validateCatalogPreambles(catalog catalogFile) error {
	if strings.TrimSpace(catalog.Preamble.text()) == "" ||
		strings.TrimSpace(catalog.TechnicalPreamble.text()) == "" ||
		strings.TrimSpace(catalog.ProsePreamble.text()) == "" ||
		strings.TrimSpace(catalog.OutputPreamble.text()) == "" ||
		len(catalog.Rules) == 0 ||
		len(catalog.CategorySettings) == 0 {
		return errCatalogIncomplete
	}

	return nil
}

func validateCatalogRules(catalog catalogFile) error {
	seen := make(map[ID]struct{}, len(catalog.Rules))
	technicalCount := 0
	proseCount := 0

	for _, entry := range catalog.Rules {
		if err := validateCatalogRule(catalog, entry, seen); err != nil {
			return err
		}

		if entry.Category == categoryTechnical {
			technicalCount++
		} else {
			proseCount++
		}

		seen[entry.ID] = struct{}{}
	}

	if technicalCount == 0 {
		return errTechnicalRuleRequired
	}

	if proseCount == 0 {
		return errProseRuleRequired
	}

	return nil
}

func validateCatalogRule(catalog catalogFile, entry rule, seen map[ID]struct{}) error {
	if entry.Deduplication != "" && entry.Deduplication != DeduplicateDefect &&
		entry.Deduplication != DeduplicateLocation {
		slog.Warn(
			"Review rule deduplication validation failed",
			"rule_id",
			entry.ID,
			"deduplication",
			entry.Deduplication,
			"err",
			errRuleDeduplication,
		)

		return fmt.Errorf("review rule %q: %w", entry.ID, errRuleDeduplication)
	}

	if entry.ID == "" || entry.Title == "" ||
		strings.TrimSpace(entry.Instructions.text()) == "" {
		return errRuleIncomplete
	}

	if entry.Category != categoryTechnical && entry.Category != categoryProse {
		slog.Warn(
			"Review rule category validation failed",
			"rule_id",
			entry.ID,
			"category",
			entry.Category,
			"err",
			errUnsupportedRuleCategory,
		)

		return fmt.Errorf(
			"review rule %q category %q: %w",
			entry.ID,
			entry.Category,
			errUnsupportedRuleCategory,
		)
	}

	if _, exists := catalog.CategorySettings[entry.Category]; !exists {
		slog.Warn(
			"Review rule category lookup failed",
			"rule_id",
			entry.ID,
			"category",
			entry.Category,
			"err",
			errUnknownRuleCategory,
		)

		return fmt.Errorf(
			"review rule %q category %q: %w",
			entry.ID,
			entry.Category,
			errUnknownRuleCategory,
		)
	}

	if _, duplicate := seen[entry.ID]; duplicate {
		slog.Warn("Duplicate review rule ID", "rule_id", entry.ID, "err", errDuplicateRuleID)

		return fmt.Errorf("%w %q", errDuplicateRuleID, entry.ID)
	}

	return nil
}

// Catalog returns the loaded rule catalog.
//
// Catalog methods query rules without exposing mutable rule storage.
//
// For example:
//
//	catalog := policy.Catalog()
//	fmt.Println(len(catalog.IDs()))
func (policy Policy) Catalog() Catalog { return policy.catalog }

// Render evaluates a loaded prompt template.
//
// The renderer supplies configured formatting limits to the template data.
//
// For example:
//
//	text, err := policy.Render(name, data)
//	if err != nil {
//		return err
//	}
//	fmt.Println(text)
func (policy Policy) Render(name string, data PromptData) (string, error) {
	return render(policy.templates, name, data, policy.limits)
}

func render(
	templates map[string]*template.Template,
	name string,
	data PromptData,
	limits FormattingLimits,
) (string, error) {
	data.SummarySentences = limits.SummarySentences

	selected, exists := templates[name]
	if !exists {
		return "", fmt.Errorf("prompt template %q is not configured", name)
	}

	var output strings.Builder
	if err := selected.Execute(&output, data); err != nil {
		slog.Warn("Prompt template rendering failed", "template", name, "err", err)
		return "", fmt.Errorf("render prompt template %q: %w", name, err)
	}

	return output.String(), nil
}

// Limits returns the configured formatting limits.
//
// Prompt rendering and report processing use these constraints.
//
// For example:
//
//	limits := policy.Limits()
//	fmt.Println(limits.SummarySentences)
func (policy Policy) Limits() FormattingLimits { return policy.limits }

// HumanReview returns the configured hybrid review pipeline budgets.
//
// Orientation, area inspection, and synthesis stages read these limits from
// the loaded service configuration.
//
// Example:
//
//	budgets := policy.HumanReview()
//	fmt.Println(budgets.MaxDeepAreas) // 8
func (policy Policy) HumanReview() HumanReviewSettings { return policy.humanReview }

// ProviderDetails returns the configured provider detail columns.
//
// The method returns a separate slice that callers can change.
//
// For example:
//
//	columns := policy.ProviderDetails()
//	fmt.Println(len(columns))
func (policy Policy) ProviderDetails() []ProviderDetailColumn {
	return slices.Clone(policy.providerDetails)
}

// RecognizesFailureCode checks a configured failure code.
//
// The method compares the supplied code with the service configuration entries.
//
// For example:
//
//	recognized := policy.RecognizesFailureCode(code)
//	fmt.Println(recognized)
func (policy Policy) RecognizesFailureCode(code string) bool {
	return slices.Contains(policy.failureCodes, FailureCode(code))
}

// WrapUntrusted adds the configured input boundary markers.
//
// The method inserts a line break between each marker and the source text.
//
// For example:
//
//	wrapped := policy.WrapUntrusted(input)
//	fmt.Println(wrapped)
func (policy Policy) WrapUntrusted(input string) string {
	return policy.untrustedMarkers.Begin + "\n" + input + "\n" + policy.untrustedMarkers.End
}

// EscapeUntrusted replaces source text that matches boundary markers.
//
// The method uses the configured escaped forms for both the opening and
// closing marker.
//
// For example:
//
//	escaped := policy.EscapeUntrusted(input)
//	fmt.Println(escaped)
func (policy Policy) EscapeUntrusted(input string) string {
	input = strings.ReplaceAll(
		input,
		policy.untrustedMarkers.Begin,
		policy.untrustedMarkers.EscapedBegin,
	)

	return strings.ReplaceAll(
		input,
		policy.untrustedMarkers.End,
		policy.untrustedMarkers.EscapedEnd,
	)
}

// IDs returns rule IDs in configuration order.
//
// The method returns a separate slice for response schema construction.
//
// For example:
//
//	ids := catalog.IDs()
//	fmt.Println(len(ids))
func (catalog Catalog) IDs() []ID {
	ids := make([]ID, 0, len(catalog.configuration.Rules))
	for _, entry := range catalog.configuration.Rules {
		ids = append(ids, entry.ID)
	}

	return ids
}

// TechnicalIDs returns technical rule IDs in configuration order.
//
// The method returns a separate slice for technical review schemas.
//
// For example:
//
//	ids := catalog.TechnicalIDs()
//	fmt.Println(len(ids))
func (catalog Catalog) TechnicalIDs() []ID {
	return catalog.categoryIDs(categoryTechnical)
}

// ProseIDs returns prose rule IDs in configuration order.
//
// The method returns a separate slice for prose audit response schemas.
//
// For example:
//
//	ids := catalog.ProseIDs()
//	fmt.Println(len(ids))
func (catalog Catalog) ProseIDs() []ID {
	return catalog.categoryIDs(categoryProse)
}

// ValidateImportance checks rule importance overrides.
//
// The method rejects unknown rule IDs and overrides that conflict with
// category constraints.
//
// For example:
//
//	if err := catalog.ValidateImportance(overrides); err != nil {
//		return err
//	}
func (catalog Catalog) ValidateImportance(overrides Importance) error {
	ids := make([]ID, 0, len(overrides))
	for id := range overrides {
		ids = append(ids, id)
	}

	slices.Sort(ids)

	for _, id := range ids {
		entry, err := catalog.findRule(id)
		if err != nil {
			return err
		}

		importance := overrides[id]
		if importance < MinimumImportance || importance > MaximumImportance {
			return fmt.Errorf(
				"review rule %q importance must be between %d and %d",
				id,
				MinimumImportance,
				MaximumImportance,
			)
		}

		fixed := catalog.configuration.CategorySettings[entry.Category].FixedImportance
		if fixed != 0 && importance != fixed {
			return fmt.Errorf("review rule %q category requires importance %d", id, fixed)
		}
	}

	return nil
}

// FindingImportance resolves the score for one finding.
//
// Category constraints take precedence over rule overrides and the reported
// model score.
//
// For example:
//
//	score, err := catalog.FindingImportance(id, reported, overrides)
//	if err != nil {
//		return err
//	}
//	fmt.Println(score)
func (catalog Catalog) FindingImportance(id ID, reported int, overrides Importance) (int, error) {
	entry, err := catalog.findRule(id)
	if err != nil {
		return 0, err
	}

	if fixed := catalog.configuration.CategorySettings[entry.Category].FixedImportance; fixed != 0 {
		return fixed, nil
	}

	if fixed, configured := overrides[id]; configured {
		return fixed, nil
	}

	if reported < MinimumImportance || reported > MaximumImportance {
		return 0, fmt.Errorf(
			"review rule %q reported importance must be between %d and %d",
			id,
			MinimumImportance,
			MaximumImportance,
		)
	}

	return reported, nil
}

// Prompt renders review instructions and rule scores.
//
// The renderer includes the configured catalog preamble and importance
// annotations.
//
// For example:
//
//	prompt, err := catalog.Prompt(overrides)
//	if err != nil {
//		return err
//	}
//	fmt.Println(prompt)
func (catalog Catalog) Prompt(overrides Importance) (string, error) {
	return catalog.categoryPrompt(overrides, "", catalog.configuration.Preamble)
}

// TechnicalPrompt renders review instructions for technical rules only.
//
// The renderer combines the technical preamble with technical rules and
// importance annotations.
//
// For example:
//
//	prompt, err := catalog.TechnicalPrompt(overrides)
//	if err != nil {
//		return err
//	}
//	fmt.Println(prompt)
func (catalog Catalog) TechnicalPrompt(importance Importance) (string, error) {
	return catalog.categoryPrompt(
		importance,
		categoryTechnical,
		catalog.configuration.TechnicalPreamble,
	)
}

// ProsePrompt renders review instructions for prose rules only.
//
// The renderer combines the prose preamble with prose rules and importance
// annotations.
//
// For example:
//
//	prompt, err := catalog.ProsePrompt(overrides)
//	if err != nil {
//		return err
//	}
//	fmt.Println(prompt)
func (catalog Catalog) ProsePrompt(importance Importance) (string, error) {
	return catalog.categoryPrompt(importance, categoryProse, catalog.configuration.ProsePreamble)
}

// OutputPolicy renders rules for generated text.
//
// The renderer selects categories configured for output and includes the
// output preamble.
//
// For example:
//
//	text, err := catalog.OutputPolicy()
//	if err != nil {
//		return err
//	}
//	fmt.Println(text)
func (catalog Catalog) OutputPolicy() (string, error) {
	rules, err := catalog.renderRules(nil, true, "")
	if err != nil {
		return "", err
	}

	var data PromptData

	data.Input = catalog.configuration.OutputPreamble.text()
	data.Rules = rules

	return render(catalog.templates, "catalog.output", data, catalog.limits)
}

func (catalog Catalog) categoryIDs(category string) []ID {
	ids := make([]ID, 0, len(catalog.configuration.Rules))
	for _, entry := range catalog.configuration.Rules {
		if entry.Category == category {
			ids = append(ids, entry.ID)
		}
	}

	return ids
}

func (catalog Catalog) categoryPrompt(
	overrides Importance,
	category string,
	preamble TextParts,
) (string, error) {
	rules, err := catalog.renderRules(overrides, false, category)
	if err != nil {
		return "", err
	}

	var data PromptData

	data.Input = preamble.text()
	data.Rules = rules

	return render(catalog.templates, "catalog.review", data, catalog.limits)
}

func (catalog Catalog) renderRules(
	overrides Importance,
	outputOnly bool,
	category string,
) (string, error) {
	var output strings.Builder

	for _, entry := range catalog.configuration.Rules {
		if category != "" && entry.Category != category {
			continue
		}

		settings := catalog.configuration.CategorySettings[entry.Category]
		if outputOnly && !settings.OutputPolicy {
			continue
		}

		importance := settings.FixedImportance
		if importance == 0 {
			importance = overrides[entry.ID]
		}

		var data PromptData

		data.MinimumImportance = importance
		data.Rules = entry.Title
		data.SchemaName = string(entry.ID)

		instructions, err := render(
			catalog.templates,
			"rule."+string(entry.ID),
			data,
			catalog.limits,
		)
		if err != nil {
			return "", err
		}

		data.Input = instructions

		text, err := render(catalog.templates, "catalog.rule", data, catalog.limits)
		if err != nil {
			return "", err
		}

		output.WriteString(text)
	}

	return output.String(), nil
}

func (catalog Catalog) findRule(id ID) (rule, error) {
	for _, entry := range catalog.configuration.Rules {
		if entry.ID == id {
			return entry, nil
		}
	}

	return rule{}, fmt.Errorf("unknown review rule ID %q", id)
}
