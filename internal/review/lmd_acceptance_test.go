package review_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"goodkind.io/pr-review-agent/internal/config"
	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/openai"
	"goodkind.io/pr-review-agent/internal/policytest"
	"goodkind.io/pr-review-agent/internal/queue"
	"goodkind.io/pr-review-agent/internal/review"
	"goodkind.io/pr-review-agent/internal/reviewrules"
	"goodkind.io/pr-review-agent/internal/testgit"
)

const (
	lmdAcceptanceRepository = "PRAGENT_LMD_ACCEPTANCE_REPO"
	lmdAcceptanceBase       = "87fc46e54f3fd44f7fae637d787390c4695599f0"
	lmdAcceptanceHead       = "4f44b14c518935850287aaedb50911a3afa7c2f1"
	lmdAcceptanceLargePatch = "patches/mlx-swift/0001-preserve-fork-integration.patch"
	lmdAcceptanceOrdinary   = "Package.swift"
	lmdAcceptancePassLimit  = 8
)

func TestPinnedLMDOversizedReviewCompletesAcrossPasses(t *testing.T) {
	repository := os.Getenv(lmdAcceptanceRepository)
	if repository == "" {
		t.Skipf(
			"Set %s to the local LMD repository to verify the pinned PR.",
			lmdAcceptanceRepository,
		)
	}

	headContent, err := exec.CommandContext(
		t.Context(),
		"git",
		"-C",
		repository,
		"cat-file",
		"blob",
		lmdAcceptanceHead+":"+lmdAcceptanceLargePatch,
	).Output()
	if err != nil {
		t.Fatalf("Read the pinned head blob: %v.", err)
	}

	model := &lmdAcceptanceModel{
		maximumBytes: config.MaximumPromptBytes,
		headLines:    strings.Split(string(headContent), "\n"),
		reviewed:     make(map[int]lmdRowVisit),
		chunkPasses:  make(map[[sha256.Size]byte]int),
	}
	fixture := newLMDAcceptanceFixture(t, repository, model)

	for pass := 1; pass <= lmdAcceptancePassLimit; pass++ {
		model.pass = pass
		outcome := runLMDAcceptancePass(t, fixture, pass)
		if model.err != nil {
			t.Fatalf("Pass %d model contract: %v.", pass, model.err)
		}

		state := decodedSummaryState(t, fixture)
		model.checkpointChunks = state.Completed
		t.Logf(
			"Pass %d returned %s with %d completed, %d pending, and %d unread chunks and %d reviewed patch rows.",
			pass,
			outcome.Disposition,
			len(state.Completed),
			len(state.Pending),
			len(state.Unread),
			len(model.reviewed),
		)

		if outcome.Disposition == domain.AssessmentCompleted ||
			outcome.Disposition == domain.AssessmentDeclined {
			if pass == 1 || len(state.Pending) != 0 || len(state.Unread) != 0 {
				t.Fatalf(
					"Expected review to finish after resuming the pending source, got %+v in pass %d.",
					outcome,
					pass,
				)
			}

			if !outcome.CoverageComplete &&
				!strings.Contains(failureSummaryComment(t, fixture), "relationship_pair_limit") {
				t.Fatal("The incomplete coverage has no recorded relationship limit.")
			}

			assertLMDAcceptanceModel(t, model)

			return
		}

		if outcome.Disposition != domain.AssessmentIncomplete || !outcome.RetryEligibility(false) {
			t.Fatalf("Expected the remaining chunks to stay eligible for review, got %+v.", outcome)
		}

		if len(state.Completed) == 0 || len(state.Pending) == 0 {
			t.Fatalf(
				"Expected the summary checkpoint to preserve both completed and pending work in pass %d.",
				pass,
			)
		}
	}

	t.Fatal("The pinned LMD review did not finish within the acceptance pass limit.")
}

func runLMDAcceptancePass(
	t *testing.T,
	fixture *serviceFixture,
	pass int,
) domain.AssessmentOutcome {
	t.Helper()

	job := fixture.job()
	job.DeliveryID = "lmd-acceptance-" + strconv.Itoa(pass)
	job.AutomaticReassessment = pass > 1

	admitted, ok, err := fixture.service.Admit(t.Context(), job)
	if err != nil || !ok {
		t.Fatalf("Admit pass %d: admitted %t, error %v.", pass, ok, err)
	}

	outcome, err := fixture.service.RunWithOutcome(t.Context(), admitted)
	if err != nil {
		t.Fatalf("Run pass %d: %v.", pass, err)
	}

	return outcome
}

