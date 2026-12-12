package review

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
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
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

const (
	humanTestBotLogin       = "review-agent[bot]"
	humanTestInstallationID = int64(42)
	humanTestPRNumber       = 77
	humanTestMinImportance  = 7
	humanTestMaxPromptBytes = 120000
)

var (
	errHumanTestLegacyNotAllowed = errors.New("legacy model method must not run in human pipeline")
	errHumanTestProviderDown     = errors.New("simulated stage 2 provider outage")
)

type humanPipelineGitHub struct {
	*orientGitFixture

	mu                sync.Mutex
	pullRequest       githubapp.PullRequest
	nextCheckRunID    int64
	nextReviewID      int64
	nextCommentID     int64
	checkRuns         []githubapp.CheckRun
	completedChecks   []completedCheckRecord
	reviews           []githubapp.Review
	submittedReqs     []githubapp.SubmitReviewRequest
	threads           []githubapp.ReviewThread
	inlineComments    []githubapp.InlineComment
	createCommentHook func(githubapp.InlineComment) error
	issueComments     []githubapp.IssueComment
	commentUpdates    int
	commentCreations  int
}

type completedCheckRecord struct {
	id         int64
	conclusion string
	title      string
	summary    string
}

func newHumanPipelineGitHub(
	fixture *orientGitFixture,
	pullRequest githubapp.PullRequest,
) *humanPipelineGitHub {
	return &humanPipelineGitHub{
		orientGitFixture:  fixture,
		mu:                sync.Mutex{},
		pullRequest:       pullRequest,
		nextCheckRunID:    100,
		nextReviewID:      200,
		nextCommentID:     300,
		checkRuns:         nil,
		completedChecks:   nil,
		reviews:           nil,
		submittedReqs:     nil,
		threads:           nil,
		inlineComments:    nil,
		createCommentHook: nil,
		issueComments:     nil,
		commentUpdates:    0,
		commentCreations:  0,
	}
}

func (gh *humanPipelineGitHub) OpenRepositorySnapshot(
	ctx context.Context,
	_ int64,
	_ domain.Repository,
	_ domain.HeadSHA,
) (context.Context, func() error, error) {
	return ctx, func() error { return nil }, nil
}

func (gh *humanPipelineGitHub) GetPullRequest(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
) (githubapp.PullRequest, error) {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	return gh.pullRequest, nil
}

func (gh *humanPipelineGitHub) FindCheckRun(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	head domain.HeadSHA,
	name string,
) (githubapp.CheckRun, bool, error) {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	for index := len(gh.checkRuns) - 1; index >= 0; index-- {
		item := gh.checkRuns[index]
		if item.Head == head && item.Name == name {
			return item, true, nil
		}
	}

	return githubapp.CheckRun{}, false, nil
}

func (gh *humanPipelineGitHub) FindCheckRunByExternalID(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	head domain.HeadSHA,
	name string,
	externalID string,
) (githubapp.CheckRun, bool, error) {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	for index := len(gh.checkRuns) - 1; index >= 0; index-- {
		item := gh.checkRuns[index]
		if item.Head == head && item.Name == name && item.ExternalID == externalID {
			return item, true, nil
		}
	}

	return githubapp.CheckRun{}, false, nil
}

func (gh *humanPipelineGitHub) CreateCheckRun(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	head domain.HeadSHA,
	name string,
	externalID string,
) (githubapp.CheckRun, error) {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	gh.nextCheckRunID++
	var outcome domain.AssessmentOutcome

	created := githubapp.CheckRun{
		Outcome:    outcome,
		ID:         gh.nextCheckRunID,
		Name:       name,
		Head:       head,
		Status:     checkRunQueued,
		Conclusion: "",
		ExternalID: externalID,
	}
	gh.checkRuns = append(gh.checkRuns, created)

	return created, nil
}

func (gh *humanPipelineGitHub) StartCheckRun(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	checkRunID int64,
	_ string,
) error {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	for index := range gh.checkRuns {
		if gh.checkRuns[index].ID == checkRunID {
			gh.checkRuns[index].Status = checkRunInProgress
		}
	}

	return nil
}

func (gh *humanPipelineGitHub) CompleteCheckRun(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	checkRunID int64,
	conclusion string,
	title string,
	summary string,
	_ string,
) error {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	for index := range gh.checkRuns {
		if gh.checkRuns[index].ID == checkRunID {
			gh.checkRuns[index].Status = checkRunCompleted
			gh.checkRuns[index].Conclusion = conclusion
		}
	}

	gh.completedChecks = append(
		gh.completedChecks,
		completedCheckRecord{
			id:         checkRunID,
			conclusion: conclusion,
			title:      title,
			summary:    summary,
		},
	)

	return nil
}

func (gh *humanPipelineGitHub) ListReviews(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
) ([]githubapp.Review, error) {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	return slices.Clone(gh.reviews), nil
}

func (gh *humanPipelineGitHub) ListReviewThreads(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
) ([]githubapp.ReviewThread, error) {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	return slices.Clone(gh.threads), nil
}

func (gh *humanPipelineGitHub) SubmitReview(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
	request githubapp.SubmitReviewRequest,
) (githubapp.Review, error) {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	gh.nextReviewID++
	gh.submittedReqs = append(gh.submittedReqs, request)

	created := githubapp.Review{
		ID:       gh.nextReviewID,
		CommitID: request.CommitID,
		Author:   humanTestBotLogin,
		Body:     request.Body,
		State:    reviewStateFor(request.Event),
	}
	gh.reviews = append(gh.reviews, created)

	return created, nil
}

func (gh *humanPipelineGitHub) UpdateReview(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
	reviewID int64,
	body string,
) (githubapp.Review, error) {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	for index := range gh.reviews {
		if gh.reviews[index].ID == reviewID {
			gh.reviews[index].Body = body

			return gh.reviews[index], nil
		}
	}

	return emptyReview(), nil
}

func (gh *humanPipelineGitHub) DismissReview(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
	reviewID int64,
	_ string,
) (githubapp.Review, error) {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	for index := range gh.reviews {
		if gh.reviews[index].ID == reviewID {
			gh.reviews[index].State = reviewStateDismissed

			return gh.reviews[index], nil
		}
	}

	return emptyReview(), nil
}

func (gh *humanPipelineGitHub) FindReviewDismissal(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
	_ int64,
) (githubapp.ReviewDismissal, bool, error) {
	return githubapp.ReviewDismissal{Actor: "", Message: ""}, false, nil
}

func (gh *humanPipelineGitHub) CreateReviewComment(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
	_ domain.HeadSHA,
	comment githubapp.InlineComment,
) error {
	gh.mu.Lock()
	hook := gh.createCommentHook
	gh.mu.Unlock()

	if hook != nil {
		if err := hook(comment); err != nil {
			return err
		}
	}

	gh.mu.Lock()
	defer gh.mu.Unlock()

	gh.nextCommentID++
	gh.inlineComments = append(gh.inlineComments, comment)

	startLine := comment.StartLine
	if startLine == 0 {
		startLine = comment.Line
	}

	gh.threads = append(
		gh.threads,
		githubapp.ReviewThread{
			NodeID:   fmt.Sprintf("PRRT_%d", gh.nextCommentID),
			Resolved: false,
			Outdated: false,
			RootComment: domain.ReviewComment{
				DatabaseID: gh.nextCommentID,
				Author:     humanTestBotLogin,
				Body:       comment.Body,
				Path:       comment.Path,
				StartLine:  startLine,
				EndLine:    comment.Line,
			},
			Replies: nil,
		},
	)

	return nil
}

func (gh *humanPipelineGitHub) ListIssueComments(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
) ([]githubapp.IssueComment, error) {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	return slices.Clone(gh.issueComments), nil
}

func (gh *humanPipelineGitHub) CreateIssueComment(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
	body string,
) (githubapp.IssueComment, error) {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	gh.nextCommentID++
	gh.commentCreations++

	created := githubapp.IssueComment{
		ID:     gh.nextCommentID,
		Author: humanTestBotLogin,
		Body:   body,
	}
	gh.issueComments = append(gh.issueComments, created)

	return created, nil
}

