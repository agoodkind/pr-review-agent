// Package domain defines review contracts shared across the service.
package domain

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"goodkind.io/pr-review-agent/internal/reviewrules"
)

// ReviewSettings overrides process defaults with authenticated delivery settings.
// The service verifies the delivery signatures before applying these settings.
// Zero numeric fields and nil Boolean fields use process configuration.
// An explicit Boolean overrides process configuration, including false.
type ReviewSettings struct {
	ApproveEachCommit *bool `json:"ApproveEachCommit,omitempty"`
	MinimumImportance int   `json:"MinimumImportance"`
	// MaxFiles and MaxChunks remain accepted compatibility fields that the hybrid review pipeline ignores.
	MaxFiles         int           `json:"MaxFiles"`
	MaxChunks        int           `json:"MaxChunks"`
	ChunkTimeout     time.Duration `json:"ChunkTimeout"`
	ChunkConcurrency int           `json:"ChunkConcurrency"`
	MaxPromptBytes   int           `json:"MaxPromptBytes"`
}

// HeadSHA is a validated pull request head commit identifier.
type HeadSHA string

// ParseHeadSHA accepts a 40- or 64-character lowercase hexadecimal SHA.
func ParseHeadSHA(value string) (HeadSHA, error) {
	if len(value) != 40 && len(value) != 64 {
		return "", fmt.Errorf("head sha length %d: want 40 or 64", len(value))
	}

	for _, character := range value {
		if character < '0' || character > '9' {
			if character < 'a' || character > 'f' {
				return "", errors.New("head sha contains non-lowercase hexadecimal")
			}
		}
	}

	return HeadSHA(value), nil
}

// ForceReviewLabelPrefix names the labels that ask for a fresh full review.
//
// It is the only re-trigger a person has. A run that died leaves a red check
// nothing clears, because only a pull request webhook starts a run and the
// check names no run identifier anyone can use. Adding a label with this prefix
// reviews the whole pull request again.
//
// It restarts nothing. An earlier version destroyed the container so the review
// that followed read its configuration fresh, and that took down every other
// review in flight, since one container holds them all. Configuration reaches a
// run by travelling with its delivery instead, so a corrected value is in force
// on the next delivery without anything being replaced.
const ForceReviewLabelPrefix = "test-review-agent-"

// RerunReviewLabel is the stable label shown when a review can retry the same head.
const RerunReviewLabel = ForceReviewLabelPrefix + "rerun"

// ForcesReview reports whether a label name asks for a fresh full review.
func ForcesReview(labelName string) bool {
	return strings.HasPrefix(labelName, ForceReviewLabelPrefix)
}

// Repository identifies a GitHub repository owner and name pair.
type Repository struct {
	Owner string `json:"Owner"`
	Name  string `json:"Name"`
}

// PullRequestRef identifies one pull request head under a GitHub installation.
type PullRequestRef struct {
	Repository     Repository `json:"Repository"`
	Number         int        `json:"Number"`
	InstallationID int64      `json:"InstallationID"`
	Head           HeadSHA    `json:"Head"`
}

// Key returns the stable queue key for this pull request.
func (ref PullRequestRef) Key() string {
	return fmt.Sprintf("%s/%s#%d", ref.Repository.Owner, ref.Repository.Name, ref.Number)
}

// ReviewDecision is the GitHub review event submitted for one head.
type ReviewDecision string

const (
	// ReviewDecisionApprove approves a pull request with no findings.
	ReviewDecisionApprove ReviewDecision = "APPROVE"
	// ReviewDecisionRequestChanges blocks merge until findings are addressed.
	ReviewDecisionRequestChanges ReviewDecision = "REQUEST_CHANGES"
	// ReviewDecisionComment states the review outcome without gating merge.
	ReviewDecisionComment ReviewDecision = "COMMENT"
)

// ParseReviewDecision parses a GitHub review event name.
func ParseReviewDecision(value string) (ReviewDecision, error) {
	switch ReviewDecision(value) {
	case ReviewDecisionApprove, ReviewDecisionRequestChanges, ReviewDecisionComment:
		return ReviewDecision(value), nil
	default:
		return "", fmt.Errorf("unknown review decision %q", value)
	}
}

// Resolution describes how an owned review thread should be handled.
type Resolution string

const (
	// ResolutionResolved means the finding is fixed or invalid and the thread may close.
	ResolutionResolved Resolution = "resolved"
	// ResolutionOpen means the finding still applies on the current head.
	ResolutionOpen Resolution = "open"
	// ResolutionUncertain means reconciliation lacks enough context to decide.
	ResolutionUncertain Resolution = "uncertain"
)

