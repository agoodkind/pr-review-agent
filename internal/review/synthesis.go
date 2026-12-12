package review

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"goodkind.io/gklog"
	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/marker"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

const (
	defaultMaxSynthesisRequests = 4
	defaultSummarySentences     = 2
	maxSynthesisPRCommentsBytes = 8000
	prFindingIDPrefix           = "pr-"
	prFindingIDHexLength        = 16
	proseAuditCandidateSource   = "prose-audit"
	prTextFixedCorpusParts      = 3
)

var (
	errSynthesisModelRequired = errors.New("stage 3 synthesis requires a human review model")
	errSynthesisResultInvalid = errors.New("stage 3 synthesis returned an invalid result")
)

type synthesizedOutcome struct {
	Findings         []domain.Finding
	MetadataFindings []domain.Finding
	PRFindings       []domain.Finding
	Summary          Report
	ScopeNote        string
	Models           []string
	Requests         int
}

type synthesisCandidate struct {
	ID      int
	Source  string
	Finding domain.Finding
}

type priorPRFindingEntry struct {
	ID      string
	Finding domain.Finding
}

type synthesisPromptInput struct {
	manifest          diff.Manifest
	plan              domain.ReviewPlan
	areaResults       []domain.AreaResult
	candidates        []synthesisCandidate
	priorPRFindings   []priorPRFindingEntry
	disputes          string
	prComments        string
	policy            reviewrules.Policy
	remainingRequests int
	finalTurn         bool
}

type synthesisGroundingContext struct {
	fileIndex      map[string]diff.FileContext
	metadataIndex  map[domain.FindingTarget]diff.MetadataSource
	diffCorpus     string
	metadataCorpus string
	prTextCorpus   string
}

type synthesisSession struct {
	model          HumanReviewModel
	tracker        *inspectionTracker
	grounding      synthesisGroundingContext
	disputes       disputeContext
	input          synthesisPromptInput
	policy         reviewrules.Policy
	maxPromptBytes int
	maxVerify      int
	minImportance  int
	models         *modelSet
	requestCount   int
}

func synthesizeReview(
	ctx context.Context,
	model HumanReviewModel,
	inspector Inspector,
	manifest diff.Manifest,
	plan domain.ReviewPlan,
	areaResults []domain.AreaResult,
	proseFindings []domain.Finding,
	priorPRFindings []domain.Finding,
	threads []githubapp.ReviewThread,
	prComments []githubapp.IssueComment,
	botLogin string,
	policy reviewrules.Policy,
	maxPromptBytes int,
	minImportance int,
) (synthesizedOutcome, error) {
	var empty synthesizedOutcome

	if model == nil {
		return empty, errSynthesisModelRequired
	}

	if maxPromptBytes <= 0 {
		return empty, errPromptBudgetInvalid
	}

	settings := effectiveHumanReviewSettings(policy.HumanReview())
	maxVerify := positiveOrDefault(settings.MaxSynthesisRequests, defaultMaxSynthesisRequests)
	grounding := newSynthesisGroundingContext(ctx, manifest)
	disputes := collectDisputes(threads, botLogin, manifest.PullRequest.Head)

	disputeText, err := disputes.promptSection(policy)
	if err != nil {
		return empty, err
	}

	session := &synthesisSession{
		model:          model,
		tracker:        newInspectionTracker(inspector, settings.MaxAreaEvidenceBytes),
		grounding:      grounding,
		disputes:       disputes,
		policy:         policy,
		maxPromptBytes: maxPromptBytes,
		maxVerify:      maxVerify,
		minImportance:  minImportance,
		models:         new(modelSet),
		requestCount:   0,
		input: synthesisPromptInput{
			manifest:    manifest,
			plan:        plan,
			areaResults: areaResults,
			candidates: collectSynthesisCandidates(
				ctx,
				areaResults,
				proseFindings,
				grounding,
				minImportance,
			),
			priorPRFindings: collectPriorPRFindings(priorPRFindings),
			disputes:        disputeText,
			prComments: formatSynthesisPRComments(
				humanIssueComments(prComments, botLogin),
				botLogin,
				maxSynthesisPRCommentsBytes,
			),
			policy:            policy,
			remainingRequests: maxVerify,
			finalTurn:         inspector == nil || maxVerify == 0,
		},
	}

	completion, err := session.runTurns(ctx)
	if err != nil {
		return empty, err
	}

	return session.finalize(ctx, completion.Result)
}

