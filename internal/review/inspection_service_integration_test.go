package review_test

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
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
	"goodkind.io/pr-review-agent/internal/testgit"
)

const (
	inspectionFinalInstruction     = "No further supporting evidence is available for this chunk."
	inspectionBudgetScenario       = "evidence_budget"
	inspectionPromptBudgetScenario = "prompt_budget"
)

const inspectionActivationSource = "#!/usr/bin/env bash\nset -euo pipefail\nsysctl --load=/etc/sysctl.d/forwarding.conf\nnetworkctl reload\n"

type inspectionServiceCapture struct {
	mu                 sync.Mutex
	reviewRequests     []string
	requests           int
	revisions          []string
	archivesAtReview   []int
	forbiddenRequests  []string
	beforeContinuation func()
	snapshotDirectory  string
	repeatInspections  bool
	inspections        []review.InspectionRequest
}

func TestServiceInspectionLoadsUnchangedSourceWithoutAddingFindingAnchors(t *testing.T) {
	fixture, job, capture := newInspectionServiceFixture(t, "complete")
	if err := fixture.run(t.Context(), job); err != nil {
		t.Fatal(err)
	}

	assertInspectionSnapshotRemoved(t, capture)
	capture.mu.Lock()
	defer capture.mu.Unlock()

	if len(capture.reviewRequests) != 2 {
		t.Fatalf(
			"The real SDK sent %d review requests; expected an inspection request and its continuation.",
			len(capture.reviewRequests),
		)
	}

	if strings.Contains(capture.reviewRequests[0], "sysctl --load") ||
		!strings.Contains(capture.reviewRequests[1], "sysctl --load") ||
		!strings.Contains(capture.reviewRequests[1], string(job.Head)) ||
		strings.Contains(capture.reviewRequests[1], "uncommitted activation source") {
		t.Fatal(
			"The continuation must receive the unchanged activation script from the reviewed commit.",
		)
	}

	if len(capture.revisions) != 1 || capture.revisions[0] != string(job.Head) {
		t.Fatalf(
			"Collection and inspection did not reuse one cached Git acquisition: %v",
			capture.revisions,
		)
	}

	if len(capture.archivesAtReview) != 2 || capture.archivesAtReview[0] != 1 ||
		capture.archivesAtReview[1] != 1 ||
		len(capture.forbiddenRequests) != 0 {
		t.Fatalf(
			"Review source or search used individual APIs instead of the existing snapshot: archives=%v forbidden=%v",
			capture.archivesAtReview,
			capture.forbiddenRequests,
		)
	}

	if len(fixture.state.streamedComments) != 1 ||
		fixture.state.streamedComments[0]["path"] != "network.tf" ||
		fixture.state.streamedComments[0]["line"] != float64(3) {
		t.Fatalf(
			"Supporting source created a finding anchor or lost the changed-line finding: %v",
			fixture.state.streamedComments,
		)
	}

	if fixture.state.lastSubmitReview["event"] != string(domain.ReviewDecisionRequestChanges) ||
		fixture.state.lastUpdateCheckRun["conclusion"] != "success" {
		t.Fatalf(
			"The complete inspected review did not publish its grounded rejection: review=%v check=%v",
			fixture.state.lastSubmitReview,
			fixture.state.lastUpdateCheckRun,
		)
	}

	body := failureSummaryComment(t, fixture)

	for _, row := range []string{
		"| `requests` | `" + strconv.Itoa(capture.requests) + "` |",
		"| `total_tokens` | `" + strconv.Itoa(capture.requests*16) + "` |",
	} {
		if !strings.Contains(body, row) {
			t.Fatalf("The completed review omitted its full request usage or coverage: %s", row)
		}
	}

	state := decodedSummaryState(t, fixture)
	if state.LastReviewed != job.Head || len(state.Pending) != 0 {
		t.Fatal("The inspected review did not complete its original source checkpoint.")
	}
}

