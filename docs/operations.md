
# Operations

The service reviews changed repository content, pull request titles and descriptions, and commit messages. It reports a verdict for the current head and current metadata revision.

Each review reads repository content from a temporary snapshot of the exact reviewed commit. The service downloads each required revision once, builds a local Git manifest, and searches local files. It deletes the snapshots when the review ends.

During review, each stage can request bounded diff slices (`read_diff`), supporting files at the reviewed head or base commit (`read_file`), repository literal searches (`search_repository`), and public documentation or dependency source (`read_url`). The service returns bounded, untrusted evidence and continues the stage within its configured turn and byte budgets. When an inspection fails or exhausts its budget, the service asks the model to finish with the evidence already gathered. The usage report includes every continuation. Supporting files do not create finding targets.

## Review lifecycle

The service accepts `opened`, `reopened`, `ready_for_review`, `synchronize`, and `edited` pull request events. Draft pull requests require a `ready_for_review` event. Each admitted review receives a `PR-Agent Review` check.

Mention `@goodkind-io-pr-agent` in a new top-level pull request comment to request a full review. A review label also requests a full review. Top-level human replies on a pull request with open pull-request-level findings trigger `issue_comment` re-evaluation of those findings without running a full file review. Replies to the service's inline findings and changes to thread resolution refresh the verdict. The GitHub App requires `issue_comment`, `pull_request_review_comment`, `pull_request_review_thread`, and `pull_request` subscriptions.

Reviews examine current pull request source and metadata. The service updates one summary comment with the purpose, changes, verdict, optional scope note, any pull-request-level findings, and collapsed review details. File findings appear inline. Title, description, and commit-message findings identify their source lines in the native rejection review. The reviewer includes an exact replacement or deletion when a safe correction is available. A verified metadata defect still requests changes when an exact correction is unavailable. The summary does not repeat metadata findings. Review details report models, duration, usage, estimated cost, coverage, and thread identifiers.

The hidden state marker and v2 checkpoint record the last reviewed commit, the Stage 1 review plan, pending and completed Stage 2 areas, prose audit status, open pull-request-level findings, run identifier, status, and review context identity. Every summary update includes the marker. Resumed reviews reuse compatible completed Stage 2 areas and prose audit results without posting premature inline comments. A changed comparison, rule policy, or pull request context invalidates incompatible checkpointed work.

A title or description edit requires reassessment when it changes the saved review context. The service checks each previous metadata finding against the current field before clearing it. An empty fresh review result does not resolve previous findings. Missing, uncertain, invalid, or failed assessments preserve those findings and prevent approval. When edit coalescing is enabled, distinct deliveries postpone the queued review until the configured interval has elapsed since the latest edit. Superseded queued checks conclude `skipped` without model requests. A base-branch change, an edit to another field, or an edit without field details starts an immediate full review. Explicit full-review triggers also supersede pending metadata edits.

Pull requests within `human_review.small_pr_max_files` and `human_review.small_pr_max_diff_bytes` take the small pull request fast path. The fast path skips Stage 1 orientation and runs one unified technical review pass in parallel with the dedicated prose audit pass. Larger pull requests enter the full three-stage pipeline. Stage 1 reads the local Git manifest and groups changed files into prioritized `deep`, `skim`, and `skip` areas without refusing pull requests at a fixed file count limit. Stage 2 runs bounded area workers and the dedicated prose audit pass in parallel, pulling diffs on demand through `read_diff` and saving completed area results in the v2 checkpoint. Stage 3 synthesizes findings across all completed areas, filters duplicates and contradicted candidates, attaches cross-file defects to the closest edited anchor or records fallback `PRFindings`, writes the summary and neutral scope note, and publishes final inline comments together with the verdict.

Each model request has a separate timeout. Interrupted Stage 2 runs preserve completed areas in the v2 checkpoint and do not post premature inline comments or submit a verdict until Stage 3 completes. A temporary model or publication failure preserves pending Stage 2 work for retry.

Automatic reassessment queues failed reviews, unfinished Stage 2 runs, and failed discussion refreshes. The queue persists one record per pull request across container restarts. Each retry reads the current head and metadata before checking that the pull request remains open, unmerged, and ready for review. The retry resumes completed Stage 2 checkpoints without forcing another full review.