func (session *synthesisSession) runTurns(ctx context.Context) (SynthesisCompletion, error) {
	var empty SynthesisCompletion

	completion, err := session.call(ctx)
	if err != nil || len(completion.InspectionRequests) == 0 || session.input.finalTurn {
		return completion, err
	}

	if _, inspectErr := session.tracker.runBatch(
		ctx,
		completion.InspectionRequests,
		session.maxVerify,
		true,
	); inspectErr != nil {
		return empty, inspectErr
	}

	session.input.remainingRequests = 0
	session.input.finalTurn = true

	return session.call(ctx)
}

func (session *synthesisSession) call(ctx context.Context) (SynthesisCompletion, error) {
	var empty SynthesisCompletion

	prompt, err := buildSynthesisPrompt(
		ctx,
		session.model,
		session.input,
		session.tracker.evidence,
		session.maxPromptBytes,
	)
	if err != nil {
		return empty, err
	}

	session.requestCount++

	completion, callErr := session.model.Synthesize(ctx, prompt)
	if callErr != nil {
		logger := gklog.L(ctx)
		logger.WarnContext(ctx, "Stage 3 synthesis model request failed", "err", callErr)

		return empty, fmt.Errorf("synthesize review: %w", callErr)
	}

	session.models.add(completion.Model)

	return completion, nil
}

func newSynthesisGroundingContext(
	ctx context.Context,
	manifest diff.Manifest,
) synthesisGroundingContext {
	diffParts := make([]string, 0, len(manifest.Files))
	for _, file := range manifest.Files {
		if !file.IsBinary && strings.TrimSpace(file.Patch) != "" {
			diffParts = append(diffParts, file.Patch)
		}
	}

	metaParts := make([]string, 0, len(manifest.Metadata))
	for _, source := range manifest.Metadata {
		if strings.TrimSpace(source.Text) != "" {
			metaParts = append(metaParts, source.Text)
		}
	}

	prParts := make([]string, 0, len(manifest.Commits)+len(metaParts)+prTextFixedCorpusParts)
	for _, text := range []string{
		manifest.PullRequest.Title,
		manifest.PullRequest.Body,
		manifest.RepoGuidance,
	} {
		if strings.TrimSpace(text) != "" {
			prParts = append(prParts, text)
		}
	}

	for _, commit := range manifest.Commits {
		if strings.TrimSpace(commit.Message) != "" {
			prParts = append(prParts, commit.Message)
		}
	}

	prParts = append(prParts, metaParts...)

	return synthesisGroundingContext{
		fileIndex:      buildManifestFileIndex(ctx, manifest),
		metadataIndex:  BuildMetadataIndex(manifest.Metadata),
		diffCorpus:     strings.Join(diffParts, "\n"),
		metadataCorpus: strings.Join(metaParts, "\n"),
		prTextCorpus:   strings.Join(prParts, "\n"),
	}
}

func collectSynthesisCandidates(
	ctx context.Context,
	areaResults []domain.AreaResult,
	proseFindings []domain.Finding,
	grounding synthesisGroundingContext,
	minImportance int,
) []synthesisCandidate {
	candidates := make([]synthesisCandidate, 0)
	seen := make(map[string]struct{})

	for _, areaResult := range areaResults {
		source := "area:" + strings.TrimSpace(areaResult.AreaID)
		validated := validateGroundedFindingsForSynthesis(
			ctx,
			areaResult.Findings,
			grounding,
			grounding.diffCorpus,
			minImportance,
		)
		candidates = appendUniqueCandidates(candidates, seen, source, validated)
	}

	validatedProse := validateGroundedFindingsForSynthesis(
		ctx,
		proseFindings,
		grounding,
		grounding.diffCorpus,
		minImportance,
	)

	return appendUniqueCandidates(candidates, seen, proseAuditCandidateSource, validatedProse)
}

func appendUniqueCandidates(
	candidates []synthesisCandidate,
	seen map[string]struct{},
	source string,
	findings []domain.Finding,
) []synthesisCandidate {
	for _, finding := range findings {
		key := normalizedFindingKey(finding)
		if _, duplicate := seen[key]; duplicate {
			continue
		}

		seen[key] = struct{}{}
		candidates = append(
			candidates,
			synthesisCandidate{ID: len(candidates) + 1, Source: source, Finding: finding},
		)
	}

	return candidates
}