func TestServiceInspectionContinuesWithCachedMissingSource(t *testing.T) {
	fixture, job, capture := newInspectionServiceFixture(t, "missing")
	if err := fixture.run(t.Context(), job); err != nil {
		t.Fatal(err)
	}

	assertInspectionSnapshotRemoved(t, capture)

	if len(fixture.state.streamedComments) != 1 ||
		fixture.state.streamedComments[0]["path"] != "network.tf" {
		t.Fatal("The missing source discarded a finding established before the inspection.")
	}

	if fixture.state.lastUpdateCheckRun["conclusion"] != "success" {
		t.Fatal("The completed review did not satisfy the review check.")
	}

	state := decodedSummaryState(t, fixture)
	if state.LastReviewed != job.Head || len(state.Pending) != 0 {
		t.Fatal("The completed review did not save the reviewed source checkpoint.")
	}

	capture.mu.Lock()
	defer capture.mu.Unlock()

	if len(capture.reviewRequests) != 3 {
		t.Fatalf(
			"The missing source and repeated request must each continue review: %d requests",
			len(capture.reviewRequests),
		)
	}

	for _, payload := range capture.reviewRequests[1:] {
		if strings.Count(payload, "not_found") != 1 ||
			!strings.Contains(payload, "network/activate.sh") ||
			!strings.Contains(payload, string(job.Head)) {
			t.Fatalf(
				"The continuation must include one cached missing result with its path and commit: %s",
				payload,
			)
		}
	}
}

func TestServiceInspectionCountsCachedMissingRequestsAgainstTheLimit(t *testing.T) {
	fixture, job, capture := newInspectionServiceFixture(t, "missing")
	capture.repeatInspections = true
	if err := fixture.run(t.Context(), job); err != nil {
		t.Fatal(err)
	}

	assertInspectionSnapshotRemoved(t, capture)
	assertInspectionReviewCompleted(t, fixture, job)

	capture.mu.Lock()
	defer capture.mu.Unlock()

	maximumRequests := policytest.Load(t).Limits().InspectionRequests
	if len(capture.reviewRequests) != maximumRequests/2+1 {
		t.Fatalf(
			"Cached inspections did not consume the request limit.\n\n"+
				"- Inspection request limit: %d\n"+
				"- Model requests: %d",
			maximumRequests,
			len(capture.reviewRequests),
		)
	}

	if last := capture.reviewRequests[len(capture.reviewRequests)-1]; !strings.Contains(
		last,
		inspectionFinalInstruction,
	) ||
		strings.Count(last, "not_found") != 1 {
		t.Fatal("The final request did not ask the model to finish with the cached evidence.")
	}
}

func TestServiceInspectionContinuesWithinEvidenceByteBudget(t *testing.T) {
	fixture, job, capture := newInspectionServiceFixture(t, inspectionBudgetScenario)
	capture.inspections = []review.InspectionRequest{
		{
			Operation: review.InspectionReadFile,
			Target:    inspectionGitActivationPath,
			EndLine:   4001,
			Reason:    "Read the first section.",
		},
		{
			Operation: review.InspectionReadFile,
			Target:    inspectionGitActivationPath,
			StartLine: 1,
			EndLine:   4001,
			Reason:    "Read the same section by line.",
		},
		{
			Operation: review.InspectionReadFile,
			Target:    inspectionGitActivationPath,
			StartLine: 4002,
			Reason:    "Read the second section.",
		},
	}

	if err := fixture.run(t.Context(), job); err != nil {
		t.Fatal(err)
	}

	assertInspectionReviewCompleted(t, fixture, job)
	capture.mu.Lock()
	defer capture.mu.Unlock()

	if len(capture.reviewRequests) != 2 {
		t.Fatalf(
			"Expected an initial request and one final request, got %d.",
			len(capture.reviewRequests),
		)
	}

	last := capture.reviewRequests[1]
	if !strings.Contains(last, inspectionFinalInstruction) ||
		strings.Count(last, "First section marker") != 1 ||
		strings.Count(last, "first section content") != 4000 ||
		strings.Contains(last, "Second section marker") {
		t.Fatal(
			"The final request did not retain the fitting evidence once and omit the excess evidence.",
		)
	}
}

func TestServiceInspectionContinuesWhenEvidenceExceedsProviderRequestSize(t *testing.T) {
	fixture, job, capture := newInspectionServiceFixture(t, inspectionPromptBudgetScenario)
	capture.inspections = []review.InspectionRequest{
		{
			Operation: review.InspectionReadFile,
			Target:    inspectionGitActivationPath,
			EndLine:   4001,
			Reason:    "Read the first section.",
		},
	}

	if err := fixture.run(t.Context(), job); err != nil {
		t.Fatal(err)
	}

	assertInspectionReviewCompleted(t, fixture, job)
	capture.mu.Lock()
	defer capture.mu.Unlock()

	if len(capture.reviewRequests) != 2 ||
		!strings.Contains(capture.reviewRequests[1], inspectionFinalInstruction) ||
		strings.Contains(capture.reviewRequests[1], "First section marker") {
		t.Fatal("The final request did not omit evidence that exceeded the provider request limit.")
	}
}

