# Human-Style Pull Request Review Implementation Plan

> Use `subagent-driven-development` or `executing-plans` to implement the plan task by task. Track steps with checkbox syntax (`- [ ]`).

**Goal:** Replace exhaustive line-coverage gates and blind byte chunking with a hybrid human-style review workflow (Orient and Triage, Pull-Based Area Agents plus Dedicated Prose Audit, and Holistic Synthesis) that reviews both small and 100 to 500+ file pull requests with cross-file intent understanding and never withholds approval over unrecognized or skimmed files.

**Architecture:** The collector reads a lightweight change manifest and commit history directly from the local `go-git` snapshot cache. Small pull requests take a unified single-pass fast path, while medium and massive pull requests run Stage 1 orientation and triage to produce a shared pull request thesis and prioritized feature areas, Stage 2 parallel pull-based area agents (technical rules only) alongside a deterministic prose audit (33 prose rules only), and Stage 3 holistic synthesis before posting finalized inline comments and one clear verdict. All model interactions use structured JSON over the existing seven-provider client (`internal/openai`) with `v2` durable checkpoints in the top-level GitHub comment.

**Tech Stack:** Go 1.27, `go-git/v5`, `go-udiff`, `go-enry/v2`, existing `internal/openai` multi-provider client (Gemini, OpenAI, OpenRouter, `clyde`), configurable JSON policy and templates under `config/`, and real temporary Git repositories for integration tests.

**Spec:** [Human-style pull request review design](../specs/2026-12-09-human-style-review-design.md)

## Global Constraints

- Keep the existing Go toolchain, `make check` quality gates, and real temporary Git repository tests (avoid mock soup for Git or diff pipelines).
- Keep all prompt templates, rule catalogs, and numeric budgets configurable in `config/review-prompts.json`, `config/review-rules.json`, and `config/review-service.json`.
- Keep every provider request within `REVIEW_MAX_PROMPT_BYTES` (262,144 bytes) that `RequestSizer` measures, and keep top-level GitHub comment markers within GitHub's 65,536-character limit.
- Use structured JSON envelopes over `internal/openai` so all seven configured providers (`gemini_4_hydrogen`, `openai_goodkind_io`, `openai_goodkindalex`, `gemini_38`, `gemini`, `openrouter`, and `clyde` with `omit_text_format: true`) work uniformly without provider-specific native tool calling.
- Preserve untrusted-input wrapping (`<<<UNTRUSTED_INPUT>>>`) and SSRF protections (`inspection_url.go`) on every snapshot read and URL fetch.
- Do not require a `git` executable in the production container image.
- Accept and ignore `REVIEW_MAX_FILES`, `REVIEW_MAX_CHUNKS`, and `domain.ReviewSettings.{MaxFiles,MaxChunks}` during rollout so existing `runtime.json` and Cloudflare Worker payloads decode without errors.
- Follow the repository's plain-English writing rules in all prompts, templates, docs, and comments.

## Review Focus

- A follow-up commit reverts lines from an earlier commit in the same pull request so `last_reviewed..head` differs from `merge_base..head`: `read_diff`, inlined diffs, and `GroundedFindings` must anchor strictly against `merge_base..head` coordinates so GitHub accepts every inline comment (verified in Task 3 and Task 7).
- A pull request exceeds GitHub's 250-commit REST cap or 300-file REST compare cap: local `go-git` snapshot diff and commit walk must succeed without failing on REST counts (verified in Task 3).
- Stage 1 triage marks every changed source file `skip` or omits a real source file: deterministic plan validation must promote the highest-churn source directory to `deep` and route omitted non-skipped files into a fallback `skim` area so real code cannot skip review silently (verified in Task 6).
- A pull request changes only `.go-mk-applied-notices` alongside Go code, or changes binary and lockfiles alongside source: the reviewer must approve when clean and must never emit `approval-withheld`, `declined`, or `action_required` (verified in Task 8 and Task 9).
- A massive pull request accumulates large Stage 2 summaries and candidate findings across 12 areas: `v2` comment checkpoint encoding must compact payloads deterministically to stay below GitHub's 65,536-character comment limit without corrupting state (verified in Task 5).

## Pull Request Stack Boundaries

This work spans four dependent pull request layers managed with `gh-stack`. Create each stack branch in order before implementing its tasks so every layer stays focused, compiles cleanly, and passes `make check` and `go test ./...` against its parent.

The table maps each pull request layer to its parent branch, tasks, and verification gate.

Stack layers:

| Layer | Branch | Parent | Assigned tasks | Verification |
| --- | --- | --- | --- | --- |
| 1 | `human-review/foundation` | `main` | Tasks 1, 2, 3 | `go test ./internal/domain ./internal/config ./internal/reviewrules ./internal/githubapp ./internal/diff ./internal/review` and `make check` |
| 2 | `human-review/model-client` | `human-review/foundation` | Tasks 4, 5 | `go test ./internal/openai ./internal/marker` and `make check` |
| 3 | `human-review/pipeline` | `human-review/model-client` | Tasks 6, 7, 8, 9 | `go test ./...` and `make check` |
| 4 | `human-review/cleanup-and-docs` | `human-review/pipeline` | Task 10 | `go test ./...` and `make check` |

Tack does not have a project for `pr-review-agent`; track progress through these four stack pull requests and the task checkboxes below.

## File Structure