func validateGroundedFindingsForSynthesis(
	ctx context.Context,
	findings []domain.Finding,
	grounding synthesisGroundingContext,
	fileCorpus string,
	minImportance int,
) []domain.Finding {
	fileRaw := make([]domain.Finding, 0)
	metadataRaw := make([]domain.Finding, 0)

	for _, finding := range findings {
		switch finding.EffectiveSurface() {
		case domain.FindingFile:
			fileRaw = append(fileRaw, finding)
		case domain.FindingPullRequestTitle,
			domain.FindingPullRequestDescription,
			domain.FindingCommitMessage:
			metadataRaw = append(metadataRaw, finding)
		case domain.FindingPullRequest:
		}
	}

	validated := make([]domain.Finding, 0, len(fileRaw)+len(metadataRaw))
	emptyMetadata := make(map[domain.FindingTarget]diff.MetadataSource)
	validated = appendGroundedSurface(
		ctx,
		validated,
		fileRaw,
		grounding.fileIndex,
		emptyMetadata,
		fileCorpus,
		minImportance,
	)

	return appendGroundedSurface(
		ctx,
		validated,
		metadataRaw,
		grounding.fileIndex,
		grounding.metadataIndex,
		grounding.metadataCorpus,
		minImportance,
	)
}

func appendGroundedSurface(
	ctx context.Context,
	target []domain.Finding,
	raw []domain.Finding,
	fileIndex map[string]diff.FileContext,
	metadataIndex map[domain.FindingTarget]diff.MetadataSource,
	corpus string,
	minImportance int,
) []domain.Finding {
	for _, finding := range GroundedFindings(ctx, raw, fileIndex, metadataIndex, corpus) {
		if (minImportance <= 0 || finding.Importance >= minImportance) &&
			finding.Validate() == nil &&
			isAnchored(finding, fileIndex, metadataIndex) {
			target = append(target, finding)
		}
	}

	return target
}

func collectPriorPRFindings(prior []domain.Finding) []priorPRFindingEntry {
	entries := make([]priorPRFindingEntry, 0, len(prior))
	seen := make(map[string]struct{}, len(prior))

	for _, finding := range prior {
		normalized := normalizeFinding(finding)
		if normalized.EffectiveSurface() != domain.FindingPullRequest ||
			normalized.Validate() != nil {
			continue
		}

		findingID := prFindingID(normalized)
		if _, duplicate := seen[findingID]; duplicate {
			continue
		}

		seen[findingID] = struct{}{}
		entries = append(entries, priorPRFindingEntry{ID: findingID, Finding: normalized})
	}

	return entries
}

func prFindingID(finding domain.Finding) string {
	var buffer bytes.Buffer

	for _, field := range []string{
		string(finding.EffectiveSurface()),
		strings.TrimSpace(string(finding.RuleID)),
		normalizeSpacesLower(finding.Title),
		normalizeSpaces(finding.Evidence),
	} {
		fmt.Fprintf(&buffer, "%08x%s", len(field), field)
	}

	sum := sha256.Sum256(buffer.Bytes())

	return prFindingIDPrefix + hex.EncodeToString(sum[:])[:prFindingIDHexLength]
}

func normalizeSpaces(value string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(value)), " ")
}

func normalizeSpacesLower(value string) string {
	return strings.ToLower(normalizeSpaces(value))
}

func buildSynthesisPrompt(
	ctx context.Context,
	model HumanReviewModel,
	input synthesisPromptInput,
	evidence []inspectionEvidenceEntry,
	maxPromptBytes int,
) (string, error) {
	state := promptBudgetState{
		commitBodies:     len(input.prComments),
		guidanceBytes:    0,
		descriptionBytes: min(len(input.manifest.PullRequest.Body), maxOrientDescriptionBytes),
		disputesBytes:    len(input.disputes),
		disputesTrimmed:  false,
		evidence:         slices.Clone(evidence),
	}

	return fitPromptToBudget(
		&state,
		maxPromptBytes,
		true,
		func() (string, int, error) {
			prompt, err := renderSynthesisPrompt(input, state)
			if err != nil {
				return "", 0, err
			}

			size, err := measureStageRequestBytes(
				ctx,
				model,
				prompt,
				"synthesis",
				HumanReviewSizer.SynthesisRequestBytes,
			)

			return prompt, size, err
		},
	)
}

