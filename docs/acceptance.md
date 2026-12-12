# Prove the durable review works

Run these live checks after a release changes review behavior. Confirm the
deployed image digest before testing.

## Verify one provider

1. Set `PR_AGENT_LIVE_PROVIDER_ID` to a configured provider ID and `PR_AGENT_LIVE_API_KEY_FILE` to its private credential file. Set `PR_AGENT_LIVE_SIGNING_KEY_FILE` when the provider has an app quota.
2. Run the live test from the repository root:

   ```bash
   go test -tags=integration ./cmd/pragent-ops -run TestLiveProviderProbe -count=1
   ```

3. Confirm that the test passes. It requires one successful model request with reported token usage. It uses the configured API, model, reasoning effort, and output limit. It does not publish a GitHub review.
4. Verify quota fallback with the configured provider credential. This test uses three real model responses and waits for a one-minute window to expire:

   ```bash
   PR_AGENT_LIVE_QUOTA_TEST=1 go test -tags=integration ./internal/quota \
       -run TestLiveReviewChecksMultipleWindowsAndChargesEachResponseOnce -count=1
   ```

   The test checks minute-limit denial, fallback, recovery after expiry, and one usage record per response in real local Cloudflare storage.

5. Verify unexpected-error fallback with an enabled provider that lacks an app quota:

   ```bash
   go test -tags=integration ./cmd/pragent-ops \
       -run 'TestLiveUnexpectedFailureSelectsNextProvider|TestLiveProviderTimeoutSelectsNextProvider|TestCancelledRequestStartsNoProvider' \
       -count=1
   ```

   The tests verify fallback after authentication errors across all review stages and after a provider timeout. Parent cancellation must stop provider selection. The fallback must receive a response from the configured endpoint; a quota error satisfies that request assertion. These tests do not establish review completion when the provider has exhausted its allowance.

## Verify prose findings and corrections

1. Select an enabled provider and its existing private credential file.
2. Run the source-derived cases through the production reviewer:

   ```bash
   go run ./cmd/pragent-ops prose-eval \
       --dataset testdata/prose-eval.json \
       --provider gemini \
       --credential-file /path/to/provider-key
   ```

   Capped providers require `--signing-key-file`. Use repeated `--case` arguments to select exact case IDs. The command applies the configured model, reasoning, output limit, and quota.
3. Read the private result artifact. Require completed responses with reported usage. Check missed findings, unexpected findings, and unsafe corrections before accepting the result.
4. Compare every proposed correction with the current source. Confirm that the replacement preserves necessary conditions, constraints, reasons, and identifiers. A passing detection count alone does not prove a safe correction.
5. Confirm that compliant comparison passages do not produce findings. Preserve the source provenance and policy hashes when comparing releases.

The command does not publish a GitHub review. A request failure or missing usage is an incomplete evaluation. The command returns a failure when a completed case misses an expected violation, reports an unexpected finding, or proposes a prohibited correction action.

## Verify metadata findings and resumed reviews

1. Save the existing test pull request's title, description, head, labels, and thread state before changing the fixture.
2. Introduce a known prose violation separately in the title, description, and a commit message. Require a current finding at the actual field lines in the existing summary. Require `request_changes` and the actual commit SHA for commit-message findings. Metadata findings must not use fabricated file anchors. Require an exact replacement or deletion when a safe correction is available. Feedback without an exact correction must request changes without printing an empty replacement.
3. Correct the title or description without pushing a commit. Require an `edited` event to produce a completed check on the unchanged head. Confirm that the corrected field no longer blocks approval.
4. Resolve file threads while retaining a metadata defect. Require `request_changes` for the metadata defect. Confirm that required commit attribution remains unchanged.
5. Interrupt a review after a metadata chunk is checkpointed. Push another commit while retaining the earlier bad commit message. Require a current finding for that commit after the resumed review completes.
6. Restore the fixture's original metadata, labels, and thread state after the check, including after a failed assertion. Keep the check identifiers and source revisions as evidence.

## Verify metadata edit scheduling

The deployed regression temporarily changes and restores a test pull request's title. It requires completed file coverage, a matching metadata assessment, an existing bot rejection, and a completed review check.

