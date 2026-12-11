# Human-style pull request review

The pull request reviewer builds a pull-request-wide understanding before inspecting individual diffs, prioritizes review effort by engineering importance, explores related code on demand, and publishes one coherent verdict on both small and massive pull requests.

## Purpose and intended result

A human engineer reviewing a pull request starts by learning why the change exists and how the pieces fit together across files. The reviewer focuses deep attention on core logic, contracts, and cross-file behavior, skims repetitive or mechanical edits, skips noise such as lockfiles or build ledgers, and submits a clear approve or request-changes verdict.

The current service does the opposite in three places:

- [classification_preflight.go](../../../internal/review/classification_preflight.go) and [coverage.go](../../../internal/review/coverage.go) require proof that the model read or formally excluded every changed line. When `go-enry` fails to recognize a readable file such as `.go-mk-applied-notices`, the omission stage withholds approval and posts a plain comment verdict after spending tokens on all source files.
- [admission.go](../../../internal/review/admission.go) declines any delta over 100 files or 60 chunks with `action_required` instead of reviewing the pull request.
- [split.go](../../../internal/diff/split.go) slices diffs by byte count and sends parallel workers isolated hunks with the full 52 KB prose rule catalog attached to every call. Workers lack a shared understanding of the pull request goal, and [relationships.go](../../../internal/review/relationships.go) pairs fragments only inside one file.

This redesign replaces exhaustive line-coverage enforcement and blind byte chunking with a hybrid workflow: pull-request orientation and triage, pull-based area review agents paired with a dedicated prose audit, and holistic synthesis before publication.

## Goals, non-goals, and failure conditions

The redesigned reviewer must achieve these outcomes:

- Understand the stated point of the pull request and its cross-file architecture before auditing details.
- Review massive pull requests (100 to 500+ changed files) by triaging work into prioritized feature areas instead of refusing them with `action_required`.
- Never withhold approval over unrecognized text files, tooling ledgers, generated artifacts, or files the triage stage intentionally skimmed or skipped.
- Keep all 33 prose rules in [review-rules.json](../../../config/review-rules.json), applying them only to changed documentation, changed source comments, user-facing strings, templates, and pull request metadata while pure code review loads only the technical rules (removing `necessary_coverage`).
- Reduce request volume and token usage sharply (target: 2 to 4 requests for small pull requests and bounded area budgets for massive pull requests).
- Preserve durable checkpoints, thread reconciliation, empty-body approvals, inline comment anchoring, and compatibility with all seven configured providers in [runtime.json](../../../runtime.json).

These items are outside the scope of this change:

- Replacing the Go service, Cloudflare Worker replay queue, or GitHub App integration.
- Switching to provider-specific native function-calling APIs that break uniform fallback across Gemini, OpenAI, OpenRouter, and `clyde`.
- Changing provider quota cooldowns, per-provider concurrency limits, or capacity retry behavior addressed separately in PR #267.
- Adding a git binary to the production container image (the service continues using its local `go-git` snapshot cache).

Any of these outcomes counts as failure even if tests pass:

- Spending model calls to review source files cleanly and then withholding approval because an unrecognized or low-value file lacked a formal exclusion.
- Refusing a pull request with `action_required` solely because its file count or diff size exceeds a hard ceiling.
- Publishing isolated line-level nitpicks that contradict the pull request's intent or another file in the same change.
- Publishing ungrounded findings or fabricated line coordinates that do not match actual diff lines.
- Allowing Stage 1 triage to skip every changed source file and approve without reading any meaningful code.

## Approaches considered

Three candidate architectures fit the existing Go service, local `go-git` snapshot cache in [inspection.go](../../../internal/githubapp/inspection.go), and seven-provider fallback client in [client.go](../../../internal/openai/client.go).

- Approach 1 runs Stage 1 orientation and triage, pushes grouped file diffs directly into parallel Stage 2 area calls, and finishes with Stage 3 holistic synthesis. Single-turn calls stay simple and predictable, but large areas inside massive refactors still require pre-splitting diffs by byte size and send mechanical hunks into prompts.
- Approach 2 runs one iterative agent over snapshot tools until it submits a verdict. This matches one person browsing an IDE, but long sequential turns grow context quadratically, cannot parallelize across a massive pull request, require persisting full multi-turn transcripts across container restarts and provider fallbacks, and risk premature shallow stopping on `low` reasoning-effort fallback models such as `gpt-6-luna`.
- Approach 3 runs Stage 1 orientation and triage to establish a pull request thesis and prioritized feature areas, runs bounded pull-based multi-turn area agents in parallel during Stage 2 (plus a small-PR fast path and a dedicated prose audit), and finishes with Stage 3 holistic synthesis.