func renderSynthesisPrompt(input synthesisPromptInput, state promptBudgetState) (string, error) {
	var body strings.Builder

	body.WriteString(formatPullRequestHeader(input.manifest, state.descriptionBytes))
	writeSynthesisPlanSection(&body, input.plan)
	writeSynthesisCoverageBreakdown(&body, input.manifest, input.plan, input.areaResults)
	writeSynthesisAreaResults(&body, input.plan, input.areaResults)
	writeSynthesisCandidates(&body, input.candidates)
	writeSynthesisPriorPRFindings(&body, input.priorPRFindings)

	if state.commitBodies > 0 && strings.TrimSpace(input.prComments) != "" {
		body.WriteString("\nRecent top-level pull request comments:\n")
		body.WriteString(truncateWithNotice(input.prComments, state.commitBodies) + "\n")
	}

	if len(state.evidence) > 0 {
		body.WriteString("\nStage 3 verification evidence:\n")
		body.WriteString(formatEvidenceEntries(state.evidence))
	}

	var data reviewrules.PromptData

	data.Disputes = formatDisputesForPrompt(
		input.disputes,
		state.disputesBytes,
		state.disputesTrimmed,
		input.policy,
	)
	data.SummarySentences = positiveOrDefault(
		input.policy.Limits().SummarySentences,
		defaultSummarySentences,
	)
	data.Input = formatSynthesisTurnNotice(input.remainingRequests, input.finalTurn) + "\n" +
		input.policy.WrapUntrusted(input.policy.EscapeUntrusted(body.String()))

	return renderPrompt(input.policy, "synthesis.input", data)
}

func formatSynthesisTurnNotice(remainingRequests int, finalTurn bool) string {
	if finalTurn {
		return "Final synthesis turn: do not request further inspections. " +
			"Return the complete SynthesisResult with an empty inspection_requests array."
	}

	return fmt.Sprintf("Remaining synthesis verification requests: %d.", remainingRequests)
}

func writeSynthesisPlanSection(body *strings.Builder, plan domain.ReviewPlan) {
	body.WriteString("\nPull request thesis:\n" + strings.TrimSpace(plan.Thesis) + "\n")
	if len(plan.CrossCuttingRisks) == 0 {
		return
	}

	body.WriteString("\nCross-cutting risks:\n")

	for _, risk := range plan.CrossCuttingRisks {
		body.WriteString("- " + strings.TrimSpace(risk) + "\n")
	}
}

func writeSynthesisCoverageBreakdown(
	body *strings.Builder,
	manifest diff.Manifest,
	plan domain.ReviewPlan,
	areaResults []domain.AreaResult,
) {
	inspected := collectAllInspectedPaths(areaResults)
	skimLines := formatPriorityAreaLines(plan.Areas, domain.AreaPrioritySkim)
	skipLines := formatSkippedBreakdownLines(manifest, plan.Areas)

	body.WriteString("\nReview coverage breakdown:\n")
	fmt.Fprintf(body, "- Directly inspected files (%d): ", len(inspected))

	if len(inspected) == 0 {
		body.WriteString("none\n")
	} else {
		body.WriteString(strings.Join(inspected, ", ") + "\n")
	}

	body.WriteString("- Skimmed areas and files:\n")
	writeBulletLinesOrNone(body, skimLines)
	body.WriteString("- Skipped areas and files:\n")
	writeBulletLinesOrNone(body, skipLines)
}

func collectAllInspectedPaths(areaResults []domain.AreaResult) []string {
	unique := make(map[string]struct{})

	for _, result := range areaResults {
		for _, filePath := range result.FilesInspected {
			addNormalizedPath(unique, filePath)
		}
	}

	return sortedInspectedPaths(nil, unique)
}