func assertLMDAcceptanceModel(t *testing.T, model *lmdAcceptanceModel) {
	t.Helper()

	if !model.assessed || !model.reviewedOrdinary || len(model.reviewed) == 0 {
		t.Fatalf(
			"Expected metadata assessment and review of both files. Assessed %t, reviewed ordinary file %t, large changed rows %d.",
			model.assessed,
			model.reviewedOrdinary,
			len(model.reviewed),
		)
	}

	if len(model.reviewed) != len(model.expectedRows) {
		t.Fatalf(
			"Reviewed %d changed patch rows, expected %d.",
			len(model.reviewed),
			len(model.expectedRows),
		)
	}

	for line := range model.expectedRows {
		if _, found := model.reviewed[line]; !found {
			t.Fatalf("The review did not see changed patch line %d.", line)
		}
	}

	t.Logf(
		"Reviewed %d distinct changed patch rows across %d passes and %d joint review requests. Largest model request was %d bytes.",
		len(model.reviewed),
		model.pass,
		model.jointRequests,
		model.largestRequest,
	)
}

func newLMDAcceptanceFixture(
	t *testing.T,
	repository string,
	model *lmdAcceptanceModel,
) *serviceFixture {
	t.Helper()

	directory := filepath.Join(t.TempDir(), "lmd.git")
	testgit.Command(
		t,
		filepath.Dir(directory),
		"clone",
		"--shared",
		"--bare",
		"--",
		repository,
		directory,
	)
	gitHandler := testgit.Handler(t, directory)

	fixture := newServiceFixture(t, serviceFixtureOptions{model: model})
	fixture.head = domain.HeadSHA(lmdAcceptanceHead)
	fixture.gitBase = lmdAcceptanceBase
	fixture.state.headSHA = lmdAcceptanceHead

	server := newLMDAcceptanceServer(t, fixture, gitHandler)
	apiURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}

	graphqlURL, err := url.Parse(server.URL + "/graphql")
	if err != nil {
		t.Fatal(err)
	}

	policy := policytest.Load(t)
	logger := slog.New(slog.DiscardHandler)

	examplePrivateKey := serviceTestPrivateKey(t)

	var githubConfig config.Config

	githubConfig.GitHubAppID = testGitHubAppID
	githubConfig.GitHubPrivateKey = examplePrivateKey
	githubConfig.GitHubAPIBaseURL = apiURL
	githubConfig.GitHubGraphQLURL = graphqlURL
	client := githubapp.NewClient(githubConfig, testgit.Client(t, server), time.Now, logger)
	t.Cleanup(func() { _ = client.Close() })

	model.sizer = newLMDAcceptanceSizer(policy)
	source := &lmdAcceptanceSource{Client: client, model: model}
	fixture.github = client
	fixture.service = review.NewService(
		client,
		diff.NewCollector(source),
		model,
		fixture.reconciler,
		queue.NewKeyedLocker(),
		testBotLogin,
		testMinimumImportance,
		config.DefaultReviewMaxFiles,
		config.DefaultReviewMaxChunks,
		config.DefaultReviewChunkTimeout,
		nil,
		testClock(8*time.Second),
		logger,
		config.MaximumChunkConcurrency,
		config.MaximumPromptBytes,
		policy,
	)

	return fixture
}

func newLMDAcceptanceServer(
	t *testing.T,
	fixture *serviceFixture,
	gitHandler http.Handler,
) *httptest.Server {
	t.Helper()

	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if strings.Contains(request.URL.Path, ".git/") {
				gitHandler.ServeHTTP(writer, request)

				return
			}

			if request.Method == http.MethodGet && isPullRequestRead(request) {
				serviceWriteJSON(
					writer,
					http.StatusOK,
					map[string]any{
						collectionFixtureNumberKey: testPRNumber,
						collectionFixtureStateKey:  collectionFixtureOpenState,
						collectionFixtureMergedKey: false,
						collectionFixtureDraftKey:  false,
						collectionFixtureTitleKey:  "Rebase the dependency patches",
						collectionFixtureBodyKey:   "This fixture uses the pinned changes from LMD pull request 131.",
						"commits":                  0,
						collectionFixtureHeadKey: map[string]string{
							collectionFixtureSHAKey: lmdAcceptanceHead,
						},
						collectionFixtureBaseKey: map[string]string{
							collectionFixtureSHAKey: lmdAcceptanceBase,
						},
					},
				)

				return
			}

			if request.Method == http.MethodGet && strings.HasSuffix(request.URL.Path, "/commits") {
				serviceWriteJSON(writer, http.StatusOK, []any{})

				return
			}

			if contentCollectionAPIRequest(request) {
				t.Errorf("Unexpected repository content API request: %s.", request.URL.RequestURI())
				http.Error(writer, "Use pinned Git objects.", http.StatusForbidden)

				return
			}

			fixture.state.mu.Lock()
			defer fixture.state.mu.Unlock()
			handleServiceRequest(writer, request, fixture.state)
		}),
	)
	t.Cleanup(server.Close)

	return server
}