The table compares the three architectures across massive pull request handling, cross-file nuance, and provider compatibility.

Architecture comparison:

| Dimension | Approach 1 (Three-stage pushed) | Approach 2 (Single free-form loop) | Approach 3 (Hybrid pull-based) |
| --- | --- | --- | --- |
| Cross-file intent understanding | Shared thesis in every group plus final synthesis | Single-thread context across turns | Shared thesis, cross-area notes, and final synthesis |
| Massive PR handling | Parallel groups, but giant areas still pre-split by bytes | Sequential turns with growing context and early-stop risk | Parallel areas pull only the hunks and callers they need |
| Seven-provider compatibility | Single-turn JSON schema | Requires full transcript replay across fallbacks | Bounded structured-JSON action turns per area |
| Checkpointing | Per-group completion | Full conversation log persistence | Persisted Stage 1 plan plus per-area completion |

The user selected Approach 3 so area reviewers on massive pull requests can pull only the hunks and surrounding callers they need rather than consuming pre-sliced diffs blindly, while retaining Stage 1 triage guardrails, parallel execution, and Stage 3 synthesis.

## System architecture

The service replaces the preflight classification, omission voting, byte-chunking, intra-file relationship pairing, and separate consolidation stages with four cohesive phases.

```mermaid
flowchart TD
    A["Collect snapshot manifest and commits"] --> B["Reconcile existing bot threads"]
    B --> C{"Small PR fast path?"}
    C -- Yes --> D["Unified Orient and Code Review pass"]
    C -- No --> E["Stage 1: Orient and Triage"]
    E --> F["Stage 2: Parallel Pull-Based Area Agents"]
    D --> G{"Prose or metadata changed?"}
    E --> G
    G -- Yes --> H["Dedicated Prose Audit pass"]
    F --> I["Stage 3: Holistic Synthesis and Filtering"]
    D --> I
    H --> I
    I --> J["Publish inline findings, summary, and verdict"]
```

### Snapshot manifest and incremental scope

The collector builds a lightweight change manifest directly from the local `go-git` snapshot in [repository_compare.go](../../../internal/githubapp/repository_compare.go) instead of failing at GitHub's 300-file REST compare cap or rejecting deltas past 100 files.