func formatPriorityAreaLines(areas []domain.ReviewArea, priority domain.AreaPriority) []string {
	lines := make([]string, 0)

	for _, area := range areas {
		if area.Priority != priority {
			continue
		}

		files := slices.Clone(area.Files)
		slices.Sort(files)

		line := fmt.Sprintf(
			"%s (%s): %s",
			strings.TrimSpace(area.ID),
			strings.TrimSpace(area.Title),
			strings.Join(files, ", "),
		)
		if rationale := strings.TrimSpace(area.Rationale); rationale != "" {
			line += " | rationale: " + rationale
		}

		lines = append(lines, line)
	}

	return lines
}

func formatSkippedBreakdownLines(manifest diff.Manifest, areas []domain.ReviewArea) []string {
	lines := formatPriorityAreaLines(areas, domain.AreaPrioritySkip)
	plannedSkipped := make(map[string]struct{})

	for _, area := range areas {
		if area.Priority != domain.AreaPrioritySkip {
			continue
		}

		for _, filePath := range area.Files {
			addNormalizedPath(plannedSkipped, filePath)
		}
	}

	for _, file := range manifest.Files {
		if !file.AutoSkip {
			continue
		}

		normalizedPath := file.Path
		if cleanPath, err := marker.NormalizePath(file.Path); err == nil {
			normalizedPath = cleanPath
		}

		if _, listed := plannedSkipped[normalizedPath]; listed {
			continue
		}

		line := normalizedPath + " (auto-skipped)"
		if reason := strings.TrimSpace(file.AutoSkipReason); reason != "" {
			line += ": " + reason
		}

		lines = append(lines, line)
	}

	return lines
}

func writeBulletLinesOrNone(body *strings.Builder, lines []string) {
	if len(lines) == 0 {
		body.WriteString("  - none\n")

		return
	}

	for _, line := range lines {
		body.WriteString("  - " + line + "\n")
	}
}

func writeSynthesisAreaResults(
	body *strings.Builder,
	plan domain.ReviewPlan,
	areaResults []domain.AreaResult,
) {
	body.WriteString("\nArea review results:\n")
	if len(areaResults) == 0 {
		body.WriteString("(none)\n")

		return
	}

	areaMeta := make(map[string]domain.ReviewArea, len(plan.Areas))
	for _, area := range plan.Areas {
		areaMeta[area.ID] = area
	}

	for _, result := range areaResults {
		header := "- Area " + strings.TrimSpace(result.AreaID)
		if area, found := areaMeta[result.AreaID]; found {
			header += fmt.Sprintf(
				" (%s, priority=%s)",
				strings.TrimSpace(area.Title),
				area.Priority,
			)
		}

		body.WriteString(header + "\n")
		body.WriteString("  Summary: " + strings.TrimSpace(result.Summary) + "\n")

		inspected := sortedInspectedPaths(result.FilesInspected, nil)
		if len(inspected) == 0 {
			body.WriteString("  Files inspected: none\n")
		} else {
			body.WriteString("  Files inspected: " + strings.Join(inspected, ", ") + "\n")
		}

		if len(result.CrossAreaNotes) > 0 {
			body.WriteString("  Cross-area notes:\n")

			for _, note := range result.CrossAreaNotes {
				body.WriteString("    - " + strings.TrimSpace(note) + "\n")
			}
		}
	}
}

func writeSynthesisCandidates(body *strings.Builder, candidates []synthesisCandidate) {
	body.WriteString("\nNumbered candidate findings:\n")
	if len(candidates) == 0 {
		body.WriteString("(none)\n")

		return
	}

	for _, candidate := range candidates {
		finding := candidate.Finding
		fmt.Fprintf(
			body,
			"%d. [%s] surface=%s | rule_id=%s | importance=%d",
			candidate.ID,
			candidate.Source,
			finding.EffectiveSurface(),
			finding.RuleID,
			finding.Importance,
		)

		switch {
		case finding.Path != "":
			fmt.Fprintf(
				body,
				" | location=%s:%d-%d",
				finding.Path,
				finding.StartLine,
				finding.EndLine,
			)
		case finding.CommitSHA != "":
			fmt.Fprintf(
				body,
				" | commit=%s lines=%d-%d",
				finding.CommitSHA,
				finding.StartLine,
				finding.EndLine,
			)
		case finding.StartLine > 0:
			fmt.Fprintf(body, " | lines=%d-%d", finding.StartLine, finding.EndLine)
		}

		body.WriteString("\n   Title: " + finding.Title + "\n")
		body.WriteString("   Body: " + finding.Body + "\n")

		if claim := strings.TrimSpace(finding.Claim); claim != "" {
			body.WriteString("   Claim: " + claim + "\n")
		}

		if evidence := strings.TrimSpace(finding.Evidence); evidence != "" {
			body.WriteString("   Evidence: " + evidence + "\n")
		}
	}
}

