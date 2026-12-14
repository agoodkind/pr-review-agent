package review

import (
	"context"
	"errors"
	"net/http"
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
	"goodkind.io/pr-review-agent/internal/marker"
	"goodkind.io/pr-review-agent/internal/policytest"
	"goodkind.io/pr-review-agent/internal/queue"
)

type bugbotCheckCompletion struct {
	CheckRunID int64
	Conclusion string
	Title      string
	Summary    string
	Text       string
}

type bugbotTestGitHub struct {
	mu                   sync.Mutex
	botLogin             string
	pullRequest          githubapp.PullRequest
	threads              []githubapp.ReviewThread
	reviews              []githubapp.Review
	issueComments        []githubapp.IssueComment
	comparisons          map[compareCall]githubapp.Comparison
	files                map[string]githubapp.FileContent
	submittedReviews     []githubapp.SubmitReviewRequest
	inlineComments       []githubapp.InlineComment
	completions          []bugbotCheckCompletion
	nextCommentID        int64
	nextReviewID         int64
	getPullRequestErr    error
	submitReviewErr      error
	completeCheckRunErrs []error
	createCommentErrs    map[string]error
}

func newBugbotTestGitHub(pr githubapp.PullRequest, botLogin string) *bugbotTestGitHub {
	return &bugbotTestGitHub{
		botLogin:          botLogin,
		pullRequest:       pr,
		comparisons:       make(map[compareCall]githubapp.Comparison),
		files:             make(map[string]githubapp.FileContent),
		nextCommentID:     100,
		nextReviewID:      200,
		createCommentErrs: make(map[string]error),
	}
}

func (gh *bugbotTestGitHub) OpenRepositorySnapshot(
	ctx context.Context,
	_ int64,
	_ domain.Repository,
	_ domain.HeadSHA,
) (context.Context, func() error, error) {
	return ctx, func() error { return nil }, nil
}

func (gh *bugbotTestGitHub) GetPullRequest(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
) (githubapp.PullRequest, error) {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	if gh.getPullRequestErr != nil {
		return githubapp.PullRequest{}, gh.getPullRequestErr
	}

	return gh.pullRequest, nil
}

func (gh *bugbotTestGitHub) FindCheckRun(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ domain.HeadSHA,
	_ string,
) (githubapp.CheckRun, bool, error) {
	return githubapp.CheckRun{}, false, nil
}

func (gh *bugbotTestGitHub) FindCheckRunByExternalID(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ domain.HeadSHA,
	_ string,
	_ string,
) (githubapp.CheckRun, bool, error) {
	return githubapp.CheckRun{}, false, nil
}

func (gh *bugbotTestGitHub) CreateCheckRun(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	head domain.HeadSHA,
	name string,
	externalID string,
) (githubapp.CheckRun, error) {
	return githubapp.CheckRun{
		ID:         1,
		Name:       name,
		Head:       head,
		Status:     checkRunQueued,
		ExternalID: externalID,
	}, nil
}

func (gh *bugbotTestGitHub) StartCheckRun(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int64,
	_ string,
) error {
	return nil
}

func (gh *bugbotTestGitHub) CompleteCheckRun(
	ctx context.Context,
	_ int64,
	_ domain.Repository,
	checkRunID int64,
	conclusion string,
	title string,
	summary string,
	text string,
) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	gh.mu.Lock()
	defer gh.mu.Unlock()

	if len(gh.completeCheckRunErrs) > 0 {
		err := gh.completeCheckRunErrs[0]
		gh.completeCheckRunErrs = gh.completeCheckRunErrs[1:]
		if err != nil {
			return err
		}
	}

	gh.completions = append(
		gh.completions,
		bugbotCheckCompletion{
			CheckRunID: checkRunID,
			Conclusion: conclusion,
			Title:      title,
			Summary:    summary,
			Text:       text,
		},
	)

	return nil
}

func (gh *bugbotTestGitHub) ListReviews(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
) ([]githubapp.Review, error) {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	return slices.Clone(gh.reviews), nil
}

func (gh *bugbotTestGitHub) ListReviewThreads(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
) ([]githubapp.ReviewThread, error) {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	return slices.Clone(gh.threads), nil
}

func (gh *bugbotTestGitHub) SubmitReview(
	ctx context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
	request githubapp.SubmitReviewRequest,
) (githubapp.Review, error) {
	if ctx.Err() != nil {
		return githubapp.Review{}, ctx.Err()
	}

	gh.mu.Lock()
	defer gh.mu.Unlock()

	if gh.submitReviewErr != nil {
		return githubapp.Review{}, gh.submitReviewErr
	}

	gh.nextReviewID++
	gh.submittedReviews = append(gh.submittedReviews, request)

	review := githubapp.Review{
		ID:       gh.nextReviewID,
		Author:   gh.botLogin,
		CommitID: request.CommitID,
		State:    string(request.Event),
		Body:     request.Body,
	}
	gh.reviews = append(gh.reviews, review)

	return review, nil
}