Reopening a pull request or marking a draft ready for review restarts queue evaluation for the current head and metadata. The new generation rejects delayed results from the earlier lifecycle. A current completed assessment can end evaluation without another model request.

The queue waits for measured app quota availability. Other operational failures use exponential backoff. A successful check does not end retry when the assessment remains incomplete. A completed assessment ends retry even when an unresolved finding requires changes. The summary reports the scheduled retry time and reassessment identifier.

The service measures complete serialized provider requests, including system instructions, response schemas, source rows, and supporting context. It trims optional context and batches prose audit chunks within the configured request byte budget while preserving exact source coordinates.

The manifest builder applies configured generated, dependency, vendor, and binary auto-skip rules as advisory signals for Stage 1 triage. Submodule review examines the parent repository's old and new commit pointers and related parent configuration without retrieving nested upstream file differences. Unrecognized non-source tooling files do not withhold approval.

Each finding requires source evidence and a valid target. Technical area passes apply only technical rules, while the dedicated prose audit pass applies only prose rules. The loaded rule policy determines importance before the publication threshold applies. Duplicate identities suppress repeated findings. The service reconciles its existing threads against current source before publication.

An open bot file thread, an actionable metadata finding, or an open pull-request-level finding (`PRFindings`) requires `request_changes`. Approval requires completed review stages without open actionable findings. A discussion refresh reviews missing or changed metadata and re-evaluates open `PRFindings` before approval. The service checks the head and metadata revision again before publishing a verdict.

The service reuses a standing rejection even when its findings change. It preserves the review body while the same prose defects and corrections still apply. If the feedback changes, the service edits the review body when the review covers the current commit and already has a body. If the review has an empty body or covers an earlier commit, the service shows new or changed prose feedback in the existing summary comment. The service continues to publish new file findings inline.

The service submits approvals without review bodies. After a new commit passes review, the service reuses its standing approval unless per-commit approval is enabled. The [summary link template](../config/templates/native.summary_link.md.tmpl) adds a backlink to rejection bodies that display metadata findings.

An unexpected terminal failure dismisses the latest bot decision when that decision requests changes. A newer approval or dismissal prevents withdrawal of an older rejection. Automatic reassessment can restore a rejection after a verified failure withdrawal. A human reviewer's dismissal prevents restoration of the rejection. Missing dismissal evidence defers reassessment.

Caller cancellation, exhausted quota, and rate limits do not withdraw the verdict. A successful provider fallback does not count as a terminal failure.

The summary and check report the recognized failure class and run identifier. Collapsed failure details report the failing provider, model, HTTP status, and recognized error code. The private service log stores raw provider messages. Public log fields use service-defined measurements, identifiers, and wording. Inspect the private records using [logs.md](logs.md).

## Configure the service

The service uses the Responses API unless a provider selects `chat_completions` or `gemini`. The Gemini integration uses Google's Go SDK. Each API streams one response per review stage over HTTP.

Edit [runtime.json](../runtime.json) to set the models, publication threshold, review limits, and service port. Merge the change to deploy it. The release packages the file into the Go container and Worker. The Go service reads it at startup. The Worker signs the review limits on each webhook. A new limit applies to the next review without restarting the container.