func writeSynthesisPriorPRFindings(body *strings.Builder, entries []priorPRFindingEntry) {
	body.WriteString("\nPrior open pull_request findings:\n")
	if len(entries) == 0 {
		body.WriteString("(none)\n")

		return
	}

	for _, entry := range entries {
		finding := entry.Finding
		fmt.Fprintf(
			body,
			"- finding_id=%s | rule_id=%s | importance=%d\n",
			entry.ID,
			finding.RuleID,
			finding.Importance,
		)
		body.WriteString("  Title: " + finding.Title + "\n")
		body.WriteString("  Body: " + finding.Body + "\n")

		if claim := strings.TrimSpace(finding.Claim); claim != "" {
			body.WriteString("  Claim: " + claim + "\n")
		}

		body.WriteString("  Evidence: " + strings.TrimSpace(finding.Evidence) + "\n")
	}
}

func formatSynthesisPRComments(
	comments []githubapp.IssueComment,
	botLogin string,
	budget int,
) string {
	if len(comments) == 0 || budget <= 0 {
		return ""
	}

	replies := make([]domain.ReviewComment, 0, len(comments))
	for _, comment := range comments {
		replies = append(
			replies,
			domain.ReviewComment{
				DatabaseID: comment.ID,
				Author:     comment.Author,
				Body:       comment.Body,
				Path:       "",
				StartLine:  0,
				EndLine:    0,
			},
		)
	}

	lines, omitted := FormatReplies(replies, botLogin, budget)
	if len(lines) == 0 {
		return ""
	}

	var builder strings.Builder
	if omitted > 0 {
		fmt.Fprintf(&builder, "%d older comments omitted.\n", omitted)
	}

	builder.WriteString(strings.Join(lines, "\n"))

	return builder.String()
}

func (session *synthesisSession) finalize(
	ctx context.Context,
	result domain.SynthesisResult,
) (synthesizedOutcome, error) {
	var empty synthesizedOutcome

	if err := result.Validate(); err != nil {
		logger := gklog.L(ctx)
		logger.WarnContext(ctx, "Stage 3 synthesis returned an invalid result", "err", err)

		return empty, fmt.Errorf("%w: %w", errSynthesisResultInvalid, err)
	}

	fileFindings, metadataFindings := selectKeptSynthesisCandidates(
		ctx,
		result.KeepCandidateIDs,
		session.input.candidates,
	)
	inspectedCorpus := buildSuccessfulInspectionCorpus(session.tracker)
	fileCorpus := combineEvidenceCorpora(session.grounding.diffCorpus, inspectedCorpus)
	nonDiffPRCorpus := combineEvidenceCorpora(session.grounding.prTextCorpus, inspectedCorpus)

	extraFindings := make([]domain.Finding, 0, len(result.MergedFindings)+len(result.NewFindings))
	extraFindings = append(extraFindings, result.MergedFindings...)
	extraFindings = append(extraFindings, result.NewFindings...)

	extraFiles, extraMetadata, extraPR := classifyAndValidateSynthesisFindings(
		ctx,
		extraFindings,
		session.grounding,
		fileCorpus,
		session.grounding.diffCorpus,
		nonDiffPRCorpus,
		session.minImportance,
	)
	fileFindings = append(fileFindings, extraFiles...)
	metadataFindings = append(metadataFindings, extraMetadata...)

	retainedPR := reconcilePriorPRFindings(
		session.input.priorPRFindings,
		result.PRFindingAssessments,
	)
	prFindings := make([]domain.Finding, 0, len(extraPR)+len(retainedPR))
	prFindings = append(prFindings, extraPR...)
	prFindings = append(prFindings, retainedPR...)

	summaryReport, err := finalizeSynthesisReport(result.Summary, session.policy)
	if err != nil {
		return empty, err
	}

	return synthesizedOutcome{
		Findings: finalizeSynthesisFileFindings(ctx, fileFindings, session.disputes),
		MetadataFindings: dedupeFindingsBy(
			metadataFindings,
			func(left domain.Finding, right domain.Finding) bool {
				return metadataFindingKey(left) == metadataFindingKey(right) ||
					sameMetadataDefect(left, right)
			},
		),
		PRFindings: dedupeFindingsBy(prFindings, samePRFinding),
		Summary:    summaryReport,
		ScopeNote:  sanitizeReportProse(result.ScopeNote),
		Models:     session.models.names,
		Requests:   session.requestCount,
	}, nil
}