- `internal/domain/review.go`: Add `FindingPullRequest` surface and update `Finding.Validate()` for pull-request-level findings.
- `internal/domain/human_review.go` (new): Define `AreaPriority`, `ReviewArea`, `ReviewPlan`, `AreaResult`, `SynthesisDecision`, `SynthesisResult`, and `PullRequestFindingAssessment`.
- `internal/config/config.go`: Keep `REVIEW_MAX_FILES` and `REVIEW_MAX_CHUNKS` accepted as deprecated ignored fields.
- `config/review-service.json` and `internal/reviewrules/settings.go`: Add `human_review` tuning settings (`small_pr_max_files`, `small_pr_max_diff_bytes`, `max_deep_areas`, `max_skim_areas`, `inline_area_diff_bytes`, `max_deep_turns`, `max_skim_turns`, `max_area_evidence_bytes`, `max_orient_turns`, `max_orient_requests`, `max_synthesis_requests`).
- `config/review-rules.json` and `internal/reviewrules/catalog.go`: Remove `necessary_coverage`, split `preamble` into `technical_preamble` and `prose_preamble`, and expose `TechnicalPrompt`, `ProsePrompt`, `TechnicalIDs`, and `ProseIDs`.
- `config/review-prompts.json`: Add prompt templates for orientation, area agents, prose audit, and holistic synthesis.
- `internal/githubapp/repository_compare.go`, `internal/githubapp/repository_history.go`, and `internal/diff/manifest.go` (new): Build local `go-git` change manifests (`merge_base..head` plus `in_delta` from `last_reviewed..head`), bounded local commit walks (up to 500 commits), per-file symbol outlines, and lazy `ReadDiff` formatting.
- `internal/review/inspection.go` and `internal/review/policy.go`: Add `InspectionReadDiff` (`read_diff`) and `ref` (`head` or `base`) support on `InspectionReadFile`.
- `internal/openai/human_review_schema.go` (new) and `internal/openai/human_review_client.go` (new): Define JSON schemas and `Orient`, `ReviewArea`, `AuditProse`, and `Synthesize` client methods plus `RequestSizer` measurement on the existing seven-provider fallback client.
- `internal/marker/state_v2.go` (new): Encode and decode `v2` checkpoints (`ReviewPlan`, area progress, compressed `AreaResult` cache, and `PRFindings`) with GitHub comment-size budgeting and backward-compatible `v1` reading.
- `internal/review/orient.go` (new): Stage 1 orientation, optional inspection turns, deterministic plan validation, and small-PR fast-path detection.
- `internal/review/area_agent.go` (new): Stage 2 pull-based area loop with inline optimization, cross-turn context compaction, deterministic `files_inspected` tracking, and grounding validation.
- `internal/review/prose_audit.go` (new): Deterministic prose surface extraction (docs, templates, changed source comments, user-facing string literals, and PR metadata) and dedicated prose audit pass.
- `internal/review/synthesis.go` (new): Stage 3 holistic synthesis, optional 1-turn verification, cross-file intent check, candidate deduplication and filtering, `PRFindings` re-evaluation, and separate `scope_note` output.
- `internal/review/human_pipeline.go` (new), `internal/review/service.go`, `internal/review/decision.go`, `internal/review/inline_verdict.go`, `internal/review/summary_comment.go`: Wire hybrid pipeline, `v2` checkpoint resume, `PRFindings` verdict validation, and `scope_note` rendering.
- `internal/app/handler.go` and `internal/webhook/`: Trigger `PRFindings` re-evaluation on non-bot `issue_comment` events when a pull request has open `PRFindings`.
- `cmd/pragent-ops/prose-eval.go`: Invoke the dedicated prose audit pass against `testdata/prose-eval.json`.
- Cleanup in Layer 4: Remove obsolete preflight classification, omission voting, byte-chunk splitting, intra-file relationship pairing, and consolidation files and update `docs/acceptance.md` and `docs/operations.md`.

---

## Layer 1: Foundation (`human-review/foundation`)

### Task 1: Domain contracts, human-review settings, and config compatibility

**Files:**
- Modify: `internal/domain/review.go`
- Create: `internal/domain/human_review.go`
- Modify: `internal/config/config.go`
- Modify: `internal/reviewrules/settings.go`
- Modify: `internal/reviewrules/catalog.go`
- Modify: `config/review-service.json`
- Test: `internal/domain/human_review_test.go`, `internal/reviewrules/settings_test.go`

**Interfaces:**
- Produces:
  - `domain.FindingPullRequest FindingSurface = "pull_request"`
  - `domain.AreaPriority` (`AreaPriorityDeep`, `AreaPrioritySkim`, `AreaPrioritySkip`)
  - `domain.ReviewArea`, `domain.ReviewPlan`, `domain.AreaResult`, `domain.SynthesisResult`, `domain.PullRequestFindingAssessment` with `.Validate() error` methods
  - `reviewrules.HumanReviewSettings` accessible via `Policy.HumanReview() HumanReviewSettings`

- [ ] **Step 1: Add `FindingPullRequest` surface and validation in `internal/domain/review.go`**

Add `FindingPullRequest FindingSurface = "pull_request"` to the `FindingSurface` enum and update `ParseFindingSurface` and `Finding.Validate()`. For `FindingPullRequest`, require `Path == ""`, `CommitSHA == ""`, `StartLine == 0`, `EndLine == 0`, `CorrectionAction == CorrectionNone`, empty `Suggestion`, and non-empty `Title`, `Body`, `Evidence`, and `RuleID`.

- [ ] **Step 2: Create `internal/domain/human_review.go` with core pipeline types**

Define `AreaPriority` (`"deep"`, `"skim"`, `"skip"`), `ReviewArea` (`ID`, `Title`, `Priority`, `Files`, `FocusQuestions`, `Rationale`), `ReviewPlan` (`Thesis`, `CrossCuttingRisks`, `Areas`), `AreaResult` (`AreaID`, `Summary`, `Findings`, `CrossAreaNotes`, `FilesInspected`), `PullRequestFindingAssessment` (`FindingID`, `Resolution`, `Reason`), and `SynthesisResult` (`KeepCandidateIDs`, `MergedFindings`, `NewFindings`, `PRFindingAssessments`, `Summary`, `ScopeNote`). Implement `.Validate() error` on each type rejecting empty required fields, duplicate area IDs, or invalid priorities.

- [ ] **Step 3: Add `HumanReviewSettings` to `config/review-service.json` and `internal/reviewrules/settings.go`**

Add a `human_review` object in `config/review-service.json` with initial defaults:
`small_pr_max_files: 12`, `small_pr_max_diff_bytes: 40000`, `max_deep_areas: 8`, `max_skim_areas: 4`, `inline_area_diff_bytes: 32000`, `max_deep_turns: 6`, `max_skim_turns: 2`, `max_area_evidence_bytes: 160000`, `max_orient_turns: 2`, `max_orient_requests: 6`, `max_synthesis_requests: 4`.
Validate all fields are positive in `LoadPolicy` and expose `Policy.HumanReview() HumanReviewSettings`.

- [ ] **Step 4: Mark `REVIEW_MAX_FILES` and `REVIEW_MAX_CHUNKS` as accepted deprecated fields in `internal/config/config.go`**

