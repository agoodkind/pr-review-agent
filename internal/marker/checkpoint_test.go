package marker

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

func TestCheckpointV2RoundTrip(t *testing.T) {
	original := buildTwelveAreaCheckpoint(false)

	v1State := State{
		PolicyRevision: "policy-rev-2026-12",
		LastReviewed:   domain.HeadSHA("a3c4f1cac7f595bc824704b9d2a1f1191630dc32"),
		RunID:          "delivery-v2-roundtrip",
		Status:         StateReviewing,
		Pending:        []string{"area-09", "area-10"},
		Completed:      []string{"area-01", "area-02"},
		ForcedBy:       "delivery-forced-1",
		Unread:         []string{"unread-chunk-1"},
	}

	encodedV2, err := EncodeCheckpointV2(original, 0)
	if err != nil {
		t.Fatalf("EncodeCheckpointV2 returned unexpected error: %v", err)
	}

	if len(encodedV2) > DefaultCheckpointV2MaxBytes {
		t.Fatalf(
			"encoded v2 marker length = %d, want <= %d",
			len(encodedV2),
			DefaultCheckpointV2MaxBytes,
		)
	}

	body := "## Review Summary\n\nAll checks are running.\n\n" +
		EncodeState(v1State) + "\n" +
		encodedV2 + "\n"

	if !HasState(body) {
		t.Fatal("HasState returned false for comment containing v1 marker")
	}

	if !HasCheckpointV2(body) {
		t.Fatal("HasCheckpointV2 returned false for comment containing v2 marker")
	}

	decodedV1, okV1 := DecodeState(body)
	if !okV1 {
		t.Fatal("DecodeState failed when v2 marker was also present")
	}

	if !reflect.DeepEqual(decodedV1, v1State) {
		t.Fatalf("DecodeState = %+v, want %+v", decodedV1, v1State)
	}

	decodedV2, okV2, err := DecodeCheckpointV2(body)
	if err != nil {
		t.Fatalf("DecodeCheckpointV2 returned unexpected error: %v", err)
	}

	if !okV2 {
		t.Fatal("DecodeCheckpointV2 returned found=false for comment containing v2 marker")
	}

	if !reflect.DeepEqual(decodedV2, original) {
		t.Fatalf("DecodeCheckpointV2 mismatch:\ngot:  %+v\nwant: %+v", decodedV2, original)
	}

	assertCheckpointDomainValid(t, decodedV2)
}

func TestCheckpointV2CompactsOversizedPayloadWithinBudget(t *testing.T) {
	original := buildTwelveAreaCheckpoint(true)
	snapshot := cloneCheckpointV2(original)

	rawJSON, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}

	const minimumOversizedJSONBytes = 200 * 1024
	if len(rawJSON) <= minimumOversizedJSONBytes {
		t.Fatalf(
			"test fixture uncompressed JSON = %d bytes, want > %d",
			len(rawJSON),
			minimumOversizedJSONBytes,
		)
	}

	uncompacted, err := marshalCheckpointV2Marker(original)
	if err != nil {
		t.Fatalf("marshalCheckpointV2Marker failed: %v", err)
	}

	if len(uncompacted) <= DefaultCheckpointV2MaxBytes {
		t.Fatalf(
			"test fixture uncompacted marker = %d bytes, want > %d to exercise compaction",
			len(uncompacted),
			DefaultCheckpointV2MaxBytes,
		)
	}

	encoded, err := EncodeCheckpointV2(original, DefaultCheckpointV2MaxBytes)
	if err != nil {
		t.Fatalf("EncodeCheckpointV2 failed on oversized payload: %v", err)
	}

	if len(encoded) > DefaultCheckpointV2MaxBytes {
		t.Fatalf(
			"compacted marker length = %d, want <= %d",
			len(encoded),
			DefaultCheckpointV2MaxBytes,
		)
	}

	if !reflect.DeepEqual(original, snapshot) {
		t.Fatal("EncodeCheckpointV2 mutated caller checkpoint during compaction")
	}

	decoded, found, err := DecodeCheckpointV2(encoded)
	if err != nil {
		t.Fatalf("DecodeCheckpointV2 failed on compacted marker: %v", err)
	}

	if !found {
		t.Fatal("DecodeCheckpointV2 returned found=false on compacted marker")
	}

	assertCompactedCheckpointPreserved(t, decoded, original)
	assertCheckpointDomainValid(t, decoded)
}