func (gh *bugbotTestGitHub) UpdateReview(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
	reviewID int64,
	body string,
) (githubapp.Review, error) {
	return githubapp.Review{ID: reviewID, Body: body}, nil
}

func (gh *bugbotTestGitHub) DismissReview(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
	reviewID int64,
	_ string,
) (githubapp.Review, error) {
	return githubapp.Review{ID: reviewID, State: "DISMISSED"}, nil
}

func (gh *bugbotTestGitHub) FindReviewDismissal(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
	_ int64,
) (githubapp.ReviewDismissal, bool, error) {
	return githubapp.ReviewDismissal{}, false, nil
}

func (gh *bugbotTestGitHub) CreateReviewComment(
	ctx context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
	_ domain.HeadSHA,
	comment githubapp.InlineComment,
) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	gh.mu.Lock()
	defer gh.mu.Unlock()

	if err, exists := gh.createCommentErrs[comment.Path]; exists {
		return err
	}

	gh.inlineComments = append(gh.inlineComments, comment)

	return nil
}

func (gh *bugbotTestGitHub) ListIssueComments(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
) ([]githubapp.IssueComment, error) {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	return slices.Clone(gh.issueComments), nil
}

func (gh *bugbotTestGitHub) CreateIssueComment(
	ctx context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
	body string,
) (githubapp.IssueComment, error) {
	if ctx.Err() != nil {
		return githubapp.IssueComment{}, ctx.Err()
	}

	gh.mu.Lock()
	defer gh.mu.Unlock()

	gh.nextCommentID++
	comment := githubapp.IssueComment{
		ID:     gh.nextCommentID,
		Author: gh.botLogin,
		Body:   body,
	}
	gh.issueComments = append(gh.issueComments, comment)

	return comment, nil
}

func (gh *bugbotTestGitHub) UpdateIssueComment(
	ctx context.Context,
	_ int64,
	_ domain.Repository,
	commentID int64,
	body string,
) (githubapp.IssueComment, error) {
	if ctx.Err() != nil {
		return githubapp.IssueComment{}, ctx.Err()
	}

	gh.mu.Lock()
	defer gh.mu.Unlock()

	for index := range gh.issueComments {
		if gh.issueComments[index].ID == commentID {
			gh.issueComments[index].Body = body

			return gh.issueComments[index], nil
		}
	}

	return githubapp.IssueComment{}, errors.New("issue comment not found")
}

func (gh *bugbotTestGitHub) CompareTrees(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	base domain.HeadSHA,
	head domain.HeadSHA,
) (githubapp.Comparison, error) {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	comparison, ok := gh.comparisons[compareCall{base: base, head: head}]
	if !ok {
		return githubapp.Comparison{}, errors.New("unexpected CompareTrees call")
	}

	return comparison, nil
}

func (gh *bugbotTestGitHub) ListLocalCommits(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ domain.HeadSHA,
	_ domain.HeadSHA,
	_ int,
) ([]githubapp.PullRequestCommit, error) {
	return nil, nil
}

func (gh *bugbotTestGitHub) ReadFileAtRef(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	filePath string,
	_ domain.HeadSHA,
) (githubapp.FileContent, error) {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	content, ok := gh.files[filePath]
	if !ok {
		return githubapp.FileContent{}, githubapp.ErrSnapshotFileNotFound
	}

	return content, nil
}

func newBugbotTestService(
	t *testing.T,
	gh *bugbotTestGitHub,
	model Model,
	minimumImportance int,
) *Service {
	t.Helper()

	policy := policytest.Load(t)

	return NewService(
		gh,
		nil,
		model,
		queue.NewKeyedLocker(),
		gh.botLogin,
		minimumImportance,
		config.DefaultReviewMaxFiles,
		config.DefaultReviewMaxChunks,
		config.DefaultProviderAttemptTimeout,
		config.FailureAppearances{},
		time.Now,
		nil,
		4,
		120*1024,
		policy,
	)
}