1. Open the pinned repository snapshot at the reviewed head SHA.
2. Compute the canonical pull request diff (`merge_base..head`) from the local `go-git` snapshot so every diff hunk and line number matches GitHub's pull request diff for inline comment anchoring (agent decision). On an incremental push where `last_reviewed` is an ancestor of head, also compute the local tree diff `last_reviewed..head` solely to mark which paths changed since the last review (`in_delta: true`) and which commits are new.
3. Record for each changed file: `path`, `old_path`, `status`, `additions`, `deletions`, `patch_bytes`, `in_delta`, `is_binary`, `is_submodule`, `.gitattributes` values (`linguist-generated`, `linguist-vendored`), and a deterministic `auto_skip` flag for binary files, lockfiles, vendored paths, and explicit generated markers unless a configured review override requires inspection.
4. Collect pull request metadata: title, full description, base and head branch names, existing review threads, and repository guidance (`AGENTS.md`, `CLAUDE.md`, and `README.md`) from the local snapshot. Read commit messages in the `merge_base..head` range directly from the local `go-git` snapshot (bounded in memory to 500 commits, falling back to GitHub REST only when a snapshot is unavailable without failing on GitHub's 250-commit REST cap; agent decision).
5. Keep full diffs and full file contents addressable lazily from the local snapshot rather than expanding every byte into memory or prompts up front.

On an incremental push, `read_diff`, inlined diffs, and `GroundedFindings` always use `merge_base..head` coordinates so GitHub accepts inline anchors even when a follow-up commit edits lines from an earlier commit in the same pull request. Stage 1 focuses active areas on `in_delta: true` files by default, and may include an `in_delta: false` pull request file in a `deep` or `skim` area when the new delta alters a shared contract with that file (agent decision).

### Small pull request fast path

When the number of non-auto-skipped delta files and their combined patch bytes fit within configured thresholds (initial defaults: at most 12 files and 40 KB of diff bytes in [review-service.json](../../../config/review-service.json)), the service skips separate Stage 1 triage:

1. Run one unified code review pass containing the pull request title, description, commit messages, complete file list, repository guidance, open threads, full diffs of all non-auto-skipped files, and the technical rules (without the 52 KB prose catalog or `necessary_coverage`).
2. Allow the pass to use the pull-based inspection tools (`read_file`, `search_repository`, `read_url`) up to the deep-area turn limit to verify callers or contracts.
3. In parallel, run the Dedicated Prose Audit pass only if the delta changed documentation files, source comment blocks, or pull request metadata.
4. Run Stage 3 synthesis when both passes produced findings or when candidate findings overlap with open threads; otherwise validate grounding and publish directly using the unified pass's summary.

This path finishes ordinary pull requests in 2 to 4 model calls without losing pull-request-wide nuance.

### Stage 1: Orient and Triage

For medium and massive pull requests above the fast-path threshold, one orientation pass establishes the shared mental model before any detailed code audit runs.

Stage 1 receives:

- Pull request title, description (bounded to 16 KB), base and head refs, and commit messages in the reviewed range (all commit subjects plus bounded bodies).
- Complete file manifest grouped by directory, with status, `+add/-del`, byte size, `in_delta` marker, and deterministic `auto_skip` hints.
- Root repository guidance (`AGENTS.md` or `CLAUDE.md` and `README.md` excerpts) that the service loads once per run.
- Summary of existing open and resolved bot review threads.

Stage 1 may execute up to 2 optional orientation inspection turns (bounded to 6 tool calls total) using `read_file`, `read_diff`, `search_repository`, or `read_url` when reading a core interface, design doc, or entry point clarifies the architecture.

The table defines the fields in the validated JSON `ReviewPlan` that Stage 1 outputs.

ReviewPlan fields:

| Field | Purpose |
| --- | --- |
| `thesis` | Plain-English explanation of the problem the pull request solves, its architectural approach, and the primary contracts it changes. |
| `cross_cutting_risks` | Concrete cross-file invariants or questions to verify across areas. |
| `areas` | Ordered list of feature areas (`id`, `title`, `priority` of `deep`, `skim`, or `skip`, `files`, `focus_questions`, `rationale`). |

Deterministic guardrails validate `ReviewPlan` before Stage 2 starts:

- Reject unknown file paths that do not exist in the manifest.
- Pre-assign deterministic `auto_skip` files to `skip`, while allowing Stage 1 to promote any file to `deep` or `skim` if the pull request intent makes it relevant.
- Never allow Stage 1 to leave non-auto-skipped source files completely unreviewed: if any non-auto-skipped source file exists and Stage 1 marked all of them `skip`, promote the highest-churn source directory into a `deep` area. Assign any non-auto-skipped file that Stage 1 omitted from all areas to a bounded fallback `skim` area.
- Cap active work on massive pull requests via configurable limits (initial defaults: `max_deep_areas: 8`, `max_skim_areas: 4`, total active areas at most 12) so even a 500-file pull request finishes within predictable latency and token budgets.

### Stage 2: Pull-Based Area Agents

The service runs `deep` and `skim` areas concurrently up to `REVIEW_CHUNK_CONCURRENCY` (default 4). `skip` areas (lockfiles, generated files, binary assets, tooling ledgers such as `.go-mk-applied-notices`) do not trigger model calls and never block approval.

Each area agent receives a stable prefix (maximizing provider prompt caching):

- System instructions with only the technical rules from the catalog (removing `necessary_coverage` because strict unread-file withholding no longer applies, and splitting the catalog preamble into `technical_preamble` and `prose_preamble` so code calls omit prose-auditing instructions and the 52 KB prose catalog; agent decision).
- The `thesis` and `cross_cutting_risks` from Stage 1, plus a concise repository guidance digest from Stage 1.
- The complete changed-file path list for cross-file awareness.
- Its assigned area (`title`, `priority`, `focus_questions`), relevant open threads, and a per-file diff index showing line counts, hunk headers, and changed top-level symbol names (using Go AST parsing for `.go` files and hunk context headers for other languages).

When an area's total diff fits within an inline threshold (initial default: 32 KB), Turn 1 includes those diffs and their exact `ChangedSourceRows` directly to avoid an extra round-trip. When an area's diff exceeds 32 KB, Turn 1 supplies the file and hunk/symbol index so the agent pulls only the hunks and surrounding code it chooses to examine.

Every area agent uses structured-JSON action requests over the existing `internal/openai` provider layer so the loop works uniformly across Gemini, OpenAI, OpenRouter, and `clyde`:

The table defines the read-only snapshot tools available to Stage 1, Stage 2, and Stage 3 agents.

Agent inspection tools:

| Tool | Arguments | Behavior |
| --- | --- | --- |
| `read_diff` | `path`, optional `hunk_index` or `start_line`/`end_line` | Returns unified diff lines with exact right-side line numbers and verbatim `ChangedSourceRows` for any changed file in the PR, including files outside the current area. |
| `read_file` | `path`, optional `start_line`/`end_line`, optional `query`, optional `ref` (`head` or `base`) | Reads bounded lines from the pinned local `go-git` snapshot at head or merge base. |
| `search_repository` | `query`, optional `path_prefix` | Runs literal search across the pinned local snapshot to trace callers, definitions, and shared utilities. |
| `read_url` | `url`, optional `query` | Fetches public HTTPS documentation with the existing SSRF protections in [inspection_url.go](../../../internal/review/inspection_url.go). |

Each area loop enforces strict configurable budgets (initial defaults: `max_deep_turns: 6`, `max_skim_turns: 2`, `max_area_evidence_bytes: 160000`, plus `REVIEW_MAX_PROMPT_BYTES` per request). When approaching the prompt byte cap across turns, the orchestrator compacts earlier raw tool outputs into short one-line read receipts while retaining the system prompt, PR thesis, and recent outputs, and marks the final turn so the agent must return its `AreaResult`.

The table defines the fields in the `AreaResult` that each Stage 2 area returns.

AreaResult fields:

| Field | Purpose |
| --- | --- |
| `summary` | Two to three plain sentences explaining what the area changes, how it serves the PR thesis, and what the agent verified. |
| `findings` | Grounded technical findings using the existing `domain.Finding` schema (`path`, `start_line`, `end_line`, verbatim `evidence`, `rule_id`, `importance`, `title`, `body`, `correction_action`, `suggestion`, `claim`). |
| `cross_area_notes` | Potential mismatches, missing caller updates, or contract questions affecting other areas for Stage 3 to evaluate. |

The orchestrator records `files_inspected` deterministically from inlined diffs and actual `read_diff` calls rather than trusting model self-reports. Every file finding passes deterministic grounding (`GroundedFindings` and `ValidRange`) against the diff rows supplied to that agent (or the snapshot diff for that file).

### Dedicated Prose and Metadata Audit

To keep all 33 prose rules without inflating code-review prompts, deterministic detection selects every changed prose surface (Stage 1 cannot omit changed prose targets; agent decision) and runs the Dedicated Prose Audit in parallel with Stage 2 so it receives Stage 1's `thesis`:

1. Changed pull request metadata (`title`, `description`, and commit messages), preserving the existing metadata-edit fast path in [metadata_refresh.go](../../../internal/review/metadata_refresh.go) and [metadata_reassessment.go](../../../internal/review/metadata_reassessment.go).
2. Changed documentation and template files (`.md`, `.txt`, `.rst`, `.tmpl`, and other doc or template files not marked `auto_skip`).
3. Changed source comment blocks and changed user-facing string literals that the service extracts deterministically from non-skipped changed code files (preserving `artifact_grammar` and `prose-eval` coverage for intended product output inside strings, templates, and fixtures; agent decision).

The prose audit loads the PR `thesis` (so rewrites preserve technical meaning), `prose_preamble`, and only the 33 prose rules from the rule catalog. It outputs standard anchored `domain.Finding` entries for files and metadata surfaces. `cmd/pragent-ops prose-eval` invokes this prose pass directly against `testdata/prose-eval.json`.

### Stage 3: Holistic Synthesis and Verdict

Once all active Stage 2 areas and any prose audit complete, one synthesis pass reads the whole review picture before posting a single inline comment:

- The PR `thesis` and `cross_cutting_risks` from Stage 1.
- Every `AreaResult` summary, `cross_area_notes`, and deterministic `files_inspected` / `skim` / `skip` breakdown.
- All grounded candidate findings from Stage 2 code areas and the prose audit, numbered for reference.
- Existing open and resolved bot review threads and human replies.

Stage 3 may take at most 1 optional verification turn (up to 4 snapshot reads) to check a suspected cross-area bug before raising or dropping a finding.

Stage 3 performs four operations:

1. Verify cross-file and intent alignment: check whether the combined areas fulfill the PR thesis and whether any `cross_area_notes` expose an unhandled caller, broken invariant, or incomplete migration. Attach any cross-file or missing-file defect as a normal inline `file` finding on the closest edited file and line (without attaching code defects to the pull request description). Fall back to an unanchored `pull_request` finding in the top-level summary comment only when an edited file cannot provide a sensible anchor.
2. Re-evaluate open `pull_request` findings from earlier runs against the current repository snapshot and top-level pull request comment replies. Clear each item once a code fix or a valid human reply settles the concern.
3. Filter nuance and deduplicate: merge duplicate candidates across areas, drop candidates that restate open threads or settled human replies, and drop pedantic or out-of-context candidates that another area of the pull request resolves.
4. Produce the final summary prose (following the corpus writing rules and preserving `limits.summary_sentences: 2` for the main summary) plus a separate optional `scope_note` field rendered outside `SanitizeReport`'s two-sentence cap on triaged massive pull requests to list skimmed or skipped groups neutrally (agent decision).
5. Hand the finalized findings and summary to the deterministic verdict and publication layer.

### Fallback pull-request-level findings

When a cross-file or missing-file defect cannot attach cleanly to any edited file, Stage 3 records it using a dedicated `FindingPullRequest` (`"pull_request"`) surface in [review.go](../../../internal/domain/review.go):

- Validation requires `path == ""`, `commit_sha == ""`, `start_line == 0`, `end_line == 0`, `correction_action == "none"`, and a non-empty verbatim `evidence` quote from the snapshot file or pull request text.
- The service stores `pull_request` findings in their own list (`PRFindings` on `Summary` and in the `v2` checkpoint marker) so metadata reassessment stays scoped strictly to title, description, and commit-message prose.
- [inline_verdict.go](../../../internal/review/inline_verdict.go) accepts `REQUEST_CHANGES` when at least one open bot inline thread, valid `Metadata` finding, or valid `PRFinding` exists.
- On a later push, or on a non-bot `issue_comment` event when open `PRFindings` exist on that pull request (extending `issue_comment` handling in [handler.go](../../../internal/app/handler.go)), Stage 3 (or the small-PR fast path) re-evaluates the open `PRFindings` against current code and top-level pull request comments and clears resolved items so approval unblocks cleanly.

### Verdict, publication, and checkpointing

Publication preserves the proven invariants from [2026-08-29-reviewer-model-design.md](2026-08-29-reviewer-model-design.md) while removing every coverage-withholding path:

- Re-check `current.Head == head` before writing reviews; cancel the check run if the head moved.
- Publish finalized inline findings (`importance >= REVIEW_MIN_IMPORTANCE`) as a `COMMENTED` review. Retain any fallback `pull_request` findings (`PRFindings`) and metadata findings in the top-level summary comment.
- Reload open bot threads after posting inline comments.
- Submit `REQUEST_CHANGES` when at least one bot inline thread, blocking metadata finding, or blocking PR-level finding remains open.
- Submit `APPROVE` (with an empty review body) when all active stages completed and zero open bot threads, blocking metadata findings, or blocking PR-level findings remain. Never downgrade to `COMMENT` or `action_required` when triage skims or skips files, when files are binary or large, or when `go-enry` does not recognize a file.
- Conclude the check run `success` whenever the review completes (both `APPROVE` and `REQUEST_CHANGES`). Reserve incomplete retryable runs strictly for infrastructure or provider capacity failures, which the existing reassessment coordinator retries.

Checkpointing uses a versioned `v2` state marker alongside backward-compatible `v1` decoding on the single top-level editable comment:

- Bind in-flight `v2` checkpoints to `policy.Fingerprint()`, `pullRequest.Base`, `pullRequest.Head`, `PullRequestRevision(pullRequest)`, and `minimumImportance` (agent decision). When a new push moves `head` or an edit changes title or description while Stage 2 still has pending areas, discard the in-flight plan and restart cleanly so all areas share one consistent PR thesis. Once a head completes with `status=done`, metadata-only edits continue using the existing metadata-refresh fast path without re-running completed code areas.
- After Stage 1 completes, persist the compact compressed `ReviewPlan` (thesis + area definitions) and mark all active areas pending.
- After each Stage 2 area or prose audit completes, persist its compressed `AreaResult` (summary, cross-area notes, and candidate findings) and move its ID from `pending` to `completed`.
- If a run stops mid-Stage 2 due to provider exhaustion or container restart, reassessment resumes only the remaining pending areas without repeating Stage 1 or completed areas, and without prematurely posting unfiltered inline comments.
- Once Stage 3 finishes and publishes, clear pending work and advance `last_reviewed` to `head`.

## Constraints

- Keep the existing Go toolchain, linting rules (`make check`), and real temporary git repository tests.
- Keep all prompt templates, rule catalogs, and tuning budgets configurable in `config/review-prompts.json`, `config/review-rules.json`, and `config/review-service.json`.
- Keep `REVIEW_MAX_FILES`, `REVIEW_MAX_CHUNKS`, and `domain.ReviewSettings.{MaxFiles,MaxChunks}` accepted as ignored compatibility fields during rollout so existing `runtime.json` and Cloudflare Worker signed payloads decode without startup or delivery errors (agent decision).
- Keep all model I/O within `REVIEW_MAX_PROMPT_BYTES` (262,144 bytes) that `RequestSizer` measures, and keep persisted GitHub comment markers comfortably within GitHub's 65,536-character comment limit.
- Preserve untrusted-input wrapping (`<<<UNTRUSTED_INPUT>>>`) and secret/SSRF protections on all snapshot reads and URL fetches.
- Preserve `prose-eval` and live provider verification commands in [acceptance.md](../../acceptance.md), updating acceptance scenarios that tested the removed hard file-limit and omission-withholding behaviors.

## Decisions delegated to the builder

A builder implementing this design may decide these details without re-consulting the user:

- Exact Go file and type organization across `internal/review`, `internal/diff`, `internal/openai`, `internal/domain`, and `internal/marker`, plus exact deletion order for obsolete preflight, omission, and byte-chunking files.
- Exact default tuning values in `config/review-service.json` within the documented bounds (`small_pr_max_files`, `small_pr_max_diff_bytes`, `max_deep_areas`, `max_skim_areas`, `inline_area_diff_bytes`, `max_deep_turns`, `max_skim_turns`, `max_area_evidence_bytes`).
- Exact JSON schemas for `ReviewPlan`, `AreaTurn`, `AreaResult`, and `SynthesisResult` in `internal/openai/schema.go` and prompt wording in `config/review-prompts.json`.
- Exact comment-marker payload layout and gzip/base64 size budgeting for persisted Stage 1 and Stage 2 checkpoints (including fallback truncation of older raw notes if a massive PR approaches GitHub's comment size limit).
- Comment-extraction heuristic for identifying changed source-comment blocks for the Dedicated Prose Audit (for example, language comment-token scanning on added/modified diff lines).
- Decomposition of implementation into reviewable commits or stacked pull requests.

## Verification

1. Unit and integration tests using real temporary git repositories verify:
   - Small PR fast path reviews a normal PR (including a `.go-mk-applied-notices` ledger file alongside Go code) cleanly in 2 to 4 requests and approves when the review does not find any defects.
   - Massive PR fixture (150+ files including generated, binary, repetitive, and core logic files) completes Stage 1 triage, Stage 2 pull-based `read_diff` / `read_file` / `search_repository` turns, and Stage 3 synthesis without refusing on file count and without leaking prose rules into code-only prompts.
   - Stage 3 catches a cross-file intent defect via `cross_area_notes` and filters out a duplicate or contradicted candidate before inline publication.
   - Mid-Stage 2 provider failure checkpoints completed areas and resumes only pending areas on retry without duplicating findings or prematurely publishing unfiltered comments.
   - Grounding verification rejects fabricated line numbers or quotes not present in diff rows.
   - Dedicated Prose Audit runs on changed docs, source comments, and PR metadata, preserving `prose-eval` and metadata-edit fast-path behavior.
2. Run `make check` and `go test ./...` cleanly before opening the pull request.
3. Update the acceptance guide to reflect human-style triage and verify live on a real multi-file pull request and a massive pull request after deployment.
