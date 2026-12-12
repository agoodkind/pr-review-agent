package review

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/reviewrules"
	"goodkind.io/pr-review-agent/internal/runlog"
)

// unreadHunk names one piece of the head that went unread: the file or metadata
// surface, the hunk range, and the reason.
type unreadHunk struct {
	Path           string                `json:"path"`
	Header         string                `json:"header"`
	Reason         string                `json:"reason"`
	Target         *domain.FindingTarget `json:"target,omitempty"`
	ReasonTemplate string                `json:"reason_template,omitempty"`
	Omitted        int                   `json:"omitted,omitempty"`
}

const (
	omissionMarkerPrefix         = "<!-- pr-review-agent:omissions:v1 "
	omissionDecisionMarkerPrefix = "<!-- pr-review-agent:omissions-acceptable:v1 "
	decisionReasonMarkerPrefix   = "<!-- pr-review-agent:decision-reason:v1 "

	maximumPullRequestDescriptionBytes = 8000

	oversizedHunkReason   = "output.oversized-hunk-reason"
	binaryFileReason      = "output.binary-file-reason"
	patchAbsentReason     = "output.patch-absent-reason"
	patchUnreadableReason = "output.patch-unreadable-reason"
	contentMissingReason  = "output.content-missing-reason"
	truncatedAnswerReason = "output.truncated-answer-reason"
)

func scopeDecisionReason(
	reason string,
	omissions []unreadHunk,
	assessments []domain.FileAssessment,
) string {
	if len(omissions) > 0 {
		return sanitizeDecisionReason(reason)
	}

	for _, assessment := range assessments {
		if assessment.Validate() != nil {
			continue
		}

		switch assessment.Action {
		case domain.FileActionGap, domain.FileActionInspectRelated:
			return sanitizeDecisionReason(reason)
		case domain.FileActionExclude:
			if assessment.PermitsContentExclusion() {
				return sanitizeDecisionReason(reason)
			}
		case domain.FileActionReview:
		}
	}

	return ""
}

func sanitizeDecisionReason(reason string) string {
	reason = strings.Join(strings.Fields(sanitizeProse(reason)), " ")
	reason = strings.ReplaceAll(reason, "<!--", "&lt;!--")

	return strings.ReplaceAll(reason, "-->", "--&gt;")
}

// sortedUnreadHunks orders unread hunks by source key and then by header.
func sortedUnreadHunks(hunks []unreadHunk) []unreadHunk {
	ordered := append([]unreadHunk{}, hunks...)
	sort.Slice(
		ordered,
		func(left, right int) bool {
			leftLabel := ordered[left].sourceKey()
			rightLabel := ordered[right].sourceKey()
			if leftLabel != rightLabel {
				return leftLabel < rightLabel
			}

			return ordered[left].Header < ordered[right].Header
		},
	)

	return ordered
}

// classifyMetadataShortfall collects oversized pieces from metadata chunks.
func classifyMetadataShortfall(chunks []diff.Chunk) []unreadHunk {
	hunks := make([]unreadHunk, 0)

	for _, chunk := range chunks {
		for _, piece := range chunk.Pieces {
			if !piece.Oversized {
				continue
			}

			hunks = append(hunks, unreadPiece(piece, oversizedHunkReason))
		}
	}

	return hunks
}