1. Set `PR_AGENT_LIVE_REPOSITORY`, `PR_AGENT_LIVE_PULL_REQUEST`, `PR_AGENT_LIVE_INSTALLATION_ID`, and `PR_AGENT_LIVE_GITHUB_APP_KEY_FILE` for an eligible test fixture or the configured recovery pull request.
2. Set `PR_AGENT_LIVE_OPERATOR_TOKEN_FILE` to inspect durable records and `PR_AGENT_LIVE_CLOUDFLARE_ACCOUNT_TOKEN_FILE` to verify model request telemetry. The runtime metadata settling interval must permit observing both queued edits.
3. Run the regression after deploying the change.

   ```bash
   PR_AGENT_LIVE_METADATA_SETTLE_TEST=1 go test -tags=integration ./cmd/pragent-ops \
       -run TestLiveMetadataEditsCoalesceWithoutRepeatingCompletedReview -count=1
   ```

4. Require the original title, review decisions, inline findings, summary ID, and file checkpoints to remain unchanged. The earlier check must conclude `skipped`, and the latest admitted check must complete. Inspect the private evidence directory for durable generations and request telemetry.

## Watch what happens

Every check below is easier with the log open in another terminal:

```bash
cd deploy/cloudflare
npx wrangler tail goodkind-io-pr-review-agent --format json
```

The run identifier on the check and in the top level comment is the same string
as the `request_id` on every log line, so a single run reads end to end. When a
run has already finished, pull its lines from Workers Logs instead, using the
procedure in [logs.md](logs.md).

## 1. A normal pull request completes in one run

Open a small pull request with one real defect in it.

Expect:

- one check named PR-Agent Review that runs and concludes `success`
- the defect as an inline comment; below the configured importance, silence
- exactly one top level comment, created once, carrying the summary, the
  detail table, the run identifier, and the state marker with `last_reviewed`
  at the head and `status=done`
- the detail table reports `head`, `result`, `retryable`, `retry_at`, `providers`,
  token usage, `service_tiers`, estimated costs, and `priced_requests`
- A native approval does not include a review body. Requested changes require actionable findings.
- The editable summary stores review details and checkpoint data.
- one run identifier on the check text, the comment marker, and every log line

## 2. The same delivery and the same head never review twice

Redeliver the webhook, or close and reopen the pull request at the same head.

Expect: `review job suppressed` in the log without new model calls, comments, or reviews. Proven live on 2026-08-30, and it is why replaying webhook deliveries is safe.

## 3. A fixed pull request unblocks itself

On the pull request from proof 1, fix what the inline comment raised and push.

Expect:

- the thread the service opened resolves itself during reconciliation
- the verdict is recomputed and an approval replaces the standing block, without anyone dismissing reviews manually. The service once wrote `CHANGES_REQUESTED` and never withdrew it; operators cleared every recorded block before the redesign by hand
- the second run reviews only the delta: the log shows a compare fetch, never
  a second full file listing

Replying to or changing a thread triggers a verdict refresh without a push.
A new required check enters progress before the asynchronous refresh starts,
then completes with the verdict recomputed from current thread state.

## 4. Requested changes require an actionable finding

On a pull request where the run posts a new inline finding, expect the same run to request changes with `Resolve the open inline findings.` The visible verdict does not repeat file paths or line numbers. GitHub connects the review to the inline comments, and the collapsed details carry their thread identifiers and counts. The verdict reads its threads after publication so it cannot approve over a defect it just raised.

Create a pull request with a cross-file defect where the missing target file does not appear in the diff, such as a new caller that omits a required registration or migration file.

Expect:

- Stage 3 synthesis attaches the defect inline to the closest edited file when an edited anchor supports the defect.
- When the pull request lacks a valid edited anchor for a cross-file defect, synthesis records a pull-request-level finding (`PRFindings`) in the summary comment and v2 checkpoint and submits `REQUEST_CHANGES`.
- Replying to the pull request in a top-level comment that explains or disproves the pull-request-level finding triggers `issue_comment` re-evaluation and clears `PRFindings`, allowing approval without a push when other open findings do not remain.
- Pushing a commit that fixes the defect also clears `PRFindings` and approves the updated head.

## 5. Small pull request fast path with unrecognized tooling files

Open a small pull request with up to 12 changed files and at most 40,000 diff bytes, including an unrecognized tooling ledger file such as `.go-mk-applied-notices` alongside normal source changes and clean prose.

Expect:

- The service skips Stage 1 orientation and runs the small pull request review pass in parallel with the dedicated prose audit pass.
- The service completes the review in 2 to 4 model requests without rejecting or withholding approval because of the unrecognized ledger file.
- The check named `PR-Agent Review` concludes `success` and submits a clean approval with an empty native review body.
- The top-level summary comment records `last_reviewed` at the head commit and `status=done`.

## 6. Massive pull request triages areas and concludes cleanly