Keep both keys in `runtimeConfigKeys` and on `domain.ReviewSettings` so existing `runtime.json` and signed Worker payloads decode cleanly without error, while documenting that the hybrid pipeline ignores file and chunk admission caps.

- [ ] **Step 5: Add unit tests for domain validation and settings loading**

In `internal/domain/human_review_test.go`, add `TestFindingPullRequestValidation` (accepts zero coordinates with verbatim evidence; rejects non-empty path, non-zero line, or replace suggestion) and `TestReviewPlanValidation` (rejects empty thesis, unknown priority, duplicate area ID). In `internal/reviewrules/settings_test.go`, add `TestLoadPolicyHumanReviewSettings` loading the repo `config/` directory and asserting every default matches `config/review-service.json`.

- [ ] **Step 6: Verify Task 1**

Run: `go test ./internal/domain ./internal/config ./internal/reviewrules`
Expected: PASS across all three packages.

- [ ] **Step 7: Commit Task 1**

```bash
git add internal/domain/review.go internal/domain/human_review.go internal/domain/human_review_test.go internal/config/config.go internal/reviewrules/settings.go internal/reviewrules/catalog.go internal/reviewrules/settings_test.go config/review-service.json
git commit -m "Add human-review domain types and service settings" -m "Co-authored-by: Gemini <gemini-code-assist@google.com>"
```

---

### Task 2: Split rule catalog by technical vs prose category and add stage prompt templates

**Files:**
- Modify: `config/review-rules.json`
- Modify: `internal/reviewrules/catalog.go`
- Modify: `config/review-prompts.json`
- Test: `internal/reviewrules/catalog_split_test.go`

**Interfaces:**
- Consumes: `reviewrules.Catalog`, `reviewrules.Policy`
- Produces:
  - `(catalog Catalog) TechnicalPrompt(importance Importance) (string, error)`
  - `(catalog Catalog) ProsePrompt(importance Importance) (string, error)`
  - `(catalog Catalog) TechnicalIDs() []ID`
  - `(catalog Catalog) ProseIDs() []ID`
  - Configured prompt templates: `orient.system`, `orient.input`, `area.system`, `area.input`, `prose.system`, `prose.input`, `synthesis.system`, `synthesis.input`

- [ ] **Step 1: Remove `necessary_coverage` and split preamble in `config/review-rules.json`**

Delete the `necessary_coverage` rule entry from `config/review-rules.json`. Keep `preamble` backward-compatible if any legacy caller reads it, and add `technical_preamble` (engineering correctness and evidence grounding only, without prose auditing instructions) and `prose_preamble` (prose review instructions for changed docs, comments, user-facing strings, templates, and metadata).

- [ ] **Step 2: Implement category-scoped prompt rendering and ID accessors in `internal/reviewrules/catalog.go`**

Add `TechnicalPreamble` and `ProsePreamble` to `catalogFile`. Implement `Catalog.TechnicalPrompt(importance)`, `Catalog.ProsePrompt(importance)`, `Catalog.TechnicalIDs()`, and `Catalog.ProseIDs()`. Validate in `validateCatalog` that every rule belongs to `"technical"` or `"prose"` and that both sets are non-empty.

- [ ] **Step 3: Add human-review stage templates to `config/review-prompts.json`**