func (gh *humanPipelineGitHub) UpdateIssueComment(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	commentID int64,
	body string,
) (githubapp.IssueComment, error) {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	gh.commentUpdates++

	for index := range gh.issueComments {
		if gh.issueComments[index].ID == commentID {
			gh.issueComments[index].Body = body

			return gh.issueComments[index], nil
		}
	}

	return githubapp.IssueComment{ID: commentID, Author: humanTestBotLogin, Body: body}, nil
}

func (gh *humanPipelineGitHub) addHumanComment(author string, body string) {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	gh.nextCommentID++
	gh.issueComments = append(
		gh.issueComments,
		githubapp.IssueComment{
			ID:     gh.nextCommentID,
			Author: author,
			Body:   body,
		},
	)
}

func (gh *humanPipelineGitHub) botSummaryBody() string {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	comment, found := findSummaryComment(gh.issueComments, humanTestBotLogin)
	if !found {
		return ""
	}

	return comment.Body
}

type noopHumanReconciler struct {
	github *humanPipelineGitHub
}

func (reconciler noopHumanReconciler) Reconcile(
	ctx context.Context,
	job domain.ReviewJob,
) ([]githubapp.ReviewThread, error) {
	return reconciler.github.ListReviewThreads(ctx, job.InstallationID, job.Repository, job.Number)
}

type noopCollector struct{}

func (noopCollector) CollectRange(
	_ context.Context,
	_ domain.PullRequestRef,
	_ githubapp.PullRequest,
	_ domain.HeadSHA,
) (diff.ReviewInput, error) {
	return diff.ReviewInput{}, errHumanTestLegacyNotAllowed
}

type humanPipelineModel struct {
	mu               sync.Mutex
	orientPrompts    []string
	areaPrompts      []string
	prosePrompts     []string
	synthesisPrompts []string
	orientHandler    func(call int, prompt string) (OrientCompletion, error)
	areaHandler      func(call int, prompt string) (AreaCompletion, error)
	proseHandler     func(call int, prompt string) (ProseCompletion, error)
	synthesisHandler func(call int, prompt string) (SynthesisCompletion, error)
}

func (model *humanPipelineModel) Review(_ context.Context, _ string) (Completion, error) {
	return Completion{}, errHumanTestLegacyNotAllowed
}

func (model *humanPipelineModel) Orient(
	_ context.Context,
	prompt string,
) (OrientCompletion, error) {
	model.mu.Lock()
	model.orientPrompts = append(model.orientPrompts, prompt)
	call := len(model.orientPrompts)
	handler := model.orientHandler
	model.mu.Unlock()

	if handler == nil {
		return OrientCompletion{}, errors.New("unexpected orient call")
	}

	return handler(call, prompt)
}

func (model *humanPipelineModel) ReviewArea(
	_ context.Context,
	prompt string,
) (AreaCompletion, error) {
	model.mu.Lock()
	model.areaPrompts = append(model.areaPrompts, prompt)
	call := len(model.areaPrompts)
	handler := model.areaHandler
	model.mu.Unlock()

	if handler == nil {
		return AreaCompletion{}, errors.New("unexpected area call")
	}

	return handler(call, prompt)
}

func (model *humanPipelineModel) AuditProse(
	_ context.Context,
	prompt string,
) (ProseCompletion, error) {
	model.mu.Lock()
	model.prosePrompts = append(model.prosePrompts, prompt)
	call := len(model.prosePrompts)
	handler := model.proseHandler
	model.mu.Unlock()

	if handler == nil {
		return ProseCompletion{Findings: nil, Model: "test-prose-model"}, nil
	}

	return handler(call, prompt)
}

func (model *humanPipelineModel) Synthesize(
	_ context.Context,
	prompt string,
) (SynthesisCompletion, error) {
	model.mu.Lock()
	model.synthesisPrompts = append(model.synthesisPrompts, prompt)
	call := len(model.synthesisPrompts)
	handler := model.synthesisHandler
	model.mu.Unlock()

	if handler == nil {
		return SynthesisCompletion{}, errors.New("unexpected synthesis call")
	}

	return handler(call, prompt)
}

func (model *humanPipelineModel) OrientRequestBytes(prompt string) (int, error) {
	return len(prompt), nil
}

func (model *humanPipelineModel) AreaRequestBytes(prompt string) (int, error) {
	return len(prompt), nil
}

func (model *humanPipelineModel) ProseRequestBytes(prompt string) (int, error) {
	return len(prompt), nil
}

func (model *humanPipelineModel) SynthesisRequestBytes(prompt string) (int, error) {
	return len(prompt), nil
}

func (model *humanPipelineModel) totalCalls() int {
	model.mu.Lock()
	defer model.mu.Unlock()

	return len(model.orientPrompts) + len(model.areaPrompts) +
		len(model.prosePrompts) + len(model.synthesisPrompts)
}

func newHumanPipelineTestService(
	gh *humanPipelineGitHub,
	model *humanPipelineModel,
	policy reviewrules.Policy,
) *Service {
	var failureAppearances config.FailureAppearances

	return NewService(
		gh,
		noopCollector{},
		model,
		noopHumanReconciler{github: gh},
		queue.NewKeyedLocker(),
		humanTestBotLogin,
		humanTestMinImportance,
		config.DefaultReviewMaxFiles,
		config.DefaultReviewMaxChunks,
		time.Minute,
		failureAppearances,
		func() time.Time { return time.Date(2026, 12, 11, 5, 0, 0, 0, time.UTC) },
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		defaultHumanConcurrency,
		humanTestMaxPromptBytes,
		policy,
	)
}

func makeHumanPipelineJob(head domain.HeadSHA, deliveryID string) domain.ReviewJob {
	return domain.ReviewJob{
		AutomaticReassessment:  false,
		ReassessmentID:         "",
		ReassessmentGeneration: "",
		DeliveryID:             deliveryID,
		CheckRunID:             0,
		CheckRunStatus:         "",
		CheckRunConclusion:     "",
		ThreadRootCommentID:    0,
		RefreshVerdict:         false,
		MetadataOnly:           false,
		Forced:                 false,
		Settings: domain.ReviewSettings{
			ApproveEachCommit: nil,
			MinimumImportance: 0,
			MaxFiles:          0,
			MaxChunks:         0,
			ChunkTimeout:      0,
			ChunkConcurrency:  0,
			MaxPromptBytes:    0,
		},
		PullRequestRef: domain.PullRequestRef{
			Repository:     domain.Repository{Owner: "owner", Name: "repo"},
			Number:         humanTestPRNumber,
			InstallationID: humanTestInstallationID,
			Head:           head,
		},
	}
}

func runAdmittedHumanJob(
	t *testing.T,
	service *Service,
	job domain.ReviewJob,
) (domain.AssessmentOutcome, error) {
	t.Helper()

	admitted, ok, err := service.Admit(t.Context(), job)
	if err != nil {
		t.Fatalf("Admit failed: %v", err)
	}

	if !ok {
		t.Fatal("Admit returned ok=false, want true")
	}

	return service.RunWithOutcome(t.Context(), admitted)
}

