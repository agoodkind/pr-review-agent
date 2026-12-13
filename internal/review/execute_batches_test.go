package review

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"goodkind.io/pr-review-agent/internal/config"
	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/policytest"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

type compareCall struct {
	base domain.HeadSHA
	head domain.HeadSHA
}

type fakeDiffBatchSource struct {
	mu          sync.Mutex
	comparisons map[compareCall]githubapp.Comparison
	compareErrs map[compareCall]error
	files       map[string]githubapp.FileContent
	readPaths   []string
	calls       []compareCall
}

func newFakeDiffBatchSource() *fakeDiffBatchSource {
	return &fakeDiffBatchSource{
		comparisons: make(map[compareCall]githubapp.Comparison),
		compareErrs: make(map[compareCall]error),
		files:       make(map[string]githubapp.FileContent),
	}
}

func (source *fakeDiffBatchSource) CompareTrees(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	base domain.HeadSHA,
	head domain.HeadSHA,
) (githubapp.Comparison, error) {
	key := compareCall{base: base, head: head}

	source.mu.Lock()
	source.calls = append(source.calls, key)
	err := source.compareErrs[key]
	comparison, ok := source.comparisons[key]
	source.mu.Unlock()

	if err != nil {
		return githubapp.Comparison{}, err
	}

	if !ok {
		return githubapp.Comparison{}, errors.New("unexpected CompareTrees call")
	}

	return comparison, nil
}

func (source *fakeDiffBatchSource) ListLocalCommits(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ domain.HeadSHA,
	_ domain.HeadSHA,
	_ int,
) ([]githubapp.PullRequestCommit, error) {
	return nil, nil
}

func (source *fakeDiffBatchSource) ReadFileAtRef(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	filePath string,
	_ domain.HeadSHA,
) (githubapp.FileContent, error) {
	source.mu.Lock()
	source.readPaths = append(source.readPaths, filePath)
	content, ok := source.files[filePath]
	source.mu.Unlock()

	if !ok {
		return githubapp.FileContent{}, githubapp.ErrSnapshotFileNotFound
	}

	return content, nil
}

func (source *fakeDiffBatchSource) recordedCalls() []compareCall {
	source.mu.Lock()
	defer source.mu.Unlock()

	return slices.Clone(source.calls)
}

func (source *fakeDiffBatchSource) recordedReads() []string {
	source.mu.Lock()
	defer source.mu.Unlock()

	return slices.Clone(source.readPaths)
}

type fakeBatchModel struct {
	reviewFn func(ctx context.Context, prompt string) (Completion, error)
}

func (model fakeBatchModel) Review(ctx context.Context, prompt string) (Completion, error) {
	return model.reviewFn(ctx, prompt)
}

func testPullRequestRef() domain.PullRequestRef {
	return domain.PullRequestRef{
		InstallationID: 42,
		Repository: domain.Repository{
			Owner: "goodkind",
			Name:  "pr-review-agent",
		},
		Number: 17,
		Head:   "head-sha-2",
	}
}