func TestServiceInspectionContinuesAfterAnEvidenceReadFails(t *testing.T) {
	fixture, job, capture := newInspectionServiceFixture(t, "complete")
	capture.inspections = []review.InspectionRequest{
		{
			Operation: review.InspectionReadFile,
			Target:    inspectionGitActivationPath,
			Reason:    "Read the activation script.",
		},
		{
			Operation: review.InspectionReadFile,
			Target:    inspectionGitActivationPath,
			Query:     "missing literal",
			Reason:    "Find the requested command.",
		},
	}

	if err := fixture.run(t.Context(), job); err != nil {
		t.Fatal(err)
	}

	assertInspectionReviewCompleted(t, fixture, job)
	capture.mu.Lock()
	defer capture.mu.Unlock()

	if len(capture.reviewRequests) != 2 ||
		!strings.Contains(capture.reviewRequests[1], inspectionFinalInstruction) ||
		!strings.Contains(capture.reviewRequests[1], "sysctl --load") {
		t.Fatal(
			"The failed read did not leave the earlier evidence available for the final request.",
		)
	}
}

func TestServiceInspectionCancelsPublicationAfterTheHeadChanges(t *testing.T) {
	fixture, job, capture := newInspectionServiceFixture(t, "head_moved")
	if err := fixture.run(t.Context(), job); err != nil {
		t.Fatal(err)
	}

	assertInspectionSnapshotRemoved(t, capture)

	if len(fixture.state.streamedComments) != 0 || len(fixture.state.submittedReviews) != 0 ||
		fixture.state.lastUpdateCheckRun["conclusion"] != "cancelled" {
		t.Fatalf(
			"The head guard allowed stale inspected findings to publish: comments=%v reviews=%v check=%v",
			fixture.state.streamedComments,
			fixture.state.submittedReviews,
			fixture.state.lastUpdateCheckRun,
		)
	}

	capture.mu.Lock()
	defer capture.mu.Unlock()

	if len(capture.revisions) != 1 || capture.revisions[0] != string(job.Head) {
		t.Fatal("A head change altered the pinned inspection revision.")
	}
}

func TestServiceInspectionContinuesWhenTheSourceIsUnavailable(t *testing.T) {
	fixture, job, capture := newInspectionServiceFixture(t, "unavailable")
	if err := fixture.run(t.Context(), job); err != nil {
		t.Fatal(err)
	}

	assertInspectionSnapshotRemoved(t, capture)
	assertInspectionReviewCompleted(t, fixture, job)
	capture.mu.Lock()
	defer capture.mu.Unlock()

	if len(capture.reviewRequests) != 2 ||
		!strings.Contains(capture.reviewRequests[1], inspectionFinalInstruction) {
		t.Fatal("The service did not ask the model to finish after the source became unavailable.")
	}
}

func assertInspectionReviewCompleted(t *testing.T, fixture *serviceFixture, job domain.ReviewJob) {
	t.Helper()

	if fixture.state.lastUpdateCheckRun["conclusion"] != "success" {
		t.Fatal("The completed inspection review did not satisfy the review check.")
	}

	state := decodedSummaryState(t, fixture)
	if state.LastReviewed != job.Head || len(state.Pending) != 0 {
		t.Fatal("The completed inspection review did not save the reviewed source checkpoint.")
	}
}

