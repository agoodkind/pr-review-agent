# Prove the durable review works

Run these live checks after a release changes review behavior. Confirm the
deployed image digest before testing.

## Verify one provider

1. Set `PR_AGENT_LIVE_PROVIDER_ID` to a configured provider ID and `PR_AGENT_LIVE_API_KEY_FILE` to its private credential file. Set `PR_AGENT_LIVE_SIGNING_KEY_FILE` when the provider has an app quota.
2. Run the live test from the repository root:

   ```bash
   go test -tags=integration ./cmd/pragent-ops -run TestLiveProviderProbe -count=1
   ```

3. Confirm that the test passes. It requires one successful model request with reported token usage. It uses the configured API, model, reasoning effort, and output limit. It publishes no GitHub review.
4. Verify quota fallback with the configured provider credential. This test uses three real model responses and waits for a one-minute window to expire:

   ```bash
   PR_AGENT_LIVE_QUOTA_TEST=1 go test -tags=integration ./internal/quota \
       -run TestLiveReviewChecksMultipleWindowsAndChargesEachResponseOnce -count=1
   ```

   The test checks minute-limit denial, fallback, recovery after expiry, and one usage record per response in real local Cloudflare storage.

5. Verify unexpected-error fallback with an enabled provider that has no app quota:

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
5. Confirm that compliant comparison passages produce no findings. Preserve the source provenance and policy hashes when comparing releases.

The command publishes no GitHub review. A request failure or missing usage is an incomplete evaluation. The command returns a failure when a completed case misses an expected violation, reports an unexpected finding, or proposes a prohibited correction action.

## Verify repeated prose findings

The live test commits temporary prose changes to a dedicated pull request and waits for the deployed reviewer. Cleanup restores the original file and verifies its metadata. The test refuses to overwrite an unexpected branch update.