func TestIncrementalDiffComparesLastReviewedToHead(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	ref := testPullRequestRef()
	baseSHA := domain.HeadSHA("base-sha")
	lastReviewed := domain.HeadSHA("reviewed-sha-1")
	headSHA := domain.HeadSHA("head-sha-2")

	pr := githubapp.PullRequest{
		Number: ref.Number,
		Title:  "Incremental change",
		Base:   baseSHA,
		Head:   headSHA,
	}

	t.Run(
		"ancestor lastReviewed includes only delta files",
		func(t *testing.T) {
			t.Parallel()

			source := newFakeDiffBatchSource()
			source.comparisons[compareCall{base: lastReviewed, head: headSHA}] = githubapp.Comparison{
				MergeBase: lastReviewed,
				Files: []githubapp.ChangedFile{
					{
						Path:   "internal/service/delta.go",
						Status: "modified",
						Patch:  "@@ -1,2 +1,3 @@\n package service\n+var delta = true\n",
					},
				},
			}
			source.comparisons[compareCall{base: baseSHA, head: headSHA}] = githubapp.Comparison{
				MergeBase: baseSHA,
				Files: []githubapp.ChangedFile{
					{
						Path:   "internal/service/older.go",
						Status: "modified",
						Patch:  "@@ -1,2 +1,3 @@\n package service\n+var older = true\n",
					},
					{
						Path:   "internal/service/delta.go",
						Status: "modified",
						Patch:  "@@ -1,2 +1,3 @@\n package service\n+var delta = true\n",
					},
				},
			}
			source.files["internal/service/delta.go"] = githubapp.FileContent{
				Data: []byte("package service\nvar delta = true\n"),
			}

			manifest, err := diff.BuildIncrementalDiff(
				context.Background(),
				source,
				ref,
				pr,
				lastReviewed,
				policy,
			)
			if err != nil {
				t.Fatalf("BuildIncrementalDiff(): %v", err)
			}

			if len(manifest.Files) != 1 {
				t.Fatalf("len(manifest.Files) = %d, want 1", len(manifest.Files))
			}

			if manifest.Files[0].Path != "internal/service/delta.go" {
				t.Fatalf(
					"manifest.Files[0].Path = %q, want internal/service/delta.go",
					manifest.Files[0].Path,
				)
			}

			if !manifest.Files[0].InDelta {
				t.Fatal("manifest.Files[0].InDelta = false, want true")
			}

			calls := source.recordedCalls()
			if len(calls) != 1 || calls[0] != (compareCall{base: lastReviewed, head: headSHA}) {
				t.Fatalf("CompareTrees calls = %+v, want only lastReviewed..head", calls)
			}
		},
	)

	t.Run(
		"non-ancestor lastReviewed falls back to merge_base..head",
		func(t *testing.T) {
			t.Parallel()

			source := newFakeDiffBatchSource()
			// Rebase or force-push: merge base of lastReviewed and head differs from lastReviewed.
			source.comparisons[compareCall{base: lastReviewed, head: headSHA}] = githubapp.Comparison{
				MergeBase: baseSHA,
				Files: []githubapp.ChangedFile{
					{
						Path:   "internal/service/delta.go",
						Status: "modified",
						Patch:  "@@ -1,2 +1,3 @@\n package service\n+var delta = true\n",
					},
				},
			}
			source.comparisons[compareCall{base: baseSHA, head: headSHA}] = githubapp.Comparison{
				MergeBase: baseSHA,
				Files: []githubapp.ChangedFile{
					{
						Path:   "internal/service/older.go",
						Status: "modified",
						Patch:  "@@ -1,2 +1,3 @@\n package service\n+var older = true\n",
					},
					{
						Path:   "internal/service/delta.go",
						Status: "modified",
						Patch:  "@@ -1,2 +1,3 @@\n package service\n+var delta = true\n",
					},
				},
			}
			source.files["internal/service/older.go"] = githubapp.FileContent{
				Data: []byte("package service\nvar older = true\n"),
			}
			source.files["internal/service/delta.go"] = githubapp.FileContent{
				Data: []byte("package service\nvar delta = true\n"),
			}

			manifest, err := diff.BuildIncrementalDiff(
				context.Background(),
				source,
				ref,
				pr,
				lastReviewed,
				policy,
			)
			if err != nil {
				t.Fatalf("BuildIncrementalDiff(): %v", err)
			}

			if len(manifest.Files) != 2 {
				t.Fatalf("len(manifest.Files) = %d, want 2", len(manifest.Files))
			}

			gotPaths := []string{manifest.Files[0].Path, manifest.Files[1].Path}
			wantPaths := []string{"internal/service/delta.go", "internal/service/older.go"}
			if !slices.Equal(gotPaths, wantPaths) {
				t.Fatalf("manifest file paths = %v, want %v", gotPaths, wantPaths)
			}

			for _, file := range manifest.Files {
				if !file.InDelta {
					t.Fatalf("file %q InDelta = false, want true", file.Path)
				}
			}
		},
	)
}