func newInspectionServiceFixture(
	t *testing.T,
	scenario string,
) (*serviceFixture, domain.ReviewJob, *inspectionServiceCapture) {
	t.Helper()
	snapshotDirectory := t.TempDir()
	t.Setenv("TMPDIR", snapshotDirectory)
	directory, base, head := inspectionServiceRepository(t, scenario)
	gitHandler := testgit.Handler(t, directory)

	fixture := newServiceFixture(t, serviceFixtureOptions{})
	fixture.state.headSHA = head

	capture := &inspectionServiceCapture{snapshotDirectory: snapshotDirectory}
	if scenario == "head_moved" {
		capture.beforeContinuation = func() {
			fixture.state.mu.Lock()
			fixture.state.headSHA = testStaleHeadSHA
			fixture.state.mu.Unlock()
		}
	}

	githubServer := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if strings.Contains(request.URL.Path, ".git/") {
				if request.Method == http.MethodPost {
					capture.mu.Lock()
					capture.revisions = append(capture.revisions, head)
					capture.mu.Unlock()
				}

				gitHandler.ServeHTTP(writer, request)

				return
			}

			if request.Method == http.MethodGet {
				switch {
				case isPullRequestRead(request):
					fixture.state.mu.Lock()
					currentHead := fixture.state.headSHA
					fixture.state.mu.Unlock()
					serviceWriteJSON(
						writer,
						http.StatusOK,
						map[string]any{
							"number":  testPRNumber,
							"state":   "open",
							"merged":  false,
							"draft":   false,
							"title":   "Rename the upstream bridge",
							"body":    "The host requires the renamed bridge during network activation.",
							"commits": 0,
							"head":    map[string]string{"sha": currentHead},
							"base":    map[string]string{"sha": base},
						},
					)

					return
				case strings.HasSuffix(request.URL.Path, "/commits"):
					serviceWriteJSON(writer, http.StatusOK, []any{})
					return
				case strings.Contains(
					request.URL.Path,
					"/contents/",
				) || request.URL.Path == "/search/code":
					capture.mu.Lock()
					capture.forbiddenRequests = append(
						capture.forbiddenRequests,
						request.URL.RequestURI(),
					)
					capture.mu.Unlock()
					t.Errorf(
						"The review requested an individual source API: %s",
						request.URL.RequestURI(),
					)
					http.Error(writer, "Use pinned Git objects.", http.StatusInternalServerError)

					return
				}
			}

			fixture.state.mu.Lock()
			defer fixture.state.mu.Unlock()

			handleServiceRequest(writer, request, fixture.state)
		}),
	)
	t.Cleanup(githubServer.Close)
	providerServer := inspectionServiceProvider(t, capture, scenario)
	logger := slog.New(slog.DiscardHandler)

	apiAddress, err := url.Parse(githubServer.URL)
	if err != nil {
		t.Fatal(err)
	}

	graphqlAddress, err := url.Parse(githubServer.URL + "/graphql")
	if err != nil {
		t.Fatal(err)
	}

	providerAddress, err := url.Parse(providerServer.URL)
	if err != nil {
		t.Fatal(err)
	}

	policy := policytest.Load(t)
	examplePrivateKey := serviceTestPrivateKey(t)

	var githubConfig config.Config

	githubConfig.GitHubAppID = testGitHubAppID
	githubConfig.GitHubPrivateKey = examplePrivateKey
	githubConfig.GitHubAPIBaseURL = apiAddress
	githubConfig.GitHubGraphQLURL = graphqlAddress
	github := githubapp.NewClient(
		githubConfig,
		testgit.Client(t, githubServer),
		func() time.Time {
			return time.Unix(1_700_000_000, 0)
		},
		logger,
	)
	t.Cleanup(func() { _ = github.Close() })

	model := openai.NewClient(
		config.Config{
			ReviewPolicy:      policy,
			MinimumImportance: 5,
			Providers: []config.ProviderConfig{
				{
					ID:      "inspection",
					API:     config.ResponsesAPI,
					Model:   "inspection-service-model",
					APIKey:  "example-credential",
					BaseURL: providerAddress,
				},
			},
		},
		providerServer.Client(),
	)
	fixture.github = github
	fixture.model = model

	var serviceGitHub review.GitHub = github
	if scenario == "unavailable" {
		serviceGitHub = struct{ review.GitHub }{GitHub: github}
	}

	maximumPromptBytes := config.MaximumPromptBytes
	if scenario == inspectionPromptBudgetScenario {
		maximumPromptBytes = 110_000
	}

	fixture.service = review.NewService(
		serviceGitHub,
		diff.NewCollector(github),
		model,
		fixture.reconciler,
		queue.NewKeyedLocker(),
		testBotLogin,
		5,
		config.DefaultReviewMaxFiles,
		config.DefaultReviewMaxChunks,
		config.DefaultReviewChunkTimeout,
		nil,
		testClock(8*time.Second),
		logger,
		1,
		maximumPromptBytes,
		policy,
	)
	job := fixture.job()
	job.Head = domain.HeadSHA(head)

	return fixture, job, capture
}

func assertInspectionSnapshotRemoved(t *testing.T, capture *inspectionServiceCapture) {
	t.Helper()

	entries, err := os.ReadDir(capture.snapshotDirectory)
	if err != nil {
		t.Fatal(err)
	}

	var snapshots []os.DirEntry

	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "pragent-repository-") {
			snapshots = append(snapshots, entry)
		}
	}

	if len(snapshots) != 0 {
		t.Fatalf("The completed service run retained repository snapshot files: %v", entries)
	}
}

