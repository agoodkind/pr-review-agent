package marker

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"

	"goodkind.io/pr-review-agent/internal/domain"
)

const (
	// DefaultCheckpointV2MaxBytes limits the encoded version 2 checkpoint marker
	// size so the surrounding GitHub comment remains well below the 65,536-byte
	// comment limit.
	DefaultCheckpointV2MaxBytes = 28000

	checkpointV2Prefix                 = "<!-- pr-review-agent:checkpoint:v2 "
	checkpointV2MaxDecompressedBytes   = 2 << 20
	checkpointV2Stage1ExcerptMaxBytes  = 256
	checkpointV2Stage1SummaryMaxBytes  = 512
	checkpointV2Stage1NoteMaxBytes     = 512
	checkpointV2Stage2SummaryMaxBytes  = 200
	checkpointV2Stage2NoteMaxBytes     = 200
	checkpointV2Stage2FindingBodyBytes = 512
)

var (
	errCheckpointV2ExceedsBudget = errors.New(
		"version 2 checkpoint exceeds maximum comment byte budget after compaction",
	)
	errCheckpointV2EncodeJSON = errors.New(
		"version 2 checkpoint could not be encoded as JSON",
	)
	errCheckpointV2Compress   = errors.New("version 2 checkpoint could not be compressed")
	errCheckpointV2Incomplete = errors.New(
		"version 2 checkpoint marker is missing its closing delimiter",
	)
	errCheckpointV2EmptyPayload  = errors.New("version 2 checkpoint marker payload is empty")
	errCheckpointV2InvalidBase64 = errors.New(
		"version 2 checkpoint marker contains invalid base64url data",
	)
	errCheckpointV2InvalidGzip = errors.New(
		"version 2 checkpoint marker contains invalid gzip data",
	)
	errCheckpointV2DecompressedTooLarge = errors.New(
		"version 2 checkpoint marker exceeds the 2 MiB decompression limit",
	)
	errCheckpointV2InvalidJSON = errors.New(
		"version 2 checkpoint marker contains invalid JSON",
	)
)

// CheckpointV2 stores resumable hybrid review progress and pull request
// findings inside the top-level GitHub summary comment.
type CheckpointV2 struct {
	PolicyKey      string                       `json:"policy_key"`
	Plan           *domain.ReviewPlan           `json:"plan,omitempty"`
	PendingAreas   []string                     `json:"pending_areas,omitempty"`
	CompletedAreas []string                     `json:"completed_areas,omitempty"`
	AreaResults    map[string]domain.AreaResult `json:"area_results,omitempty"`
	ProseCompleted bool                         `json:"prose_completed,omitempty"`
	ProseFindings  []domain.Finding             `json:"prose_findings,omitempty"`
	PRFindings     []domain.Finding             `json:"pr_findings,omitempty"`
}

// EncodeCheckpointV2 encodes a version 2 checkpoint as a bounded marker.
//
// The encoder serializes checkpoint as JSON, compresses it with best gzip
// compression, encodes the stream with unpadded base64url, and wraps the
// payload in an HTML comment. When maxBytes is zero or negative,
// DefaultCheckpointV2MaxBytes applies. If the encoded marker exceeds the
// byte budget, the encoder compacts non-essential prose fields on a cloned
// copy across two deterministic stages and returns a static error if the
// marker still exceeds maxBytes.
//
// Example:
//
//	encoded, err := EncodeCheckpointV2(checkpoint, DefaultCheckpointV2MaxBytes)
//	if err != nil {
//		return err
//	}
//	fmt.Println(len(encoded))
func EncodeCheckpointV2(checkpoint CheckpointV2, maxBytes int) (string, error) {
	budget := maxBytes
	if budget <= 0 {
		budget = DefaultCheckpointV2MaxBytes
	}

	encoded, err := marshalCheckpointV2Marker(checkpoint)
	if err != nil {
		return "", err
	}

	if len(encoded) <= budget {
		return encoded, nil
	}

	compacted := cloneCheckpointV2(checkpoint)
	compactCheckpointV2Stage1(&compacted)

	encoded, err = marshalCheckpointV2Marker(compacted)
	if err != nil {
		return "", err
	}

	if len(encoded) <= budget {
		return encoded, nil
	}

	compactCheckpointV2Stage2(&compacted)

	encoded, err = marshalCheckpointV2Marker(compacted)
	if err != nil {
		return "", err
	}

	if len(encoded) <= budget {
		return encoded, nil
	}

	return "", errCheckpointV2ExceedsBudget
}