func TestHumanPipelineSmallPRWithLedgerApprovesInFewRequests(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	fixture := newOrientGitFixture(t)
	now := time.Date(2026, 12, 11, 5, 0, 0, 0, time.UTC)

	base := fixture.commit(
		t,
		map[string]string{
			"internal/math/add.go":   "package math\n\nfunc Add(a int, b int) int {\n\treturn a + b\n}\n",
			".go-mk-applied-notices": "v1\n",
		},
		"Initial math package",
		now,
	)

	head := fixture.commit(
		t,
		map[string]string{
			"internal/math/add.go":   "package math\n\nfunc Add(a int, b int) int {\n\treturn a + b\n}\n\nfunc Sub(a int, b int) int {\n\treturn a - b\n}\n",
			".go-mk-applied-notices": "v1\nv2\n",
		},
		"Add Sub helper and update applied notices ledger",
		now.Add(time.Minute),
	)

	pullRequest := githubapp.PullRequest{
		Number:           humanTestPRNumber,
		State:            "open",
		Draft:            false,
		Merged:           false,
		EligibilityKnown: true,
		Head:             head,
		Base:             base,
		Title:            "Add Sub helper",
		Body:             "Adds integer subtraction alongside Add.",
		MetadataKnown:    true,
		CommitCount:      1,
	}
	gh := newHumanPipelineGitHub(fixture, pullRequest)
	model := &humanPipelineModel{
		areaHandler: func(_ int, prompt string) (AreaCompletion, error) {
			if !strings.Contains(prompt, "func Sub(") {
				t.Errorf("small PR prompt did not inline add.go diff")
			}

			return AreaCompletion{
				Result: domain.AreaResult{
					AreaID:         smallPRAreaID,
					Summary:        "Adds a clean Sub helper in internal/math/add.go with no defects.",
					Findings:       nil,
					CrossAreaNotes: nil,
					FilesInspected: []string{"internal/math/add.go"},
				},
				InspectionRequests: nil,
				Model:              "test-small-model",
			}, nil
		},
		proseHandler: func(_ int, _ string) (ProseCompletion, error) {
			return ProseCompletion{Findings: nil, Model: "test-prose-model"}, nil
		},
	}

	service := newHumanPipelineTestService(gh, model, policy)
	outcome, err := runAdmittedHumanJob(t, service, makeHumanPipelineJob(head, "delivery-small-1"))
	if err != nil {
		t.Fatalf("RunWithOutcome failed: %v", err)
	}

	if outcome.Disposition != domain.AssessmentCompleted {
		t.Fatalf("outcome disposition = %q, want completed", outcome.Disposition)
	}

	if calls := model.totalCalls(); calls > 4 {
		t.Fatalf("total model calls = %d, want <= 4", calls)
	}

	if len(model.orientPrompts) != 0 {
		t.Fatalf("orient calls = %d, want 0 on small-PR fast path", len(model.orientPrompts))
	}

	if len(model.synthesisPrompts) != 0 {
		t.Fatalf(
			"synthesis calls = %d, want 0 when clean fast path needs no synthesis",
			len(model.synthesisPrompts),
		)
	}

	if len(gh.submittedReqs) != 1 || gh.submittedReqs[0].Event != domain.ReviewDecisionApprove {
		t.Fatalf("submitted reviews = %+v, want single APPROVE", gh.submittedReqs)
	}

	if gh.submittedReqs[0].Body != "" {
		t.Fatalf("approve review body = %q, want empty body", gh.submittedReqs[0].Body)
	}

	if len(gh.completedChecks) != 1 || gh.completedChecks[0].conclusion != checkConclusionSuccess {
		t.Fatalf("completed checks = %+v, want success", gh.completedChecks)
	}

	body := gh.botSummaryBody()
	state, ok := marker.DecodeState(body)
	if !ok || state.Status != marker.StateDone || state.LastReviewed != head ||
		len(state.Pending) != 0 {
		t.Fatalf("saved v1 state = %+v (ok=%t), want done at head with no pending", state, ok)
	}

	if !marker.HasCheckpointV2(body) {
		t.Fatal("summary comment missing v2 checkpoint marker")
	}
}

func TestHumanPipelineMassive150FilePRTriagesAndSynthesizes(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	fixture := newOrientGitFixture(t)
	now := time.Date(2026, 12, 11, 5, 10, 0, 0, time.UTC)

	baseFiles := map[string]string{
		"internal/core/engine.go": buildLargeTwoHunkGoSource(
			"\treturn len(items)\n",
			"\treturn count\n",
		),
		"internal/api/handler.go": "package api\n\nfunc Handle() int { return 1 }\n",
		"docs/guide.md":           "# Guide\n\nInitial guide text.\n",
	}
	base := fixture.commit(t, baseFiles, "Base commit", now)

	headUpdates := map[string]string{
		"internal/core/engine.go": buildLargeTwoHunkGoSource(
			"\tif len(items) == 0 {\n\t\treturn 0\n\t}\n"+repeatPaddingLines(
				"core1",
				25,
			)+"\treturn len(items)\n",
			"\tif count < 0 {\n\t\treturn 0\n\t}\n"+repeatPaddingLines(
				"core2",
				25,
			)+"\treturn count\n",
		),
		"internal/api/handler.go": "package api\n\n// Handle returns the updated response status.\nfunc Handle() int { return 2 }\n",
		"docs/guide.md":           "# Guide\n\nUpdated guide text explaining batch behavior.\n",
	}

	// Add generated files, binary assets, and repetitive JSON fixtures to exceed 150 files total.
	for index := range 25 {
		headUpdates[fmt.Sprintf("internal/gen/model_%02d_generated.go", index)] = fmt.Sprintf(
			"// Code generated by protoc-gen-go. DO NOT EDIT.\npackage gen\n\nconst Gen%02d = %d\n",
			index,
			index,
		)
	}

	binaryPayload := "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\xff\xfe\xfd"

	for index := range 22 {
		headUpdates[fmt.Sprintf("assets/icons/icon_%02d.png", index)] = binaryPayload + string(
			byte(index),
		)
	}

	for index := range 100 {
		headUpdates[fmt.Sprintf("fixtures/case_%03d.json", index)] = fmt.Sprintf(
			"{\"id\": %d, \"status\": \"ok\"}\n",
			index,
		)
	}

	head := fixture.commit(
		t,
		headUpdates,
		"Large 150-file refactor with fixtures and assets",
		now.Add(time.Minute),
	)

	pullRequest := githubapp.PullRequest{
		Number:           humanTestPRNumber,
		State:            "open",
		Draft:            false,
		Merged:           false,
		EligibilityKnown: true,
		Head:             head,
		Base:             base,
		Title:            "Refactor core batch engine and refresh fixtures",
		Body:             "Updates core engine handling, regenerates schemas, and refreshes fixtures.",
		MetadataKnown:    true,
		CommitCount:      1,
	}
	gh := newHumanPipelineGitHub(fixture, pullRequest)

	var (
		pullDiffRequested atomic.Bool
		pullDiffReceived  atomic.Bool
		proseAuditRan     atomic.Bool
	)

	proseRuleIDs := policy.Catalog().ProseIDs()
	if len(proseRuleIDs) == 0 {
		t.Fatal("expected non-empty prose rule catalog")
	}

	model := &humanPipelineModel{
		orientHandler: func(_ int, prompt string) (OrientCompletion, error) {
			if !strings.Contains(prompt, "internal/core/engine.go") {
				t.Errorf("orient prompt missing core file")
			}

			fixturePaths := make([]string, 0, 100)

			for index := range 100 {
				fixturePaths = append(fixturePaths, fmt.Sprintf("fixtures/case_%03d.json", index))
			}

			return OrientCompletion{
				Plan: domain.ReviewPlan{
					Thesis: "Refactors core batch processing and updates generated code and fixtures.",
					CrossCuttingRisks: []string{
						"Core engine behavior must stay compatible with API handler.",
					},
					Areas: []domain.ReviewArea{
						{
							ID:       "core-engine",
							Title:    "Core batch engine",
							Priority: domain.AreaPriorityDeep,
							Files:    []string{"internal/core/engine.go"},
							FocusQuestions: []string{
								"Verify ProcessBatch and FinalizeBatch guards.",
							},
							Rationale: "Highest risk logic change.",
						},
						{
							ID:             "api-handler",
							Title:          "API handler",
							Priority:       domain.AreaPrioritySkim,
							Files:          []string{"internal/api/handler.go", "docs/guide.md"},
							FocusQuestions: []string{"Check handler update."},
							Rationale:      "Small wrapper change.",
						},
						{
							ID:             "repetitive-fixtures",
							Title:          "Repetitive JSON fixtures",
							Priority:       domain.AreaPrioritySkip,
							Files:          fixturePaths,
							FocusQuestions: nil,
							Rationale:      "Repetitive generated test fixture data.",
						},
					},
				},
				InspectionRequests: nil,
				Model:              "test-orient-model",
			}, nil
		},
		areaHandler: func(_ int, prompt string) (AreaCompletion, error) {
			for _, proseID := range proseRuleIDs {
				if strings.Contains(prompt, string(proseID)) {
					t.Errorf("code-area prompt leaked prose rule %q", proseID)
				}
			}

			if strings.Contains(prompt, "- ID: core-engine") {
				if !strings.Contains(prompt, "core1 line 000") {
					pullDiffRequested.Store(true)

					return AreaCompletion{
						Result: domain.AreaResult{},
						InspectionRequests: []InspectionRequest{
							{
								Operation: InspectionReadDiff,
								Target:    "internal/core/engine.go",
								Query:     "",
								Ref:       "",
								HunkIndex: 1,
								StartLine: 0,
								EndLine:   0,
								Reason:    "Inspect ProcessBatch guard changes in hunk 1.",
							},
						},
						Model: "test-area-model",
					}, nil
				}

				pullDiffReceived.Store(true)

				return AreaCompletion{
					Result: domain.AreaResult{
						AreaID:         "core-engine",
						Summary:        "Core batch engine guards handle empty and negative inputs cleanly.",
						Findings:       nil,
						CrossAreaNotes: nil,
						FilesInspected: []string{"internal/core/engine.go"},
					},
					InspectionRequests: nil,
					Model:              "test-area-model",
				}, nil
			}

			return AreaCompletion{
				Result: domain.AreaResult{
					AreaID:         "api-handler",
					Summary:        "API handler update is straightforward with no issues.",
					Findings:       nil,
					CrossAreaNotes: nil,
					FilesInspected: []string{"internal/api/handler.go"},
				},
				InspectionRequests: nil,
				Model:              "test-area-model",
			}, nil
		},
		proseHandler: func(_ int, _ string) (ProseCompletion, error) {
			proseAuditRan.Store(true)

			return ProseCompletion{Findings: nil, Model: "test-prose-model"}, nil
		},
		synthesisHandler: func(_ int, prompt string) (SynthesisCompletion, error) {
			if !strings.Contains(prompt, "repetitive-fixtures") {
				t.Errorf("synthesis prompt missing skipped fixtures coverage breakdown")
			}

			return SynthesisCompletion{
				Result: domain.SynthesisResult{
					KeepCandidateIDs:     nil,
					MergedFindings:       nil,
					NewFindings:          nil,
					PRFindingAssessments: nil,
					Summary:              "The core engine and API handler changes preserve existing contracts.",
					ScopeNote:            "Focused deep review on internal/core/engine.go; skimmed internal/api/handler.go; skipped 100 repetitive fixtures, 25 generated files, and 22 binary assets.",
				},
				InspectionRequests: nil,
				Model:              "test-synthesis-model",
			}, nil
		},
	}

	service := newHumanPipelineTestService(gh, model, policy)
	outcome, err := runAdmittedHumanJob(
		t,
		service,
		makeHumanPipelineJob(head, "delivery-massive-1"),
	)
	if err != nil {
		t.Fatalf("RunWithOutcome failed: %v", err)
	}

	if outcome.Disposition != domain.AssessmentCompleted {
		t.Fatalf("outcome disposition = %q, want completed", outcome.Disposition)
	}

	if len(model.orientPrompts) != 1 || len(model.synthesisPrompts) != 1 {
		t.Fatalf(
			"expected 1 orient call and 1 synthesis call, got orient=%d synthesis=%d",
			len(model.orientPrompts),
			len(model.synthesisPrompts),
		)
	}

	if !pullDiffRequested.Load() || !pullDiffReceived.Load() {
		t.Fatalf(
			"pull-based read_diff did not complete (requested=%t received=%t areaPrompts=%d)",
			pullDiffRequested.Load(),
			pullDiffReceived.Load(),
			len(model.areaPrompts),
		)
	}

	if !proseAuditRan.Load() {
		t.Fatal("expected dedicated prose audit pass to execute")
	}

	if len(gh.submittedReqs) != 1 || gh.submittedReqs[0].Event != domain.ReviewDecisionApprove {
		t.Fatalf("submitted reviews = %+v, want APPROVE", gh.submittedReqs)
	}

	if gh.submittedReqs[0].Body != "" {
		t.Fatalf("approve review body = %q, want empty", gh.submittedReqs[0].Body)
	}

	if len(gh.completedChecks) != 1 || gh.completedChecks[0].conclusion != checkConclusionSuccess {
		t.Fatalf("completed checks = %+v, want success", gh.completedChecks)
	}

	body := gh.botSummaryBody()
	if !strings.Contains(body, "Focused deep review on internal/core/engine.go") {
		t.Fatalf("summary comment missing neutral ScopeNote:\n%s", body)
	}
}