Open or reopen a pull request with more than 100 changed files, including generated files, lockfiles, and application source files.

Expect:

- Stage 1 orientation reads the local Git manifest and groups changed files into prioritized `deep`, `skim`, and `skip` areas without refusing the pull request at a 100-file limit.
- Stage 2 area workers pull diffs on demand through `read_diff` and inspect supporting files through `read_file` and `search_repository` within the configured turn and byte budgets.
- Stage 3 synthesis merges findings across areas, writes a concise summary, and records a neutral scope note that explains skipped or deprioritized areas.
- The check named `PR-Agent Review` concludes `success` with an approval when the review does not find blocking defects, or `REQUEST_CHANGES` when actionable findings remain.

## 7. Verify mid-Stage 2 checkpoint recovery without premature inline comments

1. Select a multi-area pull request that enters the full Stage 1, Stage 2, and Stage 3 pipeline. Cause a provider request to fail for one Stage 2 area after another Stage 2 area completes.
2. Confirm that the summary comment stores the v2 checkpoint with completed areas in `completed_areas` and remaining areas in `pending_areas`. Confirm that the check conclusion follows `SERVICE_FAILURE_APPEARANCE`.
3. Confirm that the interrupted run does not post premature inline comments and does not submit an approval or rejection before Stage 3 synthesis completes. An unexpected failure dismisses only the latest bot rejection, while quota and rate-limit failures retain that decision.
4. Restore the provider and trigger reassessment. Confirm that the resumed run reuses completed Stage 2 areas from the v2 checkpoint, runs only the remaining pending areas and Stage 3 synthesis, posts each final inline comment once, and concludes `success`.
5. Confirm that public diagnostics report the provider and recognized error details without raw provider messages or credentials.

## 8. Verify dismissal after an unexpected failure

The live test dismisses the selected bot rejection and publishes a failed check. Use an open, non-draft test pull request with another reviewer's submitted decision.

1. Set the explicit test inputs.

   | Variable | Required input |
   | --- | --- |
   | `PR_AGENT_LIVE_REPOSITORY` | Repository in `owner/repo` format |
   | `PR_AGENT_LIVE_PULL_REQUEST` | Test pull request number |
   | `PR_AGENT_LIVE_FAILURE_REVIEW_ID` | Latest bot rejection's review ID |
   | `PR_AGENT_LIVE_INSTALLATION_ID` | GitHub App installation ID for the repository |
   | `PR_AGENT_LIVE_GITHUB_APP_KEY_FILE` | Matching GitHub App private-key file |
   | `PR_AGENT_LIVE_FAILURE_PROVIDER_ID` | Runtime provider ID without Cloudflare Access requirements |

2. Run the production service against GitHub and the selected provider with an invalid test credential.

   ```bash
   PR_AGENT_LIVE_FAILURE_VERDICT_TEST=1 go test -tags=integration ./cmd/pragent-ops \
       -run TestLiveUnexpectedFailureDismissesLatestOwnRejection -count=1
   ```

   Require a real provider authentication or request error, dismissal of the expected review ID, unchanged decisions from other reviewers, a safe failure summary, and the failed assessment receipt.

3. Set `PR_AGENT_LIVE_FAILURE_APPROVAL_PULL_REQUEST` and `PR_AGENT_LIVE_FAILURE_APPROVAL_REVIEW_ID` to a separate fixture with an earlier bot rejection and a later bot approval. Verify that failure preserves both decisions.

   ```bash
   PR_AGENT_LIVE_FAILURE_VERDICT_TEST=1 go test -tags=integration ./cmd/pragent-ops \
       -run TestLiveUnexpectedFailurePreservesLaterOwnApproval -count=1
   ```

## Verify approval publication

The live regression seeds an older approval and a completed current-head assessment on a dedicated test pull request. It creates check runs and approvals, restores the original summary, and dismisses only approvals created by the test.

1. Select an open, non-draft test pull request with an existing bot summary, zero active bot approvals or rejections, and zero unresolved bot threads. Set `PR_AGENT_LIVE_REPOSITORY`, `PR_AGENT_LIVE_PULL_REQUEST`, `PR_AGENT_LIVE_INSTALLATION_ID`, and `PR_AGENT_LIVE_GITHUB_APP_KEY_FILE` for that fixture.
2. Set `PR_AGENT_LIVE_APPROVAL_OLDER_HEAD` to an earlier commit in the pull request and `PR_AGENT_LIVE_FAILURE_PROVIDER_ID` to a configured provider without Cloudflare Access requirements. The test uses an invalid provider credential because a completed assessment refresh must not send a model request.
3. Run the regression.

   ```bash
   PR_AGENT_LIVE_APPROVAL_PUBLICATION_TEST=1 go test -tags=integration ./cmd/pragent-ops \
       -run TestLiveApprovalPublicationUsesEmptyBodiesAndDeliveryPolicy -count=1
   ```