1. Select the open [prose fixture](https://github.com/agoodkind/goodkind.io/pull/353). Authenticate `gh` with read access to the pull request and write access to its metadata. Prepare a clean worktree on the fixture branch with Git push access and commit signing.
2. Set `PR_AGENT_LIVE_REPOSITORY`, `PR_AGENT_LIVE_PULL_REQUEST`, `PR_AGENT_LIVE_INSTALLATION_ID`, and `PR_AGENT_LIVE_GITHUB_APP_KEY_FILE` for the fixture. Set `PR_AGENT_LIVE_CLIPPED_PATH` to [docs/pr-agent-prose-fixture.md](https://github.com/agoodkind/goodkind.io/blob/codex/pragent-prose-fixture/docs/pr-agent-prose-fixture.md).
3. Set `PR_AGENT_LIVE_CLIPPED_WORKTREE` to the fixture worktree's absolute path. Run the test from the repository root after deploying the rule and duplicate-handling changes.

   ```bash
   PR_AGENT_LIVE_CLIPPED_CONTRASTS_TEST=1 go test -tags=integration ./cmd/pragent-ops \
       -run '^TestLiveClippedContrasts' -count=1 -v -timeout 75m
   ```

4. Require separate findings at importance 8 or higher for repeated file and description passages.
5. Require continued rejection after one correction.
6. Require approval after both corrections.
7. Require a new rejection after the test reintroduces the violation at another file location.
8. Confirm that cleanup restores the original file and description.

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
npx wrangler tail agoodkind-nano-pr-reviewer --format json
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
- the detail table carries duration, every reported token category, estimated
  cost, and the current thread identifiers and counts
- A native approval has no review body. Requested changes require actionable findings.
- The editable summary stores review details and checkpoint data.
- one run identifier on the check text, the comment marker, and every log line

## 2. The same delivery and the same head never review twice

Redeliver the webhook, or close and reopen the pull request at the same head.

Expect: `review job suppressed` in the log and no new model call, no new
comment, no new review. Proven live on 2026-08-30, and it is why replaying
webhook deliveries is safe.

## 3. A fixed pull request unblocks itself

On the pull request from proof 1, fix what the inline comment raised and push.

Expect:

- the thread the service opened resolves itself during reconciliation
- the verdict is recomputed and an approval replaces the standing block, with
  nobody dismissing anything. The service once wrote `CHANGES_REQUESTED` and
  never withdrew it; every recorded block before the redesign was cleared by
  hand
- the second run reviews only the delta: the log shows a compare fetch, never
  a second full file listing

Replying to or changing a thread triggers a verdict refresh without a push.
A new required check enters progress before the asynchronous refresh starts,
then completes with the verdict recomputed from current thread state.

## 4. Requested changes require an actionable inline finding

On a pull request where the run posts a new finding, expect the same run to
request changes with `Resolve the open inline findings.` The visible verdict
does not repeat their locations. GitHub connects the review to the inline
comments, and the collapsed details carry their thread identifiers and counts.
The verdict reads its threads after publication precisely so it cannot approve
over a defect it raised minutes earlier.

Make GitHub refuse the inline comment, or reject an omission without finding
a defect. Expect `COMMENT` and an `action_required` check when no actionable
inline finding remains. Repeat the delivery and refresh the threads: neither
operation may turn that result into approval or requested changes. The summary
retains any finding GitHub could not place inline.

## 5. An oversized delta is declined and stays declined

mlx-swift-lm 8 is the standing target: 200 changed files against the 100 file
budget. Trigger it with a reopen.

Expect:

- the comment says skipped and names the measured size
- the check concludes `action_required`, never `skipped` or `neutral`: GitHub
  counts both of those as satisfying a required check, and each of the two was
  shipped once before the suite caught it
- the marker's `last_reviewed` does NOT advance. It advanced once, and the
  next small push then measured only itself, approved, and would have merged
  the unreviewed range; a plain redelivery opened the same gate without even
  a push
- no review object is touched, and nothing retries
- a later small push is STILL declined, because the un-advanced baseline keeps
  the oversized range in every later delta. The way out is a person's: split
  the pull request, raise its budget, or ask for the review

## 6. Verify checkpoint recovery after a failed chunk

1. Select a test pull request with multiple chunks. Cause a provider request to fail after another chunk completes.
2. Confirm that the summary marker records unread chunks in `pending` and reviewed chunks in `completed`. Check the conclusion against `SERVICE_FAILURE_APPEARANCE`.
3. Confirm that the service submits no new approval or rejection after the failure. An unexpected failure must dismiss only the latest bot rejection. Quota and rate-limit failures must retain that decision.
4. Restore the provider and trigger reassessment. Require reuse of completed chunks, review of pending chunks, and no duplicate findings.
5. Confirm that public diagnostics contain the provider and recognized error details without raw provider messages or credentials.


## 7. Verify dismissal after an unexpected failure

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

1. Select an open, non-draft test pull request with an existing bot summary, no active bot approval or rejection, and no unresolved bot threads. Set `PR_AGENT_LIVE_REPOSITORY`, `PR_AGENT_LIVE_PULL_REQUEST`, `PR_AGENT_LIVE_INSTALLATION_ID`, and `PR_AGENT_LIVE_GITHUB_APP_KEY_FILE` for that fixture.
2. Set `PR_AGENT_LIVE_APPROVAL_OLDER_HEAD` to an earlier commit in the pull request and `PR_AGENT_LIVE_FAILURE_PROVIDER_ID` to a configured provider without Cloudflare Access requirements. The test uses an invalid provider credential because a completed assessment refresh must send no model request.
3. Run the regression.

   ```bash
   PR_AGENT_LIVE_APPROVAL_PUBLICATION_TEST=1 go test -tags=integration ./cmd/pragent-ops \
       -run TestLiveApprovalPublicationUsesEmptyBodiesAndDeliveryPolicy -count=1
   ```

4. Require approval reuse under the default policy, delivery overrides in both directions, one empty-body approval under the per-commit policy, and no duplicate approval on repetition. Require the original summary ID and checkpoint data to remain intact.

## Verify review details after a refresh failure

1. Select an approved, open test pull request with a completed current-head review and measured model usage. Configure its repository, pull request, installation, and App key inputs from the [unexpected-failure test](#7-verify-dismissal-after-an-unexpected-failure).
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

3. Require the dry run and repeated apply to preserve review IDs, decisions, metadata, summary, and inline comments. Require the all-empty selection to create no new backup file.
4. Verify that the dismissed review's original requested-changes decision remains available from GitHub's timeline after body cleanup.

## 8. A lost delivery is replayed, not dropped

While the container is cold starting or crash looping, deliveries used to die:
GitHub delivers a webhook once, so 33 deliveries returned 500 during one
outage and the affected pull requests were left with a required check that
never appeared, blocked with nothing a person could point at.

Kill the container (a deploy does it) and open a pull request in the same
minute.

Expect: `webhook queued for replay` in the Worker log, a 202 to GitHub, then
`webhook replayed` once the container answers, and the check appears without
any human touching the pull request. Deliveries the service itself answers,
including 4xx refusals, are never replayed.

## 9. A forged marker cannot skip the review

Post a comment on a test pull request impersonating the state marker with
`last_reviewed` at the head, from any account that is not the app.

Expect the run to ignore it entirely: authorship is the gate and the marker
only locates the comment behind it. Trusting the marker alone would let any
commenter mark code reviewed.

## 10. Killing the process loses only the chunks in flight

Kill the container mid run on a multi chunk pull request.

Expect the marker to keep every checkpointed chunk in `completed`. The replayed
delivery reviews only pending chunks and posts no duplicate findings.
The pre-redesign service lost the whole run: 31 logged timeouts came from one
shared ten minute clock over a 173 chunk diff, and death kept no progress at
all.