// DecodeCheckpointV2 decodes the version 2 checkpoint marker from a body.
//
// The decoder locates the last version 2 checkpoint marker in body, decodes
// the unpadded base64url payload, decompresses the gzip stream within a
// 2 MiB limit, and unmarshals the JSON checkpoint. When body contains no
// version 2 marker, the function returns a zero CheckpointV2, false, and a
// nil error.
//
// Example:
//
//	checkpoint, found, err := DecodeCheckpointV2(commentBody)
//	if err != nil {
//		return err
//	}
//	if found {
//		fmt.Println(checkpoint.PolicyKey)
//	}
func DecodeCheckpointV2(body string) (CheckpointV2, bool, error) {
	var empty CheckpointV2

	_, afterPrefix, hasPrefix := strings.CutLast(body, checkpointV2Prefix)
	if !hasPrefix {
		return empty, false, nil
	}

	payload, _, found := strings.Cut(afterPrefix, markerSuffix)
	if !found {
		return empty, false, errCheckpointV2Incomplete
	}

	if payload == "" {
		return empty, false, errCheckpointV2EmptyPayload
	}

	compressed, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return empty, false, errCheckpointV2InvalidBase64
	}

	rawJSON, err := gunzipBounded(compressed, checkpointV2MaxDecompressedBytes)
	if err != nil {
		return empty, false, err
	}

	var checkpoint CheckpointV2
	if err := json.Unmarshal(rawJSON, &checkpoint); err != nil {
		return empty, false, errCheckpointV2InvalidJSON
	}

	return checkpoint, true, nil
}

// HasCheckpointV2 reports whether body contains a version 2 marker.
//
// The function searches for the version 2 checkpoint prefix without decoding or
// validating the embedded payload.
//
// Example:
//
//	if HasCheckpointV2(commentBody) {
//		fmt.Println("checkpoint present")
//	}
func HasCheckpointV2(body string) bool {
	return strings.Contains(body, checkpointV2Prefix)
}

func marshalCheckpointV2Marker(checkpoint CheckpointV2) (string, error) {
	rawJSON, err := json.Marshal(checkpoint)
	if err != nil {
		return "", errCheckpointV2EncodeJSON
	}

	var compressed bytes.Buffer

	writer, err := gzip.NewWriterLevel(&compressed, gzip.BestCompression)
	if err != nil {
		return "", errCheckpointV2Compress
	}

	_, writeErr := writer.Write(rawJSON)
	closeErr := writer.Close()
	if writeErr != nil || closeErr != nil {
		return "", errCheckpointV2Compress
	}

	payload := base64.RawURLEncoding.EncodeToString(compressed.Bytes())

	return checkpointV2Prefix + payload + markerSuffix, nil
}

func gunzipBounded(compressed []byte, maxBytes int64) ([]byte, error) {
	reader, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, errCheckpointV2InvalidGzip
	}

	limited := io.LimitReader(reader, maxBytes+1)
	decompressed, readErr := io.ReadAll(limited)
	closeErr := reader.Close()

	if int64(len(decompressed)) > maxBytes {
		return nil, errCheckpointV2DecompressedTooLarge
	}

	if readErr != nil || closeErr != nil {
		return nil, errCheckpointV2InvalidGzip
	}

	return decompressed, nil
}

func cloneCheckpointV2(checkpoint CheckpointV2) CheckpointV2 {
	return CheckpointV2{
		PolicyKey:      checkpoint.PolicyKey,
		Plan:           cloneReviewPlan(checkpoint.Plan),
		PendingAreas:   slices.Clone(checkpoint.PendingAreas),
		CompletedAreas: slices.Clone(checkpoint.CompletedAreas),
		AreaResults:    cloneAreaResults(checkpoint.AreaResults),
		ProseCompleted: checkpoint.ProseCompleted,
		ProseFindings:  slices.Clone(checkpoint.ProseFindings),
		PRFindings:     slices.Clone(checkpoint.PRFindings),
	}
}