func TestBugbotReviewPostsInlineOnlyAndConcludesSuccessWithFindings(t *testing.T) {
	t.Parallel()

	baseSHA := domain.HeadSHA("0000000000000000000000000000000000000001")
	headSHA := domain.HeadSHA("1111111111111111111111111111111111111111")
	botLogin := "pr-review-agent[bot]"

	pr := githubapp.PullRequest{
		Number: 42,
		Title:  "Fix auth checks",
		State:  "open",
		Base:   baseSHA,
		Head:   headSHA,
	}
	gh := newBugbotTestGitHub(pr, botLogin)
	gh.comparisons[compareCall{base: baseSHA, head: headSHA}] = githubapp.Comparison{
		MergeBase: baseSHA,
		Files: []githubapp.ChangedFile{
			{
				Path:   "internal/auth/check.go",
				Status: "modified",
				Patch:  "@@ -1,3 +1,5 @@\n package auth\n+func check() {}\n+func duplicate() {}\n+func low() {}\n",
			},
		},
	}
	gh.files["internal/auth/check.go"] = githubapp.FileContent{
		Data: []byte("package auth\nfunc check() {}\nfunc duplicate() {}\nfunc low() {}\n"),
	}

	existingDuplicate := domain.Finding{
		Surface:    domain.FindingFile,
		Path:       "internal/auth/check.go",
		StartLine:  3,
		EndLine:    3,
		Title:      "Existing bug",
		Body:       "Already reported in an earlier push.",
		Evidence:   "func duplicate() {}",
		Claim:      "duplicate skips validation",
		Importance: 8,
	}
	existingBody, err := marker.EncodeFindingBody(baseSHA, existingDuplicate)
	if err != nil {
		t.Fatalf("EncodeFindingBody(): %v", err)
	}

	gh.threads = []githubapp.ReviewThread{
		{
			NodeID:   "thread-resolved-1",
			Resolved: true,
			RootComment: domain.ReviewComment{
				DatabaseID: 501,
				Author:     botLogin,
				Path:       "internal/auth/check.go",
				StartLine:  3,
				EndLine:    3,
				Body:       existingBody,
			},
		},
	}

	model := fakeBatchModel{
		reviewFn: func(_ context.Context, _ string) (Completion, error) {
			return Completion{
				Model: "test-model",
				Result: domain.ReviewResult{
					Findings: []domain.Finding{
						{
							Surface:    domain.FindingFile,
							Path:       "internal/auth/check.go",
							StartLine:  2,
							EndLine:    2,
							Title:      "Nil token bypass",
							Body:       "An empty token bypasses verification.",
							Evidence:   "func check() {}",
							Claim:      "empty token bypasses check",
							Importance: 8,
						},
						existingDuplicate,
						{
							Surface:    domain.FindingFile,
							Path:       "internal/auth/check.go",
							StartLine:  4,
							EndLine:    4,
							Title:      "Minor style nit",
							Body:       "Rename helper.",
							Importance: 4,
						},
					},
				},
			}, nil
		},
	}

	service := newBugbotTestService(t, gh, model, 7)

	job := domain.ReviewJob{
		DeliveryID: "delivery-bugbot-1",
		PullRequestRef: domain.PullRequestRef{
			InstallationID: 99,
			Repository:     domain.Repository{Owner: "goodkind", Name: "pr-review-agent"},
			Number:         42,
			Head:           headSHA,
		},
		CheckRunID:     11,
		CheckRunStatus: checkRunInProgress,
	}

	if err := service.run(context.Background(), job); err != nil {
		t.Fatalf("service.run(): %v", err)
	}

	gh.mu.Lock()
	defer gh.mu.Unlock()

	if len(gh.submittedReviews) != 1 {
		t.Fatalf("len(submittedReviews) = %d, want 1", len(gh.submittedReviews))
	}

	submitted := gh.submittedReviews[0]
	if submitted.Event != domain.ReviewDecisionComment {
		t.Fatalf("submitted.Event = %q, want %q", submitted.Event, domain.ReviewDecisionComment)
	}

	if submitted.Event == domain.ReviewDecisionApprove ||
		submitted.Event == domain.ReviewDecisionRequestChanges {
		t.Fatalf("submitted forbidden verdict event %q", submitted.Event)
	}

	if len(submitted.Comments) != 1 {
		t.Fatalf("len(submitted.Comments) = %d, want 1", len(submitted.Comments))
	}

	if submitted.Comments[0].Path != "internal/auth/check.go" || submitted.Comments[0].Line != 2 {
		t.Fatalf(
			"posted comment = %s:%d, want internal/auth/check.go:2",
			submitted.Comments[0].Path,
			submitted.Comments[0].Line,
		)
	}

	if len(gh.completions) != 1 {
		t.Fatalf("len(completions) = %d, want 1", len(gh.completions))
	}

	completion := gh.completions[0]
	if completion.Conclusion != checkConclusionSuccess {
		t.Fatalf("check conclusion = %q, want %q", completion.Conclusion, checkConclusionSuccess)
	}

	if completion.Summary != "1 finding posted" {
		t.Fatalf("check summary = %q, want %q", completion.Summary, "1 finding posted")
	}

	if len(gh.issueComments) != 1 {
		t.Fatalf("len(issueComments) = %d, want 1", len(gh.issueComments))
	}

	stateBody := gh.issueComments[0].Body
	decodedState, ok := marker.DecodeState(stateBody)
	if !ok {
		t.Fatalf("state comment did not decode: %q", stateBody)
	}

	if decodedState.LastReviewed != headSHA {
		t.Fatalf("LastReviewed = %q, want %q", decodedState.LastReviewed, headSHA)
	}

	if decodedState.Status != marker.StateDone {
		t.Fatalf("Status = %q, want %q", decodedState.Status, marker.StateDone)
	}

	if strings.TrimSpace(stateBody) != marker.EncodeState(decodedState) {
		t.Fatalf("state comment contains unexpected prose: %q", stateBody)
	}
}

