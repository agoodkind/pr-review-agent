package review_test

import (
	"testing"

	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/marker"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

func TestLocationMarkersRetainIdentityAfterGitHubRemapsTheSource(t *testing.T) {
	finding := domain.Finding{
		Path:          "guide.md",
		StartLine:     2,
		EndLine:       3,
		Title:         "Complete the contrast",
		Body:          "The paragraph needs a complete explanation.",
		Importance:    10,
		Deduplication: reviewrules.DeduplicateLocation,
	}

	body, err := marker.EncodeFindingBody(domain.HeadSHA(testHeadSHA), finding)
	if err != nil {
		t.Fatal(err)
	}

	_, restored, err := marker.DecodeFindingBody(domain.ReviewComment{
		Body:      body,
		Path:      finding.Path,
		StartLine: 9,
		EndLine:   10,
	})
	if err != nil {
		t.Fatal(err)
	}

	if restored.StartLine != 9 || restored.EndLine != 10 ||
		restored.Deduplication != reviewrules.DeduplicateLocation {
		t.Fatalf("the decoded finding did not retain its current source range: %+v", restored)
	}

	published, ok := marker.FindFinding(body)
	if !ok || published.OriginalStartLine != 2 || published.OriginalEndLine != 3 {
		t.Fatalf("the marker did not preserve its publication range: %+v", published)
	}

	finding.Deduplication = ""

	legacyBody, err := marker.EncodeFindingBody(domain.HeadSHA(testHeadSHA), finding)
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := marker.DecodeFindingBody(domain.ReviewComment{
		Body:      legacyBody,
		Path:      finding.Path,
		StartLine: 9,
		EndLine:   10,
	}); err != nil {
		t.Fatalf("the remapped legacy marker failed to decode: %v", err)
	}
}
