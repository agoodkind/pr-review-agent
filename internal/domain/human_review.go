package domain

import (
	"errors"
	"strconv"
	"strings"
)

var (
	errReviewAreaIDRequired     = errors.New("review area id is required")
	errReviewAreaTitleRequired  = errors.New("review area title is required")
	errReviewAreaFilesRequired  = errors.New("review area requires at least one file")
	errReviewAreaFilePathEmpty  = errors.New("review area file path is required")
	errReviewAreaQuestionEmpty  = errors.New("review area focus_questions entries cannot be empty")
	errReviewPlanThesisRequired = errors.New("review plan thesis is required")
	errReviewPlanRiskEmpty      = errors.New(
		"review plan cross_cutting_risks entries cannot be empty",
	)
	errAreaResultAreaIDRequired  = errors.New("area result area_id is required")
	errAreaResultSummaryRequired = errors.New("area result summary is required")
	errAreaResultNoteEmpty       = errors.New(
		"area result cross_area_notes entries cannot be empty",
	)
	errAreaResultFileEmpty = errors.New("area result files_inspected entries cannot be empty")
	errPRFindingIDRequired = errors.New(
		"pull request finding assessment finding_id is required",
	)
	errPRFindingResolution = errors.New(
		"pull request finding assessment resolution is invalid",
	)
	errPRFindingReasonRequired   = errors.New("pull request finding assessment reason is required")
	errSynthesisSummaryRequired  = errors.New("synthesis result summary is required")
	errSynthesisCandidateInvalid = errors.New(
		"synthesis result keep_candidate_ids entries must be positive",
	)
)

type humanReviewValueError struct {
	message string
}

func (err humanReviewValueError) Error() string {
	return err.message
}

// AreaPriority controls how deeply the pipeline inspects one review area.
type AreaPriority string

const (
	// AreaPriorityDeep assigns a full multi-turn technical inspection budget.
	AreaPriorityDeep AreaPriority = "deep"
	// AreaPrioritySkim assigns a short inspection budget for lower-risk files.
	AreaPrioritySkim AreaPriority = "skim"
	// AreaPrioritySkip omits inspection for excluded or irrelevant files.
	AreaPrioritySkip AreaPriority = "skip"
)

// ParseAreaPriority parses a review area priority string.
//
// The function accepts deep, skim, or skip and returns an error for any other
// value.
//
// Example:
//
//	priority, err := ParseAreaPriority("deep")
//	if err != nil {
//		return err
//	}
//	fmt.Println(priority) // deep
func ParseAreaPriority(value string) (AreaPriority, error) {
	priority := AreaPriority(value)
	if err := priority.Validate(); err != nil {
		return "", err
	}

	return priority, nil
}

// Validate checks that the area priority uses a supported level.
//
// Only deep, skim, and skip are valid priorities for Stage 1 review plans.
//
// Example:
//
//	if err := AreaPriorityDeep.Validate(); err != nil {
//		return err
//	}
func (priority AreaPriority) Validate() error {
	switch priority {
	case AreaPriorityDeep, AreaPrioritySkim, AreaPrioritySkip:
		return nil
	default:
		return humanReviewValueError{
			message: "unknown area priority " + strconv.Quote(string(priority)),
		}
	}
}

// ReviewArea groups related pull request files under one review focus.
type ReviewArea struct {
	ID             string       `json:"id"`
	Title          string       `json:"title"`
	Priority       AreaPriority `json:"priority"`
	Files          []string     `json:"files"`
	FocusQuestions []string     `json:"focus_questions"`
	Rationale      string       `json:"rationale"`
}

// Validate checks required fields, priority, and file entries for one area.
//
// Every area must define an identifier, a title, a valid priority, and at least
// one unique non-empty file path.
//
// Example:
//
//	if err := area.Validate(); err != nil {
//		return err
//	}
func (area ReviewArea) Validate() error {
	if strings.TrimSpace(area.ID) == "" {
		return errReviewAreaIDRequired
	}

	if strings.TrimSpace(area.Title) == "" {
		return errReviewAreaTitleRequired
	}

	if err := area.Priority.Validate(); err != nil {
		return err
	}

	if len(area.Files) == 0 {
		return errReviewAreaFilesRequired
	}

	seenFiles := make(map[string]struct{}, len(area.Files))
	for _, file := range area.Files {
		if strings.TrimSpace(file) == "" {
			return errReviewAreaFilePathEmpty
		}

		if _, duplicate := seenFiles[file]; duplicate {
			return humanReviewValueError{
				message: "duplicate file " + strconv.Quote(
					file,
				) + " in review area " + strconv.Quote(area.ID),
			}
		}

		seenFiles[file] = struct{}{}
	}

	for _, question := range area.FocusQuestions {
		if strings.TrimSpace(question) == "" {
			return errReviewAreaQuestionEmpty
		}
	}

	return nil
}

// ReviewPlan records the Stage 1 thesis, risks, and prioritized areas.
type ReviewPlan struct {
	Thesis            string       `json:"thesis"`
	CrossCuttingRisks []string     `json:"cross_cutting_risks"`
	Areas             []ReviewArea `json:"areas"`
}