func TestHumanPipelineResumesFromMidStage2FailureWithoutReposting(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	fixture := newOrientGitFixture(t)
	now := time.Date(2026, 12, 11, 5, 20, 0, 0, time.UTC)

	baseFiles := make(map[string]string, 15)
	headUpdates := make(map[string]string, 15)
	area1Files := make([]string, 0, 5)
	area2Files := make([]string, 0, 5)
	area3Files := make([]string, 0, 5)

	for index := range 15 {
		path := fmt.Sprintf("internal/pkg%02d/worker.go", index)
		baseFiles[path] = fmt.Sprintf(
			"package pkg%02d\n\nfunc Run(v int) int {\n\treturn v\n}\n",
			index,
		)
		headUpdates[path] = fmt.Sprintf(
			"package pkg%02d\n\nfunc Run(v int) int {\n\treturn v + %d\n}\n",
			index,
			index+1,
		)

		switch {
		case index < 5:
			area1Files = append(area1Files, path)
		case index < 10:
			area2Files = append(area2Files, path)
		default:
			area3Files = append(area3Files, path)
		}
	}

	// Put a clear grounded defect line in pkg00/worker.go for area-1.
	headUpdates["internal/pkg00/worker.go"] = "package pkg00\n\nfunc Run(v int) int {\n\treturn 100 / v\n}\n"

	base := fixture.commit(t, baseFiles, "Base packages", now)
	head := fixture.commit(t, headUpdates, "Update 15 worker packages", now.Add(time.Minute))

	pullRequest := githubapp.PullRequest{
		Number:           humanTestPRNumber,
		State:            "open",
		Draft:            false,
		Merged:           false,
		EligibilityKnown: true,
		Head:             head,
		Base:             base,
		Title:            "Update worker packages",
		Body:             "Updates worker arithmetic across 15 packages.",
		MetadataKnown:    true,
		CommitCount:      1,
	}
	gh := newHumanPipelineGitHub(fixture, pullRequest)
	techRule := policy.Catalog().TechnicalIDs()[0]

	var (
		mu             sync.Mutex
		failArea2      = true
		areaExecCounts = make(map[string]int)
	)

	model := &humanPipelineModel{
		orientHandler: func(_ int, _ string) (OrientCompletion, error) {
			return OrientCompletion{
				Plan: domain.ReviewPlan{
					Thesis:            "Updates 15 worker packages across three areas.",
					CrossCuttingRisks: []string{"Division by zero in worker helpers."},
					Areas: []domain.ReviewArea{
						{
							ID:             "area-1",
							Title:          "Workers 00-04",
							Priority:       domain.AreaPriorityDeep,
							Files:          area1Files,
							FocusQuestions: []string{"Check arithmetic safety."},
							Rationale:      "First batch.",
						},
						{
							ID:             "area-2",
							Title:          "Workers 05-09",
							Priority:       domain.AreaPriorityDeep,
							Files:          area2Files,
							FocusQuestions: []string{"Check arithmetic safety."},
							Rationale:      "Second batch.",
						},
						{
							ID:             "area-3",
							Title:          "Workers 10-14",
							Priority:       domain.AreaPriorityDeep,
							Files:          area3Files,
							FocusQuestions: []string{"Check arithmetic safety."},
							Rationale:      "Third batch.",
						},
					},
				},
				InspectionRequests: nil,
				Model:              "test-orient-model",
			}, nil
		},
		areaHandler: func(_ int, prompt string) (AreaCompletion, error) {
			areaID := "unknown"
			switch {
			case strings.Contains(prompt, "- ID: area-1"):
				areaID = "area-1"
			case strings.Contains(prompt, "- ID: area-2"):
				areaID = "area-2"
			case strings.Contains(prompt, "- ID: area-3"):
				areaID = "area-3"
			}

			mu.Lock()
			areaExecCounts[areaID]++
			shouldFail := areaID == "area-2" && failArea2
			mu.Unlock()

			if shouldFail {
				return AreaCompletion{}, fmt.Errorf(
					"%w: %w",
					errHumanTestProviderDown,
					context.DeadlineExceeded,
				)
			}

			var findings []domain.Finding
			if areaID == "area-1" {
				findings = []domain.Finding{
					{
						Surface:    domain.FindingFile,
						RuleID:     techRule,
						Path:       "internal/pkg00/worker.go",
						StartLine:  4,
						EndLine:    4,
						Title:      "Guard division by zero in Run",
						Body:       "Run divides 100 by v without checking whether v is zero.",
						Evidence:   "return 100 / v",
						Claim:      "Run panics when v is zero.",
						Importance: 9,
					},
				}
			}

			return AreaCompletion{
				Result: domain.AreaResult{
					AreaID:         areaID,
					Summary:        "Reviewed " + areaID + ".",
					Findings:       findings,
					CrossAreaNotes: nil,
					FilesInspected: nil,
				},
				InspectionRequests: nil,
				Model:              "test-area-model",
			}, nil
		},
		proseHandler: func(_ int, _ string) (ProseCompletion, error) {
			return ProseCompletion{Findings: nil, Model: "test-prose-model"}, nil
		},
		synthesisHandler: func(_ int, _ string) (SynthesisCompletion, error) {
			return SynthesisCompletion{
				Result: domain.SynthesisResult{
					KeepCandidateIDs:     []int{1},
					MergedFindings:       nil,
					NewFindings:          nil,
					PRFindingAssessments: nil,
					Summary:              "Found an unguarded division by zero in internal/pkg00/worker.go.",
					ScopeNote:            "",
				},
				InspectionRequests: nil,
				Model:              "test-synthesis-model",
			}, nil
		},
	}

	service := newHumanPipelineTestService(gh, model, policy)

	// Run 1: area-2 fails while area-1 and area-3 succeed and checkpoint.
	outcome1, err := runAdmittedHumanJob(
		t,
		service,
		makeHumanPipelineJob(head, "delivery-resume-1"),
	)
	if err != nil {
		t.Fatalf("Run 1 returned error: %v", err)
	}

	if outcome1.Disposition != domain.AssessmentIncomplete {
		t.Fatalf("Run 1 disposition = %q, want incomplete", outcome1.Disposition)
	}

	if len(gh.inlineComments) != 0 {
		t.Fatalf("Run 1 posted %d premature inline comments, want 0", len(gh.inlineComments))
	}

	if len(gh.submittedReqs) != 0 {
		t.Fatalf("Run 1 submitted %d premature verdict reviews, want 0", len(gh.submittedReqs))
	}

	bodyAfterRun1 := gh.botSummaryBody()
	cp1, hasCP1, decodeErr := marker.DecodeCheckpointV2(bodyAfterRun1)
	if decodeErr != nil || !hasCP1 {
		t.Fatalf("Run 1 v2 checkpoint decode failed: found=%t err=%v", hasCP1, decodeErr)
	}

	if !slices.Equal(cp1.PendingAreas, []string{"area-2"}) {
		t.Fatalf("Run 1 pending areas = %v, want [area-2]", cp1.PendingAreas)
	}

	if _, hasArea1 := cp1.AreaResults["area-1"]; !hasArea1 {
		t.Fatal("Run 1 checkpoint missing completed area-1 result")
	}

	if _, hasArea3 := cp1.AreaResults["area-3"]; !hasArea3 {
		t.Fatal("Run 1 checkpoint missing completed area-3 result")
	}

	if !cp1.ProseCompleted {
		t.Fatal("Run 1 checkpoint expected prose audit completed")
	}

	// Run 2: resume after transient failure; only area-2 must execute before Stage 3 publishes once.
	mu.Lock()
	failArea2 = false
	mu.Unlock()

	outcome2, err := runAdmittedHumanJob(
		t,
		service,
		makeHumanPipelineJob(head, "delivery-resume-2"),
	)
	if err != nil {
		t.Fatalf("Run 2 returned error: %v", err)
	}

	if outcome2.Disposition != domain.AssessmentCompleted {
		t.Fatalf("Run 2 disposition = %q, want completed", outcome2.Disposition)
	}

	if len(model.orientPrompts) != 1 {
		t.Fatalf("total orient calls across both runs = %d, want 1", len(model.orientPrompts))
	}

	mu.Lock()
	c1, c2, c3 := areaExecCounts["area-1"], areaExecCounts["area-2"], areaExecCounts["area-3"]
	mu.Unlock()

	if c1 != 1 || c2 != 2 || c3 != 1 {
		t.Fatalf("area execution counts = area-1:%d area-2:%d area-3:%d, want 1, 2, 1", c1, c2, c3)
	}

	if len(model.synthesisPrompts) != 1 {
		t.Fatalf("synthesis calls = %d, want 1", len(model.synthesisPrompts))
	}

	if len(gh.inlineComments) != 1 {
		t.Fatalf("inline comments posted = %d, want 1", len(gh.inlineComments))
	}

	if len(gh.submittedReqs) != 1 ||
		gh.submittedReqs[0].Event != domain.ReviewDecisionRequestChanges {
		t.Fatalf("submitted reviews = %+v, want single REQUEST_CHANGES", gh.submittedReqs)
	}

	cp2, hasCP2, decodeErr := marker.DecodeCheckpointV2(gh.botSummaryBody())
	if decodeErr != nil || !hasCP2 {
		t.Fatalf("Run 2 v2 checkpoint decode failed: found=%t err=%v", hasCP2, decodeErr)
	}

	if len(cp2.PendingAreas) != 0 || len(cp2.AreaResults) != 0 {
		t.Fatalf("Run 2 final checkpoint must clear pending/area results, got %+v", cp2)
	}
}