func newLMDAcceptanceSizer(policy reviewrules.Policy) *openai.Client {
	providers := make([]config.ProviderConfig, 0, 3)

	for _, api := range []config.ProviderAPI{
		config.ResponsesAPI,
		config.ChatCompletionsAPI,
		config.GeminiAPI,
	} {
		providers = append(
			providers,
			config.ProviderConfig{
				ID:              string(api),
				API:             api,
				Model:           "lmd-acceptance-measurement",
				ReasoningEffort: config.ReasoningLow,
			},
		)
	}

	return openai.NewClient(
		config.Config{
			Providers:            providers,
			MinimumImportance:    testMinimumImportance,
			ReviewPolicy:         policy,
			ReviewMaxPromptBytes: config.MaximumPromptBytes,
		},
		nil,
	)
}

type lmdAcceptanceSource struct {
	*githubapp.Client
	model *lmdAcceptanceModel
}

func (source *lmdAcceptanceSource) ReadOversizedDiff(
	ctx context.Context,
	ref domain.PullRequestRef,
	change githubapp.ChangedFile,
) (githubapp.ChangedFile, error) {
	source.model.mu.Lock()
	assessed := source.model.assessed
	source.model.mu.Unlock()

	if change.Path == lmdAcceptanceLargePatch && !assessed {
		_, err := source.model.fail(
			errors.New("the oversized patch opened before the model assessed its metadata"),
		)

		return githubapp.ChangedFile{}, err
	}

	result, err := source.Client.ReadOversizedDiff(ctx, ref, change)
	if err != nil || change.Path != lmdAcceptanceLargePatch {
		return result, err
	}

	source.model.mu.Lock()
	defer source.model.mu.Unlock()

	if source.model.expectedRows == nil {
		rows, _, err := diff.ChangedRightLines(result.Patch)
		if err != nil {
			source.model.err = err

			return githubapp.ChangedFile{}, err
		}

		source.model.expectedRows = rows
	}

	return result, nil
}

type lmdAcceptanceModel struct {
	noConsolidation
	mu               sync.Mutex
	maximumBytes     int
	largestRequest   int
	assessed         bool
	reviewedOrdinary bool
	pass             int
	jointRequests    int
	headLines        []string
	reviewed         map[int]lmdRowVisit
	checkpointChunks []string
	expectedRows     map[int]struct{}
	chunkPasses      map[[sha256.Size]byte]int
	sizer            *openai.Client
	err              error
}

func (model *lmdAcceptanceModel) ReviewRequestBytes(prompt string) (int, error) {
	return model.sizer.ReviewRequestBytes(prompt)
}

func (model *lmdAcceptanceModel) ClassificationRequestBytes(prompt string) (int, error) {
	return model.sizer.ClassificationRequestBytes(prompt)
}

func (model *lmdAcceptanceModel) ClassifyFileContent(
	_ context.Context,
	prompt string,
) (review.Completion, error) {
	path := lmdAcceptancePromptLine(prompt, "Source: ")
	identity := lmdAcceptancePromptLine(prompt, "File identity: ")
	evidence := lmdAcceptancePromptLine(prompt, "Evidence ID: ")
	if path == "" || identity == "" || evidence == "" {
		return model.fail(errors.New("the assessment prompt lacks file identity and evidence"))
	}

	if path == lmdAcceptanceLargePatch {
		const baseEvidence = "Base blob: 47211b8e221fa6e7ebffff969b35b04b57406d92 (21679109 bytes)"
		const headEvidence = "Head blob: b6f991a7feae0127a686785873458a4a6c36e85b (22456479 bytes)"

		if !strings.Contains(prompt, baseEvidence) || !strings.Contains(prompt, headEvidence) {
			return model.fail(errors.New("the oversized assessment lacks the pinned blob sizes"))
		}

		model.mu.Lock()
		model.assessed = true
		model.mu.Unlock()
	}

	return review.Completion{
		Model: testReviewModel,
		Result: domain.ReviewResult{
			FileAssessments: []domain.FileAssessment{
				{
					Path:                     path,
					Identity:                 identity,
					ContentKind:              reviewrules.ContentSource,
					ContentReviewRequirement: domain.ContentReviewRequired,
					Action:                   domain.FileActionReview,
					Reason:                   "The changed source requires direct review.",
					Evidence:                 []string{evidence},
				},
			},
		},
	}, nil
}