Add concise, plain-English templates (following the repository's writing rules) for `orient.system`, `orient.input`, `area.system`, `area.input`, `prose.system`, `prose.input`, `synthesis.system`, and `synthesis.input`. Require all eight templates in `requirePolicyTemplates` inside `internal/reviewrules/catalog.go`.

- [ ] **Step 4: Add catalog split tests in `internal/reviewrules/catalog_split_test.go`**

Write `TestCatalogSplitsTechnicalAndProseRules`: load `config/review-rules.json` through `LoadPolicy`, assert `TechnicalIDs()` has 21 rules and omits `necessary_coverage`, assert `ProseIDs()` has 33 rules, assert `TechnicalPrompt(nil)` does not contain any prose rule ID or prose-auditing instruction, and assert `ProsePrompt(nil)` does not contain any technical rule ID.

- [ ] **Step 5: Verify Task 2**

Run: `go test ./internal/reviewrules ./internal/policytest`
Expected: PASS. Update any existing policy test expecting `necessary_coverage` or 55 rules.

- [ ] **Step 6: Commit Task 2**

```bash
git add config/review-rules.json config/review-prompts.json internal/reviewrules/catalog.go internal/reviewrules/catalog_split_test.go
git commit -m "Split technical and prose rule catalogs and add stage prompt templates" -m "Co-authored-by: Gemini <gemini-code-assist@google.com>"
```

---

### Task 3: Local snapshot manifest, bounded commit walk, symbol index, and `read_diff` tool

**Files:**
- Modify: `internal/githubapp/repository_compare.go`
- Modify: `internal/githubapp/repository_history.go`
- Modify: `internal/githubapp/inspection.go`
- Create: `internal/diff/manifest.go`
- Modify: `internal/review/inspection.go`
- Modify: `internal/review/policy.go`
- Test: `internal/diff/manifest_integration_test.go`, `internal/review/inspection_read_diff_test.go`

**Interfaces:**
- Consumes: `githubapp.Client` local snapshot cache (`repository_cache.go`), `diff.ChangedSourceRows`
- Produces:
  - `githubapp.SnapshotDiffSource` interface: `CompareTrees(ctx, installationID, repo, base, head) (Comparison, error)`, `ListLocalCommits(ctx, installationID, repo, base, head, limit int) ([]PullRequestCommit, error)`, `ReadFileAtRef(ctx, installationID, repo, path string, ref domain.HeadSHA) (FileContent, error)`
  - `diff.Manifest`, `diff.ManifestFile`, `diff.HunkSummary`, `diff.BuildManifest(ctx, source, ref, pullRequest, lastReviewed domain.HeadSHA, policy reviewrules.Policy) (diff.Manifest, error)`
  - `diff.ReadFileDiff(manifest diff.Manifest, path string, hunkIndex int, startLine int, endLine int) (string, []diff.ChangedRow, error)`
  - `review.InspectionReadDiff InspectionOperation = "read_diff"` and optional `Ref string` (`"head"` or `"base"`) on `review.InspectionRequest`

- [ ] **Step 1: Add bounded local commit walk and base-ref file read in `internal/githubapp/`**

In `internal/githubapp/repository_history.go`, add `ListLocalCommits(ctx, installationID, repo, base, head, limit)` walking `head` back to `merge_base` in the local `go-git` object store (default cap 500 commits), returning commits newest-first without calling GitHub REST `/pulls/{n}/commits` and without failing when a pull request exceeds 250 commits. In `internal/githubapp/inspection.go`, expose `ReadFileAtRef` supporting either `head` or `merge_base` from the pinned snapshot.

- [ ] **Step 2: Create `internal/diff/manifest.go` for lightweight change manifests and lazy diff rendering**

Implement `BuildManifest`:
1. Always compute the canonical pull request comparison (`merge_base..head`) from the local snapshot so every hunk and line coordinate matches GitHub's pull request diff.
2. When `lastReviewed != ""` and `lastReviewed` is an ancestor of `head`, compute the local tree diff `lastReviewed..head` solely to set `InDelta: true` on paths edited since the last review.
3. Populate each `ManifestFile` with `Path`, `PreviousPath`, `Status`, `Additions`, `Deletions`, `PatchBytes`, `InDelta`, `IsBinary`, `IsSubmodule`, `.gitattributes`, deterministic `AutoSkip` (binary, lockfiles, vendored, `linguist-generated=true`, generated header markers, respecting `linguist-generated=false` and `review_overrides`), and `Hunks []HunkSummary` (hunk index, header, line range, and changed top-level symbol names via `go/parser` for `.go` files and hunk context headers for other languages).
4. Load root `AGENTS.md` (falling back to `CLAUDE.md`) and `README.md` excerpts once into `Manifest.RepoGuidance`.
5. Implement `ReadFileDiff` returning formatted unified diff text plus exact `[]diff.ChangedRow` for anchoring.

- [ ] **Step 3: Add `read_diff` and `ref` support to `internal/review/inspection.go` and `internal/review/policy.go`**

Add `InspectionReadDiff InspectionOperation = "read_diff"` and `Ref string` (`""`, `"head"`, `"base"`) plus `HunkIndex int` on `InspectionRequest`. Validate `read_diff` targets against `Manifest` paths. When `read_diff` runs, invoke `diff.ReadFileDiff` and record the inspected path in the inspector's deterministic `InspectedDiffPaths() []string` tracker. When `read_file` specifies `Ref: "base"`, read from `Manifest.MergeBase`.

- [ ] **Step 4: Add real temporary Git repository integration tests**

In `internal/diff/manifest_integration_test.go`, create a real temporary Git repository using `internal/testgit` and add:
- `TestBuildManifestHandles350FilesAnd300Commits`: verify manifest builds cleanly with >300 changed files and >250 commits without error.
- `TestBuildManifestIncrementalRevertPreservesMergeBaseAnchors`: commit A adds a file, commit B (`last_reviewed`) modifies line 10, commit C (`head`) modifies line 10 back; verify `ReadFileDiff` serves `merge_base..head` coordinates and `InDelta` marks only files changed between B and C.
In `internal/review/inspection_read_diff_test.go`, add `TestInspectorReadDiffAndBaseReadFile` verifying `read_diff`, `read_file` at `base`, and deterministic `InspectedDiffPaths()`.

- [ ] **Step 5: Verify Layer 1**

Run: `go test ./internal/domain ./internal/config ./internal/reviewrules ./internal/githubapp ./internal/diff ./internal/review` and `make check`
Expected: PASS and clean quality checks.

- [ ] **Step 6: Commit Task 3**

```bash
git add internal/githubapp/repository_compare.go internal/githubapp/repository_history.go internal/githubapp/inspection.go internal/diff/manifest.go internal/diff/manifest_integration_test.go internal/review/inspection.go internal/review/policy.go internal/review/inspection_read_diff_test.go
git commit -m "Add local snapshot manifest, commit walk, and read_diff inspection tool" -m "Co-authored-by: Gemini <gemini-code-assist@google.com>"
```

---

## Layer 2: Model Client and Checkpoints (`human-review/model-client`)

### Task 4: Structured JSON schemas and multi-provider client methods for Orient, Area, Prose, and Synthesis

**Files:**
- Create: `internal/openai/human_review_schema.go`
- Create: `internal/openai/human_review_client.go`
- Modify: `internal/review/policy.go`
- Test: `internal/openai/human_review_client_test.go`

**Interfaces:**
- Consumes: `openai.Client.complete`, `reviewrules.Policy`, `domain.ReviewPlan`, `domain.AreaResult`, `domain.SynthesisResult`, `review.InspectionRequest`
- Produces:
  - `review.HumanReviewModel` interface:
    - `Orient(ctx context.Context, prompt string) (OrientCompletion, error)`
    - `ReviewArea(ctx context.Context, prompt string) (AreaCompletion, error)`
    - `AuditProse(ctx context.Context, prompt string) (ProseCompletion, error)`
    - `Synthesize(ctx context.Context, prompt string) (SynthesisCompletion, error)`
  - `review.HumanReviewSizer` interface measuring full provider request bytes for all four stages
  - `openai.Client` implementations of both interfaces

- [ ] **Step 1: Define structured JSON schemas in `internal/openai/human_review_schema.go`**

Build JSON schemas for:
1. `orient_result`: `{inspection_requests, plan: {thesis, cross_cutting_risks, areas}}` where `inspection_requests` allows `read_diff`, `read_file`, `search_repository`, `read_url`.
2. `area_result`: `{inspection_requests, summary, cross_area_notes, findings}` restricting `findings[].rule_id` strictly to `Catalog.TechnicalIDs()` and `surface` to `["file"]`.
3. `prose_result`: `{findings}` restricting `findings[].rule_id` strictly to `Catalog.ProseIDs()` and `surface` to `["file", "pull_request_title", "pull_request_description", "commit_message"]`.
4. `synthesis_result`: `{inspection_requests, keep_candidate_ids, merged_findings, new_findings, pr_finding_assessments, summary, scope_note}` permitting `surface` `"file"` or `"pull_request"` on `new_findings` and `merged_findings`.

- [ ] **Step 2: Implement `Orient`, `ReviewArea`, `AuditProse`, `Synthesize`, and sizing methods in `internal/openai/human_review_client.go`**

Route all four methods through the existing `Client.complete` fallback loop so Gemini, OpenAI, OpenRouter, and `clyde` (`omit_text_format: true` with `structured.output` JSON instructions) work identically. Validate decoded results inside the `accept` callback (applying configured rule importance and deduplication modes) before accepting a provider response. Implement `OrientRequestBytes`, `AreaRequestBytes`, `ProseRequestBytes`, and `SynthesisRequestBytes` using the same payload builder `Client.complete` submits.

- [ ] **Step 3: Add provider contract tests in `internal/openai/human_review_client_test.go`**

Add `TestHumanReviewClientAcrossDialects` exercising OpenAI Responses, Gemini, and `clyde` (`omit_text_format: true`) HTTP test servers for all four stages, asserting schema rule-ID separation (`Area` rejects prose rule IDs; `Prose` rejects technical rule IDs), fallback on malformed JSON, and accurate `RequestSizer` byte counts.

- [ ] **Step 4: Verify Task 4**

Run: `go test ./internal/openai`
Expected: PASS.

- [ ] **Step 5: Commit Task 4**

```bash
git add internal/openai/human_review_schema.go internal/openai/human_review_client.go internal/openai/human_review_client_test.go internal/review/policy.go
git commit -m "Add multi-provider structured client methods for hybrid review stages" -m "Co-authored-by: Gemini <gemini-code-assist@google.com>"
```

---

### Task 5: Versioned `v2` checkpoint markers and `PRFindings` persistence

**Files:**
- Create: `internal/marker/state_v2.go`
- Test: `internal/marker/state_v2_test.go`

**Interfaces:**
- Consumes: `domain.ReviewPlan`, `domain.AreaResult`, `domain.Finding`, `marker.State`
- Produces:
  - `marker.CheckpointV2` (`PolicyKey string`, `Plan *domain.ReviewPlan`, `PendingAreas []string`, `CompletedAreas []string`, `AreaResults map[string]domain.AreaResult`, `ProseCompleted bool`, `ProseFindings []domain.Finding`, `PRFindings []domain.Finding`)
  - `marker.EncodeCheckpointV2(checkpoint CheckpointV2, maxBytes int) (string, error)`
  - `marker.DecodeCheckpointV2(body string) (CheckpointV2, bool, error)`

- [ ] **Step 1: Implement `v2` compressed checkpoint codec in `internal/marker/state_v2.go`**

Encode `CheckpointV2` as gzipped base64url JSON inside `<!-- pr-review-agent:checkpoint:v2 <payload> -->`. Keep `DecodeState` (`v1`) intact so existing in-flight PR comments decode cleanly during rollout. Enforce an explicit `maxBytes` ceiling (default 28,000 bytes, leaving wide margin inside GitHub's 65,536-character comment limit alongside prose, details table, and metadata markers). If compressed payload exceeds `maxBytes`, deterministically trim non-essential text (`Rationale`, long `Summary` excerpts, and `CrossAreaNotes` beyond 512 bytes) while preserving `PendingAreas`, `CompletedAreas`, finding anchors/claims, and `PRFindings`.

- [ ] **Step 2: Add unit tests in `internal/marker/state_v2_test.go`**

Add `TestCheckpointV2RoundTripAndSizeBudget`: round-trip a `CheckpointV2` containing a 12-area `ReviewPlan`, 12 `AreaResult` entries, prose findings, and `PRFindings`; then construct an oversized 12-area payload (>200 KB uncompressed) and assert `EncodeCheckpointV2(cp, 28000)` succeeds, stays under 28,000 bytes, and preserves every pending/completed area ID and every finding.

- [ ] **Step 3: Verify Layer 2**

Run: `go test ./internal/openai ./internal/marker` and `make check`
Expected: PASS.

- [ ] **Step 4: Commit Task 5**

```bash
git add internal/marker/state_v2.go internal/marker/state_v2_test.go
git commit -m "Add v2 checkpoint codec with comment size budgeting" -m "Co-authored-by: Gemini <gemini-code-assist@google.com>"
```

---

## Layer 3: Hybrid Review Pipeline (`human-review/pipeline`)

### Task 6: Stage 1 Orient and Triage plus Small-PR fast path

**Files:**
- Create: `internal/review/orient.go`
- Test: `internal/review/orient_test.go`

**Interfaces:**
- Consumes: `diff.Manifest`, `review.HumanReviewModel`, `review.Inspector`, `reviewrules.HumanReviewSettings`
- Produces:
  - `isSmallPullRequest(manifest diff.Manifest, settings reviewrules.HumanReviewSettings) bool`
  - `orientPullRequest(ctx, model, inspector, manifest, disputes, policy, maxPromptBytes) (domain.ReviewPlan, []string, int, error)`
  - `normalizeReviewPlan(plan domain.ReviewPlan, manifest diff.Manifest, settings reviewrules.HumanReviewSettings) (domain.ReviewPlan, error)`
  - `reviewSmallPullRequest(ctx, model, inspector, manifest, disputes, policy, maxPromptBytes, minImportance) (smallPRResult, error)`

- [ ] **Step 1: Implement `isSmallPullRequest`, `orientPullRequest`, and `normalizeReviewPlan` in `internal/review/orient.go`**

Build the bounded Stage 1 prompt from `manifest` (title, description bounded to 16 KB, commit messages, directory-grouped file list with `+add/-del`, byte size, `in_delta`, and `auto_skip`, repo guidance loaded once, and open threads). Allow up to `MaxOrientTurns` (default 2) and `MaxOrientRequests` (default 6) snapshot reads before requiring a final `ReviewPlan`.
In `normalizeReviewPlan`:
1. Strip or reject any path not present in `manifest`.
2. Ensure deterministic `auto_skip` files default to `skip` unless Stage 1 explicitly promoted them.
3. Enforce the non-skip guardrail: if at least one non-`auto_skip` `in_delta` file exists and Stage 1 marked all of them `skip`, promote the highest-churn non-skipped directory into a `deep` area.
4. Assign any non-`auto_skip` `in_delta` file omitted from all areas into a fallback `skim` area.
5. Enforce `MaxDeepAreas` (8) and `MaxSkimAreas` (4) caps cleanly by demoting overflow areas to `skim` or `skip` with a clear rationale.

- [ ] **Step 2: Implement `reviewSmallPullRequest` in `internal/review/orient.go`**

When `isSmallPullRequest` returns true (non-`auto_skip` `in_delta` files `<= SmallPRMaxFiles` and total diff bytes `<= SmallPRMaxDiffBytes`), run one unified technical review pass containing full PR context, repo guidance, open threads, and inlined diffs of all non-skipped files (using `TechnicalPrompt` only), with pull-based `inspection_requests` (`read_file`, `search_repository`, `read_url`) up to `MaxDeepTurns`. Validate every returned finding through `GroundedFindings`.

- [ ] **Step 3: Add tests in `internal/review/orient_test.go`**

Add:
- `TestNormalizeReviewPlanPreventsSkippingAllSourceFiles` (all-skip model plan promotes highest-churn source files to `deep`).
- `TestNormalizeReviewPlanAssignsOmittedFilesToFallbackSkim` (omitted non-skipped file enters a fallback `skim` area; `.go-mk-applied-notices` marked `skip` stays `skip`).
- `TestOrientPullRequestSupportsBoundedInspectionTurns` (verifies Stage 1 executes 1 `read_file` turn and outputs a valid `ReviewPlan` within budget).

- [ ] **Step 4: Verify Task 6**

Run: `go test ./internal/review -run 'TestNormalizeReviewPlan|TestOrientPullRequest'`
Expected: PASS.

- [ ] **Step 5: Commit Task 6**

```bash
git add internal/review/orient.go internal/review/orient_test.go
git commit -m "Implement Stage 1 orientation triage and small-PR fast path" -m "Co-authored-by: Gemini <gemini-code-assist@google.com>"
```

---

### Task 7: Stage 2 Pull-Based Area Agents and Dedicated Prose Audit

**Files:**
- Create: `internal/review/area_agent.go`
- Create: `internal/review/prose_audit.go`
- Modify: `cmd/pragent-ops/prose-eval.go`
- Test: `internal/review/area_agent_test.go`, `internal/review/prose_audit_test.go`

**Interfaces:**
- Consumes: `diff.Manifest`, `diff.ReadFileDiff`, `domain.ReviewPlan`, `review.HumanReviewModel`, `review.Inspector`
- Produces:
  - `runAreaAgent(ctx, model, inspector, manifest, plan, area, disputes, policy, maxPromptBytes, minImportance) (domain.AreaResult, []string, int, error)`
  - `extractProseTargets(manifest diff.Manifest) proseAuditInputs`
  - `runProseAudit(ctx, model, manifest, thesis string, disputes string, policy reviewrules.Policy, maxPromptBytes int, minImportance int) ([]domain.Finding, []string, int, error)`

- [ ] **Step 1: Implement pull-based area loop in `internal/review/area_agent.go`**

Build a stable prompt prefix containing `TechnicalPrompt` (never the prose catalog), `plan.Thesis`, `plan.CrossCuttingRisks`, repo guidance digest, complete PR path list, area `FocusQuestions`, relevant open threads, and the area's file/hunk/symbol index.
- If the area's total diff bytes `<= InlineAreaDiffBytes` (32 KB), inline all area diffs and `ChangedSourceRows` on Turn 1 and mark those files in `filesInspected`.
- Otherwise, supply the hunk/symbol index on Turn 1 and loop up to `MaxDeepTurns` (`deep`) or `MaxSkimTurns` (`skim`) fulfilling `inspection_requests` (`read_diff`, `read_file`, `search_repository`, `read_url`) within `MaxAreaEvidenceBytes` (160 KB).
- Compact older tool outputs into one-line read receipts whenever the rendered request approaches `maxPromptBytes` (measured via `HumanReviewSizer`), and mark the final turn so the agent must finalize `AreaResult`.
- Record `FilesInspected` deterministically from inlined paths plus `inspector.InspectedDiffPaths()`.
- Validate every returned file finding with `GroundedFindings` against `merge_base..head` diff rows.

- [ ] **Step 2: Implement deterministic prose extraction and `runProseAudit` in `internal/review/prose_audit.go`**

Implement `extractProseTargets(manifest)`:
1. Always include changed PR metadata (`title`, `description`, and commits in the delta).
2. Always include non-`auto_skip` `in_delta` documentation and template files (`.md`, `.txt`, `.rst`, `.tmpl`, `docs/**`).
3. For non-`auto_skip` `in_delta` code files, scan added/modified diff lines to extract files that add or modify comment blocks or user-facing string/template literals (so pure logic edits without prose changes pay zero prose-audit cost).
Implement `runProseAudit` sending the extracted prose surfaces plus `thesis` under `ProsePrompt` (33 prose rules only), batching by `maxPromptBytes` if a massive PR edits many docs, and validating all findings with `GroundedFindings`.

- [ ] **Step 3: Update `cmd/pragent-ops/prose-eval.go` to invoke the dedicated prose audit pass**

Switch `evaluateProseCase` to call the dedicated prose audit prompt builder and `AuditProse` client method so `prose-eval` exercises the exact production prose path against `testdata/prose-eval.json`.

- [ ] **Step 4: Add tests in `internal/review/area_agent_test.go` and `internal/review/prose_audit_test.go`**

Add:
- `TestAreaAgentPullsDiffsAndCompactsAcrossTurns`: large area (>32 KB) pulls 2 hunks via `read_diff`, verifies a caller via `search_repository`, compacts context cleanly under budget, records `FilesInspected` deterministically, and rejects a hallucinated line number.
- `TestAreaAgentPromptExcludesProseCatalog`: asserts the prompt sent to `ReviewArea` contains technical rule IDs and zero prose rule IDs.
- `TestExtractProseTargetsDetectsDocsTemplatesCommentsAndStrings`: asserts deterministic detection excludes pure-logic Go diffs from prose audit and includes `.md`, `.tmpl`, changed Go comments, error strings, and PR metadata.

- [ ] **Step 5: Verify Task 7**

Run: `go test ./internal/review -run 'TestAreaAgent|TestExtractProseTargets|TestProseAudit'` and `go test ./cmd/pragent-ops`
Expected: PASS.

- [ ] **Step 6: Commit Task 7**

```bash
git add internal/review/area_agent.go internal/review/area_agent_test.go internal/review/prose_audit.go internal/review/prose_audit_test.go cmd/pragent-ops/prose-eval.go
git commit -m "Implement pull-based area agents and dedicated prose audit pass" -m "Co-authored-by: Gemini <gemini-code-assist@google.com>"
```

---

### Task 8: Stage 3 Holistic Synthesis, fallback `PRFindings`, and non-blocking verdict rules

**Files:**
- Create: `internal/review/synthesis.go`
- Modify: `internal/review/decision.go`
- Modify: `internal/review/inline_verdict.go`
- Modify: `internal/review/summary_comment.go`
- Modify: `config/templates/output.review.md.tmpl`
- Test: `internal/review/synthesis_test.go`

**Interfaces:**
- Consumes: `domain.ReviewPlan`, `[]domain.AreaResult`, `[]domain.Finding`, `[]githubapp.ReviewThread`, `review.HumanReviewModel`, `review.Inspector`
- Produces:
  - `synthesizeReview(ctx, model, inspector, manifest, plan, areaResults, proseFindings, priorPRFindings, threads, prComments, policy, maxPromptBytes, minImportance) (synthesizedOutcome, error)`
  - `Summary.PRFindings []domain.Finding` and `Summary.ScopeNote string`

- [ ] **Step 1: Implement `synthesizeReview` in `internal/review/synthesis.go`**

Pass Stage 1's `Thesis` and `CrossCuttingRisks`, all `AreaResult` summaries and `CrossAreaNotes`, deterministic `FilesInspected` / `skim` / `skip` lists, numbered candidate findings from Stage 2 and prose audit, prior open `PRFindings`, open/resolved bot threads, and recent top-level human PR comments.
Allow at most 1 optional verification turn (up to `MaxSynthesisRequests`, default 4 snapshot reads).
Process `SynthesisResult`:
1. Keep selected/merged candidates and validate any newly emitted `file` findings through `GroundedFindings` against `merge_base..head`.
2. Enforce the user's cross-file defect rule: instruct synthesis to attach cross-file or missing-file defects to the closest edited file (never to the PR description) and use `FindingPullRequest` only as a fallback when an edited file cannot host the comment.
3. Re-evaluate prior open `PRFindings` via `PRFindingAssessments`, dropping resolved items and retaining open ones.
4. Apply `SanitizeReport` (2-sentence cap) strictly to `Summary`, and store `ScopeNote` separately on `Summary` without 2-sentence truncation.

- [ ] **Step 2: Update verdict rules in `internal/review/decision.go`, `internal/review/inline_verdict.go`, and summary rendering**

- Remove all `approval-withheld` / `omissionsDecided` / `acceptsOmissions` gates from `decidePublication`. When all active stages complete, `approvalAllowed` is unconditionally `true` (never withheld for skipped, skimmed, binary, large, or unrecognized files).
- Update `validateInlineVerdict` and `decidePublication` so the service triggers and validates `REQUEST_CHANGES` whenever at least one open bot inline thread, valid `Metadata` finding, or valid `PRFinding` exists; otherwise submit `APPROVE` with an empty review body.
- Update `config/templates/output.review.md.tmpl` and `internal/review/summary_comment.go` to render `Summary.PRFindings` (when non-empty) and optional `Summary.ScopeNote` neutrally, replacing the old `Omissions: The model did not read these changes` blocking section.

- [ ] **Step 3: Add tests in `internal/review/synthesis_test.go`**

Add:
- `TestSynthesisDeduplicatesAndFiltersContradictedCandidates`
- `TestSynthesisAttachesCrossFileDefectInlineAndFallsBackToPRFinding`
- `TestSynthesisResolvesPriorPRFindingAfterHumanReplyOrFix`
- `TestVerdictApprovesCleanPRWithSkippedLedgerFile` (`.go-mk-applied-notices` skipped, zero findings -> `APPROVE`, check conclusion `success`).

- [ ] **Step 4: Verify Task 8**

Run: `go test ./internal/review -run 'TestSynthesis|TestVerdictApproves'`
Expected: PASS.

- [ ] **Step 5: Commit Task 8**

```bash
git add internal/review/synthesis.go internal/review/synthesis_test.go internal/review/decision.go internal/review/inline_verdict.go internal/review/summary_comment.go config/templates/output.review.md.tmpl
git commit -m "Implement Stage 3 holistic synthesis, fallback PRFindings, and human-style verdicts" -m "Co-authored-by: Gemini <gemini-code-assist@google.com>"
```

---

### Task 9: Wire hybrid pipeline into `Service`, `v2` checkpoint resume, and `issue_comment` re-evaluation

**Files:**
- Create: `internal/review/human_pipeline.go`
- Modify: `internal/review/service.go`
- Modify: `internal/review/lifecycle.go`
- Modify: `internal/review/refresh.go`
- Modify: `internal/app/handler.go`
- Modify: `internal/webhook/event.go`
- Test: `internal/review/human_pipeline_integration_test.go`, `internal/app/issue_comment_pr_finding_test.go`

**Interfaces:**
- Consumes: `diff.BuildManifest`, `orientPullRequest`, `reviewSmallPullRequest`, `runAreaAgent`, `runProseAudit`, `synthesizeReview`, `marker.EncodeCheckpointV2`, `marker.DecodeCheckpointV2`
- Produces: End-to-end `Service.reviewOwedWork` running the hybrid pipeline with `v2` checkpoint persistence and `issue_comment` webhook handling for open `PRFindings`.

- [ ] **Step 1: Implement `Service.runHumanPipeline` in `internal/review/human_pipeline.go` and connect `service.go`**

In `reviewOwedWork`:
1. Reconcile existing bot threads (`reconcileThreads`) and load prior top-level comment (`v2` checkpoint or legacy `v1` state).
2. Build `diff.Manifest` from the local `go-git` snapshot (without any 100-file or 60-chunk refusal).
3. Compute `policyKey` from `policy.Fingerprint()`, `pullRequest.Base`, `pullRequest.Head`, `PullRequestRevision(pullRequest)`, and `minimumImportance`. If an existing `v2` checkpoint matches `policyKey`, reuse its `ReviewPlan` and completed `AreaResults`; otherwise start fresh.
4. If `isSmallPullRequest(manifest, settings)` and an existing `v2` plan is not in progress: run `reviewSmallPullRequest` in parallel with `runProseAudit` (when prose targets exist), run synthesis when needed (or when prior `PRFindings` exist), and publish once.
5. Otherwise run Stage 1 (`orientPullRequest`), persist `CheckpointV2` with all active areas in `PendingAreas`, run pending Stage 2 areas (up to `REVIEW_CHUNK_CONCURRENCY`) and `runProseAudit` in parallel, checkpointing after each completed area. If any area fails with a provider/network error, save `CheckpointV2`, conclude incomplete/retryable via reassessment without posting unfiltered comments, and stop.
6. Once all pending areas and prose audit succeed, run Stage 3 (`synthesizeReview`), confirm `current.Head == head`, publish finalized inline comments, reload open threads, submit `APPROVE` or `REQUEST_CHANGES`, clear `PendingAreas`, persist remaining open `PRFindings`, advance `last_reviewed = head`, and conclude check run `success`.

- [ ] **Step 2: Preserve completed-head metadata refresh and add `issue_comment` trigger for open `PRFindings`**

Keep `reviewMetadataEdit` (`metadata_refresh.go`) reusing completed code reviews when `status=done` and `last_reviewed == head`.
In `internal/webhook/event.go` and `internal/app/handler.go`, allow non-bot `issue_comment` events on open non-draft pull requests to check the bot summary comment for open `PRFindings` (even without an explicit `@bot` mention) and enqueue a lightweight verdict refresh that runs Stage 3 re-evaluation on those `PRFindings` and updates the verdict cleanly.

- [ ] **Step 3: Add end-to-end integration tests with real temporary Git repos**

In `internal/review/human_pipeline_integration_test.go`, add:
- `TestHumanPipelineSmallPRWithLedgerApprovesInFewRequests`: Go change + `.go-mk-applied-notices` finishes via fast path in <=4 requests and submits `APPROVE` with `success`.
- `TestHumanPipelineMassive150FilePRTriagesAndSynthesizes`: 150-file real Git repo (core Go packages, generated files, binary assets, repetitive fixtures) runs Stage 1 -> parallel Stage 2 pull-based `read_diff` -> Stage 3 synthesis -> `APPROVE` with `ScopeNote`.
- `TestHumanPipelineResumesFromMidStage2FailureWithoutReposting`: inject provider failure on area 2 of 3, verify area 1 and 3 checkpoint in `v2` marker with zero premature inline comments, then resume and verify only area 2 runs before Stage 3 publishes once.
- `TestHumanPipelineIssueCommentResolvesOpenPRFinding`: verify a human top-level comment triggers `PRFindings` re-evaluation and transitions `REQUEST_CHANGES` to `APPROVE`.

- [ ] **Step 4: Verify Layer 3**

Run: `go test ./...` and `make check`
Expected: PASS (updating any existing tests in `internal/review/` that asserted the old 100-file decline or `.go-mk-applied-notices` omission withholding).

- [ ] **Step 5: Commit Task 9**

```bash
git add internal/review/human_pipeline.go internal/review/human_pipeline_integration_test.go internal/review/service.go internal/review/lifecycle.go internal/review/refresh.go internal/app/handler.go internal/webhook/event.go internal/app/issue_comment_pr_finding_test.go
git commit -m "Wire hybrid human-style review pipeline, v2 resume, and issue_comment re-evaluation" -m "Co-authored-by: Gemini <gemini-code-assist@google.com>"
```

---

## Layer 4: Cleanup and Documentation (`human-review/cleanup-and-docs`)

### Task 10: Remove obsolete preflight/omission/chunking code and update docs

**Files:**
- Delete: `internal/review/classification_preflight.go`, `internal/review/classification_admission.go`, `internal/review/classification_plan.go`, `internal/review/assess_file.go`, `internal/review/assessment_validation.go`, `internal/review/large_file_scope.go`, `internal/review/relationships.go`, `internal/review/consolidate.go`, `internal/review/unread.go`, `internal/diff/split.go`, and their obsolete `*_test.go` files
- Modify: `internal/review/admission.go`, `internal/review/coverage.go`, `internal/openai/schema.go`, `config/review-prompts.json`, `config/templates/`
- Modify: `docs/acceptance.md`, `docs/operations.md`

**Interfaces:**
- Consumes: Layer 3 complete hybrid pipeline
- Produces: Clean codebase with zero dead preflight/omission/chunking paths and updated acceptance and operations guides.

- [ ] **Step 1: Delete obsolete preflight, omission, byte-chunking, relationship, and consolidation code and tests**

Remove all files that Layers 1 through 3 replace, remove obsolete schema and template entries (`classification.system`, `omissions.decision`, `relationship.input`, `consolidate.system`), and remove unused admission refusal paths in `internal/review/admission.go` and `coverage.go`. Update `.deadcode-baseline.txt` and `.golangci-lint-baseline.txt` only if `make check` requires it.

- [ ] **Step 2: Update `docs/acceptance.md` and `docs/operations.md`**

Replace Test 5 ("An oversized delta is declined and stays declined") and omission-withholding scenarios in `docs/acceptance.md` with verification procedures for:
1. Small PR fast path (including an unrecognized tooling ledger file) approving cleanly in 2 to 4 requests.
2. Massive PR (100+ files) triaging into prioritized areas, pulling diffs on demand, and concluding `success` with a neutral scope note.
3. Mid-Stage 2 checkpoint resume without premature inline comments.
4. Cross-file missing-file defect attached inline or via fallback `PRFindings` cleared by push or pull request comment reply.
Document the new `human_review` settings in `docs/operations.md` and mark `REVIEW_MAX_FILES` / `REVIEW_MAX_CHUNKS` as deprecated compatibility settings.

- [ ] **Step 3: Verify Layer 4**

Run: `go test ./...` and `make check`
Expected: PASS with zero lint, deadcode, or test regressions.

- [ ] **Step 4: Commit Task 10**

```bash
git add -A
git commit -m "Remove obsolete omission and byte-chunking pipeline code and update docs" -m "Co-authored-by: Gemini <gemini-code-assist@google.com>"
```
