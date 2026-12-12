package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	udiff "github.com/aymanbagabas/go-udiff"
	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-git/v5/plumbing"
	gitcache "github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/filesystem"

	"goodkind.io/pr-review-agent/internal/config"
	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/marker"
	"goodkind.io/pr-review-agent/internal/policytest"
	"goodkind.io/pr-review-agent/internal/queue"
	"goodkind.io/pr-review-agent/internal/review"
)

var (
	errIssueCommentLegacyDisallowed = errors.New("legacy model call not expected")
	errIssueCommentMergeBaseMissing = errors.New("merge base unavailable in pure-Go git fixture")
)

type pureGoGitRepo struct {
	storage *filesystem.Storage
	files   map[string]string
	head    plumbing.Hash
}

func newPureGoGitRepo(t *testing.T) *pureGoGitRepo {
	t.Helper()

	store := filesystem.NewStorage(osfs.New(t.TempDir()), gitcache.NewObjectLRUDefault())
	if err := store.Init(); err != nil {
		t.Fatalf("init pure-Go git storage: %v", err)
	}

	return &pureGoGitRepo{
		storage: store,
		files:   make(map[string]string),
		head:    plumbing.ZeroHash,
	}
}

func (repo *pureGoGitRepo) commit(
	t *testing.T,
	updates map[string]string,
	message string,
	when time.Time,
) domain.HeadSHA {
	t.Helper()

	maps.Copy(repo.files, updates)
	treeHash := storePureGoTree(t, repo.storage, repo.files)

	var parents []plumbing.Hash
	if !repo.head.IsZero() {
		parents = []plumbing.Hash{repo.head}
	}

	sig := object.Signature{
		Name:  "App Fixture",
		Email: "app-fixture@example.test",
		When:  when,
	}
	commitObj := &object.Commit{
		Hash:         plumbing.ZeroHash,
		Author:       sig,
		Committer:    sig,
		MergeTag:     "",
		PGPSignature: "",
		Message:      message,
		TreeHash:     treeHash,
		ParentHashes: parents,
		Encoding:     "",
	}

	encoded := repo.storage.NewEncodedObject()
	if err := commitObj.Encode(encoded); err != nil {
		t.Fatalf("encode commit: %v", err)
	}

	hash, err := repo.storage.SetEncodedObject(encoded)
	if err != nil {
		t.Fatalf("store commit: %v", err)
	}

	repo.head = hash

	return domain.HeadSHA(hash.String())
}

type pureGoTreeNode struct {
	blobs map[string][]byte
	dirs  map[string]*pureGoTreeNode
}

func storePureGoTree(
	t *testing.T,
	store *filesystem.Storage,
	files map[string]string,
) plumbing.Hash {
	t.Helper()

	root := &pureGoTreeNode{
		blobs: make(map[string][]byte),
		dirs:  make(map[string]*pureGoTreeNode),
	}

	for filePath, content := range files {
		parts := strings.Split(filePath, "/")
		current := root

		for _, segment := range parts[:len(parts)-1] {
			child := current.dirs[segment]
			if child == nil {
				child = &pureGoTreeNode{
					blobs: make(map[string][]byte),
					dirs:  make(map[string]*pureGoTreeNode),
				}
				current.dirs[segment] = child
			}

			current = child
		}

		current.blobs[parts[len(parts)-1]] = []byte(content)
	}

	return writePureGoTreeNode(t, store, root)
}