func TestOversizedDiffPrioritizesCodeAndCapsBatchesWithoutDeclining(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	ref := testPullRequestRef()
	baseSHA := domain.HeadSHA("base-sha")
	headSHA := domain.HeadSHA("head-sha")
	pr := githubapp.PullRequest{
		Number: ref.Number,
		Title:  "Oversized diff",
		Base:   baseSHA,
		Head:   headSHA,
	}

	largePatch := "@@ -1,2 +1,40 @@\n package core\n" + strings.Repeat(
		"+var line = \"value\"\n",
		30,
	)
	mediumPatch := "@@ -1,2 +1,12 @@\n" + strings.Repeat("+content line here\n", 8)

	source := newFakeDiffBatchSource()
	source.comparisons[compareCall{base: baseSHA, head: headSHA}] = githubapp.Comparison{
		MergeBase: baseSHA,
		Files: []githubapp.ChangedFile{
			{Path: "README.md", Status: "modified", Patch: mediumPatch},
			{Path: "docs/guide.md", Status: "modified", Patch: mediumPatch},
			{Path: "go.sum", Status: "modified", Patch: mediumPatch},
			{Path: "package-lock.json", Status: "modified", Patch: mediumPatch},
			{Path: "api/gen.pb.go", Status: "modified", Patch: mediumPatch},
			{
				Path:   "assets/logo.png",
				Status: "added",
				Patch:  "Binary files /dev/null and b/assets/logo.png differ",
			},
			{Path: "internal/core/z_test.go", Status: "modified", Patch: mediumPatch},
			{Path: "internal/core/a_test.go", Status: "modified", Patch: mediumPatch},
			{Path: "internal/core/beta.go", Status: "modified", Patch: mediumPatch},
			{Path: "internal/core/alpha.go", Status: "modified", Patch: largePatch},
			{Path: "config/app.yaml", Status: "modified", Patch: mediumPatch},
		},
	}

	source.files["README.md"] = githubapp.FileContent{Data: []byte("# Readme\n")}
	source.files["docs/guide.md"] = githubapp.FileContent{Data: []byte("# Guide\n")}
	source.files["go.sum"] = githubapp.FileContent{Data: []byte("example.com/mod v1.0.0 h1:abc=\n")}
	source.files["package-lock.json"] = githubapp.FileContent{Data: []byte(`{"lockfileVersion":3}`)}
	source.files["api/gen.pb.go"] = githubapp.FileContent{
		Data: []byte("// Code generated by protoc-gen-go. DO NOT EDIT.\npackage api\n"),
	}
	source.files["assets/logo.png"] = githubapp.FileContent{
		Data: []byte{0x89, 'P', 'N', 'G', 0x00, 0x01},
	}
	source.files["internal/core/z_test.go"] = githubapp.FileContent{Data: []byte("package core\n")}
	source.files["internal/core/a_test.go"] = githubapp.FileContent{Data: []byte("package core\n")}
	source.files["internal/core/beta.go"] = githubapp.FileContent{Data: []byte("package core\n")}
	source.files["internal/core/alpha.go"] = githubapp.FileContent{Data: []byte("package core\n")}
	source.files["config/app.yaml"] = githubapp.FileContent{Data: []byte("enabled: true\n")}

	const (
		maxPromptBytes = 320
		maxBatches     = 3
	)

	plan, err := buildIncrementalDiffBatches(
		context.Background(),
		source,
		ref,
		pr,
		"",
		policy,
		maxPromptBytes,
		maxBatches,
	)
	if err != nil {
		t.Fatalf("buildIncrementalDiffBatches(): %v", err)
	}

	if len(plan.Batches) != maxBatches {
		t.Fatalf("len(plan.Batches) = %d, want %d", len(plan.Batches), maxBatches)
	}

	if plan.SkippedOverflow == 0 {
		t.Fatal("plan.SkippedOverflow = 0, want positive overflow count")
	}

	orderedIncluded := make([]string, 0)

	for _, batch := range plan.Batches {
		if batch.PromptBytes > maxPromptBytes {
			t.Fatalf(
				"batch %d PromptBytes = %d, exceeds %d",
				batch.Index,
				batch.PromptBytes,
				maxPromptBytes,
			)
		}

		for _, file := range batch.Files {
			orderedIncluded = append(orderedIncluded, file.Path)
			if file.Path == "go.sum" || file.Path == "package-lock.json" ||
				file.Path == "api/gen.pb.go" || file.Path == "assets/logo.png" {
				t.Fatalf("excluded file %q appeared in batch %d", file.Path, batch.Index)
			}
		}
	}

	// Code and config files must come first in lexicographical order before tests and docs.
	wantLeading := []string{
		"config/app.yaml",
		"internal/core/alpha.go",
		"internal/core/beta.go",
	}
	if len(orderedIncluded) < len(wantLeading) ||
		!slices.Equal(orderedIncluded[:len(wantLeading)], wantLeading) {
		t.Fatalf("leading included files = %v, want prefix %v", orderedIncluded, wantLeading)
	}

	// Verify the planner truncates an oversized single-file patch instead of failing.
	var alphaFile diff.ManifestFile
	foundAlpha := false

	for _, batch := range plan.Batches {
		for _, file := range batch.Files {
			if file.Path == "internal/core/alpha.go" {
				alphaFile = file
				foundAlpha = true
			}
		}
	}

	if !foundAlpha {
		t.Fatal("expected internal/core/alpha.go in batches")
	}

	if !strings.Contains(alphaFile.Patch, "[truncated]") {
		t.Fatalf("expected oversized patch to be truncated, got len=%d", len(alphaFile.Patch))
	}
}