| Setting | Value |
| --- | --- |
| `GITHUB_APP_ID`, `GITHUB_BOT_LOGIN` | Existing GitHub App identity |
| `PROVIDERS` | Provider IDs, endpoints, models, and Cloudflare secret binding names |
| `PROVIDERS[].api_kind` | Select `responses`, `chat_completions`, or Google's native `gemini` API |
| `PROVIDERS[].reasoning_effort` | Reasoning effort for every review stage sent to that provider; select a level supported by the configured model |
| `PROVIDER_PRIORITY` | Provider IDs in request order |
| `PROVIDER_FAILURE_POLICY` | `any_failure` selects the next provider after any unsuccessful attempt; `recoverable` selects it only for quota, rate-limit, or availability errors |
| `PROVIDERS[].request_timeout` | Positive duration for one provider attempt; omit it to use the review timeout |
| `PROVIDERS[].max_output_tokens` | Maximum output tokens per request for one provider; omit or set `0` to use 8,000 |
| `PROVIDERS[].omit_max_output_tokens` | Omit the output token limit for a backend that rejects it |
| `PROVIDERS[].omit_text_format` | Omit JSON schema enforcement for a backend that rejects it; the system prompt still requests JSON matching the schema |
| `PROVIDERS[].auto_router_cost_tier` | Set the OpenRouter auto router's cost tier; `low` favors inexpensive models |
| `PROVIDERS[].disabled` | Keep the provider configured without sending it requests |
| `PROVIDER_BUDGET_URL` | Worker endpoint that records reported usage after model requests |
| `SERVICE_FAILURE_APPEARANCE` | Choose whether each service failure class blocks the check |
| `SERVICE_FAILURE_VERDICT_POLICY` | `dismiss_latest_block` withdraws the latest bot rejection after an unexpected terminal failure; `preserve` retains that rejection |
| `REVIEW_MIN_IMPORTANCE` | Minimum published importance from `1` through `10` |
| `REVIEW_APPROVE_EACH_COMMIT` | Set `true` to submit an approval for each newly reviewed clean head; set `false` to reuse the latest standing approval |
| `REVIEW_RULE_IMPORTANCE` | Fixed importance values indexed by stable rule ID |
| `REVIEW_RULES_FILE` | Required path to the external rule catalog |
| `REVIEW_PROMPTS_FILE` | Required path to the external stage prompt templates |
| `REVIEW_SERVICE_FILE` | Required path to review execution and presentation settings |
| `REVIEW_TEMPLATES_DIR` | Required directory of Markdown output templates |
| `REVIEW_WORKERS` | Maximum reviews that can run at once |
| `REVIEW_MAX_FILES`, `REVIEW_MAX_CHUNKS` | Deprecated compatibility settings for rollout; the service accepts both fields in runtime configuration without enforcing legacy file or chunk refusal gates |
| `REVIEW_CHUNK_TIMEOUT` | Timeout for one model request |
| `REVIEW_CHUNK_CONCURRENCY` | Maximum Stage 2 area and prose workers that run concurrently within one review |
| `REVIEW_MAX_PROMPT_BYTES` | Complete serialized provider request budget, in bytes |
| `REVIEW_MODEL_PRICING` | Estimated dollars per million input, cached input, and output tokens by model |
| `PORT` | Sets the container listener port and the Worker connection port |
| `CONTAINER_SLEEP_AFTER` | Container idle duration |
| `LOG_FORWARD_URL` | Service log destination |
| `REASSESSMENT` | Enables persistent automatic retries and configures `queue_url`, `initial_delay`, `maximum_delay`, `maximum_attempts`, `ttl`, `terminal_retention`, and `retry_declined` |
| `REASSESSMENT.metadata_settle_interval` | Set a positive duration with reassessment enabled to wait for title and description edits to stop. Omit the field or set `0s` to process those edits immediately. |