func writePureGoTreeNode(
	t *testing.T,
	store *filesystem.Storage,
	node *pureGoTreeNode,
) plumbing.Hash {
	t.Helper()

	entries := make([]object.TreeEntry, 0, len(node.blobs)+len(node.dirs))

	for name, content := range node.blobs {
		blobObj := store.NewEncodedObject()
		blobObj.SetType(plumbing.BlobObject)
		blobObj.SetSize(int64(len(content)))

		writer, err := blobObj.Writer()
		if err != nil {
			t.Fatalf("open blob writer: %v", err)
		}

		if _, err := writer.Write(content); err != nil {
			t.Fatalf("write blob: %v", err)
		}

		if err := writer.Close(); err != nil {
			t.Fatalf("close blob: %v", err)
		}

		hash, err := store.SetEncodedObject(blobObj)
		if err != nil {
			t.Fatalf("store blob: %v", err)
		}

		entries = append(
			entries,
			object.TreeEntry{
				Name: name,
				Mode: filemode.Regular,
				Hash: hash,
			},
		)
	}

	for name, child := range node.dirs {
		entries = append(
			entries,
			object.TreeEntry{
				Name: name,
				Mode: filemode.Dir,
				Hash: writePureGoTreeNode(t, store, child),
			},
		)
	}

	slices.SortFunc(
		entries,
		func(left, right object.TreeEntry) int {
			leftKey := left.Name
			if left.Mode == filemode.Dir {
				leftKey += "/"
			}

			rightKey := right.Name
			if right.Mode == filemode.Dir {
				rightKey += "/"
			}

			return strings.Compare(leftKey, rightKey)
		},
	)

	tree := &object.Tree{Entries: entries, Hash: plumbing.ZeroHash}
	encoded := store.NewEncodedObject()
	if err := tree.Encode(encoded); err != nil {
		t.Fatalf("encode tree: %v", err)
	}

	hash, err := store.SetEncodedObject(encoded)
	if err != nil {
		t.Fatalf("store tree: %v", err)
	}

	return hash
}

func (repo *pureGoGitRepo) CompareTrees(
	ctx context.Context,
	_ int64,
	_ domain.Repository,
	base domain.HeadSHA,
	head domain.HeadSHA,
) (githubapp.Comparison, error) {
	baseCommit, err := object.GetCommit(repo.storage, plumbing.NewHash(string(base)))
	if err != nil {
		return githubapp.Comparison{}, err
	}

	headCommit, err := object.GetCommit(repo.storage, plumbing.NewHash(string(head)))
	if err != nil {
		return githubapp.Comparison{}, err
	}

	bases, err := baseCommit.MergeBase(headCommit)
	if err != nil || len(bases) == 0 {
		return githubapp.Comparison{}, errIssueCommentMergeBaseMissing
	}

	baseTree, err := bases[0].Tree()
	if err != nil {
		return githubapp.Comparison{}, err
	}

	headTree, err := headCommit.Tree()
	if err != nil {
		return githubapp.Comparison{}, err
	}

	changes, err := object.DiffTreeWithOptions(
		ctx,
		baseTree,
		headTree,
		object.DefaultDiffTreeOptions,
	)
	if err != nil {
		return githubapp.Comparison{}, err
	}

	files := make([]githubapp.ChangedFile, 0, len(changes))
	for _, change := range changes {
		prev, readErr := readPureGoEntry(change.From)
		if readErr != nil {
			return githubapp.Comparison{}, readErr
		}

		curr, readErr := readPureGoEntry(change.To)
		if readErr != nil {
			return githubapp.Comparison{}, readErr
		}

		patch, patchErr := udiff.ToUnified(
			"base",
			"head",
			prev,
			udiff.Lines(prev, curr),
			udiff.DefaultContextLines,
		)
		if patchErr != nil {
			return githubapp.Comparison{}, patchErr
		}

		status := "modified"
		filePath := change.To.Name
		if change.From.Name == "" {
			status = "added"
		} else if change.To.Name == "" {
			status = "removed"
			filePath = change.From.Name
		}

		files = append(
			files,
			githubapp.ChangedFile{
				Path:              filePath,
				PreviousPath:      "",
				Oversized:         nil,
				Status:            status,
				Patch:             patch,
				PatchPresent:      true,
				Additions:         0,
				Deletions:         0,
				ChangeCountsKnown: false,
			},
		)
	}

	return githubapp.Comparison{
		MergeBase: domain.HeadSHA(bases[0].Hash.String()),
		Files:     files,
	}, nil
}