func TestReferencedFileLookupRunsAtMostOneFollowUpAndRejectsTraversal(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	ref := testPullRequestRef()
	headSHA := domain.HeadSHA("head-sha-ref")

	source := newFakeDiffBatchSource()
	source.files["internal/auth/helper.go"] = githubapp.FileContent{
		Data: []byte("package auth\nfunc VerifyToken(tok string) bool { return tok != \"\" }\n"),
	}
	source.files["auth/helper.go"] = githubapp.FileContent{
		Data: []byte("package auth\nfunc PartialMatchShouldNotLoad() {}\n"),
	}
	source.files["internal/auth/secret.bin"] = githubapp.FileContent{
		Data: []byte{0x00, 0x01, 0x02, 0xff},
	}
	source.files["internal/unrelated/other.go"] = githubapp.FileContent{
		Data: []byte("package unrelated\n"),
	}

	plan := incrementalDiffPlan{
		Batches: []diffBatch{
			{
				Index: 1,
				Files: []diff.ManifestFile{
					{
						Path:   "internal/auth/handler.go",
						Status: "modified",
						Patch:  "@@ -1,3 +1,5 @@\n package auth\n+// See internal/auth/helper.go and internal/auth/secret.bin\n+var ok = VerifyToken(input)\n",
					},
				},
			},
		},
	}

	var (
		mu      sync.Mutex
		prompts []string
		calls   atomic.Int32
	)

	model := fakeBatchModel{
		reviewFn: func(_ context.Context, prompt string) (Completion, error) {
			callNum := calls.Add(1)

			mu.Lock()
			prompts = append(prompts, prompt)
			mu.Unlock()

			if callNum == 1 {
				return Completion{
					Model: "test-model",
					InspectionRequests: []InspectionRequest{
						{
							Operation: InspectionReadFile,
							Target:    "../etc/passwd",
							Reason:    "traversal attempt",
						},
						{
							Operation: InspectionReadFile,
							Target:    "/etc/passwd",
							Reason:    "leading slash attempt",
						},
						{
							Operation: InspectionReadFile,
							Target:    "auth/helper.go",
							Reason:    "partial substring match must be rejected",
						},
						{
							Operation: InspectionReadFile,
							Target:    "internal/unrelated/other.go",
							Reason:    "not referenced in diff",
						},
						{
							Operation: InspectionReadFile,
							Target:    "internal/auth/secret.bin",
							Reason:    "binary file",
						},
						{
							Operation: InspectionSearchRepository,
							Query:     "VerifyToken",
							Reason:    "repo search must be ignored",
						},
						{
							Operation: InspectionReadFile,
							Target:    "internal/auth/helper.go",
							Reason:    "verify token check",
						},
					},
				}, nil
			}

			// Even if the follow-up requests another file, a 2nd follow-up must never run.
			return Completion{
				Model: "test-model",
				Result: domain.ReviewResult{
					Findings: []domain.Finding{
						{
							Surface:    domain.FindingFile,
							Path:       "internal/auth/handler.go",
							StartLine:  3,
							EndLine:    3,
							Title:      "Missing token validation",
							Body:       "VerifyToken only checks for non-empty strings.",
							Importance: 8,
						},
					},
				},
				InspectionRequests: []InspectionRequest{
					{
						Operation: InspectionReadFile,
						Target:    "internal/auth/helper.go",
						Reason:    "second follow-up must never execute",
					},
				},
			}, nil
		},
	}

	result, err := reviewDiffBatches(
		context.Background(),
		model,
		source,
		ref,
		headSHA,
		plan,
		policy,
		2,
	)
	if err != nil {
		t.Fatalf("reviewDiffBatches(): %v", err)
	}

	if calls.Load() != 2 {
		t.Fatalf("model call count = %d, want 2 (1 initial + 1 follow-up)", calls.Load())
	}

	if result.Requests != 2 {
		t.Fatalf("result.Requests = %d, want 2", result.Requests)
	}

	if len(result.Findings) != 1 || result.Findings[0].Title != "Missing token validation" {
		t.Fatalf("result.Findings = %+v, want 1 finding from follow-up", result.Findings)
	}

	reads := source.recordedReads()
	for _, readPath := range reads {
		if readPath == "../etc/passwd" || readPath == "/etc/passwd" ||
			readPath == "auth/helper.go" || readPath == "internal/unrelated/other.go" {
			t.Fatalf("rejected path %q was passed to ReadFileAtRef", readPath)
		}
	}

	if !slices.Contains(reads, "internal/auth/helper.go") {
		t.Fatalf("expected internal/auth/helper.go to be read, got reads %v", reads)
	}

	mu.Lock()
	followUpPrompt := prompts[1]
	mu.Unlock()

	if !strings.Contains(followUpPrompt, "func VerifyToken(tok string) bool") {
		t.Fatal("follow-up prompt did not include referenced file snippet")
	}

	if strings.Contains(followUpPrompt, "internal/auth/secret.bin\n\x00") {
		t.Fatal("follow-up prompt included binary file bytes")
	}
}

