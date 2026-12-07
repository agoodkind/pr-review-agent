package review

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

func TestOversizedCompressedAssessmentWithholdsApproval(t *testing.T) {
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	_, writeErr := writer.Write(bytes.Repeat([]byte{' '}, maximumAssessmentDecodedBytes+1))
	if err := errors.Join(writeErr, writer.Close()); err != nil {
		t.Fatal(err)
	}

	_, err := readCompressedFileAssessments(compressed.Bytes())
	var failure *AssessmentValidationError
	if !errors.As(err, &failure) || failure.Limit != maximumAssessmentDecodedBytes {
		t.Fatalf("Decompression must enforce the decoded byte limit: %v", err)
	}

	body := compressedAssessmentPrefix + base64.RawURLEncoding.EncodeToString(compressed.Bytes()) +
		fileAssessmentMarkerEnd
	snapshot := parseAssessmentSnapshot(body)
	if len(snapshot.fileAssessments) != 0 || !snapshot.approvalWithheld {
		t.Fatal("An assessment above the decompression limit must block approval.")
	}
}

func TestFileAssessmentStoragePreservesPublishedRecords(t *testing.T) {
	const allowance = 120000
	const oversizedBytes = 62735

	assessments := make([]domain.FileAssessment, 180)
	for index := range assessments {
		path := fmt.Sprintf("internal/routing/source-file-%03d.go", index)
		identity := fmt.Sprintf("%x", sha256.Sum256([]byte(path)))
		assessments[index] = domain.FileAssessment{
			Path:                     path,
			Identity:                 identity,
			ContentKind:              reviewrules.ContentSource,
			ContentReviewRequirement: domain.ContentReviewRequired,
			Action:                   domain.FileActionReview,
			Reason:                   "This file contains source changes that require review.",
			Evidence:                 []string{"file:" + identity},
			Reviewed:                 true,
		}
	}

	payload, err := json.Marshal(assessments)
	if err != nil {
		t.Fatal(err)
	}

	plainBytes := fileAssessmentMarkerBytes(fileAssessmentMarkerPrefix, len(payload))
	if plainBytes < oversizedBytes {
		t.Fatalf(
			"The fixture needs an assessment of at least %d bytes, got %d.",
			oversizedBytes,
			plainBytes,
		)
	}

	legacy := fileAssessmentMarkerPrefix + base64.RawURLEncoding.EncodeToString(
		payload,
	) + fileAssessmentMarkerEnd
	if !reflect.DeepEqual(parseAssessmentSnapshot(legacy).fileAssessments, assessments) {
		t.Fatal("The reviewer must recover every field from an existing legacy record.")
	}

	for _, fixture := range []struct {
		assessments []domain.FileAssessment
		prefix      string
	}{
		{assessments[:1], compressedAssessmentPrefix},
		{assessments[:116], compressedAssessmentPrefix},
		{assessments[:128], compressedAssessmentPrefix},
		{assessments, compressedAssessmentPrefix},
	} {
		body := rendered(t)(
			RenderBody(Summary{
				Head:                       "abc123",
				Decision:                   domain.ReviewDecisionApprove,
				FileAssessments:            fixture.assessments,
				FileAssessmentsDisplay:     reviewrules.FindingsCollapsed,
				FileAssessmentMaximumBytes: allowance,
				CoverageComplete:           true,
			}),
		)
		if len(body) > 65536 {
			t.Fatal("The review summary exceeds the GitHub comment limit.")
		}

		_, suffix, found := strings.Cut(body, fixture.prefix)
		if !found {
			t.Fatal("The review summary must store an assessment marker in the expected format.")
		}

		encoded, _, _ := strings.Cut(suffix, fileAssessmentMarkerEnd)
		if len(fixture.prefix)+len(encoded)+len(fileAssessmentMarkerEnd) > allowance {
			t.Fatal("The assessment marker exceeds the storage allowance.")
		}

		restored := parseAssessmentSnapshot(body)
		if !reflect.DeepEqual(fixture.assessments, restored.fileAssessments) {
			t.Fatal("The reviewer must recover every original field from the published summary.")
		}

		original, err := json.Marshal(fixture.assessments)
		if err != nil {
			t.Fatal(err)
		}

		originalSize := fileAssessmentMarkerBytes(fileAssessmentMarkerPrefix, len(original))
		storedSize := len(fixture.prefix) + len(encoded) + len(fileAssessmentMarkerEnd)
		t.Logf(
			"files=%d original_marker_bytes=%d stored_marker_bytes=%d summary_bytes=%d",
			len(fixture.assessments),
			originalSize,
			storedSize,
			len(body),
		)
	}

	marker, err := marshalFileAssessmentMarker(assessments, allowance)
	if err != nil {
		t.Fatal(err)
	}

	limit := len(marker) - 1
	_, err = marshalFileAssessmentMarker(assessments, limit)
	var failure *AssessmentValidationError
	if !errors.As(err, &failure) || failure.Code != AssessmentPersistenceLimit ||
		failure.Observed != len(marker) || failure.Limit != limit {
		t.Fatalf(
			"A record above the allowance must report its encoded size and limit, got %v.",
			err,
		)
	}
}

func TestMalformedCompressedAssessmentWithholdsApproval(t *testing.T) {
	for _, payload := range []string{
		"not-base64!",
		base64.RawURLEncoding.EncodeToString([]byte("invalid gzip")),
	} {
		body := compressedAssessmentPrefix + payload + fileAssessmentMarkerEnd
		snapshot := parseAssessmentSnapshot(body)
		if len(snapshot.fileAssessments) != 0 || !snapshot.approvalWithheld {
			t.Fatal("A malformed compressed assessment must withhold approval.")
		}
	}
}

func TestCompressedAssessmentStillEnforcesConfiguredAllowance(t *testing.T) {
	const recordCount = 300

	assessments := make([]domain.FileAssessment, recordCount)
	for index := range assessments {
		var reason strings.Builder

		for part := range 8 {
			fmt.Fprintf(&reason, "%x", sha256.Sum256(fmt.Appendf(nil, "%d:%d", index, part)))
		}

		identity := fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%d", index)))
		assessments[index] = domain.FileAssessment{
			Path:                     fmt.Sprintf("file-%03d.go", index),
			Identity:                 identity,
			ContentKind:              reviewrules.ContentSource,
			ContentReviewRequirement: domain.ContentReviewRequired,
			Action:                   domain.FileActionReview,
			Reason:                   reason.String(),
			Evidence:                 []string{"file:" + identity},
			Reviewed:                 true,
		}
	}

	for _, allowance := range []int{0, 1, 48000} {
		stored, err := marshalFileAssessmentMarker(assessments, allowance)
		var failure *AssessmentValidationError
		if stored != "" || !errors.As(
			err,
			&failure,
		) || failure.Code != AssessmentPersistenceLimit ||
			failure.Observed <= allowance ||
			failure.Limit != allowance {
			t.Fatalf("The assessment must fail at the configured allowance %d: %v", allowance, err)
		}
	}

	const expandedAllowance = 120000
	expanded := assessments[:180]
	stored, err := marshalFileAssessmentMarker(expanded, expandedAllowance)
	if err != nil {
		t.Fatal(err)
	}

	if len(stored) <= 48000 || len(stored) > expandedAllowance ||
		!reflect.DeepEqual(parseAssessmentSnapshot(stored).fileAssessments, expanded) {
		t.Fatalf(
			"The larger allowance must accept and restore this compressed record: %d bytes",
			len(stored),
		)
	}

	t.Logf(
		"The 120000-byte allowance accepts and restores a %d-byte compressed record.",
		len(stored),
	)
}