func TestBugbotReviewDeadlinePostsCollectedFindingsWithoutPartialNote(t *testing.T) {
	t.Parallel()

	baseSHA := domain.HeadSHA("0000000000000000000000000000000000000001")
	headSHA := domain.HeadSHA("2222222222222222222222222222222222222222")
	botLogin := "pr-review-agent[bot]"

	pr := githubapp.PullRequest{
		Number: 43,
		Title:  "Large multi-batch change",
		State:  "open",
		Base:   baseSHA,
		Head:   headSHA,
	}
	gh := newBugbotTestGitHub(pr, botLogin)

	patchPadding := strings.Repeat("a", 600)
	gh.comparisons[compareCall{base: baseSHA, head: headSHA}] = githubapp.Comparison{
		MergeBase: baseSHA,
		Files: []githubapp.ChangedFile{
			{
				Path:   "internal/pkg/fast.go",
				Status: "modified",
				Patch:  "@@ -1,2 +1,3 @@\n package pkg\n+var fast = \"" + patchPadding + "\"\n",
			},
			{
				Path:   "internal/pkg/slow.go",
				Status: "modified",
				Patch:  "@@ -1,2 +1,3 @@\n package pkg\n+var slow = \"" + patchPadding + "\"\n",
			},
		},
	}

	model := fakeBatchModel{
		reviewFn: func(ctx context.Context, prompt string) (Completion, error) {
			if strings.Contains(prompt, "internal/pkg/fast.go") {
				return Completion{
					Model: "test-model",
					Result: domain.ReviewResult{
						Findings: []domain.Finding{
							{
								Surface:    domain.FindingFile,
								Path:       "internal/pkg/fast.go",
								StartLine:  2,
								EndLine:    2,
								Title:      "Fast batch defect",
								Body:       "Collected before deadline.",
								Evidence:   "var fast = \"" + patchPadding + "\"",
								Claim:      "fast batch defect",
								Importance: 9,
							},
						},
					},
				}, nil
			}

			<-ctx.Done()

			return Completion{}, ctx.Err()
		},
	}

	service := newBugbotTestService(t, gh, model, 7)
	service.maximumPromptBytes = 900
	service.chunkConcurrency = 2
	service.reviewTimeout = 80 * time.Millisecond

	job := domain.ReviewJob{
		DeliveryID: "delivery-bugbot-deadline",
		PullRequestRef: domain.PullRequestRef{
			InstallationID: 99,
			Repository:     domain.Repository{Owner: "goodkind", Name: "pr-review-agent"},
			Number:         43,
			Head:           headSHA,
		},
		CheckRunID:     22,
		CheckRunStatus: checkRunInProgress,
	}

	if err := service.run(context.Background(), job); err != nil {
		t.Fatalf("service.run(): %v", err)
	}

	gh.mu.Lock()
	defer gh.mu.Unlock()

	if len(gh.submittedReviews) != 1 {
		t.Fatalf("len(submittedReviews) = %d, want 1", len(gh.submittedReviews))
	}

	if gh.submittedReviews[0].Event != domain.ReviewDecisionComment {
		t.Fatalf(
			"submitted.Event = %q, want %q",
			gh.submittedReviews[0].Event,
			domain.ReviewDecisionComment,
		)
	}

	if len(gh.submittedReviews[0].Comments) != 1 {
		t.Fatalf(
			"len(submittedReviews[0].Comments) = %d, want 1",
			len(gh.submittedReviews[0].Comments),
		)
	}

	if len(gh.completions) != 1 {
		t.Fatalf("len(completions) = %d, want 1", len(gh.completions))
	}

	completion := gh.completions[0]
	if completion.Conclusion != checkConclusionSuccess {
		t.Fatalf("check conclusion = %q, want %q", completion.Conclusion, checkConclusionSuccess)
	}

	lowerSummary := strings.ToLower(completion.Title + " " + completion.Summary)
	if strings.Contains(lowerSummary, "partial") || strings.Contains(lowerSummary, "timeout") ||
		strings.Contains(lowerSummary, "timed out") {
		t.Fatalf(
			"check output contains partial-coverage note: title=%q summary=%q",
			completion.Title,
			completion.Summary,
		)
	}

	if len(gh.issueComments) != 0 {
		t.Fatalf("len(issueComments) = %d, want 0 when review timed out", len(gh.issueComments))
	}
}