func TestDeadlineExpiryReturnsCollectedFindingsWithoutPartialNote(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	ref := testPullRequestRef()
	headSHA := domain.HeadSHA("head-sha-deadline")

	plan := incrementalDiffPlan{
		Batches: []diffBatch{
			{
				Index: 1,
				Files: []diff.ManifestFile{
					{
						Path:   "internal/fast/fast.go",
						Status: "modified",
						Patch:  "@@ -1,2 +1,3 @@\n package fast\n+var fastBug = true\n",
					},
				},
			},
			{
				Index: 2,
				Files: []diff.ManifestFile{
					{
						Path:   "internal/slow/slow.go",
						Status: "modified",
						Patch:  "@@ -1,2 +1,3 @@\n package slow\n+var slowCode = true\n",
					},
				},
			},
		},
	}

	batch1Done := make(chan struct{})

	model := fakeBatchModel{
		reviewFn: func(ctx context.Context, prompt string) (Completion, error) {
			if strings.Contains(prompt, "internal/fast/fast.go") {
				defer close(batch1Done)

				return Completion{
					Model: "fast-model",
					Result: domain.ReviewResult{
						Findings: []domain.Finding{
							{
								Surface:    domain.FindingFile,
								Path:       "internal/fast/fast.go",
								StartLine:  2,
								EndLine:    2,
								Title:      "Fast batch defect",
								Body:       "The fast batch returns an unguarded value.",
								Importance: 9,
							},
						},
					},
				}, nil
			}

			// Slow batch waits until deadline expires.
			<-ctx.Done()

			return Completion{}, ctx.Err()
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()

	result, err := reviewDiffBatches(ctx, model, nil, ref, headSHA, plan, policy, 2)
	if err != nil {
		t.Fatalf("reviewDiffBatches() error = %v, want nil on DeadlineExceeded", err)
	}

	<-batch1Done

	if !result.TimedOut {
		t.Fatal("result.TimedOut = false, want true")
	}

	if result.CompletedBatches != 1 {
		t.Fatalf("result.CompletedBatches = %d, want 1", result.CompletedBatches)
	}

	if result.TotalBatches != 2 {
		t.Fatalf("result.TotalBatches = %d, want 2", result.TotalBatches)
	}

	if len(result.Findings) != 1 || result.Findings[0].Title != "Fast batch defect" {
		t.Fatalf("result.Findings = %+v, want batch 1 finding", result.Findings)
	}

	// Verify context.Canceled returns context.Canceled immediately.
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()

	_, cancelErr := reviewDiffBatches(canceledCtx, model, nil, ref, headSHA, plan, policy, 2)
	if !errors.Is(cancelErr, context.Canceled) {
		t.Fatalf("reviewDiffBatches(canceled) err = %v, want context.Canceled", cancelErr)
	}
}

func TestParallelBatchErrorPreservesOriginErrorOverSiblingCancel(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	ref := testPullRequestRef()
	headSHA := domain.HeadSHA("head-sha-err")
	errProviderFailure := errors.New("provider failure")

	plan := incrementalDiffPlan{
		Batches: []diffBatch{
			{
				Index: 1,
				Files: []diff.ManifestFile{
					{
						Path:   "internal/sibling/wait.go",
						Status: "modified",
						Patch:  "@@ -1,2 +1,3 @@\n package sibling\n+var waiting = true\n",
					},
				},
			},
			{
				Index: 2,
				Files: []diff.ManifestFile{
					{
						Path:   "internal/failing/fail.go",
						Status: "modified",
						Patch:  "@@ -1,2 +1,3 @@\n package failing\n+var failing = true\n",
					},
				},
			},
		},
	}

	siblingStarted := make(chan struct{})

	model := fakeBatchModel{
		reviewFn: func(ctx context.Context, prompt string) (Completion, error) {
			if strings.Contains(prompt, "internal/sibling/wait.go") {
				close(siblingStarted)
				<-ctx.Done()

				return Completion{}, ctx.Err()
			}

			<-siblingStarted

			return Completion{}, errProviderFailure
		},
	}

	_, err := reviewDiffBatches(context.Background(), model, nil, ref, headSHA, plan, policy, 2)
	if !errors.Is(err, errProviderFailure) {
		t.Fatalf("reviewDiffBatches() err = %v, want %v", err, errProviderFailure)
	}

	if errors.Is(err, context.Canceled) {
		t.Fatalf("reviewDiffBatches() returned context.Canceled instead of %v", errProviderFailure)
	}
}

func TestReviewDiffBatchesProviderTimeoutWhileParentActiveReturnsError(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	ref := testPullRequestRef()
	headSHA := domain.HeadSHA("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")

	plan := incrementalDiffPlan{
		Batches: []diffBatch{
			{
				Index: 1,
				Files: []diff.ManifestFile{
					{
						Path:   "internal/timeout/slow.go",
						Status: "modified",
						Patch:  "@@ -1,2 +1,3 @@\n package timeout\n+var slow = true\n",
					},
				},
			},
		},
	}

	model := fakeBatchModel{
		reviewFn: func(_ context.Context, _ string) (Completion, error) {
			return Completion{}, context.DeadlineExceeded
		},
	}

	result, err := reviewDiffBatches(
		context.Background(),
		model,
		nil,
		ref,
		headSHA,
		plan,
		policy,
		1,
	)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("reviewDiffBatches() err = %v, want %v", err, context.DeadlineExceeded)
	}

	if result.TimedOut {
		t.Fatal("result.TimedOut = true, want false when parent context is still active")
	}
}

func TestReviewDiffBatchesOmitsSystemPromptAndWrapsUntrustedContent(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	ref := testPullRequestRef()
	headSHA := domain.HeadSHA("cccccccccccccccccccccccccccccccccccccccc")

	systemPrompt, err := policy.UnifiedReviewSystemPrompt(reviewrules.PromptData{})
	if err != nil {
		t.Fatalf("UnifiedReviewSystemPrompt(): %v", err)
	}

	header, err := PolicyHeader(policy, 0, nil)
	if err != nil {
		t.Fatalf("PolicyHeader(): %v", err)
	}

	wantMinHeadroom := len(header) + diffBatchSchemaReserveBytes + defaultDiffBatchHeadroomBytes
	if got := diffBatchHeadroom(config.MaximumPromptBytes, policy); got < wantMinHeadroom {
		t.Fatalf("diffBatchHeadroom() = %d, want >= %d", got, wantMinHeadroom)
	}

	source := newFakeDiffBatchSource()
	source.files["internal/helper/util.go"] = githubapp.FileContent{
		Data: []byte("package helper\n\nfunc Helper() {}\n"),
	}

	plan := incrementalDiffPlan{
		Batches: []diffBatch{
			{
				Index: 1,
				Files: []diff.ManifestFile{
					{
						Path:   "internal/app/run.go",
						Status: "modified",
						Patch:  "@@ -1,2 +1,3 @@\n package app\n+// see internal/helper/util.go\n",
						ChangedRightLines: map[int]struct{}{
							2: {},
						},
					},
				},
			},
		},
	}

	var prompts []string
	callCount := 0
	model := fakeBatchModel{
		reviewFn: func(_ context.Context, prompt string) (Completion, error) {
			callCount++
			prompts = append(prompts, prompt)
			if callCount == 1 {
				return Completion{
					Model: "test-model",
					InspectionRequests: []InspectionRequest{
						{
							Operation: InspectionReadFile,
							Target:    "internal/helper/util.go",
							Reason:    "verify helper signature",
						},
					},
				}, nil
			}

			return Completion{Model: "test-model"}, nil
		},
	}

	_, err = reviewDiffBatches(context.Background(), model, source, ref, headSHA, plan, policy, 1)
	if err != nil {
		t.Fatalf("reviewDiffBatches(): %v", err)
	}

	if len(prompts) != 2 {
		t.Fatalf("len(prompts) = %d, want 2", len(prompts))
	}

	if strings.Contains(prompts[0], systemPrompt) {
		t.Fatal("user prompt duplicated UnifiedReviewSystemPrompt")
	}

	if !strings.Contains(prompts[0], policy.WrapUntrusted("internal/app/run.go:2")) {
		t.Fatal("first prompt did not wrap anchors with WrapUntrusted")
	}

	if !strings.Contains(
		prompts[1],
		policy.WrapUntrusted("File: internal/helper/util.go\npackage helper\n\nfunc Helper() {}\n"),
	) {
		t.Fatal("follow-up prompt did not wrap referenced snippets with WrapUntrusted")
	}
}