// ParseResolution parses a reconciliation resolution value.
func ParseResolution(value string) (Resolution, error) {
	switch Resolution(value) {
	case ResolutionResolved, ResolutionOpen, ResolutionUncertain:
		return Resolution(value), nil
	default:
		return "", fmt.Errorf("unknown resolution %q", value)
	}
}

// FindingSurface distinguishes repository lines from pull request metadata.
type FindingSurface string

const (
	// FindingFile requires an actual changed repository path.
	FindingFile FindingSurface = "file"
	// FindingPullRequestTitle uses the title's single source line.
	FindingPullRequestTitle FindingSurface = "pull_request_title"
	// FindingPullRequestDescription uses description line numbers.
	FindingPullRequestDescription FindingSurface = "pull_request_description"
	// FindingCommitMessage requires the commit's immutable identifier.
	FindingCommitMessage FindingSurface = "commit_message"
	// FindingPullRequest attaches a defect to the pull request itself.
	FindingPullRequest FindingSurface = "pull_request"
)

var (
	errPullRequestFindingLocation = errors.New(
		"pull request findings cannot set path or commit_sha",
	)
	errPullRequestFindingCorrection = errors.New(
		"pull request findings require correction_action to be none or empty",
	)
	errPullRequestFindingSuggestion = errors.New(
		"pull request findings cannot include a suggestion",
	)
	errPullRequestFindingLines = errors.New(
		"pull request findings require start_line and end_line to be zero",
	)
	errPullRequestFindingTitle      = errors.New("finding title is required")
	errPullRequestFindingBody       = errors.New("finding body is required")
	errPullRequestFindingEvidence   = errors.New("pull request findings require evidence")
	errPullRequestFindingRuleID     = errors.New("pull request findings require rule_id")
	errPullRequestFindingImportance = errors.New("finding importance must be between 1 and 10")
)

// CorrectionAction distinguishes an unavailable correction from an empty deletion.
type CorrectionAction string

const (
	// CorrectionNone permits a finding without an exact edit.
	CorrectionNone CorrectionAction = "none"
	// CorrectionReplace includes the complete replacement for the selected lines.
	CorrectionReplace CorrectionAction = "replace"
	// CorrectionDelete removes the selected lines without replacement text.
	CorrectionDelete CorrectionAction = "delete"
)

// FindingTarget identifies a metadata field without assigning a file path.
type FindingTarget struct {
	Surface   FindingSurface `json:"surface"`
	CommitSHA HeadSHA        `json:"commit_sha"`
}

// FindingIdentity stores digests for comparing saved metadata findings.
type FindingIdentity struct {
	Claim    string `json:"claim,omitempty"`
	Evidence string `json:"evidence,omitempty"`
}

// Finding includes the source coordinates and the proposed correction.
type Finding struct {
	Surface          FindingSurface            `json:"surface"`
	CommitSHA        HeadSHA                   `json:"commit_sha"`
	CorrectionAction CorrectionAction          `json:"correction_action"`
	RuleID           reviewrules.ID            `json:"rule_id"`
	Deduplication    reviewrules.Deduplication `json:"-"`
	Identity         FindingIdentity           `json:"-"`
	Path             string                    `json:"path"`
	StartLine        int                       `json:"start_line"`
	EndLine          int                       `json:"end_line"`
	Title            string                    `json:"title"`
	Body             string                    `json:"body"`
	// Evidence is the exact source line the finding relies on, copied verbatim
	// from the code the model was shown. Publication drops a finding whose
	// evidence does not appear in that source, so a claim about code the model
	// never saw cannot reach the pull request. An answer without it decodes,
	// and the missing evidence makes the finding ungrounded.
	Evidence string `json:"evidence"`
	// Claim is one short sentence naming the defect independent of the wording
	// the finding is written in, a canonical label for what is wrong. Two
	// reports of one defect carry the same claim even when their titles,
	// bodies, and anchored lines differ, which is what lets a restatement be
	// recognized as one. It is never published: only its hash reaches the
	// marker. An answer from an older schema carries none, and decodes empty.
	Claim      string `json:"claim"`
	Suggestion string `json:"suggestion"`
	Importance int    `json:"importance"`
}

// The importance a finding may carry. The floor a run publishes at is bound by
// the same range: a threshold above the ceiling publishes nothing while the run
// still reports a successful verdict, which reads as a pull request with no
// defects rather than as a threshold nothing could clear.
const (
	MinimumFindingImportance = reviewrules.MinimumImportance
	MaximumFindingImportance = reviewrules.MaximumImportance
)