func TestCheckpointV2Stage1CompactionAndHardBudgetError(t *testing.T) {
	original := buildTwelveAreaCheckpoint(true)

	stage1Clone := cloneCheckpointV2(original)
	compactCheckpointV2Stage1(&stage1Clone)

	stage1Marker, err := marshalCheckpointV2Marker(stage1Clone)
	if err != nil {
		t.Fatalf("marshalCheckpointV2Marker(stage1) failed: %v", err)
	}

	uncompactedMarker, err := marshalCheckpointV2Marker(original)
	if err != nil {
		t.Fatalf("marshalCheckpointV2Marker(original) failed: %v", err)
	}

	if len(stage1Marker) >= len(uncompactedMarker) {
		t.Fatalf(
			"stage 1 marker (%d) did not shrink below uncompacted marker (%d)",
			len(stage1Marker),
			len(uncompactedMarker),
		)
	}

	encodedStage1, err := EncodeCheckpointV2(original, len(stage1Marker))
	if err != nil {
		t.Fatalf("EncodeCheckpointV2 at stage 1 budget failed: %v", err)
	}

	decodedStage1, found, err := DecodeCheckpointV2(encodedStage1)
	if err != nil || !found {
		t.Fatalf("DecodeCheckpointV2(stage1) = found:%v err:%v, want true/nil", found, err)
	}

	if decodedStage1.Plan == nil || decodedStage1.Plan.Areas[0].Rationale == "" {
		t.Fatal("stage 1 compaction cleared area rationale instead of trimming excerpt")
	}

	if len(decodedStage1.Plan.Areas[0].Rationale) > checkpointV2Stage1ExcerptMaxBytes {
		t.Fatalf(
			"stage 1 rationale length = %d, want <= %d",
			len(decodedStage1.Plan.Areas[0].Rationale),
			checkpointV2Stage1ExcerptMaxBytes,
		)
	}

	if decodedStage1.AreaResults["area-01"].Findings[0].Body !=
		original.AreaResults["area-01"].Findings[0].Body {
		t.Fatal("stage 1 compaction unexpectedly modified finding body")
	}

	_, err = EncodeCheckpointV2(original, 128)
	if !errors.Is(err, errCheckpointV2ExceedsBudget) {
		t.Fatalf(
			"EncodeCheckpointV2 with impossible budget err = %v, want %v",
			err,
			errCheckpointV2ExceedsBudget,
		)
	}
}

func TestCheckpointV2MissingAndCorrupt(t *testing.T) {
	v1Only := "Review notes\n\n" + EncodeState(State{
		PolicyRevision: "rev-1",
		LastReviewed:   domain.HeadSHA("a3c4f1cac7f595bc824704b9d2a1f1191630dc32"),
		RunID:          "run-1",
		Status:         StateDone,
		Pending:        nil,
		Completed:      nil,
		ForcedBy:       "",
		Unread:         nil,
	})

	for _, body := range []string{"", "Plain markdown comment", v1Only} {
		if HasCheckpointV2(body) {
			t.Fatalf("HasCheckpointV2(%q) = true, want false", body)
		}

		decoded, found, err := DecodeCheckpointV2(body)
		if err != nil || found || !reflect.DeepEqual(decoded, CheckpointV2{}) {
			t.Fatalf(
				"DecodeCheckpointV2(%q) = (%+v, %v, %v), want (zero, false, nil)",
				body,
				decoded,
				found,
				err,
			)
		}
	}

	corruptCases := []struct {
		name    string
		body    string
		wantErr error
	}{
		{
			name:    "missing closing suffix",
			body:    checkpointV2Prefix + "abc123",
			wantErr: errCheckpointV2Incomplete,
		},
		{
			name:    "empty payload",
			body:    checkpointV2Prefix + markerSuffix,
			wantErr: errCheckpointV2EmptyPayload,
		},
		{
			name:    "invalid base64url",
			body:    checkpointV2Prefix + "!!!not-base64!!!" + markerSuffix,
			wantErr: errCheckpointV2InvalidBase64,
		},
		{
			name: "valid base64url with invalid gzip",
			body: checkpointV2Prefix + base64.RawURLEncoding.EncodeToString(
				[]byte("not gzip data"),
			) + markerSuffix,
			wantErr: errCheckpointV2InvalidGzip,
		},
		{
			name:    "valid gzip with invalid json",
			body:    wrapRawGzipForTest(t, []byte("{not-json")),
			wantErr: errCheckpointV2InvalidJSON,
		},
		{
			name: "oversized decompressed gzip bomb",
			body: wrapRawGzipForTest(
				t,
				bytes.Repeat([]byte("a"), checkpointV2MaxDecompressedBytes+64),
			),
			wantErr: errCheckpointV2DecompressedTooLarge,
		},
	}

	for _, testCase := range corruptCases {
		t.Run(
			testCase.name,
			func(t *testing.T) {
				decoded, found, err := DecodeCheckpointV2(testCase.body)
				if !errors.Is(err, testCase.wantErr) {
					t.Fatalf("DecodeCheckpointV2 error = %v, want %v", err, testCase.wantErr)
				}

				if found {
					t.Fatal("DecodeCheckpointV2 returned found=true on corrupt marker")
				}

				if !reflect.DeepEqual(decoded, CheckpointV2{}) {
					t.Fatalf(
						"DecodeCheckpointV2 returned non-zero checkpoint %+v on error",
						decoded,
					)
				}
			},
		)
	}
}