func readPureGoEntry(entry object.ChangeEntry) (string, error) {
	if entry.Name == "" {
		return "", nil
	}

	file, err := entry.Tree.TreeEntryFile(&entry.TreeEntry)
	if err != nil {
		return "", err
	}

	reader, err := file.Reader()
	if err != nil {
		return "", err
	}

	defer func() { _ = reader.Close() }()

	data, err := io.ReadAll(reader)
	if err != nil {
		return "", err
	}

	return string(data), nil
}

func (repo *pureGoGitRepo) ListLocalCommits(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	base domain.HeadSHA,
	head domain.HeadSHA,
	limit int,
) ([]githubapp.PullRequestCommit, error) {
	if limit <= 0 {
		limit = 500
	}

	baseHash := plumbing.NewHash(string(base))
	current, err := object.GetCommit(repo.storage, plumbing.NewHash(string(head)))
	if err != nil {
		return nil, err
	}

	commits := make([]githubapp.PullRequestCommit, 0)
	for current != nil && current.Hash != baseHash && len(commits) < limit {
		commits = append(
			commits,
			githubapp.PullRequestCommit{
				SHA:     domain.HeadSHA(current.Hash.String()),
				Message: current.Message,
			},
		)

		if len(current.ParentHashes) == 0 {
			break
		}

		current, err = object.GetCommit(repo.storage, current.ParentHashes[0])
		if err != nil {
			return nil, err
		}
	}

	return commits, nil
}

func (repo *pureGoGitRepo) ReadFileAtRef(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	filePath string,
	ref domain.HeadSHA,
) (githubapp.FileContent, error) {
	commitObj, err := object.GetCommit(repo.storage, plumbing.NewHash(string(ref)))
	if err != nil {
		return githubapp.FileContent{}, err
	}

	tree, err := commitObj.Tree()
	if err != nil {
		return githubapp.FileContent{}, err
	}

	file, err := tree.File(filePath)
	if errors.Is(err, object.ErrFileNotFound) {
		return githubapp.FileContent{}, githubapp.ErrSnapshotFileNotFound
	}

	if err != nil {
		return githubapp.FileContent{}, err
	}

	reader, err := file.Reader()
	if err != nil {
		return githubapp.FileContent{}, err
	}

	defer func() { _ = reader.Close() }()

	data, err := io.ReadAll(reader)
	if err != nil {
		return githubapp.FileContent{}, err
	}

	return githubapp.FileContent{Data: data, Metadata: ""}, nil
}