func lmdAcceptancePromptLine(prompt, label string) string {
	_, value, _ := strings.Cut(prompt, label)
	line, _, _ := strings.Cut(value, "\n")

	return line
}

func (model *lmdAcceptanceModel) Review(
	_ context.Context,
	prompt string,
) (review.Completion, error) {
	size, err := model.ReviewRequestBytes(prompt)
	if err != nil {
		return model.fail(err)
	}

	if size > model.maximumBytes {
		return model.fail(fmt.Errorf("model request size %d exceeds %d", size, model.maximumBytes))
	}

	instructions, source, found := strings.Cut(prompt, "Changed source rows:\n")
	if !found {
		return review.Completion{Model: testReviewModel}, nil
	}

	rows, err := lmdAcceptanceRows(source)
	if err != nil {
		return model.fail(err)
	}

	joint := strings.Contains(instructions, "Each fragment also receives its own ordinary review.")
	chunk := sha256.Sum256([]byte(source))
	visit := lmdAcceptanceVisit(instructions, source, rows, model.pass)
	model.mu.Lock()
	defer model.mu.Unlock()
	model.largestRequest = max(model.largestRequest, size)

	if earlier := model.chunkPasses[chunk]; earlier != 0 && earlier != model.pass {
		model.err = fmt.Errorf(
			"pass %d replayed a complete chunk from pass %d",
			model.pass,
			earlier,
		)

		return review.Completion{}, model.err
	}

	model.chunkPasses[chunk] = model.pass
	if joint {
		model.jointRequests++
	}

	for _, row := range rows {
		if row.Path == lmdAcceptanceOrdinary {
			model.reviewedOrdinary = true
		}

		if row.Path != lmdAcceptanceLargePatch {
			continue
		}

		if err := model.recordPatchRow(row, joint, visit); err != nil {
			model.err = err

			return review.Completion{}, err
		}
	}

	return review.Completion{Model: testReviewModel}, nil
}

func (model *lmdAcceptanceModel) fail(err error) (review.Completion, error) {
	model.mu.Lock()
	defer model.mu.Unlock()
	model.err = err

	return review.Completion{}, err
}

func lmdAcceptanceRows(section string) ([]diff.ChangedSourceRow, error) {
	start := strings.Index(section, "[")
	if start < 0 {
		return nil, errors.New("the review prompt lacks its changed source rows")
	}

	var rows []diff.ChangedSourceRow
	if err := json.NewDecoder(strings.NewReader(section[start:])).Decode(&rows); err != nil {
		return nil, fmt.Errorf("decode changed source rows: %w", err)
	}

	return rows, nil
}

type lmdRowVisit struct {
	pass  int
	id    string
	index string
	first int
	last  int
	count int
}

func lmdAcceptanceVisit(
	instructions string,
	source string,
	rows []diff.ChangedSourceRow,
	pass int,
) lmdRowVisit {
	const boundary = "\n<<<END_UNTRUSTED_INPUT>>>\n<<<UNTRUSTED_INPUT>>>\n"

	_, body, _ := strings.Cut(source, boundary)
	if end := strings.LastIndex(body, "\n<<<END_UNTRUSTED_INPUT>>>"); end >= 0 {
		body = body[:end]
	}

	digest := sha256.Sum256([]byte(body))
	visit := lmdRowVisit{
		pass:  pass,
		id:    fmt.Sprintf("%x", digest[:6]),
		index: lmdAcceptancePromptLine(instructions, "Review chunk "),
	}

	for _, row := range rows {
		if row.Path != lmdAcceptanceLargePatch {
			continue
		}

		if visit.count == 0 {
			visit.first = row.RightLine
		}

		visit.last = row.RightLine
		visit.count++
	}

	return visit
}

func (model *lmdAcceptanceModel) recordPatchRow(
	row diff.ChangedSourceRow,
	joint bool,
	visit lmdRowVisit,
) error {
	index := row.RightLine - 1
	if index < 0 || index >= len(model.headLines) || model.headLines[index] != row.Text {
		return fmt.Errorf("line %d does not match the pinned source", row.RightLine)
	}

	if joint {
		return nil
	}

	if earlier, exists := model.reviewed[row.RightLine]; exists && earlier.pass != model.pass {
		return fmt.Errorf(
			"reread line %d: previous %+v (checkpointed %t); current %+v (checkpointed %t)",
			row.RightLine,
			earlier,
			slices.Contains(model.checkpointChunks, earlier.id),
			visit,
			slices.Contains(model.checkpointChunks, visit.id),
		)
	}

	model.reviewed[row.RightLine] = visit

	return nil
}