func TestHumanPipelineIssueCommentResolvesOpenPRFinding(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	fixture := newOrientGitFixture(t)
	now := time.Date(2026, 12, 11, 5, 30, 0, 0, time.UTC)

	baseFiles := make(map[string]string, 14)
	headUpdates := make(map[string]string, 14)
	allFiles := make([]string, 0, 14)

	for index := range 14 {
		path := fmt.Sprintf("internal/svc%02d/store.go", index)
		baseFiles[path] = fmt.Sprintf("package svc%02d\n\nconst SchemaVersion = 1\n", index)
		headUpdates[path] = fmt.Sprintf("package svc%02d\n\nconst SchemaVersion = 2\n", index)
		allFiles = append(allFiles, path)
	}

	base := fixture.commit(t, baseFiles, "Base schema v1", now)
	head := fixture.commit(
		t,
		headUpdates,
		"Bump schema to v2 across services",
		now.Add(time.Minute),
	)

	pullRequest := githubapp.PullRequest{
		Number:           humanTestPRNumber,
		State:            "open",
		Draft:            false,
		Merged:           false,
		EligibilityKnown: true,
		Head:             head,
		Base:             base,
		Title:            "Bump schema version to v2",
		Body:             "Updates schema constants to v2.",
		MetadataKnown:    true,
		CommitCount:      1,
	}
	gh := newHumanPipelineGitHub(fixture, pullRequest)
	techRule := policy.Catalog().TechnicalIDs()[0]

	prFinding := domain.Finding{
		Surface:    domain.FindingPullRequest,
		RuleID:     techRule,
		Title:      "Document schema v2 rollout order",
		Body:       "The pull request bumps SchemaVersion to 2 across services without explaining the rollout order.",
		Evidence:   "const SchemaVersion = 2",
		Claim:      "Coordinated schema bump requires an explicit rollout sequence.",
		Importance: 9,
	}
	expectedFindingID := prFindingID(prFinding)

	model := &humanPipelineModel{
		orientHandler: func(_ int, _ string) (OrientCompletion, error) {
			return OrientCompletion{
				Plan: domain.ReviewPlan{
					Thesis:            "Bumps SchemaVersion to 2 across 14 service packages.",
					CrossCuttingRisks: []string{"Rollout ordering across services."},
					Areas: []domain.ReviewArea{
						{
							ID:             "schema-bump",
							Title:          "Service schema constants",
							Priority:       domain.AreaPriorityDeep,
							Files:          allFiles,
							FocusQuestions: []string{"Check rollout order."},
							Rationale:      "Cross-service schema change.",
						},
					},
				},
				InspectionRequests: nil,
				Model:              "test-orient-model",
			}, nil
		},
		areaHandler: func(_ int, _ string) (AreaCompletion, error) {
			return AreaCompletion{
				Result: domain.AreaResult{
					AreaID:         "schema-bump",
					Summary:        "All 14 services bump SchemaVersion from 1 to 2.",
					Findings:       nil,
					CrossAreaNotes: []string{"No rollout order documented."},
					FilesInspected: allFiles,
				},
				InspectionRequests: nil,
				Model:              "test-area-model",
			}, nil
		},
		proseHandler: func(_ int, _ string) (ProseCompletion, error) {
			return ProseCompletion{Findings: nil, Model: "test-prose-model"}, nil
		},
		synthesisHandler: func(call int, prompt string) (SynthesisCompletion, error) {
			if call == 1 {
				return SynthesisCompletion{
					Result: domain.SynthesisResult{
						KeepCandidateIDs:     nil,
						MergedFindings:       nil,
						NewFindings:          []domain.Finding{prFinding},
						PRFindingAssessments: nil,
						Summary:              "The schema bump needs rollout sequencing before merge.",
						ScopeNote:            "",
					},
					InspectionRequests: nil,
					Model:              "test-synthesis-model",
				}, nil
			}

			if !strings.Contains(prompt, expectedFindingID) {
				t.Errorf(
					"re-evaluation synthesis prompt missing prior PR finding id %q",
					expectedFindingID,
				)
			}

			if !strings.Contains(prompt, "backfill job already upgraded all rows") {
				t.Errorf("re-evaluation synthesis prompt missing author issue comment")
			}

			return SynthesisCompletion{
				Result: domain.SynthesisResult{
					KeepCandidateIDs: nil,
					MergedFindings:   nil,
					NewFindings:      nil,
					PRFindingAssessments: []domain.PullRequestFindingAssessment{
						{
							FindingID:  expectedFindingID,
							Resolution: domain.ResolutionResolved,
							Reason:     "Author confirmed the backfill job completed before this deployment.",
						},
					},
					Summary:   "Rollout ordering concern is resolved by the completed backfill.",
					ScopeNote: "",
				},
				InspectionRequests: nil,
				Model:              "test-synthesis-model",
			}, nil
		},
	}

	service := newHumanPipelineTestService(gh, model, policy)

	// Run 1: raises open PRFinding and submits REQUEST_CHANGES.
	outcome1, err := runAdmittedHumanJob(
		t,
		service,
		makeHumanPipelineJob(head, "delivery-pr-finding-1"),
	)
	if err != nil {
		t.Fatalf("Run 1 failed: %v", err)
	}

	if outcome1.Disposition != domain.AssessmentCompleted {
		t.Fatalf("Run 1 disposition = %q, want completed", outcome1.Disposition)
	}

	if len(gh.submittedReqs) != 1 ||
		gh.submittedReqs[0].Event != domain.ReviewDecisionRequestChanges {
		t.Fatalf("Run 1 submitted reviews = %+v, want REQUEST_CHANGES", gh.submittedReqs)
	}

	cp1, hasCP1, decodeErr := marker.DecodeCheckpointV2(gh.botSummaryBody())
	if decodeErr != nil || !hasCP1 || len(cp1.PRFindings) != 1 {
		t.Fatalf(
			"Run 1 checkpoint PRFindings = %+v (has=%t err=%v), want 1",
			cp1.PRFindings,
			hasCP1,
			decodeErr,
		)
	}

	// Author posts a non-bot issue_comment explaining the rollout.
	gh.addHumanComment(
		"pr-author",
		"The backfill job already upgraded all rows to v2 in production.",
	)

	// Run 2: RefreshVerdict job re-evaluates PRFindings and approves.
	refreshJob := makeHumanPipelineJob(head, "delivery-pr-finding-comment-2")
	refreshJob.RefreshVerdict = true

	outcome2, err := runAdmittedHumanJob(t, service, refreshJob)
	if err != nil {
		t.Fatalf("Run 2 refresh failed: %v", err)
	}

	if outcome2.Disposition != domain.AssessmentCompleted {
		t.Fatalf("Run 2 disposition = %q, want completed", outcome2.Disposition)
	}

	if len(gh.submittedReqs) != 2 || gh.submittedReqs[1].Event != domain.ReviewDecisionApprove {
		t.Fatalf("submitted reviews = %+v, want second review APPROVE", gh.submittedReqs)
	}

	if gh.submittedReqs[1].Body != "" {
		t.Fatalf("second review APPROVE body = %q, want empty", gh.submittedReqs[1].Body)
	}

	cp2, hasCP2, decodeErr := marker.DecodeCheckpointV2(gh.botSummaryBody())
	if decodeErr != nil || !hasCP2 || len(cp2.PRFindings) != 0 {
		t.Fatalf(
			"Run 2 checkpoint PRFindings = %+v (has=%t err=%v), want 0",
			cp2.PRFindings,
			hasCP2,
			decodeErr,
		)
	}
}