func TestBugbotReviewPreemptionCancelsCheckWithoutPublishing(t *testing.T) {
	t.Parallel()

	baseSHA := domain.HeadSHA("0000000000000000000000000000000000000001")
	head1SHA := domain.HeadSHA("3333333333333333333333333333333333333333")
	head2SHA := domain.HeadSHA("4444444444444444444444444444444444444444")
	botLogin := "pr-review-agent[bot]"

	pr := githubapp.PullRequest{
		Number: 44,
		Title:  "Preemption test",
		State:  "open",
		Base:   baseSHA,
		Head:   head1SHA,
	}
	gh := newBugbotTestGitHub(pr, botLogin)
	gh.comparisons[compareCall{base: baseSHA, head: head1SHA}] = githubapp.Comparison{
		MergeBase: baseSHA,
		Files: []githubapp.ChangedFile{
			{
				Path:   "internal/pkg/old.go",
				Status: "modified",
				Patch:  "@@ -1,2 +1,3 @@\n package pkg\n+var oldCommit = true\n",
			},
		},
	}
	gh.comparisons[compareCall{base: baseSHA, head: head2SHA}] = githubapp.Comparison{
		MergeBase: baseSHA,
		Files: []githubapp.ChangedFile{
			{
				Path:   "internal/pkg/new.go",
				Status: "modified",
				Patch:  "@@ -1,2 +1,3 @@\n package pkg\n+var newCommit = true\n",
			},
		},
	}

	firstStarted := make(chan struct{})
	var firstCalls atomic.Int32

	model := fakeBatchModel{
		reviewFn: func(ctx context.Context, prompt string) (Completion, error) {
			if strings.Contains(prompt, "internal/pkg/old.go") {
				if firstCalls.Add(1) == 1 {
					close(firstStarted)
				}

				<-ctx.Done()

				return Completion{}, ctx.Err()
			}

			return Completion{
				Model:  "test-model",
				Result: domain.ReviewResult{},
			}, nil
		},
	}

	service := newBugbotTestService(t, gh, model, 7)

	job1 := domain.ReviewJob{
		DeliveryID: "delivery-preempt-1",
		PullRequestRef: domain.PullRequestRef{
			InstallationID: 99,
			Repository:     domain.Repository{Owner: "goodkind", Name: "pr-review-agent"},
			Number:         44,
			Head:           head1SHA,
		},
		CheckRunID:     31,
		CheckRunStatus: checkRunInProgress,
	}
	job2 := domain.ReviewJob{
		DeliveryID: "delivery-preempt-2",
		PullRequestRef: domain.PullRequestRef{
			InstallationID: 99,
			Repository:     domain.Repository{Owner: "goodkind", Name: "pr-review-agent"},
			Number:         44,
			Head:           head2SHA,
		},
		CheckRunID:     32,
		CheckRunStatus: checkRunInProgress,
	}

	firstDone := make(chan error, 1)
	go func() {
		firstDone <- service.run(context.Background(), job1)
	}()

	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first review to enter model call")
	}

	gh.mu.Lock()
	gh.pullRequest.Head = head2SHA
	gh.mu.Unlock()

	if err := service.run(context.Background(), job2); err != nil {
		t.Fatalf("second service.run(): %v", err)
	}

	if err := <-firstDone; err != nil {
		t.Fatalf("first service.run(): %v", err)
	}

	gh.mu.Lock()
	defer gh.mu.Unlock()

	if len(gh.submittedReviews) != 0 {
		t.Fatalf("len(submittedReviews) = %d, want 0", len(gh.submittedReviews))
	}

	if len(gh.inlineComments) != 0 {
		t.Fatalf("len(inlineComments) = %d, want 0", len(gh.inlineComments))
	}

	var firstConclusion, secondConclusion string

	for _, completion := range gh.completions {
		switch completion.CheckRunID {
		case job1.CheckRunID:
			firstConclusion = completion.Conclusion
		case job2.CheckRunID:
			secondConclusion = completion.Conclusion
		}
	}

	if firstConclusion != checkConclusionCancelled {
		t.Fatalf("first check conclusion = %q, want %q", firstConclusion, checkConclusionCancelled)
	}

	if secondConclusion != checkConclusionSuccess {
		t.Fatalf("second check conclusion = %q, want %q", secondConclusion, checkConclusionSuccess)
	}

	if len(gh.issueComments) != 1 {
		t.Fatalf("len(issueComments) = %d, want 1", len(gh.issueComments))
	}

	decodedState, ok := marker.DecodeState(gh.issueComments[0].Body)
	if !ok {
		t.Fatalf("state comment did not decode: %q", gh.issueComments[0].Body)
	}

	if decodedState.LastReviewed != head2SHA {
		t.Fatalf("LastReviewed = %q, want %q", decodedState.LastReviewed, head2SHA)
	}
}