func selectKeptSynthesisCandidates(
	ctx context.Context,
	keepIDs []int,
	candidates []synthesisCandidate,
) ([]domain.Finding, []domain.Finding) {
	byID := make(map[int]domain.Finding, len(candidates))
	for _, candidate := range candidates {
		byID[candidate.ID] = candidate.Finding
	}

	fileFindings := make([]domain.Finding, 0)
	metadataFindings := make([]domain.Finding, 0)

	for _, candidateID := range keepIDs {
		finding, found := byID[candidateID]
		if !found {
			gklog.L(ctx).WarnContext(
				ctx,
				"Stage 3 synthesis referenced an unknown candidate identifier",
				slog.Int("candidate_id", candidateID),
			)

			continue
		}

		if finding.EffectiveSurface() == domain.FindingFile {
			fileFindings = append(fileFindings, finding)
		} else {
			metadataFindings = append(metadataFindings, finding)
		}
	}

	return fileFindings, metadataFindings
}

func classifyAndValidateSynthesisFindings(
	ctx context.Context,
	findings []domain.Finding,
	grounding synthesisGroundingContext,
	fileCorpus string,
	prDiffCorpus string,
	prNonDiffCorpus string,
	minImportance int,
) ([]domain.Finding, []domain.Finding, []domain.Finding) {
	fileRaw := make([]domain.Finding, 0)
	metadataRaw := make([]domain.Finding, 0)
	prFindings := make([]domain.Finding, 0)

	for _, finding := range findings {
		switch finding.EffectiveSurface() {
		case domain.FindingFile:
			fileRaw = append(fileRaw, finding)
		case domain.FindingPullRequestTitle,
			domain.FindingPullRequestDescription,
			domain.FindingCommitMessage:
			metadataRaw = append(metadataRaw, finding)
		case domain.FindingPullRequest:
			if validated, valid := validatePullRequestFinding(
				ctx,
				finding,
				prDiffCorpus,
				prNonDiffCorpus,
				minImportance,
			); valid {
				prFindings = append(prFindings, validated)
			}
		}
	}

	emptyMetadata := make(map[domain.FindingTarget]diff.MetadataSource)
	validatedFiles := appendGroundedSurface(
		ctx,
		nil,
		fileRaw,
		grounding.fileIndex,
		emptyMetadata,
		fileCorpus,
		minImportance,
	)
	validatedMetadata := appendGroundedSurface(
		ctx,
		nil,
		metadataRaw,
		grounding.fileIndex,
		grounding.metadataIndex,
		grounding.metadataCorpus,
		minImportance,
	)

	return validatedFiles, validatedMetadata, prFindings
}

func validatePullRequestFinding(
	ctx context.Context,
	finding domain.Finding,
	diffCorpus string,
	nonDiffCorpus string,
	minImportance int,
) (domain.Finding, bool) {
	var empty domain.Finding

	sanitized := normalizeFinding(finding)
	if sanitized.EffectiveSurface() != domain.FindingPullRequest ||
		(minImportance > 0 && sanitized.Importance < minImportance) {
		return empty, false
	}

	if err := sanitized.Validate(); err != nil {
		gklog.L(ctx).WarnContext(
			ctx,
			"Pull request finding discarded during synthesis validation",
			slog.String("title", sanitized.Title),
			slog.String("err", err.Error()),
		)

		return empty, false
	}

	if !matchesDiffLine(diffCorpus, sanitized.Evidence) &&
		!matchesFileLine(nonDiffCorpus, sanitized.Evidence) {
		gklog.L(ctx).WarnContext(
			ctx,
			"Pull request finding discarded because evidence is not grounded in manifest or snapshot reads",
			slog.String("title", sanitized.Title),
			slog.String("evidence", sanitized.Evidence),
		)

		return empty, false
	}

	return sanitized, true
}