func TestHumanPipelineStage2ContextCanceledInterruptsWithoutDeclining(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	fixture := newOrientGitFixture(t)
	now := time.Date(2026, 12, 11, 5, 40, 0, 0, time.UTC)

	baseFiles := make(map[string]string, 14)
	headUpdates := make(map[string]string, 14)
	allFiles := make([]string, 0, 14)

	for index := range 14 {
		path := fmt.Sprintf("internal/cancel%02d/worker.go", index)
		baseFiles[path] = fmt.Sprintf("package cancel%02d\n\nfunc Run() int { return 1 }\n", index)
		headUpdates[path] = fmt.Sprintf(
			"package cancel%02d\n\nfunc Run() int { return 2 }\n",
			index,
		)
		allFiles = append(allFiles, path)
	}

	base := fixture.commit(t, baseFiles, "Base cancel packages", now)
	head := fixture.commit(t, headUpdates, "Update cancel packages", now.Add(time.Minute))

	pullRequest := githubapp.PullRequest{
		Number:           humanTestPRNumber,
		State:            "open",
		Draft:            false,
		Merged:           false,
		EligibilityKnown: true,
		Head:             head,
		Base:             base,
		Title:            "Update cancel packages",
		Body:             "Updates worker return values.",
		MetadataKnown:    true,
		CommitCount:      1,
	}
	gh := newHumanPipelineGitHub(fixture, pullRequest)
	gh.reviews = []githubapp.Review{
		{
			ID:       901,
			CommitID: base,
			Author:   humanTestBotLogin,
			Body:     "Prior blocking review",
			State:    reviewStateChangesRequested,
		},
	}

	runCtx, cancelRun := context.WithCancel(t.Context())
	defer cancelRun()

	model := &humanPipelineModel{
		orientHandler: func(_ int, _ string) (OrientCompletion, error) {
			return OrientCompletion{
				Plan: domain.ReviewPlan{
					Thesis:            "Updates 14 worker files.",
					CrossCuttingRisks: nil,
					Areas: []domain.ReviewArea{
						{
							ID:             "cancel-area",
							Title:          "Cancel area",
							Priority:       domain.AreaPriorityDeep,
							Files:          allFiles,
							FocusQuestions: []string{"Verify worker changes."},
							Rationale:      "All worker files.",
						},
					},
				},
				InspectionRequests: nil,
				Model:              "test-orient-model",
			}, nil
		},
		areaHandler: func(_ int, _ string) (AreaCompletion, error) {
			cancelRun()

			return AreaCompletion{}, context.Canceled
		},
		proseHandler: func(_ int, _ string) (ProseCompletion, error) {
			return ProseCompletion{Findings: nil, Model: "test-prose-model"}, nil
		},
	}

	service := newHumanPipelineTestService(gh, model, policy)
	job := makeHumanPipelineJob(head, "delivery-cancel-stage2")

	admitted, ok, err := service.Admit(t.Context(), job)
	if err != nil || !ok {
		t.Fatalf("Admit failed: ok=%t err=%v", ok, err)
	}

	outcome, err := service.RunWithOutcome(runCtx, admitted)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RunWithOutcome err = %v, want context.Canceled", err)
	}

	if outcome.Disposition != domain.AssessmentInterrupted {
		t.Fatalf("outcome disposition = %q, want interrupted", outcome.Disposition)
	}

	if len(gh.completedChecks) != 0 {
		t.Fatalf("canceled Stage 2 must not conclude check run, got %+v", gh.completedChecks)
	}

	if gh.reviews[0].State != reviewStateChangesRequested {
		t.Fatalf(
			"standing review state = %q, want unchanged CHANGES_REQUESTED",
			gh.reviews[0].State,
		)
	}
}