4. Require approval reuse under the default policy, delivery overrides in both directions, one empty-body approval under the per-commit policy, and zero duplicate approvals on repetition. Require the original summary ID and checkpoint data to remain intact.

## Verify review details after a refresh failure

1. Select an approved, open test pull request with a completed current-head review and measured model usage. Configure its repository, pull request, installation, and App key inputs from the [unexpected-failure test](#8-verify-dismissal-after-an-unexpected-failure).
2. Set `PR_AGENT_LIVE_FAILURE_PROVIDER_ID` to a configured provider without Cloudflare Access requirements. Run the regression with an invalid test credential.

   ```bash
   PR_AGENT_LIVE_REVIEW_DETAILS_TEST=1 go test -tags=integration ./cmd/pragent-ops \
       -run TestLiveReviewDetailsSurviveRefreshFailureAndRecovery -count=1 -v
   ```

3. Require the original measured details after the provider refusal, the successful refresh, and recovery from a legacy failure body. Require recovery to clear the failed status. Confirm that cleanup restores the original summary and preserves native reviews, inline threads, and pull request metadata.

4. Set `PR_AGENT_LIVE_SOURCE_CHECK_RUN_ID` to a successful review check on the fixture's current head with measured details. Run the command regression.

   ```bash
   PR_AGENT_LIVE_REVIEW_DETAILS_COMMAND_TEST=1 go test -tags=integration ./cmd/pragent-ops \
       -run TestLiveReviewDetailsCommandRepairsAndRepeats -count=1 -v
   ```

   Require the dry run to preserve the comment. Require repair to restore the source statistics, remove the failure notice, complete the checkpoint, and save a private backup. Require repetition to leave the comment unchanged and cleanup to restore its original body.

## Verify hidden review body cleanup

The live regression verifies dry-run and apply idempotence on a fixture with already-empty native bot decision bodies. Use an open, non-draft test pull request with one completed current-head bot summary, a current bot rejection, and an older dismissed bot rejection with a lower review ID. The configured [recovery-test pull request](../deploy/cloudflare/recovery-test.json) is also supported when it satisfies those conditions.

1. Set `PR_AGENT_LIVE_REPOSITORY`, `PR_AGENT_LIVE_PULL_REQUEST`, `PR_AGENT_LIVE_INSTALLATION_ID`, and `PR_AGENT_LIVE_GITHUB_APP_KEY_FILE` for the selected fixture.
2. Run the regression from the repository root.

   ```bash
   PR_AGENT_LIVE_REVIEW_BODIES_TEST=1 go test -tags=integration ./cmd/pragent-ops \
       -run TestLiveReviewBodiesPreservesEmptyReviewDecisions -count=1
   ```

3. Require the dry run and repeated apply to preserve review IDs, decisions, metadata, summary, and inline comments. Require the all-empty selection not to create a new backup file.
4. Verify that the dismissed review's original requested-changes decision remains available from GitHub's timeline after body cleanup.

## 9. A lost delivery is replayed, not dropped

While the container is cold starting or crash looping, deliveries used to die:
GitHub delivers a webhook once, so 33 deliveries returned 500 during one
outage and the affected pull requests were left with a required check that
never appeared, blocked without any visible record.

Kill the container (a deploy does it) and open a pull request in the same
minute.

Expect: `webhook queued for replay` in the Worker log, a 202 to GitHub, then
`webhook replayed` once the container answers, and the check appears without
any human touching the pull request. Deliveries the service itself answers,
including 4xx refusals, are never replayed.

## 10. A forged marker cannot skip the review

Post a comment on a test pull request impersonating the state marker with
`last_reviewed` at the head, from any account that is not the app.

Expect the run to ignore it entirely: authorship is the gate and the marker
only locates the comment behind it. Trusting the marker alone would let any
commenter mark code reviewed.

## 11. Killing the process loses only the Stage 2 areas in flight

Kill the container mid-run on a multi-area pull request.

Expect the v2 checkpoint to keep every completed Stage 2 area in `completed_areas` without posting premature inline comments. The replayed delivery runs only pending Stage 2 areas and Stage 3 synthesis and posts each finding once.
