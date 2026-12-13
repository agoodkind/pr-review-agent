package review

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"goodkind.io/gklog"
	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/marker"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

// normalizeFinding puts one model finding into the shape the rest of the review
// works with: sanitized text and a path that matches the diff.
func normalizeFinding(finding domain.Finding) domain.Finding {
	sanitized := sanitizeFinding(finding)

	sanitized.Surface = finding.EffectiveSurface()
	if sanitized.Surface == domain.FindingFile {
		if normalizedPath, err := marker.NormalizePath(sanitized.Path); err == nil {
			sanitized.Path = normalizedPath
		}
	}

	return sanitized
}

// GroundedFindings returns findings supported by the supplied source.
//
// The function normalizes findings and rejects unsupported evidence before
// the collector counts them.
//
// For example:
//
//	grounded := GroundedFindings(ctx, findings, files, metadata, chunkText)
//	fmt.Println(len(grounded))
func GroundedFindings(
	ctx context.Context,
	findings []domain.Finding,
	fileIndex map[string]diff.FileContext,
	metadataIndex map[domain.FindingTarget]diff.MetadataSource,
	chunkText string,
) []domain.Finding {
	logger := gklog.L(ctx)

	grounded := make([]domain.Finding, 0, len(findings))
	for _, finding := range findings {
		sanitized := normalizeFinding(finding)
		if !findingGrounded(sanitized, chunkText, fileIndex, metadataIndex) {
			logger.WarnContext(
				ctx,
				"finding discarded, evidence not in the source shown",
				slog.String("path", sanitized.Path),
				slog.String("title", sanitized.Title),
				slog.String("evidence", sanitized.Evidence),
			)

			continue
		}

		grounded = append(grounded, sanitized)
	}

	return grounded
}

// EligibleFindings selects grounded findings for publication.
//
// A finding must identify changed source and meet the importance floor. The
// caller suppresses existing pull request duplicates.
//
// For example:
//
//	eligible := EligibleFindings(
//		findings,
//		files,
//		metadata,
//		minimumImportance,
//	)
//	fmt.Println(len(eligible))
func EligibleFindings(
	findings []domain.Finding,
	fileIndex map[string]diff.FileContext,
	metadataIndex map[domain.FindingTarget]diff.MetadataSource,
	minimumImportance int,
) []domain.Finding {
	eligible := make([]domain.Finding, 0, len(findings))
	for _, finding := range findings {
		sanitized := normalizeFinding(finding)
		if !isAnchored(sanitized, fileIndex, metadataIndex) {
			continue
		}

		if sanitized.Importance < minimumImportance {
			continue
		}

		eligible = append(eligible, sanitized)
	}

	return eligible
}

// findingGrounded reports whether the finding's evidence is a whole line of the
// source the model was shown: the chunk text it reviewed, or the current content
// of the file the finding anchors to. A finding without evidence is ungrounded,
// which is also how an answer from an older schema reads, so a claim quoting
// code the model never saw cannot pass.
func findingGrounded(
	finding domain.Finding,
	chunkText string,
	fileIndex map[string]diff.FileContext,
	metadataIndex map[domain.FindingTarget]diff.MetadataSource,
) bool {
	if finding.EffectiveSurface() != domain.FindingFile {
		source, found := metadataIndex[finding.Target()]

		return found && source.Text != "" && matchesFileLine(chunkText, finding.Evidence)
	}

	evidence := strings.TrimSpace(finding.Evidence)
	if evidence == "" {
		return false
	}

	if matchesDiffLine(chunkText, evidence) {
		return true
	}

	file, ok := fileIndex[finding.Path]
	if !ok {
		return false
	}

	return matchesFileLine(file.CurrentContent, evidence)
}