func (repo *pureGoGitRepo) SearchRepository(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	query string,
) ([]string, error) {
	commitObj, err := object.GetCommit(repo.storage, repo.head)
	if err != nil {
		return nil, err
	}

	tree, err := commitObj.Tree()
	if err != nil {
		return nil, err
	}

	matches := make([]string, 0)
	err = tree.Files().ForEach(func(file *object.File) error {
		content, contentErr := file.Contents()
		if contentErr != nil {
			return contentErr
		}

		if strings.Contains(content, query) {
			matches = append(matches, file.Name)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	slices.Sort(matches)

	return matches, nil
}

type issueCommentFakeGitHub struct {
	*pureGoGitRepo

	mu              sync.Mutex
	pullRequest     githubapp.PullRequest
	nextCheckRunID  int64
	nextReviewID    int64
	nextCommentID   int64
	checkRuns       []githubapp.CheckRun
	completedChecks chan string
	reviews         []githubapp.Review
	submitted       []githubapp.SubmitReviewRequest
	threads         []githubapp.ReviewThread
	issueComments   []githubapp.IssueComment
}

func newIssueCommentFakeGitHub(
	repo *pureGoGitRepo,
	pullRequest githubapp.PullRequest,
) *issueCommentFakeGitHub {
	return &issueCommentFakeGitHub{
		pureGoGitRepo:   repo,
		mu:              sync.Mutex{},
		pullRequest:     pullRequest,
		nextCheckRunID:  10,
		nextReviewID:    20,
		nextCommentID:   30,
		checkRuns:       nil,
		completedChecks: make(chan string, 16),
		reviews:         nil,
		submitted:       nil,
		threads:         nil,
		issueComments:   nil,
	}
}

func (gh *issueCommentFakeGitHub) OpenRepositorySnapshot(
	ctx context.Context,
	_ int64,
	_ domain.Repository,
	_ domain.HeadSHA,
) (context.Context, func() error, error) {
	return ctx, func() error { return nil }, nil
}

func (gh *issueCommentFakeGitHub) GetPullRequest(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
) (githubapp.PullRequest, error) {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	return gh.pullRequest, nil
}

func (gh *issueCommentFakeGitHub) FindCheckRun(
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

func (gh *issueCommentFakeGitHub) FindCheckRunByExternalID(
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

func (gh *issueCommentFakeGitHub) CreateCheckRun(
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
		Status:     "queued",
		Conclusion: "",
		ExternalID: externalID,
	}
	gh.checkRuns = append(gh.checkRuns, created)

	return created, nil
}

func (gh *issueCommentFakeGitHub) StartCheckRun(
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
			gh.checkRuns[index].Status = "in_progress"
		}
	}

	return nil
}

func (gh *issueCommentFakeGitHub) CompleteCheckRun(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	checkRunID int64,
	conclusion string,
	_ string,
	_ string,
	_ string,
) error {
	gh.mu.Lock()
	for index := range gh.checkRuns {
		if gh.checkRuns[index].ID == checkRunID {
			gh.checkRuns[index].Status = "completed"
			gh.checkRuns[index].Conclusion = conclusion
		}
	}

	gh.mu.Unlock()

	gh.completedChecks <- conclusion

	return nil
}

func (gh *issueCommentFakeGitHub) ListReviews(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
) ([]githubapp.Review, error) {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	return slices.Clone(gh.reviews), nil
}

func (gh *issueCommentFakeGitHub) ListReviewThreads(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
) ([]githubapp.ReviewThread, error) {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	return slices.Clone(gh.threads), nil
}

func (gh *issueCommentFakeGitHub) SubmitReview(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
	request githubapp.SubmitReviewRequest,
) (githubapp.Review, error) {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	gh.nextReviewID++
	gh.submitted = append(gh.submitted, request)

	state := "COMMENTED"
	switch request.Event {
	case domain.ReviewDecisionApprove:
		state = "APPROVED"
	case domain.ReviewDecisionRequestChanges:
		state = "CHANGES_REQUESTED"
	case domain.ReviewDecisionComment:
	}

	created := githubapp.Review{
		ID:       gh.nextReviewID,
		CommitID: request.CommitID,
		Author:   testBotLogin,
		Body:     request.Body,
		State:    state,
	}
	gh.reviews = append(gh.reviews, created)

	return created, nil
}

func (gh *issueCommentFakeGitHub) UpdateReview(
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

	return githubapp.Review{}, nil
}

func (gh *issueCommentFakeGitHub) DismissReview(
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
			gh.reviews[index].State = "DISMISSED"

			return gh.reviews[index], nil
		}
	}

	return githubapp.Review{}, nil
}

func (gh *issueCommentFakeGitHub) FindReviewDismissal(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
	_ int64,
) (githubapp.ReviewDismissal, bool, error) {
	return githubapp.ReviewDismissal{Actor: "", Message: ""}, false, nil
}

func (gh *issueCommentFakeGitHub) CreateReviewComment(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
	_ domain.HeadSHA,
	_ githubapp.InlineComment,
) error {
	return nil
}

func (gh *issueCommentFakeGitHub) ListIssueComments(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
) ([]githubapp.IssueComment, error) {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	return slices.Clone(gh.issueComments), nil
}

func (gh *issueCommentFakeGitHub) CreateIssueComment(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
	body string,
) (githubapp.IssueComment, error) {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	gh.nextCommentID++
	created := githubapp.IssueComment{
		ID:     gh.nextCommentID,
		Author: testBotLogin,
		Body:   body,
	}
	gh.issueComments = append(gh.issueComments, created)

	return created, nil
}