The usage estimate uses configured paid list rates. It does not subtract free-tier usage or [complimentary data-sharing tokens](https://help.openai.com/en/articles/10306912-sharing-feedback-evaluation-and-fine-tuning-data-and-api-inputs-and-outputs-with-openai). The report marks an unpriced model as unknown. The token limit applies to the provider's requests from this service.

Keep `GITHUB_PRIVATE_KEY`, `GITHUB_WEBHOOK_SECRET`, and the provider credentials in Cloudflare secret bindings. Set each provider's binding names in the runtime configuration. The Go service rejects secret values in that file.

## Configure finding details

Use the [rule-change procedure](#change-review-rules) to edit `metadata_findings_display` and select how the native rejection displays title, description, and commit-message findings.

| Value | Display |
| --- | --- |
| `expanded` | The rejection displays the complete Prose findings section. |
| `collapsed` | The rejection puts the section inside a disclosure labeled Prose findings. |
| `hidden` | The rejection omits the section. Review decisions and stored findings remain active. |

The renderer excludes findings with IDs that already appear in published inline comments. Findings that GitHub refused to publish inline remain in the summary. The service stores those unpublished findings separately so later thread refreshes can compare their IDs. Older summaries without that record retain their unpublished findings until a full review writes the record.

## Configure hybrid review stages

Edit the `human_review` object in `config/review-service.json` using the rule-change procedure below. The service validates every field at startup and requires positive limits.

| Setting | Default | Behavior |
| --- | --- | --- |
| `human_review.small_pr_max_files` | `12` | Maximum changed non-auto-skipped files for the small pull request fast path |
| `human_review.small_pr_max_diff_bytes` | `40000` | Maximum total diff bytes for the small pull request fast path |
| `human_review.max_deep_areas` | `8` | Maximum `deep` priority areas that Stage 1 orientation keeps |
| `human_review.max_skim_areas` | `4` | Maximum `skim` priority areas that Stage 1 orientation keeps |
| `human_review.inline_area_diff_bytes` | `32000` | Diff byte budget that Stage 2 preloads into an area prompt before the model calls `read_diff` |
| `human_review.max_deep_turns` | `6` | Maximum inspection and review turns for one `deep` priority Stage 2 area |
| `human_review.max_skim_turns` | `2` | Maximum inspection and review turns for one `skim` priority Stage 2 area |
| `human_review.max_area_evidence_bytes` | `160000` | Cumulative inspection evidence byte cap across turns for one Stage 2 area |
| `human_review.max_orient_turns` | `2` | Maximum turns for Stage 1 orientation |
| `human_review.max_orient_requests` | `6` | Maximum inspection requests per Stage 1 orientation turn |
| `human_review.max_synthesis_requests` | `4` | Maximum verification inspection requests during Stage 3 synthesis |

## Configure file review scope

Edit `file_classification` in `config/review-service.json` using the rule-change procedure below to configure deterministic manifest auto-skip detectors and path rules. Trusted detectors and path exclusions mark generated, vendor, binary, and lockfile artifacts as advisory `auto_skip` entries in the local Git manifest. Review overrides require direct content review.

File review settings:

| Setting | Behavior |
| --- | --- |
| `file_classification.allowed_exclusions` | Permits content exclusions for selected categories after evidence validation. |
| `file_classification.trusted_detectors` | Selects generated, vendor, binary, and repository attribute detectors with an allowed content kind and explanation. |
| `file_classification.header_patterns` | Selects explicit generated declarations in the initial comment header using Go regular expressions. |
| `file_classification.maximum_header_bytes` | Bounds the initial source bytes inspected by configured header patterns. |
| `file_classification.path_exclusions` | Selects artifact paths or basenames to exclude with an allowed content kind and explanation. |
| `file_classification.review_overrides` | Requires content review for matching paths before applying exclusions. |
| `file_classification.maximum_evidence_bytes` | Bounds contextual classification evidence. |
| `file_classification.maximum_preview_bytes` | Bounds individual source previews for uncertain classifications. |
| `file_classification.maximum_direct_review_bytes` | Requires contextual classification when an unexcluded patch exceeds this size. |
| `file_classification.uncertain_content_prefixes` | Identifies opaque content that requires contextual classification. |
| `file_classification.instructions` | Defines shared scope guidance, including parent-only submodule review. |
| `file_classification.path_instructions` | Adds trusted guidance for paths matching Go `path.Match` patterns. A star matches within one path component. |
| `file_classification.maximum_reason_bytes` | Bounds each persisted assessment reason. |
| `file_classification.maximum_evidence_references` | Bounds the supplied evidence references in each assessment. |
| `file_classification.maximum_persisted_bytes` | Bounds the complete hidden assessment record and visible assessment table separately. An incomplete record cannot justify approval. |
| `file_assessments_display` | Selects `collapsed`, `expanded`, or `hidden` assessment details without changing review decisions. |
| `relationship_review.enabled` | Adds joint source review for related fragments from separate requests. |
| `relationship_review.maximum_pairs` | Bounds joint assessments. Necessary relationships beyond the limit remain explicit gaps. |

The reviewer can exclude ciphertext during a credential rotation when parent source establishes the relevant behavior. Hidden permission changes still require evidence about those permissions. Marked generated SQL uses the configured exclusion policy; a review override can require direct SQL inspection. Classification reasons and evidence references appear in Review details by default.

## Configure provider order

List every configured provider ID once in `PROVIDER_PRIORITY`, including providers marked `disabled`. Put the preferred provider first. The service rejects incomplete providers and invalid priority lists at startup.

The configured `any_failure` policy selects the next enabled provider after an unsuccessful request, timeout, invalid response, or provider adapter panic. Each provider receives one attempt with a separate timeout. Parent cancellation stops provider selection. The service accepts a provider response after the stage's decoding and validation succeed.

OpenAI bills requests outside its complimentary data-sharing allowance at normal API rates.

Set `disabled` to keep a provider available in the configuration without sending it requests. The service still validates that provider and its credentials. At least one provider must stay enabled.

Set `SERVICE_FAILURE_APPEARANCE` to choose whether each service failure class blocks the check. The available classes are `usage_exceeded`, `rate_limited`, `daily_budget`, `provider_unavailable`, `deadline`, `panic`, and `other`.

Set a class to `fail` to preserve the existing blocking conclusion. An aborted run concludes with `failure`. A run with unread chunks concludes with `action_required`.

Set a class to `pass` to conclude the check with `success`. Every failure class in the run must be set to `pass`. One passing class cannot hide a blocking class. An omitted class remains blocking.

The shipped configuration treats app quota exhaustion and provider allowance exhaustion as nonblocking. An incomplete review publishes no approval.

The selected appearance changes only the check conclusion. The check title and the summary comment still report the recognized failure class. The run publishes no review verdict.

Unread chunks stay pending. Automatic reassessment retries those chunks when enabled. A later push includes the pending chunks and new changes.

The shipped reassessment configuration imposes no attempt or age limit. Set a positive `maximum_attempts` or `ttl` to impose a limit. Set `retry_declined` to retry admission after a size or review-limit change. A declined review does not count as completed coverage.

Configure each provider's quota fields using the [quota reference](quotas.md). Select input and output when matching OpenAI's complimentary data-sharing allowance. Keep the quota endpoint and its Durable Object binding configured when any provider has a cap.

Set both `cf_access_client_id_binding` and `cf_access_client_secret_binding` for a provider behind Cloudflare Access. Omit both fields for public endpoints.

Change credentials through Cloudflare secret bindings. Set each provider's `api_key_binding` to its Cloudflare secret name, and upload the secret before merging the runtime configuration. The Go service validates the runtime configuration and available credentials at startup.

## Run the container

Deploy `ghcr.io/agoodkind/pr-review-agent` by digest. The image runs as user `65532:65532` and contains no shell.

Use `GET /health` for container readiness. Use `GET /` for the routed service status. Neither endpoint sends a model request.

## Deploy a release

The deployment command starts an independent candidate application while the gateway continues selecting the active application. A failed candidate does not change the selected service. After the candidate returns HTTP `200` with the expected `X-Pr-Agent-Revision`, the gateway uses that candidate for readiness and retains review deliveries in its durable queue. The command finishes or stops the old process before enabling candidate review work. The old application and its image remain available for recovery.

1. Install the Cloudflare dependencies with `npm ci` from the deployment directory. Set the public origins, independent Worker names, and elapsed readiness limits in [deployment.json](../deploy/cloudflare/deployment.json).

   | Setting | Purpose |
   | --- | --- |
   | `gateway_origin` | Public endpoint that continues serving accepted webhook traffic. |
   | `slots` | Exactly two independent Worker names and their public readiness origins. |
   | `candidate_timeout` | Maximum elapsed wait for each readiness, draining, or handoff stage. |
   | `probe_interval` | Elapsed interval between readiness checks. |

2. Read the current selection and test gateway readiness without changing Cloudflare:

   ```bash
   go run ./cmd/pragent-ops deploy --preflight \
       --account-token-file /path/to/cloudflare-account-token
   ```

   Run this command from the repository root. The account token creates a temporary credential with Workers Scripts Read permission. The command revokes that credential and verifies rejection before it returns. Use `--token-file` instead when a suitable scoped credential already exists. The command derives the account and gateway name from the Wrangler template. An existing slot must bind the gateway's `RuntimeConfiguration` entrypoint before the command can replace that slot. An unknown active service stops deployment.
3. Set `PR_REVIEW_AGENT_IMAGE` to the verified immutable image digest, `EXPECTED_REVISION` to the full release commit, and `CLOUDFLARE_API_TOKEN` to a credential with Worker and Container deployment permission. Run `npm run deploy` from the Cloudflare deployment directory.

   The wrapper writes the credential to a temporary file with mode `0600` and invokes `pragent-ops deploy`. The command verifies gateway control support before starting the handoff. The gateway retains the selected service binding during quiescence and enables candidate review work only after the old process stops. Final promotion selects the candidate and clears the handoff in one gateway upload. Every gateway upload uses `--containers-rollout=none` to preserve the existing container application.
4. Require a successful result with `promoted:true`. Retain the private evidence directory from the command output. The directory contains stage logs and the selected Worker identifiers. Release jobs use the same command and serialize Cloudflare deployments.

Run the same deployment command to resume an interrupted handoff. The command reuses the recorded candidate and revision without replacing its image. Initial candidate warmup and inactive-slot draining use each slot's public origin. Resuming a recorded handoff checks readiness through the gateway's saved candidate service binding. Durable queue retries can also finish quiescence and resume candidate review work. When a command requests a different revision, it first finishes the existing handoff and reports that the requested release remains pending. Run the command again to deploy that requested release.

## Change review rules

1. Edit the [rule catalog](../config/review-rules.json) or [prompt configuration](../config/review-prompts.json) to change agent instructions. Preserve each rule's `id` when changing its title or instructions. The service requires both files at startup.

   Set a rule's `deduplication` to `location` when each source occurrence requires a separate correction. Use `defect` when one correction can resolve findings at several locations.
2. Edit [service settings](../config/review-service.json) to change detectors, exclusions, execution limits, presentation, or permitted `failure_codes`. The service requires that file at startup.
3. Edit the Markdown files in the [output template directory](../config/templates) to change fixed review messages. The service requires every configured template at startup.
4. Set `REVIEW_RULE_IMPORTANCE` in the public runtime configuration to override a rule's model score. For example:

   ```json
   "REVIEW_RULE_IMPORTANCE": {
     "shared_boundaries": 8
   }
   ```

   The catalog's category settings define fixed importance and which rules apply to generated review text. The shipped catalog does not fix importance for any category. A rule without fixed category importance or an override uses the model's score. `REVIEW_MIN_IMPORTANCE` controls publication after the service applies these scores.
5. Run `go test ./internal/domain ./internal/review ./internal/openai ./internal/config` and `make build`. Verify findings and corrections with the live procedure in [acceptance.md](acceptance.md), then merge the change to deploy it.

6. Confirm that the Release workflow completed successfully. Use the [release deployment procedure](#deploy-a-release) for manual deployment.

## Clear hidden review bodies

GitHub rejects body updates through its `PUT` endpoint when the submitted review body is empty. The command stores the original text in a local private backup and retains native review decisions.

The command selects the configured bot's approvals, requests for changes, and dismissed reviews when each body contains a valid review marker and no visible text. Cleanup requires one completed bot summary covering the current head. Already-empty bodies require no update.

GitHub rejects an empty body on some change-request reviews. Dismissing such a review changes its recorded decision and requires a separate operator decision; body cleanup never dismisses reviews automatically.

Use `--link-summary` to prepend the configured summary permalink to each hidden-only review body. The command copies the existing hidden recovery data after the link. This mode preserves the native decision and supports change-request reviews that GitHub refuses to clear. Repeating it does not change an already-linked review.

1. Select the repository, pull request number, installation ID, and matching GitHub App private-key file. Run the command from the repository root to inspect the eligible IDs and native states.

   ```bash
   go run ./cmd/pragent-ops review-bodies \
       --repository OWNER/REPO --pull-request NUMBER \
       --installation-id INSTALLATION_ID \
       --app-private-key-file /path/to/github-app.pem
   ```

   Replace the uppercase target placeholders with explicit values. Use `--app-id` and `--bot-login` to override the configured identity. The command requires no provider credentials or webhook secret.

   Repeat `--review-id` with each exact identifier to restrict cleanup. Every requested identifier must identify an eligible or already-empty review.
2. Apply cleanup after confirming the selected review IDs. Choose a backup path that does not exist.

   ```bash
   go run ./cmd/pragent-ops review-bodies \
       --repository OWNER/REPO --pull-request NUMBER \
       --installation-id INSTALLATION_ID \
       --app-private-key-file /path/to/github-app.pem \
       --apply --backup-file /path/to/new-private-backup.json
   ```

   The command saves the original review bodies and verification snapshots in the new backup with mode `0600` before changing GitHub bodies.
3. Require a successful result with unchanged review IDs and states, summary comments, and inline comments. The command verifies those values after cleanup. A mismatch causes restoration attempts for bodies the command changed. The command reports restoration failures and does not overwrite an unexpected nonempty body. Retain the private backup after cleanup.

   A rejected GitHub update records the review identifier, operation, HTTP status, and native error in a private file ending in `.error.json` beside the backup. Public output contains only the status and diagnostic path.

## Restore review details

The `review-details` command restores the Review details section from an exact successful review check on the current head. It preserves the summary's verdict and metadata findings, refreshes the inline thread counts, and verifies native reviews and pull request metadata without changing them.

1. Select the summary comment and the successful source check. Run the command without `--apply` to validate both records and inspect whether the summary requires repair.

   ```bash
   go run ./cmd/pragent-ops review-details \
       --repository OWNER/REPO --pull-request NUMBER \
       --installation-id INSTALLATION_ID \
       --summary-comment-id COMMENT_ID --source-check-run-id CHECK_RUN_ID \
       --app-private-key-file /path/to/github-app.pem
   ```

2. Repeat the command with `--apply --backup-file /path/to/new-private-backup.json` to save the original records before updating the comment. Retain the private backup after the command verifies the restored comment. A repeated repair does not update an unchanged comment.

The command can complete a failed checkpoint only when the checkpoint records complete coverage of the current head, the stored metadata assessment matches the current pull request revision, and the latest bot review approves that head. It does not submit reviews or send model requests.

## Resume reviews

The GitHub App installation controls webhook delivery. A suspended installation cannot start new reviews. Set `GITHUB_APP_KEY_FILE` to the matching private key path, `GITHUB_APP_ID` to the deployed App ID, and `GITHUB_APP_INSTALLATION_ID` to the account's installation ID. After a successful release, run:

```bash
python3 scripts/resume-github-app.py \
    --key-file "$GITHUB_APP_KEY_FILE" \
    --app-id "$GITHUB_APP_ID" \
    --installation-id "$GITHUB_APP_INSTALLATION_ID"
```

The script requires Python 3 and OpenSSL. Add `--status` to inspect the installation without changing it. Without that flag, the script resumes a suspended installation and confirms that GitHub reports it active. Existing failed checks do not rerun automatically. Add a temporary `test-review-agent-` label to a suitable pull request when a same-head review is required, then remove the label after checking the completed `PR-Agent Review` result.

## Test the service locally

Start Docker with Compose support and install Node.js 24. Run the following commands from the repository root.

1. Build the Linux service with the existing release command:

   ```bash
   make release RELEASE_PLATFORMS=linux/amd64 RELEASE_STAGE=compile
   ```

2. Set the full source commit for that binary and run the local harness:

   ```bash
   PRAGENT_SERVICE_TEST_BINARY=dist/pr-review-agent_linux_amd64/pr-review-agent \
   PRAGENT_SERVICE_TEST_REVISION=FULL_SOURCE_COMMIT \
   make test-service
   ```

   Replace `FULL_SOURCE_COMMIT` with the binary's full source commit. To test an image already available in local Docker, set `PRAGENT_SERVICE_TEST_IMAGE` instead of `PRAGENT_SERVICE_TEST_BINARY`.

The harness uses [compose.yaml](../deploy/cloudflare/test/compose.yaml) to start an isolated Docker daemon and test runner. Wrangler creates its containers and temporary images inside that daemon. Each invocation uses a separate Compose project. The wrapper removes the project's containers, networks, and volumes after success, failure, or interruption with `SIGINT` or `SIGTERM`. It prints the project name and private evidence directory. A cleanup failure reports the project that still requires removal.

## Verify a release

The Worker stores each signed GitHub delivery before forwarding the delivery to the container. The Durable Object retains the delivery until the service confirms that the review has finished or the event requires no review. The replay alarm retries pending deliveries after a container interruption.

1. Confirm that the routed service answers `GET /` with HTTP `200` and the expected `X-Pr-Agent-Revision`. The gateway answers `GET /health` without checking the review application.
2. Compare the deployed Worker version and container image digest with the release record.
3. Confirm that a newly admitted delivery produces a completed `PR-Agent Review` check.
4. Inspect Worker logs for `webhook review overdue` if a check remains in progress after the container has recovered. Match the delivery identifier with the GitHub webhook.

Use the [isolated deployment harness](../deploy/cloudflare/scripts/test-deployment.mjs) to test candidate rejection and promotion without production traffic. Run the harness from a clean checkout. The harness publishes separate test images with isolated runtime configuration, creates generated test Workers, records continuous availability samples and application images, and cleans up the registered Cloudflare resources. Each source archive requires a valid packaging attestation for its exact commit. The result records the controller's full source revision from its build metadata.

```bash
node deploy/cloudflare/scripts/test-deployment.mjs \
    --account-token-file /path/to/cloudflare-account-token \
    --baseline-run BASELINE_RUN_ID --baseline-revision BASELINE_COMMIT \
    --baseline-worker-revision PRIOR_WORKER_COMMIT \
    --candidate-run CANDIDATE_RUN_ID --candidate-revision CANDIDATE_COMMIT
```

Select distinct full application commits and their completed CI packaging runs. Select the prior Worker commit for the initial gateway. The harness uploads the current committed Worker during deployment and checks the transition from the prior Durable Object implementation. The default candidate timeout permits Cloudflare's deferred code update; use `--candidate-timeout` to change the elapsed limit. Authenticate `gh` with package publication permission and start Docker before running the harness. The command prints its private evidence directory after successful cleanup and credential revocation. Preserve that directory if a check fails.

Test discussion webhooks against the deployed service:

1. Keep the pull request in [recovery-test.json](../deploy/cloudflare/recovery-test.json) open with at least one unresolved review thread started by the PR Agent.
2. Authenticate `gh`.
3. Run `go run ./cmd/pragent-live-webhooks` from the repository root.

The command confirms that an untagged comment starts no review. A tagged comment must produce a complete forced review. An inline reply, thread resolution, and thread restoration must each create a distinct successful check on the unchanged head. The command deletes its test comments and verifies the original thread state, including after a failed assertion. Completed check runs remain in GitHub history.

The live recovery test sends `SIGKILL` to the single production container. Any other active reviews also stop and depend on delivery replay. Run the test when that interruption is acceptable.

1. Keep the configured test pull request open. Set the repository, pull request number, and label names in [recovery-test.json](../deploy/cloudflare/recovery-test.json) if the test pull request changes.
2. Authenticate `gh` and Wrangler. Run `npm ci` in `deploy/cloudflare`.
3. Run `go run ./cmd/pragent-live-recovery` from the repository root.

The command starts a forced review, interrupts the container after GitHub marks the new check in progress, and requires the original check to complete successfully. It also requires live Worker logs to record the interruption and the resumed delivery. The command removes both labels from the pull request after the test.

Verify release archives and the container attestation against this repository:

```bash
gh attestation verify <archive> --repo agoodkind/pr-review-agent
gh attestation verify oci://ghcr.io/agoodkind/pr-review-agent@<digest> \
    --repo agoodkind/pr-review-agent
```

Inspect the immutable image before deployment:

```bash
docker buildx imagetools inspect \
    ghcr.io/agoodkind/pr-review-agent@<digest>
```

Require only `linux/amd64`. Record the digest and current Worker version before deployment.

## Recover a failed deployment

An unsuccessful candidate does not change the gateway's selected application. Inspect the private stage log before attempting another deployment. Do not replace the active image to repair a candidate startup failure.

If the container is unavailable, restore its recorded image digest and verify the routed `GET /` response. The Durable Object retains accepted deliveries during the outage. After recovery, confirm that the replay queue has settled each accepted delivery. For events requiring review, inspect the affected pull request for a completed `PR-Agent Review` check. If a check remains in progress after the next retry interval, inspect the Worker log by delivery identifier and the service log by run identifier before requesting another review.