func cloneReviewPlan(plan *domain.ReviewPlan) *domain.ReviewPlan {
	if plan == nil {
		return nil
	}

	clonedAreas := make([]domain.ReviewArea, len(plan.Areas))
	for index, area := range plan.Areas {
		clonedAreas[index] = domain.ReviewArea{
			ID:             area.ID,
			Title:          area.Title,
			Priority:       area.Priority,
			Files:          slices.Clone(area.Files),
			FocusQuestions: slices.Clone(area.FocusQuestions),
			Rationale:      area.Rationale,
		}
	}

	return &domain.ReviewPlan{
		Thesis:            plan.Thesis,
		CrossCuttingRisks: slices.Clone(plan.CrossCuttingRisks),
		Areas:             clonedAreas,
	}
}

func cloneAreaResults(results map[string]domain.AreaResult) map[string]domain.AreaResult {
	if results == nil {
		return nil
	}

	cloned := make(map[string]domain.AreaResult, len(results))
	for areaID, result := range results {
		cloned[areaID] = domain.AreaResult{
			AreaID:         result.AreaID,
			Summary:        result.Summary,
			Findings:       slices.Clone(result.Findings),
			CrossAreaNotes: slices.Clone(result.CrossAreaNotes),
			FilesInspected: slices.Clone(result.FilesInspected),
		}
	}

	return cloned
}

func compactCheckpointV2Stage1(checkpoint *CheckpointV2) {
	if checkpoint.Plan != nil {
		for index := range checkpoint.Plan.Areas {
			checkpoint.Plan.Areas[index].Rationale = truncateUTF8Bytes(
				checkpoint.Plan.Areas[index].Rationale,
				checkpointV2Stage1ExcerptMaxBytes,
			)
			truncateStringSlice(
				checkpoint.Plan.Areas[index].FocusQuestions,
				checkpointV2Stage1ExcerptMaxBytes,
			)
		}
	}

	compactAreaResults(
		checkpoint.AreaResults,
		checkpointV2Stage1SummaryMaxBytes,
		checkpointV2Stage1NoteMaxBytes,
		0,
	)
}

func compactCheckpointV2Stage2(checkpoint *CheckpointV2) {
	if checkpoint.Plan != nil {
		for index := range checkpoint.Plan.Areas {
			checkpoint.Plan.Areas[index].Rationale = ""
			checkpoint.Plan.Areas[index].FocusQuestions = nil
		}
	}

	compactAreaResults(
		checkpoint.AreaResults,
		checkpointV2Stage2SummaryMaxBytes,
		checkpointV2Stage2NoteMaxBytes,
		checkpointV2Stage2FindingBodyBytes,
	)
	truncateFindingBodies(checkpoint.ProseFindings, checkpointV2Stage2FindingBodyBytes)
}

func compactAreaResults(
	results map[string]domain.AreaResult,
	summaryLimit int,
	noteLimit int,
	bodyLimit int,
) {
	for areaID, result := range results {
		result.Summary = truncateUTF8Bytes(result.Summary, summaryLimit)
		truncateStringSlice(result.CrossAreaNotes, noteLimit)

		if bodyLimit > 0 {
			truncateFindingBodies(result.Findings, bodyLimit)
		}

		results[areaID] = result
	}
}

func truncateFindingBodies(findings []domain.Finding, maxBytes int) {
	for index := range findings {
		findings[index].Body = truncateUTF8Bytes(findings[index].Body, maxBytes)
	}
}

func truncateStringSlice(values []string, maxBytes int) {
	for index := range values {
		values[index] = truncateUTF8Bytes(values[index], maxBytes)
	}
}

func truncateUTF8Bytes(value string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}

	if len(value) <= maxBytes {
		return value
	}

	end := 0

	for index := range value {
		if index > maxBytes {
			break
		}

		end = index
	}

	return value[:end]
}