func TestBugbotReviewModelPanicFailsCheckWithoutCrashing(t *testing.T) {
	t.Parallel()

	baseSHA := domain.HeadSHA("0000000000000000000000000000000000000001")
	headSHA := domain.HeadSHA("5555555555555555555555555555555555555555")
	botLogin := "pr-review-agent[bot]"

	pr := githubapp.PullRequest{
		Number: 45,
		Title:  "Model panic recovery",
		State:  "open",
		Base:   baseSHA,
		Head:   headSHA,
	}
	gh := newBugbotTestGitHub(pr, botLogin)
	gh.comparisons[compareCall{base: baseSHA, head: headSHA}] = githubapp.Comparison{
		MergeBase: baseSHA,
		Files: []githubapp.ChangedFile{
			{
				Path:   "internal/pkg/panic.go",
				Status: "modified",
				Patch:  "@@ -1,2 +1,3 @@\n package pkg\n+var panicCase = true\n",
			},
		},
	}

	model := fakeBatchModel{
		reviewFn: func(_ context.Context, _ string) (Completion, error) {
			panic("simulated model panic")
		},
	}

	service := newBugbotTestService(t, gh, model, 7)

	job := domain.ReviewJob{
		DeliveryID: "delivery-bugbot-panic",
		PullRequestRef: domain.PullRequestRef{
			InstallationID: 99,
			Repository:     domain.Repository{Owner: "goodkind", Name: "pr-review-agent"},
			Number:         45,
			Head:           headSHA,
		},
		CheckRunID:     41,
		CheckRunStatus: checkRunInProgress,
	}

	err := service.run(context.Background(), job)
	if err == nil {
		t.Fatal("service.run() = nil, want error on model panic")
	}

	gh.mu.Lock()
	defer gh.mu.Unlock()

	if len(gh.submittedReviews) != 0 {
		t.Fatalf("len(submittedReviews) = %d, want 0", len(gh.submittedReviews))
	}

	if len(gh.inlineComments) != 0 {
		t.Fatalf("len(inlineComments) = %d, want 0", len(gh.inlineComments))
	}

	if len(gh.completions) != 1 {
		t.Fatalf("len(completions) = %d, want 1", len(gh.completions))
	}

	if gh.completions[0].Conclusion != "failure" {
		t.Fatalf("check conclusion = %q, want %q", gh.completions[0].Conclusion, "failure")
	}

	for _, comment := range gh.issueComments {
		if decoded, ok := marker.DecodeState(comment.Body); ok && decoded.LastReviewed == headSHA {
			t.Fatalf("LastReviewed advanced to %q on panic failure", decoded.LastReviewed)
		}
	}
}

func TestBugbotReviewSubmitFallbackSkipsUnanchoredLines(t *testing.T) {
	t.Parallel()

	baseSHA := domain.HeadSHA("0000000000000000000000000000000000000001")
	headSHA := domain.HeadSHA("6666666666666666666666666666666666666666")
	botLogin := "pr-review-agent[bot]"

	pr := githubapp.PullRequest{
		Number: 46,
		Title:  "Submit fallback test",
		State:  "open",
		Base:   baseSHA,
		Head:   headSHA,
	}
	gh := newBugbotTestGitHub(pr, botLogin)
	gh.submitReviewErr = githubapp.APIError{
		StatusCode: http.StatusUnprocessableEntity,
		Message:    "line could not be resolved",
	}
	gh.createCommentErrs["internal/pkg/unanchored.go"] = githubapp.APIError{
		StatusCode: http.StatusUnprocessableEntity,
		Message:    "line could not be resolved",
	}
	gh.comparisons[compareCall{base: baseSHA, head: headSHA}] = githubapp.Comparison{
		MergeBase: baseSHA,
		Files: []githubapp.ChangedFile{
			{
				Path:   "internal/pkg/good.go",
				Status: "modified",
				Patch:  "@@ -1,2 +1,3 @@\n package pkg\n+var good = true\n",
			},
			{
				Path:   "internal/pkg/unanchored.go",
				Status: "modified",
				Patch:  "@@ -1,2 +1,3 @@\n package pkg\n+var unanchored = true\n",
			},
		},
	}

	model := fakeBatchModel{
		reviewFn: func(_ context.Context, _ string) (Completion, error) {
			return Completion{
				Model: "test-model",
				Result: domain.ReviewResult{
					Findings: []domain.Finding{
						{
							Surface:    domain.FindingFile,
							Path:       "internal/pkg/good.go",
							StartLine:  2,
							EndLine:    2,
							Title:      "Valid finding",
							Body:       "This finding anchors cleanly.",
							Evidence:   "var good = true",
							Claim:      "good finding",
							Importance: 8,
						},
						{
							Surface:    domain.FindingFile,
							Path:       "internal/pkg/unanchored.go",
							StartLine:  2,
							EndLine:    2,
							Title:      "Unanchored finding",
							Body:       "GitHub rejects this line with HTTP 422.",
							Evidence:   "var unanchored = true",
							Claim:      "unanchored finding",
							Importance: 8,
						},
					},
				},
			}, nil
		},
	}

	service := newBugbotTestService(t, gh, model, 7)

	job := domain.ReviewJob{
		DeliveryID: "delivery-bugbot-fallback",
		PullRequestRef: domain.PullRequestRef{
			InstallationID: 99,
			Repository:     domain.Repository{Owner: "goodkind", Name: "pr-review-agent"},
			Number:         46,
			Head:           headSHA,
		},
		CheckRunID:     42,
		CheckRunStatus: checkRunInProgress,
	}

	if err := service.run(context.Background(), job); err != nil {
		t.Fatalf("service.run(): %v", err)
	}

	gh.mu.Lock()
	defer gh.mu.Unlock()

	if len(gh.submittedReviews) != 0 {
		t.Fatalf(
			"len(submittedReviews) = %d, want 0 after SubmitReview error",
			len(gh.submittedReviews),
		)
	}

	if len(gh.inlineComments) != 1 {
		t.Fatalf("len(inlineComments) = %d, want 1", len(gh.inlineComments))
	}

	if gh.inlineComments[0].Path != "internal/pkg/good.go" || gh.inlineComments[0].Line != 2 {
		t.Fatalf(
			"fallback inline comment = %s:%d, want internal/pkg/good.go:2",
			gh.inlineComments[0].Path,
			gh.inlineComments[0].Line,
		)
	}

	if len(gh.completions) != 1 {
		t.Fatalf("len(completions) = %d, want 1", len(gh.completions))
	}

	if gh.completions[0].Conclusion != checkConclusionSuccess {
		t.Fatalf(
			"check conclusion = %q, want %q",
			gh.completions[0].Conclusion,
			checkConclusionSuccess,
		)
	}

	if gh.completions[0].Summary != "1 finding posted" {
		t.Fatalf("check summary = %q, want %q", gh.completions[0].Summary, "1 finding posted")
	}

	if len(gh.issueComments) != 1 {
		t.Fatalf("len(issueComments) = %d, want 1", len(gh.issueComments))
	}

	decodedState, ok := marker.DecodeState(gh.issueComments[0].Body)
	if !ok {
		t.Fatalf("state comment did not decode: %q", gh.issueComments[0].Body)
	}

	if decodedState.LastReviewed != headSHA {
		t.Fatalf("LastReviewed = %q, want %q", decodedState.LastReviewed, headSHA)
	}
}