func TestHumanPipelineFallbackWithOpenThreadWithholdsApprovalAcrossRefresh(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	fixture := newOrientGitFixture(t)
	now := time.Date(2026, 12, 11, 5, 50, 0, 0, time.UTC)

	base := fixture.commit(
		t,
		map[string]string{
			"internal/core/a.go": "package core\n\nfunc Alpha() int { return 1 }\n",
			"internal/core/b.go": "package core\n\nfunc Beta() int { return 2 }\n",
		},
		"Base commit",
		now,
	)
	head := fixture.commit(
		t,
		map[string]string{
			"internal/core/a.go": "package core\n\nfunc Alpha() int { return 10 }\n",
			"internal/core/b.go": "package core\n\nfunc Beta() int { return 20 }\n",
		},
		"Update alpha and beta return values",
		now.Add(time.Minute),
	)

	pullRequest := githubapp.PullRequest{
		Number:           humanTestPRNumber,
		State:            "open",
		Draft:            false,
		Merged:           false,
		EligibilityKnown: true,
		Head:             head,
		Base:             base,
		Title:            "Update core helpers",
		Body:             "Updates Alpha and Beta return values.",
		MetadataKnown:    true,
		CommitCount:      1,
	}
	gh := newHumanPipelineGitHub(fixture, pullRequest)
	gh.createCommentHook = func(comment githubapp.InlineComment) error {
		if comment.Path == "internal/core/b.go" {
			return githubapp.APIError{
				StatusCode: http.StatusUnprocessableEntity,
				Message:    "diff line rejected",
			}
		}

		return nil
	}

	techRule := policy.Catalog().TechnicalIDs()[0]
	findingAlpha := domain.Finding{
		Surface:    domain.FindingFile,
		RuleID:     techRule,
		Path:       "internal/core/a.go",
		StartLine:  3,
		EndLine:    3,
		Title:      "Validate Alpha return value",
		Body:       "Alpha returns an unvalidated value.",
		Evidence:   "func Alpha() int { return 10 }",
		Claim:      "Alpha returns 10.",
		Importance: 10,
	}
	findingBeta := domain.Finding{
		Surface:    domain.FindingFile,
		RuleID:     techRule,
		Path:       "internal/core/b.go",
		StartLine:  3,
		EndLine:    3,
		Title:      "Validate Beta return value",
		Body:       "Beta returns an unvalidated value.",
		Evidence:   "func Beta() int { return 20 }",
		Claim:      "Beta returns 20.",
		Importance: 10,
	}

	model := &humanPipelineModel{
		areaHandler: func(_ int, _ string) (AreaCompletion, error) {
			return AreaCompletion{
				Result: domain.AreaResult{
					AreaID:         smallPRAreaID,
					Summary:        "Found validation issues in Alpha and Beta.",
					Findings:       []domain.Finding{findingAlpha, findingBeta},
					FilesInspected: []string{"internal/core/a.go", "internal/core/b.go"},
				},
				Model: "test-small-model",
			}, nil
		},
		proseHandler: func(_ int, _ string) (ProseCompletion, error) {
			return ProseCompletion{Findings: nil, Model: "test-prose-model"}, nil
		},
		synthesisHandler: func(_ int, _ string) (SynthesisCompletion, error) {
			return SynthesisCompletion{
				Result: domain.SynthesisResult{
					KeepCandidateIDs: []int{1, 2},
					Summary:          "Found defects in Alpha and Beta.",
				},
				Model: "test-synthesis-model",
			}, nil
		},
	}

	service := newHumanPipelineTestService(gh, model, policy)

	outcome1, err := runAdmittedHumanJob(t, service, makeHumanPipelineJob(head, "delivery-422-1"))
	if err != nil {
		t.Fatalf("Run 1 failed: %v", err)
	}

	if outcome1.Disposition != domain.AssessmentCompleted {
		t.Fatalf("Run 1 disposition = %q, want completed", outcome1.Disposition)
	}

	if len(gh.completedChecks) != 1 || gh.completedChecks[0].conclusion != checkConclusionSuccess {
		t.Fatalf("Run 1 completed checks = %+v, want success", gh.completedChecks)
	}

	if len(gh.submittedReqs) != 1 ||
		gh.submittedReqs[0].Event != domain.ReviewDecisionRequestChanges {
		t.Fatalf("Run 1 submitted reviews = %+v, want single REQUEST_CHANGES", gh.submittedReqs)
	}

	summaryBody1 := gh.botSummaryBody()
	if !strings.Contains(summaryBody1, approvalWithheldMarker) {
		t.Fatalf("Run 1 summary comment missing approvalWithheldMarker:\n%s", summaryBody1)
	}

	if !strings.Contains(summaryBody1, "Beta returns an unvalidated value.") {
		t.Fatalf("Run 1 summary comment missing HTTP 422 fallback finding:\n%s", summaryBody1)
	}

	// Resolve the inline thread on Alpha while Beta fallback finding remains unresolved.
	gh.mu.Lock()
	for index := range gh.threads {
		gh.threads[index].Resolved = true
	}

	gh.mu.Unlock()

	refreshJob := makeHumanPipelineJob(head, "delivery-422-refresh-2")
	refreshJob.RefreshVerdict = true

	outcome2, err := runAdmittedHumanJob(t, service, refreshJob)
	if err != nil {
		t.Fatalf("Run 2 refresh failed: %v", err)
	}

	if outcome2.Disposition != domain.AssessmentDeclined {
		t.Fatalf("Run 2 disposition = %q, want declined", outcome2.Disposition)
	}

	if len(gh.completedChecks) != 2 || gh.completedChecks[1].conclusion != checkConclusionDeclined {
		t.Fatalf("Run 2 completed checks = %+v, want action_required", gh.completedChecks)
	}

	for _, submitted := range gh.submittedReqs {
		if submitted.Event == domain.ReviewDecisionApprove {
			t.Fatalf("Refresh approved while HTTP 422 fallback finding remained: %+v", submitted)
		}
	}

	if !strings.Contains(gh.botSummaryBody(), "Beta returns an unvalidated value.") {
		t.Fatalf("Refreshed summary dropped unresolved HTTP 422 fallback finding")
	}
}