func buildSuccessfulInspectionCorpus(tracker *inspectionTracker) string {
	if tracker == nil || len(tracker.evidence) == 0 {
		return ""
	}

	parts := make([]string, 0, len(tracker.evidence))
	for _, entry := range tracker.evidence {
		if strings.HasPrefix(entry.text, entry.summary+" unavailable:") {
			continue
		}

		body := entry.text
		if _, content, found := strings.Cut(entry.text, "\nContent:\n"); found {
			body = content
		}

		if strings.TrimSpace(body) != "" {
			parts = append(parts, body)
		}
	}

	return strings.Join(parts, "\n")
}

func combineEvidenceCorpora(parts ...string) string {
	nonEmpty := make([]string, 0, len(parts))
	for _, part := range parts {
		if strings.TrimSpace(part) != "" {
			nonEmpty = append(nonEmpty, part)
		}
	}

	return strings.Join(nonEmpty, "\n")
}

func reconcilePriorPRFindings(
	priorEntries []priorPRFindingEntry,
	assessments []domain.PullRequestFindingAssessment,
) []domain.Finding {
	if len(priorEntries) == 0 {
		return nil
	}

	byID := make(map[string]domain.PullRequestFindingAssessment, len(assessments))
	for _, assessment := range assessments {
		byID[strings.TrimSpace(assessment.FindingID)] = assessment
	}

	retained := make([]domain.Finding, 0, len(priorEntries))
	for _, entry := range priorEntries {
		assessment, found := byID[entry.ID]
		if found && assessment.Resolution == domain.ResolutionResolved {
			continue
		}

		retained = append(retained, entry.Finding)
	}

	return retained
}

func finalizeSynthesisFileFindings(
	ctx context.Context,
	findings []domain.Finding,
	disputes disputeContext,
) []domain.Finding {
	if len(findings) == 0 {
		return nil
	}

	unanswered := make([]domain.Finding, 0, len(findings))

	for _, finding := range findings {
		if match, answered := disputes.answered(finding); answered {
			logSuppressed(ctx, layerOpenThreads, finding, match)

			continue
		}

		unanswered = append(unanswered, finding)
	}

	collapsed := collapseChunkCandidates(ctx, unanswered)
	sortFindings(collapsed)

	return collapsed
}

func dedupeFindingsBy(
	findings []domain.Finding,
	same func(domain.Finding, domain.Finding) bool,
) []domain.Finding {
	if len(findings) == 0 {
		return nil
	}

	deduped := make([]domain.Finding, 0, len(findings))

	for _, candidate := range findings {
		matchedIndex := slices.IndexFunc(
			deduped,
			func(existing domain.Finding) bool { return same(existing, candidate) },
		)
		if matchedIndex < 0 {
			deduped = append(deduped, candidate)

			continue
		}

		if candidate.Importance > deduped[matchedIndex].Importance {
			deduped[matchedIndex] = candidate
		}
	}

	sortFindings(deduped)

	return deduped
}

func samePRFinding(left domain.Finding, right domain.Finding) bool {
	if prFindingID(left) == prFindingID(right) {
		return true
	}

	if samePRRuleFinding(left, right) {
		return true
	}

	return normalizeSpacesLower(left.Title) == normalizeSpacesLower(right.Title) &&
		normalizeSpacesLower(left.Body) == normalizeSpacesLower(right.Body)
}

func samePRRuleFinding(left domain.Finding, right domain.Finding) bool {
	if left.RuleID != right.RuleID {
		return false
	}

	leftClaim, leftErr := marker.ClaimTextKey(left.Claim)
	rightClaim, rightErr := marker.ClaimTextKey(right.Claim)
	if leftErr == nil && rightErr == nil {
		return leftClaim == rightClaim
	}

	leftEvidence := normalizeSpaces(left.Evidence)

	return leftEvidence != "" && leftEvidence == normalizeSpaces(right.Evidence)
}

func finalizeSynthesisReport(rawSummary string, policy reviewrules.Policy) (Report, error) {
	sanitized := SanitizeReport(Report{Summary: rawSummary}, policy.Limits())
	if sanitized.Validate() == nil {
		return sanitized, nil
	}

	fallback, err := fallbackReport()
	if err != nil {
		return Report{Summary: ""}, err
	}

	return SanitizeReport(fallback, policy.Limits()), nil
}
