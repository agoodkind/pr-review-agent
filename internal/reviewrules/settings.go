package reviewrules

type positiveBudgetError struct {
	field string
}

func (err positiveBudgetError) Error() string {
	return "human_review." + err.field + " must be positive"
}

// HumanReviewSettings configures budgets for the hybrid review pipeline.
type HumanReviewSettings struct {
	SmallPRMaxFiles      int `json:"small_pr_max_files"`
	SmallPRMaxDiffBytes  int `json:"small_pr_max_diff_bytes"`
	MaxDeepAreas         int `json:"max_deep_areas"`
	MaxSkimAreas         int `json:"max_skim_areas"`
	InlineAreaDiffBytes  int `json:"inline_area_diff_bytes"`
	MaxDeepTurns         int `json:"max_deep_turns"`
	MaxSkimTurns         int `json:"max_skim_turns"`
	MaxAreaEvidenceBytes int `json:"max_area_evidence_bytes"`
	MaxOrientTurns       int `json:"max_orient_turns"`
	MaxOrientRequests    int `json:"max_orient_requests"`
	MaxSynthesisRequests int `json:"max_synthesis_requests"`
}

// Validate requires every human review budget to be a positive integer.
//
// Each setting bounds model requests, area turns, or evidence payloads across
// the hybrid review stages.
//
// Example:
//
//	if err := settings.Validate(); err != nil {
//		return err
//	}
func (settings HumanReviewSettings) Validate() error {
	fields := []struct {
		name  string
		value int
	}{
		{name: "small_pr_max_files", value: settings.SmallPRMaxFiles},
		{name: "small_pr_max_diff_bytes", value: settings.SmallPRMaxDiffBytes},
		{name: "max_deep_areas", value: settings.MaxDeepAreas},
		{name: "max_skim_areas", value: settings.MaxSkimAreas},
		{name: "inline_area_diff_bytes", value: settings.InlineAreaDiffBytes},
		{name: "max_deep_turns", value: settings.MaxDeepTurns},
		{name: "max_skim_turns", value: settings.MaxSkimTurns},
		{name: "max_area_evidence_bytes", value: settings.MaxAreaEvidenceBytes},
		{name: "max_orient_turns", value: settings.MaxOrientTurns},
		{name: "max_orient_requests", value: settings.MaxOrientRequests},
		{name: "max_synthesis_requests", value: settings.MaxSynthesisRequests},
	}

	for _, field := range fields {
		if field.value <= 0 {
			return positiveBudgetError{field: field.name}
		}
	}

	return nil
}

type classificationSettings struct {
	TrustedDetectors          []FileDetector `json:"trusted_detectors"`
	PathExclusions            []FilePathRule `json:"path_exclusions"`
	ReviewOverrides           []string       `json:"review_overrides"`
	MaximumEvidenceBytes      int            `json:"maximum_evidence_bytes"`
	MaximumPreviewBytes       int            `json:"maximum_preview_bytes"`
	MaximumDirectReviewBytes  int            `json:"maximum_direct_review_bytes"`
	UncertainContentPrefixes  []string       `json:"uncertain_content_prefixes"`
	HeaderPatterns            []string       `json:"header_patterns"`
	MaximumHeaderBytes        int            `json:"maximum_header_bytes"`
	MaximumPersistedBytes     int            `json:"maximum_persisted_bytes"`
	MaximumReasonBytes        int            `json:"maximum_reason_bytes"`
	MaximumEvidenceReferences int            `json:"maximum_evidence_references"`
	AllowedExclusions         []ContentKind  `json:"allowed_exclusions"`
}

func (settings classificationSettings) policy(
	prompts classificationPrompts,
) FileClassificationPolicy {
	return FileClassificationPolicy{
		TrustedDetectors:          settings.TrustedDetectors,
		PathExclusions:            settings.PathExclusions,
		ReviewOverrides:           settings.ReviewOverrides,
		MaximumEvidenceBytes:      settings.MaximumEvidenceBytes,
		MaximumPreviewBytes:       settings.MaximumPreviewBytes,
		MaximumDirectReviewBytes:  settings.MaximumDirectReviewBytes,
		UncertainContentPrefixes:  settings.UncertainContentPrefixes,
		HeaderPatterns:            settings.HeaderPatterns,
		MaximumHeaderBytes:        settings.MaximumHeaderBytes,
		MaximumPersistedBytes:     settings.MaximumPersistedBytes,
		MaximumReasonBytes:        settings.MaximumReasonBytes,
		MaximumEvidenceReferences: settings.MaximumEvidenceReferences,
		AllowedExclusions:         settings.AllowedExclusions,
		Instructions:              prompts.Instructions,
		PathInstructions:          prompts.PathInstructions,
	}
}
