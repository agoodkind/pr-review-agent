//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path"
	"strings"
	"testing"
	"time"

	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/marker"
)

type clippedLivePR struct {
	Title string          `json:"title"`
	Body  string          `json:"body"`
	State string          `json:"state"`
	Draft bool            `json:"draft"`
	Base  clippedLiveBase `json:"base"`
	Head  struct {
		SHA  string `json:"sha"`
		Ref  string `json:"ref"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
}

type clippedLiveBase struct {
	SHA  string `json:"sha"`
	Ref  string `json:"ref"`
	Repo struct {
		FullName string `json:"full_name"`
	} `json:"repo"`
}

type clippedLiveFixture struct {
	opts     reviewBodyOptions
	client   *githubapp.Client
	repo     domain.Repository
	bot      string
	filePath string
	original clippedLivePR
	head     string
}

func clippedLiveSetup(t *testing.T) *clippedLiveFixture {
	t.Helper()
	opts := liveReviewBodyOptions(t)
	repo, err := reviewBodyRepository(opts.repository)
	if err != nil {
		t.Fatal("The dedicated fixture repository is invalid.")
	}
	cfg, err := reviewBodyIdentity(opts)
	if err != nil {
		t.Fatal("The GitHub App identity could not be loaded.")
	}
	filePath := os.Getenv("PR_AGENT_LIVE_CLIPPED_PATH")
	normalizedPath, pathErr := marker.NormalizePath(filePath)
	if pathErr != nil || normalizedPath != filePath || path.Ext(filePath) != ".md" {
		t.Fatal("The fixture requires a canonical repository-relative Markdown path.")
	}
	fixture := &clippedLiveFixture{
		opts:     opts,
		repo:     repo,
		bot:      cfg.GitHubBotLogin,
		filePath: filePath,
		client: githubapp.NewClient(
			cfg,
			&http.Client{Timeout: 30 * time.Second},
			time.Now,
			slog.New(slog.NewTextHandler(io.Discard, nil)),
		),
	}
	fixture.original = fixture.pullRequest(t, t.Context())
	fixture.head = fixture.original.Head.SHA
	return fixture
}

func (fixture *clippedLiveFixture) pullRequest(t *testing.T, ctx context.Context) clippedLivePR {
	t.Helper()
	var result clippedLivePR
	clippedLiveAPI(
		t,
		ctx,
		http.MethodGet,
		fmt.Sprintf("repos/%s/pulls/%d", fixture.opts.repository, fixture.opts.pullRequest),
		nil,
		&result,
	)
	if result.State != "open" || result.Draft || !strings.Contains(
		result.Title,
		"PR-Agent prose fixture",
	) || result.Head.Repo.FullName != fixture.opts.repository || result.Head.Ref == "" || result.Head.SHA == "" {
		t.Fatal(
			"The selected target must be an open, non-draft dedicated prose fixture in its own repository.",
		)
	}
	return result
}

func clippedLiveAPI(t *testing.T, ctx context.Context, method, endpoint string, input, result any) {
	t.Helper()
	arguments := []string{"api", "--method", method, endpoint}
	var body []byte
	var err error
	if input != nil {
		body, err = json.Marshal(input)
		if err != nil {
			t.Fatal("The fixture API request could not be encoded.")
		}
		arguments = append(arguments, "--input", "-")
	}
	command := exec.CommandContext(ctx, "gh", arguments...)
	command.Stdin = bytes.NewReader(body)
	var output, diagnostic bytes.Buffer
	command.Stdout = &output
	command.Stderr = &diagnostic
	if command.Run() != nil {
		t.Fatalf(
			"The authenticated GitHub CLI failed during %s %s: %.512s",
			method,
			endpoint,
			diagnostic.String(),
		)
	}
	if json.Unmarshal(output.Bytes(), result) != nil {
		t.Fatal("GitHub returned an invalid fixture response.")
	}
}