// Validate checks the thesis, cross-cutting risks, and unique areas.
//
// Validation rejects an empty thesis, blank risk entries, invalid areas, and
// duplicate area identifiers.
//
// Example:
//
//	if err := plan.Validate(); err != nil {
//		return err
//	}
func (plan ReviewPlan) Validate() error {
	if strings.TrimSpace(plan.Thesis) == "" {
		return errReviewPlanThesisRequired
	}

	for _, risk := range plan.CrossCuttingRisks {
		if strings.TrimSpace(risk) == "" {
			return errReviewPlanRiskEmpty
		}
	}

	seenAreas := make(map[string]struct{}, len(plan.Areas))
	for _, area := range plan.Areas {
		if err := area.Validate(); err != nil {
			return err
		}

		if _, duplicate := seenAreas[area.ID]; duplicate {
			return humanReviewValueError{
				message: "duplicate review area id " + strconv.Quote(area.ID),
			}
		}

		seenAreas[area.ID] = struct{}{}
	}

	return nil
}

// AreaResult stores the summary, findings, and notes from one area review.
type AreaResult struct {
	AreaID         string    `json:"area_id"`
	Summary        string    `json:"summary"`
	Findings       []Finding `json:"findings"`
	CrossAreaNotes []string  `json:"cross_area_notes"`
	FilesInspected []string  `json:"files_inspected"`
}

// Validate checks required metadata and nested findings for one area result.
//
// Validation requires a non-empty area identifier and summary, valid nested
// findings, and non-empty note or file entries.
//
// Example:
//
//	if err := result.Validate(); err != nil {
//		return err
//	}
func (result AreaResult) Validate() error {
	if strings.TrimSpace(result.AreaID) == "" {
		return errAreaResultAreaIDRequired
	}

	if strings.TrimSpace(result.Summary) == "" {
		return errAreaResultSummaryRequired
	}

	for _, finding := range result.Findings {
		if err := finding.Validate(); err != nil {
			return err
		}
	}

	for _, note := range result.CrossAreaNotes {
		if strings.TrimSpace(note) == "" {
			return errAreaResultNoteEmpty
		}
	}

	for _, file := range result.FilesInspected {
		if strings.TrimSpace(file) == "" {
			return errAreaResultFileEmpty
		}
	}

	return nil
}

// PullRequestFindingAssessment records Stage 3 evaluation of a prior finding.
type PullRequestFindingAssessment struct {
	FindingID  string     `json:"finding_id"`
	Resolution Resolution `json:"resolution"`
	Reason     string     `json:"reason"`
}

// Validate checks the finding identifier, resolution, and explanation.
//
// Each assessment must identify a saved pull request finding, select a valid
// resolution, and explain the decision.
//
// Example:
//
//	if err := assessment.Validate(); err != nil {
//		return err
//	}
func (assessment PullRequestFindingAssessment) Validate() error {
	if strings.TrimSpace(assessment.FindingID) == "" {
		return errPRFindingIDRequired
	}

	if _, err := ParseResolution(string(assessment.Resolution)); err != nil {
		return errPRFindingResolution
	}

	if strings.TrimSpace(assessment.Reason) == "" {
		return errPRFindingReasonRequired
	}

	return nil
}

// SynthesisResult stores Stage 3 finalized finding selections and summary text.
type SynthesisResult struct {
	KeepCandidateIDs     []int                          `json:"keep_candidate_ids"`
	MergedFindings       []Finding                      `json:"merged_findings"`
	NewFindings          []Finding                      `json:"new_findings"`
	PRFindingAssessments []PullRequestFindingAssessment `json:"pr_finding_assessments"`
	Summary              string                         `json:"summary"`
	ScopeNote            string                         `json:"scope_note"`
}

// Validate checks candidate selections, findings, assessments, and summary.
//
// Candidate identifiers must be positive and unique, nested findings and
// assessments must validate cleanly, and summary text must be non-empty.
//
// Example:
//
//	if err := synthesis.Validate(); err != nil {
//		return err
//	}
func (result SynthesisResult) Validate() error {
	if strings.TrimSpace(result.Summary) == "" {
		return errSynthesisSummaryRequired
	}

	seenCandidates := make(map[int]struct{}, len(result.KeepCandidateIDs))
	for _, candidateID := range result.KeepCandidateIDs {
		if candidateID <= 0 {
			return errSynthesisCandidateInvalid
		}

		if _, duplicate := seenCandidates[candidateID]; duplicate {
			return humanReviewValueError{
				message: "duplicate synthesis candidate id " + strconv.Itoa(candidateID),
			}
		}

		seenCandidates[candidateID] = struct{}{}
	}

	for _, finding := range result.MergedFindings {
		if err := finding.Validate(); err != nil {
			return err
		}
	}

	for _, finding := range result.NewFindings {
		if err := finding.Validate(); err != nil {
			return err
		}
	}

	seenAssessments := make(map[string]struct{}, len(result.PRFindingAssessments))
	for _, assessment := range result.PRFindingAssessments {
		if err := assessment.Validate(); err != nil {
			return err
		}

		if _, duplicate := seenAssessments[assessment.FindingID]; duplicate {
			return humanReviewValueError{
				message: "duplicate pull request finding assessment id " + strconv.Quote(
					assessment.FindingID,
				),
			}
		}

		seenAssessments[assessment.FindingID] = struct{}{}
	}

	return nil
}