func (gh *issueCommentFakeGitHub) UpdateIssueComment(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	commentID int64,
	body string,
) (githubapp.IssueComment, error) {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	for index := range gh.issueComments {
		if gh.issueComments[index].ID == commentID {
			gh.issueComments[index].Body = body

			return gh.issueComments[index], nil
		}
	}

	return githubapp.IssueComment{ID: commentID, Author: testBotLogin, Body: body}, nil
}

func (gh *issueCommentFakeGitHub) addHumanComment(author string, body string) {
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

func (gh *issueCommentFakeGitHub) botSummaryBody() string {
	gh.mu.Lock()
	defer gh.mu.Unlock()

	for _, comment := range gh.issueComments {
		if comment.Author == testBotLogin && marker.HasCheckpointV2(comment.Body) {
			return comment.Body
		}
	}

	return ""
}

type issueCommentNoopReconciler struct{}

func (issueCommentNoopReconciler) Reconcile(
	_ context.Context,
	_ domain.ReviewJob,
) ([]githubapp.ReviewThread, error) {
	return nil, nil
}

type issueCommentNoopCollector struct{}

func (issueCommentNoopCollector) CollectRange(
	_ context.Context,
	_ domain.PullRequestRef,
	_ githubapp.PullRequest,
	_ domain.HeadSHA,
) (diff.ReviewInput, error) {
	return diff.ReviewInput{}, errIssueCommentLegacyDisallowed
}

type issueCommentHumanModel struct {
	mu               sync.Mutex
	orientCalls      int
	areaCalls        int
	proseCalls       int
	synthesisCalls   int
	orientHandler    func(prompt string) (review.OrientCompletion, error)
	areaHandler      func(prompt string) (review.AreaCompletion, error)
	proseHandler     func(prompt string) (review.ProseCompletion, error)
	synthesisHandler func(call int, prompt string) (review.SynthesisCompletion, error)
}

func (model *issueCommentHumanModel) Review(
	_ context.Context,
	_ string,
) (review.Completion, error) {
	return review.Completion{}, errIssueCommentLegacyDisallowed
}

func (model *issueCommentHumanModel) Consolidate(
	_ context.Context,
	_ string,
) (review.Consolidation, error) {
	return review.Consolidation{}, errIssueCommentLegacyDisallowed
}

func (model *issueCommentHumanModel) Orient(
	_ context.Context,
	prompt string,
) (review.OrientCompletion, error) {
	model.mu.Lock()
	model.orientCalls++
	handler := model.orientHandler
	model.mu.Unlock()

	return handler(prompt)
}

func (model *issueCommentHumanModel) ReviewArea(
	_ context.Context,
	prompt string,
) (review.AreaCompletion, error) {
	model.mu.Lock()
	model.areaCalls++
	handler := model.areaHandler
	model.mu.Unlock()

	return handler(prompt)
}

func (model *issueCommentHumanModel) AuditProse(
	_ context.Context,
	prompt string,
) (review.ProseCompletion, error) {
	model.mu.Lock()
	model.proseCalls++
	handler := model.proseHandler
	model.mu.Unlock()

	if handler == nil {
		return review.ProseCompletion{Findings: nil, Model: "test-prose"}, nil
	}

	return handler(prompt)
}

func (model *issueCommentHumanModel) Synthesize(
	_ context.Context,
	prompt string,
) (review.SynthesisCompletion, error) {
	model.mu.Lock()
	model.synthesisCalls++
	call := model.synthesisCalls
	handler := model.synthesisHandler
	model.mu.Unlock()

	return handler(call, prompt)
}

func (model *issueCommentHumanModel) OrientRequestBytes(prompt string) (int, error) {
	return len(prompt), nil
}

func (model *issueCommentHumanModel) AreaRequestBytes(prompt string) (int, error) {
	return len(prompt), nil
}

func (model *issueCommentHumanModel) ProseRequestBytes(prompt string) (int, error) {
	return len(prompt), nil
}

func (model *issueCommentHumanModel) SynthesisRequestBytes(prompt string) (int, error) {
	return len(prompt), nil
}

func postSignedWebhook(
	t *testing.T,
	ctx context.Context,
	serverURL string,
	eventType string,
	deliveryID string,
	body []byte,
) *http.Response {
	t.Helper()

	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		serverURL+"/api/v1/github_webhooks",
		stringsReader(body),
	)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}

	request.Header.Set("X-Github-Event", eventType)
	request.Header.Set("X-Github-Delivery", deliveryID)
	request.Header.Set("X-Hub-Signature-256", signTestBody(body))

	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("POST webhook: %v", err)
	}

	return response
}

