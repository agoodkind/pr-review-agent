package review

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"goodkind.io/pr-review-agent/internal/domain"
)

const (
	fileAssessmentMarkerPrefix    = "<!-- pr-review-agent:file-assessments:v1 "
	compressedAssessmentPrefix    = "<!-- pr-review-agent:file-assessments:v2 "
	fileAssessmentMarkerEnd       = " -->"
	maximumAssessmentDecodedBytes = 4 * 1024 * 1024
)

var (
	errAssessmentContract = errors.New(
		"file assessment violates content exclusion contract",
	)
	errAssessmentPersistenceLimit = errors.New(
		"file assessment marker exceeds configured byte limit",
	)
)

func encodeFileAssessments(assessments []domain.FileAssessment, maximumBytes int) string {
	marker, _ := marshalFileAssessmentMarker(assessments, maximumBytes)

	return marker
}

func marshalFileAssessmentMarker(
	assessments []domain.FileAssessment,
	maximumBytes int,
) (string, error) {
	if len(assessments) == 0 {
		return "", nil
	}

	for _, assessment := range assessments {
		if err := assessment.Validate(); err != nil {
			return "", fmt.Errorf("validate file assessment: %w", err)
		}

		if assessment.Action == domain.FileActionExclude && !assessment.PermitsContentExclusion() {
			return "", errAssessmentContract
		}
	}

	encoded, err := json.Marshal(assessments)
	if err != nil {
		slog.Warn("Could not encode file assessments", "err", err)

		return "", fmt.Errorf("encode file assessments: %w", err)
	}

	plainBytes := fileAssessmentMarkerBytes(fileAssessmentMarkerPrefix, len(encoded))
	if len(encoded) > maximumAssessmentDecodedBytes {
		return "", fmt.Errorf(
			"%w: decoded %d bytes exceeds %d",
			errAssessmentPersistenceLimit,
			len(encoded),
			maximumAssessmentDecodedBytes,
		)
	}

	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	_, err = writer.Write(encoded)
	if err := errors.Join(err, writer.Close()); err != nil {
		slog.Warn("Could not compress file assessments", "err", err)

		return "", fmt.Errorf("compress file assessments: %w", err)
	}

	compressedBytes := fileAssessmentMarkerBytes(compressedAssessmentPrefix, compressed.Len())
	if min(plainBytes, compressedBytes) > maximumBytes {
		return "", fmt.Errorf(
			"%w: marker %d bytes exceeds %d",
			errAssessmentPersistenceLimit,
			min(plainBytes, compressedBytes),
			maximumBytes,
		)
	}

	if plainBytes <= compressedBytes {
		return fileAssessmentMarkerPrefix + base64.RawURLEncoding.EncodeToString(encoded) +
			fileAssessmentMarkerEnd, nil
	}

	return compressedAssessmentPrefix + base64.RawURLEncoding.EncodeToString(compressed.Bytes()) +
		fileAssessmentMarkerEnd, nil
}

func fileAssessmentMarkerBytes(prefix string, payloadBytes int) int {
	return len(prefix) + base64.RawURLEncoding.EncodedLen(payloadBytes) + len(
		fileAssessmentMarkerEnd,
	)
}