// Validate rejects empty fields, invalid line ranges, and out-of-range importance.
func (finding Finding) Validate() error {
	if err := finding.validateSurface(); err != nil {
		return err
	}

	switch finding.CorrectionAction {
	case "", CorrectionNone, CorrectionReplace, CorrectionDelete:
	default:
		return errors.New("finding correction_action is invalid")
	}

	if finding.EffectiveSurface() == FindingPullRequest {
		return finding.validatePullRequestFinding()
	}

	if finding.EffectiveSurface() != FindingFile {
		if finding.CorrectionAction == CorrectionReplace &&
			strings.TrimSpace(finding.Suggestion) == "" {
			return errors.New("metadata prose replacement is empty")
		}
	}

	if finding.CorrectionAction == CorrectionNone && finding.Suggestion != "" {
		return errors.New("an unavailable correction cannot include replacement text")
	}

	if finding.CorrectionAction == CorrectionDelete && finding.Suggestion != "" {
		return errors.New("a deletion cannot include replacement text")
	}

	if finding.EffectiveSurface() == FindingPullRequestTitle &&
		finding.CorrectionAction == CorrectionDelete {
		return errors.New("a pull request title requires a replacement")
	}

	if strings.TrimSpace(finding.Title) == "" {
		return errors.New("finding title is required")
	}

	if strings.TrimSpace(finding.Body) == "" {
		return errors.New("finding body is required")
	}

	if finding.EffectiveSurface() == FindingFile && strings.Contains(finding.Suggestion, "```") {
		return errors.New("finding suggestion contains a markdown fence")
	}

	if finding.StartLine < 1 {
		return errors.New("finding start_line must be positive")
	}

	if finding.EndLine < finding.StartLine {
		return errors.New("finding end_line must be greater than or equal to start_line")
	}

	if finding.Importance < MinimumFindingImportance ||
		finding.Importance > MaximumFindingImportance {
		return errors.New("finding importance must be between 1 and 10")
	}

	return nil
}

func (finding Finding) validateSurface() error {
	switch finding.EffectiveSurface() {
	case FindingFile:
		if strings.TrimSpace(finding.Path) == "" || finding.CommitSHA != "" {
			return errors.New("file findings require a path and no commit_sha")
		}
	case FindingPullRequestTitle, FindingPullRequestDescription:
		if finding.Path != "" || finding.CommitSHA != "" {
			return errors.New("pull request prose findings cannot set path or commit_sha")
		}
	case FindingCommitMessage:
		if finding.Path != "" {
			return errors.New("commit prose findings cannot set path")
		}

		if _, err := ParseHeadSHA(string(finding.CommitSHA)); err != nil {
			return errors.New("commit prose findings require a valid commit_sha")
		}
	case FindingPullRequest:
		if finding.Path != "" || finding.CommitSHA != "" {
			return errPullRequestFindingLocation
		}
	default:
		return errors.New("finding surface is invalid")
	}

	return nil
}

// EffectiveSurface recognizes file markers published before metadata review existed.
func (finding Finding) EffectiveSurface() FindingSurface {
	if finding.Surface == "" {
		return FindingFile
	}

	return finding.Surface
}

// Target scopes commit prose to one immutable commit.
func (finding Finding) Target() FindingTarget {
	return FindingTarget{Surface: finding.EffectiveSurface(), CommitSHA: finding.CommitSHA}
}

func (finding Finding) validatePullRequestFinding() error {
	if finding.CorrectionAction != "" && finding.CorrectionAction != CorrectionNone {
		return errPullRequestFindingCorrection
	}

	if finding.Suggestion != "" {
		return errPullRequestFindingSuggestion
	}

	if finding.StartLine != 0 || finding.EndLine != 0 {
		return errPullRequestFindingLines
	}

	if strings.TrimSpace(finding.Title) == "" {
		return errPullRequestFindingTitle
	}

	if strings.TrimSpace(finding.Body) == "" {
		return errPullRequestFindingBody
	}

	if strings.TrimSpace(finding.Evidence) == "" {
		return errPullRequestFindingEvidence
	}

	if strings.TrimSpace(string(finding.RuleID)) == "" {
		return errPullRequestFindingRuleID
	}

	if finding.Importance < MinimumFindingImportance ||
		finding.Importance > MaximumFindingImportance {
		return errPullRequestFindingImportance
	}

	return nil
}

// ReviewResult is the structured model output for one review pass.
// OmissionsAcceptable judges only the omission metadata supplied with the diff.
// The service still determines what was read and reports every omission.
type ReviewResult struct {
	Overview            string           `json:"overview"`
	OmissionsAcceptable bool             `json:"omissions_acceptable"`
	DecisionReason      string           `json:"decision_reason"`
	Findings            []Finding        `json:"findings"`
	FileAssessments     []FileAssessment `json:"file_assessments"`
}