func waitForCheckConclusion(t *testing.T, gh *issueCommentFakeGitHub) string {
	t.Helper()

	select {
	case conclusion := <-gh.completedChecks:
		return conclusion
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for check run completion")

		return ""
	}
}

func TestIssueCommentResolvesOpenPRFinding(t *testing.T) {
	policy := policytest.Load(t)
	repo := newPureGoGitRepo(t)
	now := time.Date(2026, 12, 11, 6, 0, 0, 0, time.UTC)

	baseFiles := make(map[string]string, 14)
	headUpdates := make(map[string]string, 14)
	allPaths := make([]string, 0, 14)

	for index := range 14 {
		path := fmt.Sprintf("internal/mod%02d/config.go", index)
		baseFiles[path] = fmt.Sprintf("package mod%02d\n\nconst MigrationStage = 1\n", index)
		headUpdates[path] = fmt.Sprintf("package mod%02d\n\nconst MigrationStage = 2\n", index)
		allPaths = append(allPaths, path)
	}

	base := repo.commit(t, baseFiles, "Initial migration stage 1", now)
	head := repo.commit(t, headUpdates, "Advance migration stage to 2", now.Add(time.Minute))

	pullRequest := githubapp.PullRequest{
		Number:           testPRNumber,
		State:            "open",
		Draft:            false,
		Merged:           false,
		EligibilityKnown: true,
		Head:             head,
		Base:             base,
		Title:            "Advance migration stage to 2",
		Body:             "Switches all modules to MigrationStage 2.",
		MetadataKnown:    true,
		CommitCount:      1,
	}
	gh := newIssueCommentFakeGitHub(repo, pullRequest)
	techRule := policy.Catalog().TechnicalIDs()[0]

	prFinding := domain.Finding{
		Surface:    domain.FindingPullRequest,
		RuleID:     techRule,
		Title:      "Confirm stage 2 migration prerequisite",
		Body:       "Switching MigrationStage to 2 requires confirming the stage 1 backfill finished.",
		Evidence:   "const MigrationStage = 2",
		Claim:      "MigrationStage 2 depends on stage 1 backfill completion.",
		Importance: 9,
	}

	var capturedFindingID string

	model := &issueCommentHumanModel{
		orientHandler: func(_ string) (review.OrientCompletion, error) {
			return review.OrientCompletion{
				Plan: domain.ReviewPlan{
					Thesis:            "Advances MigrationStage to 2 across 14 modules.",
					CrossCuttingRisks: []string{"Stage 1 backfill prerequisite."},
					Areas: []domain.ReviewArea{
						{
							ID:             "migration-stage",
							Title:          "Migration stage updates",
							Priority:       domain.AreaPriorityDeep,
							Files:          allPaths,
							FocusQuestions: []string{"Verify migration stage sequencing."},
							Rationale:      "Coordinated migration toggle.",
						},
					},
				},
				InspectionRequests: nil,
				Model:              "test-orient",
			}, nil
		},
		areaHandler: func(_ string) (review.AreaCompletion, error) {
			return review.AreaCompletion{
				Result: domain.AreaResult{
					AreaID:         "migration-stage",
					Summary:        "All 14 modules update MigrationStage to 2.",
					Findings:       nil,
					CrossAreaNotes: []string{"Requires stage 1 backfill confirmation."},
					FilesInspected: allPaths,
				},
				InspectionRequests: nil,
				Model:              "test-area",
			}, nil
		},
		synthesisHandler: func(call int, prompt string) (review.SynthesisCompletion, error) {
			if call == 1 {
				return review.SynthesisCompletion{
					Result: domain.SynthesisResult{
						KeepCandidateIDs:     nil,
						MergedFindings:       nil,
						NewFindings:          []domain.Finding{prFinding},
						PRFindingAssessments: nil,
						Summary:              "Waiting on confirmation that stage 1 backfill completed.",
						ScopeNote:            "",
					},
					InspectionRequests: nil,
					Model:              "test-synthesis",
				}, nil
			}

			if !strings.Contains(prompt, "stage 1 backfill finished yesterday") {
				t.Errorf("re-evaluation prompt missing author discussion comment")
			}

			_, afterID, found := strings.Cut(prompt, "- finding_id=")
			if !found {
				t.Fatal("re-evaluation prompt missing finding_id")
			}

			findingID, _, _ := strings.Cut(afterID, " ")
			capturedFindingID = strings.TrimSpace(findingID)

			return review.SynthesisCompletion{
				Result: domain.SynthesisResult{
					KeepCandidateIDs: nil,
					MergedFindings:   nil,
					NewFindings:      nil,
					PRFindingAssessments: []domain.PullRequestFindingAssessment{
						{
							FindingID:  capturedFindingID,
							Resolution: domain.ResolutionResolved,
							Reason:     "Author confirmed stage 1 backfill completed in production.",
						},
					},
					Summary:   "Stage 1 backfill prerequisite is confirmed; ready to approve.",
					ScopeNote: "",
				},
				InspectionRequests: nil,
				Model:              "test-synthesis",
			}, nil
		},
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var failureAppearances config.FailureAppearances

	reviewService := review.NewService(
		gh,
		issueCommentNoopCollector{},
		model,
		issueCommentNoopReconciler{},
		queue.NewKeyedLocker(),
		testBotLogin,
		testMinimumImportance,
		config.DefaultReviewMaxFiles,
		config.DefaultReviewMaxChunks,
		time.Minute,
		failureAppearances,
		func() time.Time { return now },
		logger,
		4,
		120000,
		policy,
	)

	cfg := config.Config{
		GitHubWebhookSecret: []byte(testWebhookSecret), // gitleaks:allow
		GitHubBotLogin:      testBotLogin,
	}
	cache := queue.NewDeliveryCache(100, time.Hour, time.Now)
	dispatcher := queue.NewDispatcher(
		16,
		1,
		reviewRunner{service: reviewService, cache: cache, reassessment: nil},
		logger,
	)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	dispatcher.Start(ctx)
	defer func() {
		if err := dispatcher.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	}()

	httpHandler := newHandler(cfg, cache, dispatcher, reviewService, gh, logger)
	server := httptest.NewServer(httpHandler)
	defer server.Close()

	// Step 1: initial pull_request opened webhook produces open PRFinding + REQUEST_CHANGES.
	prOpenedBody := []byte(
		fmt.Sprintf(
			`{"action":"opened","installation":{"id":%d},"repository":{"name":%q,"owner":{"login":%q}},"pull_request":{"number":%d,"draft":false,"head":{"sha":%q}}}`,
			testInstallation,
			testRepoName,
			testRepoOwner,
			testPRNumber,
			string(head),
		),
	)
	resp1 := postSignedWebhook(t, ctx, server.URL, "pull_request", "delivery-open-1", prOpenedBody)
	if resp1.StatusCode != http.StatusAccepted {
		t.Fatalf("pull_request opened status = %d, want 202", resp1.StatusCode)
	}

	_ = resp1.Body.Close()

	if conclusion := waitForCheckConclusion(t, gh); conclusion != "success" {
		t.Fatalf("initial check conclusion = %q, want success", conclusion)
	}

	gh.mu.Lock()
	firstReviewCount := len(gh.submitted)
	var firstEvent domain.ReviewDecision
	if firstReviewCount > 0 {
		firstEvent = gh.submitted[0].Event
	}

	gh.mu.Unlock()

	if firstReviewCount != 1 || firstEvent != domain.ReviewDecisionRequestChanges {
		t.Fatalf(
			"initial reviews count=%d event=%q, want 1 REQUEST_CHANGES",
			firstReviewCount,
			firstEvent,
		)
	}

	// Step 2: author posts non-bot issue_comment WITHOUT @mention; webhook triggers re-evaluation.
	commentText := "Confirmed: the stage 1 backfill finished yesterday across all shards."
	gh.addHumanComment("pr-author", commentText)

	issueCommentBody := []byte(
		fmt.Sprintf(
			`{"action":"created","installation":{"id":%d},"repository":{"name":%q,"owner":{"login":%q}},"issue":{"number":%d,"pull_request":{"url":"pull"}},"comment":{"body":%q,"user":{"login":"pr-author"}}}`,
			testInstallation,
			testRepoName,
			testRepoOwner,
			testPRNumber,
			commentText,
		),
	)
	resp2 := postSignedWebhook(
		t,
		ctx,
		server.URL,
		"issue_comment",
		"delivery-comment-1",
		issueCommentBody,
	)
	if resp2.StatusCode != http.StatusAccepted {
		t.Fatalf("issue_comment status = %d, want 202", resp2.StatusCode)
	}

	if state := resp2.Header.Get(deliveryStateHeader); state != deliveryStatePending {
		t.Fatalf("issue_comment delivery state = %q, want pending", state)
	}

	_ = resp2.Body.Close()

	if conclusion := waitForCheckConclusion(t, gh); conclusion != "success" {
		t.Fatalf("refresh check conclusion = %q, want success", conclusion)
	}

	gh.mu.Lock()
	submittedCopy := slices.Clone(gh.submitted)
	gh.mu.Unlock()

	if len(submittedCopy) != 2 || submittedCopy[1].Event != domain.ReviewDecisionApprove {
		t.Fatalf("submitted reviews = %+v, want second review APPROVE", submittedCopy)
	}

	if submittedCopy[1].Body != "" {
		t.Fatalf("APPROVE review body = %q, want empty", submittedCopy[1].Body)
	}

	cp, hasCP, err := marker.DecodeCheckpointV2(gh.botSummaryBody())
	if err != nil || !hasCP || len(cp.PRFindings) != 0 {
		t.Fatalf(
			"final CheckpointV2 PRFindings = %+v (has=%t err=%v), want 0",
			cp.PRFindings,
			hasCP,
			err,
		)
	}

	// Step 3: a follow-up non-bot comment now that PRFindings is empty must be ignored without model calls.
	model.mu.Lock()
	synthBefore := model.synthesisCalls
	model.mu.Unlock()

	chatterBody := []byte(
		fmt.Sprintf(
			`{"action":"created","installation":{"id":%d},"repository":{"name":%q,"owner":{"login":%q}},"issue":{"number":%d,"pull_request":{"url":"pull"}},"comment":{"body":"Thanks for the review!","user":{"login":"pr-author"}}}`,
			testInstallation,
			testRepoName,
			testRepoOwner,
			testPRNumber,
		),
	)
	resp3 := postSignedWebhook(
		t,
		ctx,
		server.URL,
		"issue_comment",
		"delivery-comment-2",
		chatterBody,
	)
	if resp3.StatusCode != http.StatusAccepted {
		t.Fatalf("chatter issue_comment status = %d, want 202", resp3.StatusCode)
	}

	if state := resp3.Header.Get(deliveryStateHeader); state != deliveryStateSettled {
		t.Fatalf("chatter issue_comment delivery state = %q, want settled", state)
	}

	_ = resp3.Body.Close()

	model.mu.Lock()
	synthAfter := model.synthesisCalls
	model.mu.Unlock()

	if synthAfter != synthBefore {
		t.Fatalf(
			"synthesis calls changed from %d to %d on chatter without open PR findings",
			synthBefore,
			synthAfter,
		)
	}
}