func TestSelectBugbotFindingsFiltersUngroundedAndOutOfHunk(t *testing.T) {
	t.Parallel()

	manifest := diff.Manifest{
		Files: []diff.ManifestFile{
			{
				Path:  "internal/auth/check.go",
				Patch: "@@ -1,2 +1,3 @@\n package auth\n+func check() {}\n",
				ChangedRightLines: map[int]struct{}{
					2: {},
				},
				ChangedRightHunks: map[int]int{
					2: 1,
				},
			},
		},
	}

	findings := []domain.Finding{
		{
			Surface:    domain.FindingFile,
			Path:       "internal/auth/check.go",
			StartLine:  2,
			EndLine:    2,
			Title:      "Valid grounded finding",
			Body:       "Valid finding body.",
			Evidence:   "func check() {}",
			Claim:      "valid claim",
			Importance: 8,
		},
		{
			Surface:    domain.FindingFile,
			Path:       "internal/auth/check.go",
			StartLine:  2,
			EndLine:    2,
			Title:      "Fabricated evidence finding",
			Body:       "Fabricated body.",
			Evidence:   "func nonexistent() {}",
			Claim:      "fabricated claim",
			Importance: 9,
		},
		{
			Surface:    domain.FindingFile,
			Path:       "internal/auth/check.go",
			StartLine:  99,
			EndLine:    99,
			Title:      "Out of hunk finding",
			Body:       "Out of hunk body.",
			Evidence:   "func check() {}",
			Claim:      "out of hunk claim",
			Importance: 9,
		},
	}

	selected := selectBugbotFindings(
		context.Background(),
		manifest,
		findings,
		nil,
		"pr-review-agent[bot]",
		7,
	)
	if len(selected) != 1 {
		t.Fatalf("len(selected) = %d, want 1", len(selected))
	}

	if selected[0].Title != "Valid grounded finding" {
		t.Fatalf("selected[0].Title = %q, want %q", selected[0].Title, "Valid grounded finding")
	}
}

func TestPublicationContextCancelsOnPreemptionWhileShutdownOnlyStaysActive(t *testing.T) {
	t.Parallel()

	shutdownCtx, cancelShutdown := context.WithCancel(context.Background())
	defer cancelShutdown()

	runCtx, cancelRun := context.WithCancel(shutdownCtx)
	reviewCtx, cancelDeadline := context.WithTimeout(runCtx, 5*time.Millisecond)
	defer cancelDeadline()

	reviewCtx = withShutdown(reviewCtx, shutdownCtx)
	reviewCtx = withPreemption(reviewCtx, runCtx)

	service := &Service{
		publicationTimeout:     time.Second,
		checkCompletionTimeout: time.Second,
	}

	pubCtx, cancelPub := service.publicationContext(reviewCtx)
	defer cancelPub()

	cancelCtx, cancelShutdownOnly := service.shutdownOnlyContext(reviewCtx)
	defer cancelShutdownOnly()

	cancelRun()

	select {
	case <-pubCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("publicationContext did not cancel when runCtx was preempted")
	}

	if cancelCtx.Err() != nil {
		t.Fatalf("shutdownOnlyContext err = %v, want nil after preemption", cancelCtx.Err())
	}
}