// BuildPullRequestContext renders pull request metadata and changed files.
//
// The renderer applies the configured context template and escapes untrusted
// source text.
//
// For example:
//
//	text, err := BuildPullRequestContext(pullRequest, files, policy)
//	if err != nil {
//		return err
//	}
//	fmt.Println(text)
func BuildPullRequestContext(
	pullRequest githubapp.PullRequest,
	files []diff.FileContext,
	policy reviewrules.Policy,
) (string, error) {
	var contextText strings.Builder
	fmt.Fprintf(
		&contextText,
		"Title: %s\nDescription: %s\nEvidence ID: pull_request\nChanged files:",
		truncateUTF8(
			escapeOmissionPromptText(pullRequest.Title, policy),
			maximumPullRequestDescriptionBytes,
		),
		truncateUTF8(
			escapeOmissionPromptText(pullRequest.Body, policy),
			maximumPullRequestDescriptionBytes,
		),
	)

	for _, file := range files {
		fmt.Fprintf(
			&contextText,
			"\n- %s (%s)",
			escapeOmissionPromptText(file.Path, policy),
			escapeOmissionPromptText(file.Status, policy),
		)
	}

	contextText.WriteString("\nEvidence ID: changed_files\n")

	var data reviewrules.PromptData

	data.Input = policy.WrapUntrusted(contextText.String())

	return renderPrompt(policy, "pull_request.input", data)
}

func escapeOmissionPromptText(text string, policy reviewrules.Policy) string {
	escaped := runlog.EscapeLineBreaks(text)
	return policy.EscapeUntrusted(escaped)
}

func encodeOmissionMarker(hunks []unreadHunk) string {
	if len(hunks) == 0 {
		return ""
	}

	bounded := boundedOmissionMarkerHunks(hunks)
	payload, err := json.Marshal(bounded)
	if err != nil {
		return ""
	}

	return omissionMarkerPrefix + base64.RawURLEncoding.EncodeToString(payload) + " -->"
}

func boundedOmissionMarkerHunks(hunks []unreadHunk) []unreadHunk {
	bounded := sortedUnreadHunks(hunks)
	if len(bounded) > maximumListedUnreadHunks {
		retained := maximumListedUnreadHunks - 1
		omitted := len(bounded) - retained
		bounded = append(
			bounded[:retained],
			unreadHunk{
				Path:           "",
				Header:         "",
				Reason:         "",
				Omitted:        omitted,
				ReasonTemplate: "",
				Target:         nil,
			},
		)
	}

	for index := range bounded {
		bounded[index].Path = truncateUTF8(
			runlog.EscapeLineBreaks(bounded[index].Path),
			maximumUnreadHunkLabelBytes,
		)
		bounded[index].Header = truncateUTF8(
			runlog.EscapeLineBreaks(bounded[index].Header),
			maximumUnreadHunkLabelBytes,
		)
	}

	return bounded
}

func decodeOmissionMarker(body string) []unreadHunk {
	_, payload, found := strings.Cut(body, omissionMarkerPrefix)
	if !found {
		return nil
	}

	payload, _, found = strings.Cut(payload, " -->")
	if !found {
		return nil
	}

	decoded, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil
	}

	var hunks []unreadHunk
	if err := json.Unmarshal(decoded, &hunks); err != nil {
		return nil
	}

	return hunks
}

func encodeOmissionDecisionMarker(accepted bool) string {
	return fmt.Sprintf("%s%t -->", omissionDecisionMarkerPrefix, accepted)
}

func decodeOmissionDecisionMarker(body string) (bool, bool) {
	_, payload, found := strings.Cut(body, omissionDecisionMarkerPrefix)
	if !found {
		return false, false
	}

	payload, _, found = strings.Cut(payload, " -->")
	if !found {
		return false, false
	}

	if payload == "true" {
		return true, true
	}

	if payload == "false" {
		return false, true
	}

	return false, false
}

func encodeDecisionReasonMarker(reason string) string {
	reason = sanitizeDecisionReason(reason)
	if reason == "" {
		return ""
	}

	return decisionReasonMarkerPrefix + base64.RawURLEncoding.EncodeToString(
		[]byte(reason),
	) + " -->"
}

func decodeDecisionReasonMarker(body string) string {
	_, payload, found := strings.Cut(body, decisionReasonMarkerPrefix)
	if !found {
		return ""
	}

	payload, _, found = strings.Cut(payload, " -->")
	if !found {
		return ""
	}

	decoded, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return ""
	}

	return sanitizeDecisionReason(string(decoded))
}