func TestTruncateUTF8BytesPreservesValidRunes(t *testing.T) {
	value := strings.Repeat("a€", 20)

	for limit := range 16 {
		truncated := truncateUTF8Bytes(value, limit)
		if len(truncated) > limit {
			t.Fatalf(
				"truncateUTF8Bytes(limit=%d) len = %d, want <= %d",
				limit,
				len(truncated),
				limit,
			)
		}

		if !utf8.ValidString(truncated) {
			t.Fatalf("truncateUTF8Bytes(limit=%d) produced invalid UTF-8: %q", limit, truncated)
		}
	}
}

func buildTwelveAreaCheckpoint(oversized bool) CheckpointV2 {
	const totalAreas = 12
	const completedCount = 8

	areas := make([]domain.ReviewArea, 0, totalAreas)
	completedAreas := make([]string, 0, completedCount)
	pendingAreas := make([]string, 0, totalAreas-completedCount)
	areaResults := make(map[string]domain.AreaResult, completedCount)

	for index := 1; index <= totalAreas; index++ {
		areaID := fmt.Sprintf("area-%02d", index)
		priority := domain.AreaPriorityDeep
		if index > 8 {
			priority = domain.AreaPrioritySkim
		}

		rationale := fmt.Sprintf("Inspect concurrency and error handling in %s.", areaID)
		focusQuestions := []string{
			fmt.Sprintf("Does %s preserve transactional invariants?", areaID),
			fmt.Sprintf("Are boundary errors surfaced cleanly in %s?", areaID),
		}

		if oversized {
			rationale = deterministicProse(areaID+"-rationale", 4000)
			focusQuestions = []string{
				deterministicProse(areaID+"-q1", 2000),
				deterministicProse(areaID+"-q2", 2000),
				deterministicProse(areaID+"-q3", 2000),
				deterministicProse(areaID+"-q4", 2000),
			}
		}

		areas = append(
			areas,
			domain.ReviewArea{
				ID:             areaID,
				Title:          fmt.Sprintf("Review Area %02d", index),
				Priority:       priority,
				Files:          []string{fmt.Sprintf("internal/pkg%02d/handler.go", index)},
				FocusQuestions: focusQuestions,
				Rationale:      rationale,
			},
		)

		if index <= completedCount {
			completedAreas = append(completedAreas, areaID)
			areaResults[areaID] = buildAreaResultFixture(areaID, index, oversized)
		} else {
			pendingAreas = append(pendingAreas, areaID)
		}
	}

	return CheckpointV2{
		PolicyKey: "policy-rev-v2",
		Plan: &domain.ReviewPlan{
			Thesis: "Migrates state persistence to compressed version 2 markers across twelve modules.",
			CrossCuttingRisks: []string{
				"Comment marker budget could exceed GitHub API limits without compaction.",
				"In-flight version 1 comments must remain decodable during rollout.",
			},
			Areas: areas,
		},
		PendingAreas:   pendingAreas,
		CompletedAreas: completedAreas,
		AreaResults:    areaResults,
		ProseCompleted: true,
		ProseFindings:  buildProseFindingsFixture(oversized),
		PRFindings:     buildPRFindingsFixture(),
	}
}