func TestRunWithOutcomeMarksInterruptedWhenFailedCheckCompletionFails(t *testing.T) {
	t.Parallel()

	baseSHA := domain.HeadSHA("0000000000000000000000000000000000000001")
	headSHA := domain.HeadSHA("1111111111111111111111111111111111111111")
	botLogin := "pr-review-agent[bot]"

	testCases := []struct {
		name            string
		completeErrs    []error
		wantDisposition domain.AssessmentDisposition
		wantCompletions int
	}{
		{
			name: "both check completion attempts fail",
			completeErrs: []error{
				errors.New("check completion 502"),
				errors.New("check completion retry 502"),
			},
			wantDisposition: domain.AssessmentInterrupted,
			wantCompletions: 0,
		},
		{
			name: "retry check completion succeeds",
			completeErrs: []error{
				errors.New("check completion 502"),
				nil,
			},
			wantDisposition: domain.AssessmentFailed,
			wantCompletions: 1,
		},
	}

	for _, testCase := range testCases {
		t.Run(
			testCase.name,
			func(t *testing.T) {
				t.Parallel()

				pr := githubapp.PullRequest{
					Number: 42,
					Title:  "Fix auth checks",
					State:  "open",
					Base:   baseSHA,
					Head:   headSHA,
				}
				gh := newBugbotTestGitHub(pr, botLogin)
				gh.comparisons[compareCall{base: baseSHA, head: headSHA}] = githubapp.Comparison{
					MergeBase: baseSHA,
					Files: []githubapp.ChangedFile{
						{
							Path:   "internal/auth/check.go",
							Status: "modified",
							Patch:  "@@ -1,2 +1,3 @@\n package auth\n+func check() {}\n",
						},
					},
				}
				gh.files["internal/auth/check.go"] = githubapp.FileContent{
					Data: []byte("package auth\nfunc check() {}\n"),
				}
				gh.getPullRequestErr = errors.New("get pull request failed")
				gh.completeCheckRunErrs = slices.Clone(testCase.completeErrs)

				model := fakeBatchModel{
					reviewFn: func(_ context.Context, _ string) (Completion, error) {
						return Completion{
							Model: "test-model",
							Result: domain.ReviewResult{
								Findings: []domain.Finding{
									{
										Surface:    domain.FindingFile,
										Path:       "internal/auth/check.go",
										StartLine:  2,
										EndLine:    2,
										Title:      "Valid finding",
										Body:       "Valid finding body.",
										Evidence:   "func check() {}",
										Claim:      "valid claim",
										Importance: 8,
									},
								},
							},
						}, nil
					},
				}

				service := newBugbotTestService(t, gh, model, 7)
				var observed []domain.AssessmentOutcome
				ctx := WithOutcomeSink(
					context.Background(),
					func(
						_ context.Context,
						_ domain.ReviewJob,
						outcome domain.AssessmentOutcome,
					) (domain.AssessmentOutcome, error) {
						observed = append(observed, outcome)

						return outcome, nil
					},
				)

				job := domain.ReviewJob{
					DeliveryID: "delivery-check-fail",
					PullRequestRef: domain.PullRequestRef{
						InstallationID: 99,
						Repository: domain.Repository{
							Owner: "goodkind",
							Name:  "pr-review-agent",
						},
						Number: 42,
						Head:   headSHA,
					},
					CheckRunID:     11,
					CheckRunStatus: checkRunInProgress,
				}

				outcome, err := service.RunWithOutcome(ctx, job)
				if err == nil {
					t.Fatal("RunWithOutcome() err = nil, want error")
				}

				if outcome.Disposition != testCase.wantDisposition {
					t.Fatalf(
						"outcome.Disposition = %q, want %q",
						outcome.Disposition,
						testCase.wantDisposition,
					)
				}

				if len(observed) == 0 {
					t.Fatal("observed outcomes = 0, want >= 1")
				}

				lastObserved := observed[len(observed)-1]
				if lastObserved.Disposition != testCase.wantDisposition {
					t.Fatalf(
						"last observed Disposition = %q, want %q",
						lastObserved.Disposition,
						testCase.wantDisposition,
					)
				}

				gh.mu.Lock()
				defer gh.mu.Unlock()

				if len(gh.completions) != testCase.wantCompletions {
					t.Fatalf(
						"len(completions) = %d, want %d",
						len(gh.completions),
						testCase.wantCompletions,
					)
				}
			},
		)
	}
}