func TestHumanPipelineRejectsConcurrentMetadataEditWithoutPriorFindings(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	fixture := newOrientGitFixture(t)
	now := time.Date(2026, 12, 11, 5, 55, 0, 0, time.UTC)

	base := fixture.commit(
		t,
		map[string]string{"internal/core/a.go": "package core\n\nfunc Alpha() int { return 1 }\n"},
		"Base commit",
		now,
	)
	head := fixture.commit(
		t,
		map[string]string{"internal/core/a.go": "package core\n\nfunc Alpha() int { return 2 }\n"},
		"Update Alpha",
		now.Add(time.Minute),
	)

	pullRequest := githubapp.PullRequest{
		Number:           humanTestPRNumber,
		State:            "open",
		Draft:            false,
		Merged:           false,
		EligibilityKnown: true,
		Head:             head,
		Base:             base,
		Title:            "Original PR title",
		Body:             "Original description.",
		MetadataKnown:    true,
		CommitCount:      1,
	}
	gh := newHumanPipelineGitHub(fixture, pullRequest)
	reviewedRevision := diff.PullRequestRevision(pullRequest)

	model := &humanPipelineModel{
		areaHandler: func(_ int, _ string) (AreaCompletion, error) {
			gh.mu.Lock()
			gh.pullRequest.Title = "Edited title during Stage 2"
			gh.mu.Unlock()

			return AreaCompletion{
				Result: domain.AreaResult{
					AreaID:         smallPRAreaID,
					Summary:        "No code defects found.",
					Findings:       nil,
					FilesInspected: []string{"internal/core/a.go"},
				},
				Model: "test-small-model",
			}, nil
		},
		proseHandler: func(_ int, _ string) (ProseCompletion, error) {
			return ProseCompletion{Findings: nil, Model: "test-prose-model"}, nil
		},
	}

	service := newHumanPipelineTestService(gh, model, policy)

	outcome, err := runAdmittedHumanJob(
		t,
		service,
		makeHumanPipelineJob(head, "delivery-concurrent-meta"),
	)
	if !errors.Is(err, errMetadataRevisionChanged) {
		t.Fatalf("RunWithOutcome err = %v, want %v", err, errMetadataRevisionChanged)
	}

	if outcome.Disposition != domain.AssessmentFailed {
		t.Fatalf("outcome disposition = %q, want failed", outcome.Disposition)
	}

	for _, submitted := range gh.submittedReqs {
		if submitted.Event == domain.ReviewDecisionApprove {
			t.Fatalf("must not approve after concurrent metadata change: %+v", submitted)
		}
	}

	gh.mu.Lock()
	currentRevision := diff.PullRequestRevision(gh.pullRequest)
	gh.mu.Unlock()

	if MetadataMatches(gh.botSummaryBody(), head, currentRevision) {
		t.Fatalf("failure summary stamped unreviewed metadata revision %q", currentRevision)
	}

	if currentRevision == reviewedRevision {
		t.Fatal("test fixture failed to mutate metadata revision")
	}
}

func TestHumanPipelineSmallPRSkipsSynthesisWhenUnresolvedThreadHasNoNewFindings(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	fixture := newOrientGitFixture(t)
	now := time.Date(2026, 12, 11, 22, 0, 0, 0, time.UTC)

	base := fixture.commit(
		t,
		map[string]string{
			"internal/core/a.go": "package core\n\nfunc Alpha() int {\n\treturn 1\n}\n",
		},
		"Base commit",
		now,
	)

	head := fixture.commit(
		t,
		map[string]string{
			"internal/core/a.go": "package core\n\nfunc Alpha() int {\n\treturn 2\n}\n",
		},
		"Update Alpha",
		now.Add(time.Minute),
	)

	pullRequest := githubapp.PullRequest{
		Number:        88,
		Base:          base,
		Head:          head,
		Title:         "Update Alpha return value",
		Body:          "Change Alpha to return 2.",
		MetadataKnown: true,
		CommitCount:   1,
	}
	gh := newHumanPipelineGitHub(fixture, pullRequest)
	gh.threads = []githubapp.ReviewThread{
		{
			NodeID:   "thread-existing-1",
			Resolved: false,
			RootComment: domain.ReviewComment{
				DatabaseID: 101,
				Author:     "pr-review-bot[bot]",
				Path:       "internal/core/a.go",
				StartLine:  4,
				EndLine:    4,
				Body:       "Earlier finding on Alpha.",
			},
		},
	}

	model := &humanPipelineModel{
		areaHandler: func(_ int, _ string) (AreaCompletion, error) {
			return AreaCompletion{
				Result: domain.AreaResult{
					AreaID:         smallPRAreaID,
					Summary:        "No new defects found.",
					Findings:       nil,
					FilesInspected: []string{"internal/core/a.go"},
				},
				Model: "test-small-model",
			}, nil
		},
		proseHandler: func(_ int, _ string) (ProseCompletion, error) {
			return ProseCompletion{Findings: nil, Model: "test-prose-model"}, nil
		},
		synthesisHandler: func(_ int, _ string) (SynthesisCompletion, error) {
			return SynthesisCompletion{}, errors.New(
				"synthesis should not run without new findings",
			)
		},
	}

	service := newHumanPipelineTestService(gh, model, policy)

	outcome, err := runAdmittedHumanJob(
		t,
		service,
		makeHumanPipelineJob(head, "delivery-small-pr-no-synth"),
	)
	if err != nil {
		t.Fatalf("RunWithOutcome failed: %v", err)
	}

	if outcome.Disposition != domain.AssessmentCompleted {
		t.Fatalf("outcome disposition = %q, want completed", outcome.Disposition)
	}

	if len(model.synthesisPrompts) != 0 {
		t.Fatalf("synthesisPrompts = %d, want 0", len(model.synthesisPrompts))
	}
}

func TestHumanPipelineMetadataRefreshUsesAuditProse(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	fixture := newOrientGitFixture(t)
	now := time.Date(2026, 12, 11, 22, 15, 0, 0, time.UTC)

	base := fixture.commit(
		t,
		map[string]string{
			"internal/core/a.go": "package core\n\nfunc Alpha() int {\n\treturn 1\n}\n",
		},
		"Base commit",
		now,
	)

	head := fixture.commit(
		t,
		map[string]string{
			"internal/core/a.go": "package core\n\nfunc Alpha() int {\n\treturn 2\n}\n",
		},
		"Update Alpha",
		now.Add(time.Minute),
	)

	pullRequest := githubapp.PullRequest{
		Number:        89,
		Base:          base,
		Head:          head,
		Title:         "Update Alpha return value",
		Body:          "Change Alpha to return 2.",
		MetadataKnown: true,
		CommitCount:   1,
	}
	gh := newHumanPipelineGitHub(fixture, pullRequest)

	model := &humanPipelineModel{
		areaHandler: func(_ int, _ string) (AreaCompletion, error) {
			return AreaCompletion{
				Result: domain.AreaResult{
					AreaID:         smallPRAreaID,
					Summary:        "Clean change.",
					Findings:       nil,
					FilesInspected: []string{"internal/core/a.go"},
				},
				Model: "test-small-model",
			}, nil
		},
		proseHandler: func(_ int, _ string) (ProseCompletion, error) {
			return ProseCompletion{Findings: nil, Model: "test-prose-model"}, nil
		},
	}

	service := newHumanPipelineTestService(gh, model, policy)
	settings := reviewSettings{
		approveEachCommit:  false,
		minimumImportance:  8,
		maxFiles:           20,
		maxChunks:          20,
		chunkTimeout:       30 * time.Second,
		chunkConcurrency:   1,
		maximumPromptBytes: 64000,
	}

	record, err := service.reviewCurrentMetadata(
		t.Context(),
		makeHumanPipelineJob(head, "delivery-metadata-prose-audit"),
		pullRequest,
		settings,
		nil,
	)
	if err != nil {
		t.Fatalf("reviewCurrentMetadata failed: %v", err)
	}

	if !record.OmissionsAccepted || len(record.Omissions) != 0 {
		t.Fatalf(
			"omissions = %+v, accepted = %v, want empty accepted omissions",
			record.Omissions,
			record.OmissionsAccepted,
		)
	}

	if len(model.prosePrompts) != 1 {
		t.Fatalf("prosePrompts = %d, want 1", len(model.prosePrompts))
	}

	if !strings.Contains(model.prosePrompts[0], "Update Alpha return value") {
		t.Fatalf("prose prompt missing PR title: %q", model.prosePrompts[0])
	}
}
