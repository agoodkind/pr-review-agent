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
	const allowance = 48000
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

	for _, fixture := range []struct {
		assessments []domain.FileAssessment
		prefix      string
	}{
		{assessments[:1], fileAssessmentMarkerPrefix},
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
	}

	assessment := assessments[:1]
	payload, err = json.Marshal(assessment)
	if err != nil {
		t.Fatal(err)
	}

	plainBytes = fileAssessmentMarkerBytes(fileAssessmentMarkerPrefix, len(payload))
	marker, err := marshalFileAssessmentMarker(assessment, plainBytes-1)
	if err != nil {
		t.Fatal(err)
	}

	limit := len(marker) - 1
	_, err = marshalFileAssessmentMarker(assessment, limit)
	var failure *AssessmentValidationError
	if !errors.As(err, &failure) || failure.Code != AssessmentPersistenceLimit ||
		failure.Observed != len(marker) || failure.Limit != limit {
		t.Fatalf(
			"A record above the allowance must report its encoded size and limit, got %v.",
			err,
		)
	}
}

func TestProjectedAssessmentStorageBoundaries(t *testing.T) {
	const (
		allowance          = 48000
		hardLimit          = 96000
		firstOverflowBytes = 35967
		allowanceBytes     = firstOverflowBytes - 1
		firstDeniedBytes   = 71967
		hardLimitBytes     = firstDeniedBytes - 1
	)

	for _, fixture := range []struct {
		payloadBytes       int
		markerBytes        int
		needsReviewability bool
	}{
		{allowanceBytes, allowance, false},
		{firstOverflowBytes, allowance + 1, true},
		{hardLimitBytes, hardLimit, true},
		{firstDeniedBytes, hardLimit + 1, false},
	} {
		assessment := domain.FileAssessment{
			Path:                     "example.go",
			Identity:                 "source",
			ContentKind:              reviewrules.ContentSource,
			ContentReviewRequirement: domain.ContentReviewRequired,
			Action:                   domain.FileActionReview,
			Reason:                   "Review this edit.",
			Evidence:                 []string{"file:source"},
			Reviewed:                 true,
		}

		payload, err := json.Marshal([]domain.FileAssessment{assessment})
		if err != nil {
			t.Fatal(err)
		}

		assessment.Reason += strings.Repeat("a", fixture.payloadBytes-len(payload))
		assessment.Reviewed = false
		required, err := projectedAssessmentRequiresReviewability(
			[]domain.FileAssessment{assessment},
			allowance,
		)
		if fixture.markerBytes > hardLimit {
			var failure *AssessmentValidationError
			if !errors.As(err, &failure) || failure.Code != AssessmentPersistenceLimit ||
				failure.Observed != fixture.markerBytes || failure.Limit != hardLimit {
				t.Fatalf(
					"A projected marker of %d bytes must fail at %d bytes: %v",
					fixture.markerBytes,
					hardLimit,
					err,
				)
			}

			continue
		}

		if err != nil || required != fixture.needsReviewability {
			t.Fatalf(
				"Projected marker of %d bytes needs reviewability %t, got %t: %v",
				fixture.markerBytes,
				fixture.needsReviewability,
				required,
				err,
			)
		}
	}
}