func buildAreaResultFixture(areaID string, index int, oversized bool) domain.AreaResult {
	summary := fmt.Sprintf("Reviewed %s and found one defect.", areaID)
	notes := []string{fmt.Sprintf("Verify callers of %s.", areaID)}
	findingBody := fmt.Sprintf("Missing nil check before dereferencing client in %s.", areaID)

	if oversized {
		summary = deterministicProse(areaID+"-summary", 5000)
		notes = []string{
			deterministicProse(areaID+"-note-1", 2000),
			deterministicProse(areaID+"-note-2", 2000),
			deterministicProse(areaID+"-note-3", 2000),
			deterministicProse(areaID+"-note-4", 2000),
		}
		findingBody = deterministicProse(areaID+"-body", 2000)
	}

	filePath := fmt.Sprintf("internal/pkg%02d/handler.go", index)

	return domain.AreaResult{
		AreaID:  areaID,
		Summary: summary,
		Findings: []domain.Finding{
			{
				Surface:          domain.FindingFile,
				CommitSHA:        "",
				CorrectionAction: domain.CorrectionReplace,
				RuleID:           reviewrules.ID("functional_correctness"),
				Deduplication:    "",
				Identity:         domain.FindingIdentity{Claim: "", Evidence: ""},
				Path:             filePath,
				StartLine:        20 + index,
				EndLine:          22 + index,
				Title:            fmt.Sprintf("Nil dereference in %s", areaID),
				Body:             findingBody,
				Evidence:         fmt.Sprintf("return client.Fetch(%q)", areaID),
				Claim:            fmt.Sprintf("Handler dereferences nil client in %s", areaID),
				Suggestion:       "if client == nil {\n\treturn errMissingClient\n}",
				Importance:       8,
			},
		},
		CrossAreaNotes: notes,
		FilesInspected: []string{filePath},
	}
}

func buildProseFindingsFixture(oversized bool) []domain.Finding {
	body := "The pull request description omits the rollback procedure."
	if oversized {
		body = deterministicProse("prose-finding-body", 2000)
	}

	return []domain.Finding{
		{
			Surface:          domain.FindingPullRequestDescription,
			CommitSHA:        "",
			CorrectionAction: domain.CorrectionReplace,
			RuleID:           reviewrules.ID("prose_clarity"),
			Deduplication:    "",
			Identity:         domain.FindingIdentity{Claim: "", Evidence: ""},
			Path:             "",
			StartLine:        3,
			EndLine:          3,
			Title:            "Clarify rollout steps",
			Body:             body,
			Evidence:         "Deploys automatically.",
			Claim:            "Pull request description omits rollback instructions",
			Suggestion:       "Deploys automatically; revert commit to roll back.",
			Importance:       5,
		},
	}
}

func buildPRFindingsFixture() []domain.Finding {
	return []domain.Finding{
		{
			Surface:          domain.FindingPullRequest,
			CommitSHA:        "",
			CorrectionAction: domain.CorrectionNone,
			RuleID:           reviewrules.ID("functional_correctness"),
			Deduplication:    "",
			Identity:         domain.FindingIdentity{Claim: "", Evidence: ""},
			Path:             "",
			StartLine:        0,
			EndLine:          0,
			Title:            "Missing database migration for checkpoint column",
			Body:             "The repository layer reads checkpoint_v2 without adding the schema migration file.",
			Evidence:         "SELECT checkpoint_v2 FROM review_runs WHERE id = ?",
			Claim:            "Pull request reads checkpoint_v2 without a schema migration",
			Suggestion:       "",
			Importance:       9,
		},
	}
}

func deterministicProse(seed string, targetBytes int) string {
	var builder strings.Builder
	builder.Grow(targetBytes + 64)

	for counter := 0; builder.Len() < targetBytes; counter++ {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", seed, counter)))
		if counter > 0 {
			builder.WriteByte(' ')
		}

		builder.WriteString(hex.EncodeToString(sum[:]))
	}

	return builder.String()[:targetBytes]
}

func wrapRawGzipForTest(t *testing.T, payload []byte) string {
	t.Helper()

	var compressed bytes.Buffer

	writer := gzip.NewWriter(&compressed)
	if _, err := writer.Write(payload); err != nil {
		t.Fatalf("gzip write failed: %v", err)
	}

	if err := writer.Close(); err != nil {
		t.Fatalf("gzip close failed: %v", err)
	}

	return checkpointV2Prefix + base64.RawURLEncoding.EncodeToString(
		compressed.Bytes(),
	) + markerSuffix
}