// Validate rejects invalid findings and exact duplicates.
func (result ReviewResult) Validate() error {
	assessed := make(map[string]bool, len(result.FileAssessments))
	for _, assessment := range result.FileAssessments {
		if err := assessment.Validate(); err != nil {
			return err
		}

		if assessed[assessment.Path] {
			return &FileAssessmentValidationError{Field: "duplicate_path"}
		}

		assessed[assessment.Path] = true
	}

	seen := make(map[string]struct{}, len(result.Findings))
	for _, finding := range result.Findings {
		if err := finding.Validate(); err != nil {
			return err
		}

		key := findingKey(finding)
		if _, exists := seen[key]; exists {
			return errors.New("duplicate finding")
		}

		seen[key] = struct{}{}
	}

	return nil
}

func findingKey(finding Finding) string {
	return fmt.Sprintf(
		"%s:%s:%s:%d:%d:%s:%s:%d",
		finding.EffectiveSurface(),
		finding.CommitSHA,
		finding.Path,
		finding.StartLine,
		finding.EndLine,
		finding.Title,
		finding.Body,
		finding.Importance,
	)
}

// ReviewJob is one webhook delivery queued for review work.
type ReviewJob struct {
	AutomaticReassessment  bool   `json:"AutomaticReassessment"`
	ReassessmentID         string `json:"ReassessmentID"`
	ReassessmentGeneration string `json:"ReassessmentGeneration"`
	DeliveryID             string `json:"DeliveryID"`
	CheckRunID             int64  `json:"CheckRunID"`
	CheckRunStatus         string `json:"CheckRunStatus"`
	CheckRunConclusion     string `json:"CheckRunConclusion"`
	// ThreadRootCommentID asks an already reviewed head to reconsider the
	// inline finding that received this reply.
	ThreadRootCommentID int64 `json:"ThreadRootCommentID"`
	// RefreshVerdict marks a delivery caused by review discussion or thread
	// state. Admission creates a dedicated check that stays in progress until
	// this delivery finishes its verdict refresh.
	RefreshVerdict bool `json:"RefreshVerdict"`
	MetadataOnly   bool `json:"MetadataOnly"`
	// Forced marks a run a ForceReviewLabelPrefix label asked for. Such a run
	// reviews the whole pull request from scratch: it ignores the commit the
	// last completed run reviewed, the chunks earlier runs read, and every gate
	// that would otherwise report this head as already reviewed. It still
	// respects the admission budgets, because an oversized delta is oversized
	// however it was triggered.
	//
	// The delivery does that once rather than on every attempt of itself. A
	// later attempt of the same delivery, admitted because its check run never
	// completed, resumes from what the earlier attempt recorded instead of
	// paying for the whole pull request again.
	Forced bool `json:"Forced"`
	// Zero numeric fields and nil Boolean fields use the process configuration.
	Settings       ReviewSettings `json:"Settings"`
	PullRequestRef `json:",inline"`
}

// ReviewComment is the root comment metadata for one review thread.
type ReviewComment struct {
	DatabaseID int64
	Author     string
	Body       string
	Path       string
	StartLine  int
	EndLine    int
}

// OwnedThread is one unresolved bot finding eligible for reconciliation.
type OwnedThread struct {
	NodeID             string
	Outdated           bool
	ViewerCanResolve   bool
	ViewerCanUnresolve bool
	RootComment        ReviewComment
	// Replies are the comments under the finding, in thread order. They carry
	// the pull request author's response, which reconciliation shows the model
	// as untrusted context.
	Replies     []ReviewComment
	Finding     Finding
	FindingHead HeadSHA
}

// ThreadResolution is the model decision for one owned thread.
type ThreadResolution struct {
	ThreadNodeID string     `json:"thread_node_id"`
	Resolution   Resolution `json:"resolution"`
	Reason       string     `json:"reason"`
}

// Validate rejects empty thread ids, unknown resolutions, and empty reasons.
func (resolution ThreadResolution) Validate() error {
	if strings.TrimSpace(resolution.ThreadNodeID) == "" {
		return errors.New("thread_node_id is required")
	}

	if _, err := ParseResolution(string(resolution.Resolution)); err != nil {
		return errors.New("parse resolution")
	}

	if strings.TrimSpace(resolution.Reason) == "" {
		return errors.New("reason is required")
	}

	return nil
}

// ValidateThreadResolutions rejects invalid or duplicate thread resolutions.
func ValidateThreadResolutions(resolutions []ThreadResolution) error {
	seen := make(map[string]struct{}, len(resolutions))
	for _, resolution := range resolutions {
		if err := resolution.Validate(); err != nil {
			return err
		}

		if _, exists := seen[resolution.ThreadNodeID]; exists {
			return errors.New("duplicate thread_node_id")
		}

		seen[resolution.ThreadNodeID] = struct{}{}
	}

	return nil
}