func inspectionServiceProvider(
	t *testing.T,
	capture *inspectionServiceCapture,
	scenario string,
) *httptest.Server {
	t.Helper()

	server := httptest.NewTLSServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			payload, err := io.ReadAll(request.Body)
			if err != nil {
				http.Error(writer, err.Error(), http.StatusBadRequest)
				return
			}

			var native struct {
				Text struct {
					Format struct {
						Name string `json:"name"`
					} `json:"format"`
				} `json:"text"`
			}
			if err := json.Unmarshal(payload, &native); err != nil {
				http.Error(writer, err.Error(), http.StatusBadRequest)
				return
			}

			capture.mu.Lock()
			capture.requests++
			requestIndex := capture.requests

			var content []byte

			switch native.Text.Format.Name {
			case "review_result":
				capture.reviewRequests = append(capture.reviewRequests, string(payload))
				capture.archivesAtReview = append(capture.archivesAtReview, len(capture.revisions))
				iteration := len(capture.reviewRequests)
				finding := domain.Finding{
					RuleID:     "functional_correctness",
					Surface:    domain.FindingFile,
					Path:       "network.tf",
					StartLine:  3,
					EndLine:    3,
					Title:      "Create the renamed bridge before activation",
					Body:       "The activation script loads settings before creating the renamed bridge. Create the bridge before loading its settings.",
					Claim:      "The activation script requires the renamed bridge before it exists.",
					Evidence:   "bridge = \"uplink\"",
					Importance: 9,
				}

				var result domain.ReviewResult

				result.OmissionsAcceptable = true

				inspections := []review.InspectionRequest{}
				if iteration == 1 ||
					scenario == "missing" && (iteration == 2 || capture.repeatInspections) {
					inspections = []review.InspectionRequest{
						{
							Operation: "search_repository",
							Query:     "sysctl --load",
							Reason:    "Find activation settings in the reviewed repository.",
						},
						{
							Operation: "read_file",
							Target:    "network/activate.sh",
							Reason:    "Check whether activation creates the renamed bridge before loading its settings.",
						},
					}

					if scenario == "missing" && iteration == 1 {
						result.Findings = []domain.Finding{finding}
					}
				} else if scenario != "missing" {
					if capture.beforeContinuation != nil {
						capture.beforeContinuation()
					}

					result.Findings = []domain.Finding{finding}
					unsupported := finding
					unsupported.Path = "network/activate.sh"
					unsupported.StartLine = 3
					unsupported.EndLine = 3
					unsupported.Evidence = "sysctl --load=/etc/sysctl.d/forwarding.conf"
					result.Findings = append(result.Findings, unsupported)
				}

				if iteration == 1 && capture.inspections != nil {
					inspections = capture.inspections
				}

				content, err = json.Marshal(
					struct {
						domain.ReviewResult
						InspectionRequests []review.InspectionRequest `json:"inspection_requests"`
					}{
						ReviewResult:       result,
						InspectionRequests: inspections,
					},
				)
			case "review_report":
				content, err = json.Marshal(review.Report{
					Summary: "The change renames the upstream bridge.",
				})
			case "finding_consolidation":
				content = []byte(
					`{"groups":[{"candidates":[1],"restates_open_thread":false,"reason":"The candidate identifies a distinct source defect."}]}`,
				)
			default:
				err = fmt.Errorf("unexpected model stage %s", native.Text.Format.Name)
			}

			capture.mu.Unlock()

			if err != nil {
				http.Error(writer, err.Error(), http.StatusBadRequest)
				return
			}

			writeInspectionServiceCompletion(writer, string(content), requestIndex)
		}),
	)
	t.Cleanup(server.Close)

	return server
}

func writeInspectionServiceCompletion(
	writer http.ResponseWriter,
	content string,
	requestIndex int,
) {
	writer.Header().Set("Content-Type", "text/event-stream")

	frames := []map[string]any{
		{
			"type":          "response.output_text.delta",
			"delta":         content,
			"output_index":  0,
			"content_index": 0,
		},
		{
			"type": "response.completed",
			"response": map[string]any{
				"id":     fmt.Sprintf("inspection-response-%d", requestIndex),
				"object": "response",
				"status": "completed",
				"model":  "inspection-service-model",
				"output": []map[string]any{
					{
						"type":   "message",
						"role":   "assistant",
						"status": "completed",
						"content": []map[string]any{
							{"type": "output_text", "text": content, "annotations": []any{}},
						},
					},
				},
				"usage": map[string]int{
					"input_tokens":  11,
					"output_tokens": 5,
					"total_tokens":  16,
				},
			},
		},
	}
	for _, frame := range frames {
		encoded, err := json.Marshal(frame)
		if err != nil {
			return
		}

		_, _ = fmt.Fprintf(writer, "data: %s\n\n", encoded)
	}
}