func assertCompactedCheckpointPreserved(
	t *testing.T,
	decoded CheckpointV2,
	original CheckpointV2,
) {
	t.Helper()

	if decoded.PolicyKey != original.PolicyKey {
		t.Fatalf("PolicyKey = %q, want %q", decoded.PolicyKey, original.PolicyKey)
	}

	if decoded.Plan == nil || decoded.Plan.Thesis != original.Plan.Thesis {
		t.Fatalf("Plan.Thesis = %+v, want %q", decoded.Plan, original.Plan.Thesis)
	}

	if !reflect.DeepEqual(decoded.PendingAreas, original.PendingAreas) {
		t.Fatalf("PendingAreas = %v, want %v", decoded.PendingAreas, original.PendingAreas)
	}

	if !reflect.DeepEqual(decoded.CompletedAreas, original.CompletedAreas) {
		t.Fatalf("CompletedAreas = %v, want %v", decoded.CompletedAreas, original.CompletedAreas)
	}

	if !reflect.DeepEqual(decoded.PRFindings, original.PRFindings) {
		t.Fatalf("PRFindings = %+v, want %+v", decoded.PRFindings, original.PRFindings)
	}

	if len(decoded.AreaResults) != len(original.AreaResults) {
		t.Fatalf(
			"AreaResults len = %d, want %d",
			len(decoded.AreaResults),
			len(original.AreaResults),
		)
	}

	for areaID, wantResult := range original.AreaResults {
		gotResult, ok := decoded.AreaResults[areaID]
		if !ok {
			t.Fatalf("missing AreaResult for %q", areaID)
		}

		if len(gotResult.Summary) == 0 ||
			len(gotResult.Summary) > checkpointV2Stage2SummaryMaxBytes {
			t.Fatalf(
				"area %q summary len = %d, want 1..%d",
				areaID,
				len(gotResult.Summary),
				checkpointV2Stage2SummaryMaxBytes,
			)
		}

		assertFindingsCorePreserved(t, areaID, gotResult.Findings, wantResult.Findings)
	}

	assertFindingsCorePreserved(t, "prose", decoded.ProseFindings, original.ProseFindings)
}

func assertFindingsCorePreserved(
	t *testing.T,
	scope string,
	got []domain.Finding,
	want []domain.Finding,
) {
	t.Helper()

	if len(got) != len(want) {
		t.Fatalf("%s findings len = %d, want %d", scope, len(got), len(want))
	}

	for index := range want {
		if got[index].Surface != want[index].Surface ||
			got[index].CommitSHA != want[index].CommitSHA ||
			got[index].Path != want[index].Path ||
			got[index].StartLine != want[index].StartLine ||
			got[index].EndLine != want[index].EndLine ||
			got[index].RuleID != want[index].RuleID ||
			got[index].Title != want[index].Title ||
			got[index].Evidence != want[index].Evidence ||
			got[index].Claim != want[index].Claim ||
			got[index].Importance != want[index].Importance {
			t.Fatalf(
				"%s finding[%d] metadata changed:\ngot:  %+v\nwant: %+v",
				scope,
				index,
				got[index],
				want[index],
			)
		}

		if len(got[index].Body) == 0 || len(got[index].Body) > checkpointV2Stage2FindingBodyBytes {
			t.Fatalf(
				"%s finding[%d] body len = %d, want 1..%d",
				scope,
				index,
				len(got[index].Body),
				checkpointV2Stage2FindingBodyBytes,
			)
		}
	}
}

func assertCheckpointDomainValid(t *testing.T, checkpoint CheckpointV2) {
	t.Helper()

	if checkpoint.Plan != nil {
		if err := checkpoint.Plan.Validate(); err != nil {
			t.Fatalf("Plan.Validate failed: %v", err)
		}
	}

	for areaID, result := range checkpoint.AreaResults {
		if err := result.Validate(); err != nil {
			t.Fatalf("AreaResult[%q].Validate failed: %v", areaID, err)
		}
	}

	for index, finding := range checkpoint.ProseFindings {
		if err := finding.Validate(); err != nil {
			t.Fatalf("ProseFindings[%d].Validate failed: %v", index, err)
		}
	}

	for index, finding := range checkpoint.PRFindings {
		if err := finding.Validate(); err != nil {
			t.Fatalf("PRFindings[%d].Validate failed: %v", index, err)
		}
	}
}
