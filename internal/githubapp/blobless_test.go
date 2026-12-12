package githubapp_test

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"goodkind.io/pr-review-agent/internal/config"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/testgit"
)

func TestBloblessFetchComparesReadsOnDemandAndMergesSearchAPI(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	gitCommand(t, directory, "init", "--quiet")
	gitCommand(t, directory, "config", "uploadpack.allowFilter", "true")
	gitCommand(t, directory, "config", "uploadpack.allowAnySHA1InWant", "true")

	writeGitFixtureFile(
		t,
		directory,
		"unchanged.go",
		"package fixture\n\nconst SharedMarker = \"needle\"\n",
	)
	writeGitFixtureFile(
		t,
		directory,
		"changed.go",
		"package fixture\n\nconst OldValue = \"needle\"\n",
	)
	writeGitFixtureFile(
		t,
		directory,
		"deleted.go",
		"package fixture\n\nconst DeletedValue = \"needle\"\n",
	)
	gitCommand(t, directory, "add", "--all")
	gitCommand(t, directory, "commit", "-m", "Base commit")
	baseSHA := domain.HeadSHA(gitCommand(t, directory, "rev-parse", "HEAD"))

	writeGitFixtureFile(
		t,
		directory,
		"changed.go",
		"package fixture\n\nconst NewValue = \"updated\"\n",
	)
	writeGitFixtureFile(
		t,
		directory,
		"added.go",
		"package fixture\n\nconst AddedValue = \"needle\"\n",
	)
	gitCommand(t, directory, "rm", "--quiet", "deleted.go")
	gitCommand(t, directory, "add", "--all")
	gitCommand(t, directory, "commit", "-m", "Head commit")
	headSHA := domain.HeadSHA(gitCommand(t, directory, "rev-parse", "HEAD"))

	backend := testgit.Handler(t, directory)

	var searchCalls atomic.Int32

	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if request.Method == http.MethodPost &&
				request.URL.Path == "/app/installations/77/access_tokens" {
				writer.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(writer).Encode(map[string]any{
					"token":      "fixture-access-value", // gitleaks:allow
					"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				})

				return
			}

			if request.Method == http.MethodGet && request.URL.Path == "/search/code" {
				searchCalls.Add(1)
				_ = json.NewEncoder(writer).Encode(map[string]any{
					"items": []map[string]string{
						{"path": "unchanged.go"},
						{"path": "changed.go"},
						{"path": "deleted.go"},
					},
				})

				return
			}

			if strings.HasPrefix(request.URL.Path, "/owner/repo.git/") {
				backend.ServeHTTP(writer, request)

				return
			}

			http.Error(writer, "unexpected request: "+request.URL.Path, http.StatusNotFound)
		}),
	)
	t.Cleanup(server.Close)

	address, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}

	var cfg config.Config

	cfg.GitHubAppID = 12345
	cfg.GitHubPrivateKey = testPrivateKey(t) // gitleaks:allow
	cfg.GitHubAPIBaseURL = address

	client := githubapp.NewClient(
		cfg,
		testgit.Client(t, server),
		time.Now,
		slog.New(slog.DiscardHandler),
	)
	t.Cleanup(func() {
		if closeErr := client.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	repo := domain.Repository{Owner: "owner", Name: "repo"}

	ctx, closeSnapshot, err := client.OpenRepositorySnapshot(t.Context(), 77, repo, headSHA)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = closeSnapshot() })

	comparison, err := client.CompareTrees(ctx, 77, repo, baseSHA, headSHA)
	if err != nil {
		t.Fatalf("CompareTrees: %v", err)
	}

	if comparison.MergeBase != baseSHA {
		t.Fatalf("merge base = %s, want %s", comparison.MergeBase, baseSHA)
	}

	changedPaths := make([]string, 0, len(comparison.Files))
	for _, file := range comparison.Files {
		changedPaths = append(changedPaths, file.Path)
	}

	slices.Sort(changedPaths)

	wantChanged := []string{"added.go", "changed.go", "deleted.go"}
	if !slices.Equal(changedPaths, wantChanged) {
		t.Fatalf("changed paths = %v, want %v", changedPaths, wantChanged)
	}

	// Search must call GitHub Code Search for omitted blobs, exclude deleted.go,
	// trust the local head content for changed.go (which removed "needle"), and
	// include added.go from local cached blobs.
	matches, err := client.SearchRepository(ctx, 77, repo, "needle")
	if err != nil {
		t.Fatalf("SearchRepository: %v", err)
	}

	wantMatches := []string{"added.go", "unchanged.go"}
	if !slices.Equal(matches, wantMatches) {
		t.Fatalf("search matches = %v, want %v", matches, wantMatches)
	}

	if searchCalls.Load() != 1 {
		t.Fatalf("search API calls = %d, want 1", searchCalls.Load())
	}

	// ReadFileAtRef must fetch unchanged.go on demand via blob fetch.
	unchanged, err := client.ReadFileAtRef(ctx, 77, repo, "unchanged.go", headSHA)
	if err != nil {
		t.Fatalf("ReadFileAtRef(unchanged.go): %v", err)
	}

	if !strings.Contains(string(unchanged.Data), `SharedMarker = "needle"`) {
		t.Fatalf("unchanged.go content = %q", unchanged.Data)
	}
}