// matchesDiffLine reports whether evidence is one whole line of the diff the
// model was shown.
//
// The diff marks every line, and the prompt asks for a verbatim copy, so an
// honest answer about an added line arrives either as "+return err" or as
// "return err" depending on whether the model kept the marker. Both ground.
//
// Only the source side is stripped. Stripping the evidence too made "-return
// err" match an added "+return err", which are different lines saying opposite
// things about the change, and let a finding about deleted code stand on code
// that is still there.
func matchesDiffLine(chunkText string, evidence string) bool {
	want := strings.TrimSpace(evidence)
	if want == "" {
		return false
	}

	for line := range strings.SplitSeq(chunkText, "\n") {
		if strings.TrimSpace(line) == want {
			return true
		}

		if strings.TrimSpace(stripDiffMarker(line)) == want {
			return true
		}
	}

	return false
}

// matchesFileLine reports whether evidence is one whole line of file content.
//
// Nothing is stripped here, because file content carries no diff markers. A
// leading "-" in a file is part of the line, so stripping it let the evidence
// "item" ground against the real source line "- item", which is a different
// line the model never quoted.
func matchesFileLine(content string, evidence string) bool {
	want := strings.TrimSpace(evidence)
	if want == "" {
		return false
	}

	for line := range strings.SplitSeq(content, "\n") {
		if strings.TrimSpace(line) == want {
			return true
		}
	}

	return false
}

// stripDiffMarker removes the single leading character a unified diff body line
// carries. Exactly one is removed, so a diff header such as "+++ b/main.go"
// cannot be mistaken for the source line "+ b/main.go".
func stripDiffMarker(line string) string {
	if line == "" {
		return line
	}

	switch line[0] {
	case '+', '-', ' ':
		return line[1:]
	default:
		return line
	}
}

func renderChunkPrompt(
	chunk diff.Chunk,
	minimumImportance int,
	disputes string,
	policy reviewrules.Policy,
) (string, error) {
	rows, err := diff.ChangedSourceRows(chunk)
	if err != nil {
		slog.Warn("Changed source row preparation failed", "err", err)
		return "", fmt.Errorf("prepare changed source rows: %w", err)
	}

	anchors, err := json.Marshal(rows)
	if err != nil {
		slog.Warn("Changed source row encoding failed", "err", err)
		return "", fmt.Errorf("encode changed source rows: %w", err)
	}

	var data reviewrules.PromptData

	data.MinimumImportance = minimumImportance
	data.Input = policy.WrapUntrusted(chunk.Text)
	data.Anchors = policy.WrapUntrusted(string(anchors))
	data.Disputes = disputes

	for _, path := range chunk.Paths {
		instruction := policy.FileClassificationPathInstructions(path)
		if instruction == "" {
			continue
		}

		var pathData reviewrules.PromptData

		pathData.Path, pathData.Input = policy.EscapeUntrusted(path), instruction

		text, err := renderPrompt(policy, "review.path_instructions", pathData)
		if err != nil {
			return "", err
		}

		data.Disputes = text + "\n" + data.Disputes
	}

	data.Index = chunk.Index
	data.Total = chunk.Total

	return renderPrompt(policy, "review.input", data)
}

// BuildFileIndex indexes files by normalized publication paths.
//
// The function skips paths that the marker path validator rejects.
//
// For example:
//
//	index := BuildFileIndex(files)
//	fmt.Println(len(index))
func BuildFileIndex(files []diff.FileContext) map[string]diff.FileContext {
	index := make(map[string]diff.FileContext, len(files))
	for _, file := range files {
		normalizedPath, err := marker.NormalizePath(file.Path)
		if err != nil {
			continue
		}

		index[normalizedPath] = file
	}

	return index
}

func isAnchored(
	finding domain.Finding,
	fileIndex map[string]diff.FileContext,
	metadataIndex map[domain.FindingTarget]diff.MetadataSource,
) bool {
	if finding.EffectiveSurface() != domain.FindingFile {
		source, found := metadataIndex[finding.Target()]
		return found && source.Text != ""
	}

	normalizedPath, err := marker.NormalizePath(finding.Path)
	if err != nil {
		return false
	}

	file, ok := fileIndex[normalizedPath]
	if !ok {
		return false
	}

	if !diff.ValidRange(
		file.ChangedRightLines,
		file.ChangedRightHunks,
		finding.StartLine,
		finding.EndLine,
	) {
		return false
	}

	return true
}
