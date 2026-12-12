package githubapp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"

	"goodkind.io/pr-review-agent/internal/config"
	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/testgit"
)

const (
	gitFixtureSourcePath     = "source.go"
	gitFixtureSourceContent  = "package fixture\nvar Value = 2\n"
	gitFixtureRepositoryName = "repository"
	gitFixtureTokenKey       = "token"
	gitFixtureExpiresAtKey   = "expires_at"
	gitFixtureNumberKey      = "number"
	gitFixtureHeadKey        = "head"
	gitFixtureSHAKey         = "sha"
	gitFixtureBaseKey        = "base"
	gitFixtureTitleKey       = "title"
	gitFixtureBodyKey        = "body"
	gitFixtureStateKey       = "state"
	gitFixtureOpenState      = "open"
	gitFixtureMergedKey      = "merged"
	gitFixtureDraftKey       = "draft"
)

type gitFixture struct {
	client           *githubapp.Client
	repo             domain.Repository
	root             domain.HeadSHA
	base             domain.HeadSHA
	head             domain.HeadSHA
	directory        string
	mutex            sync.Mutex
	transfers        int
	gitBytes         int64
	haves            []int
	wants            []plumbing.Hash
	gitStatus        int
	contentRequests  int
	metadataRequests int
	tokenRequests    int
	tokenStatuses    []int
	tokenLifetime    time.Duration
	responsePack     []byte
	cacheResponses   bool
	cachedResponses  map[string]cachedGitResponse
}

type cachedGitResponse struct {
	status  int
	headers http.Header
	body    []byte
}

type gitFixtureTemplate struct {
	rootDir   string
	directory string
	root      domain.HeadSHA
	base      domain.HeadSHA
	head      domain.HeadSHA
}

var (
	gitFixtureTemplateOnce sync.Once
	gitFixtureTemplateData gitFixtureTemplate
	gitFixtureTemplateErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if gitFixtureTemplateData.rootDir != "" {
		_ = os.RemoveAll(gitFixtureTemplateData.rootDir)
	}

	os.Exit(code)
}

func buildGitFixtureTemplate(t *testing.T) gitFixtureTemplate {
	t.Helper()

	gitFixtureTemplateOnce.Do(func() {
		projectRoot, err := os.MkdirTemp("", "githubapp-git-fixture-*")
		if err != nil {
			gitFixtureTemplateErr = err

			return
		}

		directory := filepath.Join(projectRoot, "owner", "repository.git")
		if err := os.MkdirAll(directory, 0o700); err != nil {
			_ = os.RemoveAll(projectRoot)
			gitFixtureTemplateErr = err

			return
		}

		gitCommand(t, directory, "init", "--initial-branch=main")
		gitCommand(t, directory, "config", "uploadpack.allowAnySHA1InWant", "true")
		gitCommand(t, directory, "config", "commit.gpgsign", "false")
		writeGitFixtureFile(t, directory, gitFixtureSourcePath, "package fixture\nvar Value = 1\n")
		writeGitFixtureFile(t, directory, "old.go", "package fixture\nvar Old = true\n")
		writeGitFixtureFile(
			t,
			directory,
			"removed.go",
			"// This obsolete source has a distinct implementation.\nfunc Removed() { panic(\"obsolete\") }\n",
		)
		gitCommand(t, directory, "add", ".")
		gitCommand(t, directory, "commit", "-m", "Add original sources")

		root := domain.HeadSHA(gitCommand(t, directory, "rev-parse", "HEAD"))
		writeGitFixtureFile(t, directory, "base-only.go", "package fixture\nvar Base = true\n")
		gitCommand(t, directory, "add", ".")
		gitCommand(t, directory, "commit", "-m", "Add base branch file")
		base := domain.HeadSHA(gitCommand(t, directory, "rev-parse", "HEAD"))
		gitCommand(t, directory, "checkout", "-b", "feature", string(root))
		writeGitFixtureFile(t, directory, gitFixtureSourcePath, gitFixtureSourceContent)
		writeGitFixtureFile(t, directory, "added.go", "package fixture\nvar Added = true\n")
		writeGitFixtureFile(t, directory, ".gitattributes", "added.go linguist-generated=true\n")
		writeGitFixtureFile(
			t,
			directory,
			".gitmodules",
			"[submodule \"module\"]\npath = lib/module\nurl = https://example.invalid/nested.git\n",
		)
		gitCommand(t, directory, "mv", "old.go", "renamed.go")
		gitCommand(t, directory, "rm", "removed.go")

		if symlinkErr := os.Symlink(
			gitFixtureSourcePath,
			filepath.Join(directory, "link.go"),
		); symlinkErr != nil {
			_ = os.RemoveAll(projectRoot)
			gitFixtureTemplateErr = symlinkErr

			return
		}

		gitCommand(t, directory, "add", ".")
		gitCommand(
			t,
			directory,
			"update-index",
			"--add",
			"--cacheinfo",
			"160000,"+string(root)+",lib/module",
		)
		gitCommand(t, directory, "commit", "-m", "Change feature sources")
		head := domain.HeadSHA(gitCommand(t, directory, "rev-parse", "HEAD"))

		gitFixtureTemplateData = gitFixtureTemplate{
			rootDir:   projectRoot,
			directory: directory,
			root:      root,
			base:      base,
			head:      head,
		}
	})

	if gitFixtureTemplateErr != nil {
		t.Fatal(gitFixtureTemplateErr)
	}

	return gitFixtureTemplateData
}

func copyFixtureTree(t *testing.T, sourceDir, targetDir string) {
	t.Helper()

	err := filepath.WalkDir(
		sourceDir,
		func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}

			rel, err := filepath.Rel(sourceDir, path)
			if err != nil {
				return err
			}

			destination := filepath.Join(targetDir, rel)
			if entry.IsDir() {
				return os.MkdirAll(destination, 0o700)
			}

			if entry.Type()&os.ModeSymlink != 0 {
				linkTarget, err := os.Readlink(path)
				if err != nil {
					return err
				}

				return os.Symlink(linkTarget, destination)
			}

			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}

			info, err := entry.Info()
			if err != nil {
				return err
			}

			return os.WriteFile(destination, data, info.Mode().Perm())
		},
	)
	if err != nil {
		t.Fatalf("copy git fixture: %v", err)
	}
}

func gitCommand(t *testing.T, directory string, arguments ...string) string {
	t.Helper()

	return testgit.Command(t, directory, arguments...)
}

func writeGitFixtureFile(t *testing.T, directory, name, content string) {
	t.Helper()

	err := os.WriteFile(filepath.Join(directory, name), []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func newGitFixtureRepository(t *testing.T) *gitFixture {
	t.Helper()

	template := buildGitFixtureTemplate(t)
	projectRoot := t.TempDir()
	directory := filepath.Join(projectRoot, "owner", "repository.git")
	copyFixtureTree(t, template.directory, directory)

	return &gitFixture{
		repo:      domain.Repository{Owner: "owner", Name: gitFixtureRepositoryName},
		directory: directory,
		root:      template.root,
		base:      template.base,
		head:      template.head,
	}
}

func newGitFixture(t *testing.T) *gitFixture {
	t.Helper()
	fixture := newGitFixtureRepository(t)
	fixture.tokenLifetime = time.Hour
	directory := fixture.directory
	backend := testgit.Handler(t, directory)
	server := httptest.NewTLSServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			fixture.mutex.Lock()
			defer fixture.mutex.Unlock()

			if strings.HasPrefix(request.URL.Path, "/app/installations/") {
				fixture.tokenRequests++
				if len(fixture.tokenStatuses) > 0 {
					status := fixture.tokenStatuses[0]
					fixture.tokenStatuses = fixture.tokenStatuses[1:]

					if status != http.StatusCreated {
						http.Error(
							writer,
							"The installation token fixture refused acquisition",
							status,
						)

						return
					}
				}

				writer.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(writer).Encode(map[string]string{
					gitFixtureTokenKey: "git-fixture-token",
					gitFixtureExpiresAtKey: time.Now().Add(fixture.tokenLifetime).Format(
						time.RFC3339,
					),
				})

				return
			}

			if request.URL.Path == "/repos/owner/repository/pulls/7" {
				fixture.metadataRequests++
				_ = json.NewEncoder(writer).Encode(map[string]any{
					gitFixtureNumberKey: 7,
					gitFixtureHeadKey:   map[string]string{gitFixtureSHAKey: string(fixture.head)},
					gitFixtureBaseKey:   map[string]string{gitFixtureSHAKey: string(fixture.base)},
					gitFixtureTitleKey:  "Change fixture sources",
					gitFixtureBodyKey:   "",
					gitFixtureStateKey:  gitFixtureOpenState,
					gitFixtureMergedKey: false,
					gitFixtureDraftKey:  false,
				})

				return
			}

			if strings.HasPrefix(request.URL.Path, "/owner/repository.git/") {
				serveGitFixture(t, fixture, backend, writer, request)

				return
			}

			fixture.contentRequests++

			http.Error(writer, "Repository content APIs are forbidden", http.StatusForbidden)
		}),
	)
	t.Cleanup(server.Close)

	address, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}

	var cfg config.Config

	cfg.GitHubAppID, cfg.GitHubPrivateKey, cfg.GitHubAPIBaseURL = 12345, testPrivateKey(t), address
	httpClient := testgit.Client(t, server)
	fixture.client = githubapp.NewClient(cfg, httpClient, time.Now, slog.New(slog.DiscardHandler))

	t.Cleanup(func() {
		err := fixture.client.Close()
		if err != nil {
			t.Error(err)
		}
	})

	return fixture
}

type gitCountingWriter struct {
	http.ResponseWriter

	bytes *int64
}

func (writer gitCountingWriter) Write(data []byte) (int, error) {
	count, err := writer.ResponseWriter.Write(data)
	*writer.bytes += int64(count)

	if err != nil {
		return count, fmt.Errorf("count Git response bytes: %w", err)
	}

	return count, nil
}

func assertGitCollectedFiles(t *testing.T, input diff.ReviewInput) {
	t.Helper()

	paths := make([]string, 0, len(input.Files))
	for _, file := range input.Files {
		paths = append(paths, file.Path)
		if file.Path == gitFixtureSourcePath {
			if file.CurrentContent != gitFixtureSourceContent {
				t.Fatalf("source content = %q", file.CurrentContent)
			}

			if _, ok := file.ChangedRightLines[2]; !ok {
				t.Fatal("The collector did not preserve changed source line 2")
			}

			if _, ok := file.ChangedRightHunks[2]; !ok {
				t.Fatal("The collector did not retain the source hunk anchor")
			}
		}
	}

	want := []string{
		".gitattributes",
		".gitmodules",
		"added.go",
		"lib/module",
		"link.go",
		"removed.go",
		"renamed.go",
		gitFixtureSourcePath,
	}
	if !slices.Equal(paths, want) {
		t.Fatalf("changed paths = %v, want %v", paths, want)
	}
}

func assertGitSpecialFiles(
	t *testing.T,
	fixture *gitFixture,
	ctx context.Context,
	comparison githubapp.Comparison,
) {
	t.Helper()

	client := fixture.client

	for _, file := range comparison.Files {
		if file.Path == "renamed.go" &&
			(file.Status != "renamed" || file.PreviousPath != "old.go") {
			t.Fatalf("rename = %+v", file)
		}

		if file.Path == "removed.go" && (file.Status != "removed" || file.Deletions != 2) {
			t.Fatalf("deletion = %+v", file)
		}
	}

	link, err := client.GetFileContent(ctx, 77, fixture.repo, "link.go", fixture.head)
	if err != nil || string(link.Data) != gitFixtureSourcePath || !strings.Contains(
		link.Metadata,
		"Symbolic link target text",
	) {
		t.Fatalf("symlink = %+v: %v", link, err)
	}

	module, err := client.GetFileContent(ctx, 77, fixture.repo, "lib/module", fixture.head)
	if err != nil ||
		string(module.Data) != "Subproject commit "+string(fixture.root)+"\n" ||
		module.Metadata != "Submodule repository: https://example.invalid/nested.git" {
		t.Fatalf("gitlink = %+v: %v", module, err)
	}
}

func serveGitFixture(
	t *testing.T,
	fixture *gitFixture,
	backend http.Handler,
	writer http.ResponseWriter,
	request *http.Request,
) {
	t.Helper()

	if fixture.gitStatus != 0 {
		http.Error(writer, "The Git fixture refused acquisition", fixture.gitStatus)

		return
	}

	username, password, ok := request.BasicAuth()
	if !ok || username != "x-access-token" || password != "git-fixture-token" {
		t.Error("Git HTTPS did not use installation Basic authentication")
	}

	var cacheKey string
	if fixture.cacheResponses {
		cacheKey = request.Method + "\n" + request.URL.RequestURI()
	}

	if request.Method == http.MethodPost {
		fixture.transfers++

		payload, err := io.ReadAll(request.Body)
		if err != nil {
			t.Error(err)

			return
		}

		if fixture.cacheResponses {
			cacheKey += "\n" + string(payload)
		}

		fixture.haves = append(fixture.haves, bytes.Count(payload, []byte("have ")))
		upload := packp.NewUploadPackRequest()

		decodeError := upload.UploadRequest.Decode(bytes.NewReader(payload))
		if decodeError != nil {
			t.Error(decodeError)
			http.Error(writer, "The Git request cannot be decoded", http.StatusBadRequest)

			return
		}

		fixture.wants = append(fixture.wants, upload.Wants...)
		request.Body = io.NopCloser(bytes.NewReader(payload))

		if len(fixture.responsePack) > 0 {
			response := packp.NewUploadPackResponseWithPackfile(
				upload,
				io.NopCloser(bytes.NewReader(fixture.responsePack)),
			)

			encodeError := response.Encode(writer)
			if encodeError != nil {
				t.Error(encodeError)
			}

			return
		}
	}

	if fixture.cacheResponses {
		if cached, ok := fixture.cachedResponses[cacheKey]; ok {
			for key, values := range cached.headers {
				writer.Header()[key] = slices.Clone(values)
			}

			writer.WriteHeader(cached.status)
			_, _ = writer.Write(cached.body)
			fixture.gitBytes += int64(len(cached.body))

			return
		}

		recorder := httptest.NewRecorder()
		backend.ServeHTTP(
			gitCountingWriter{ResponseWriter: recorder, bytes: &fixture.gitBytes},
			request,
		)

		if fixture.cachedResponses == nil {
			fixture.cachedResponses = make(map[string]cachedGitResponse)
		}

		cached := cachedGitResponse{
			status:  recorder.Code,
			headers: recorder.Header().Clone(),
			body:    slices.Clone(recorder.Body.Bytes()),
		}
		fixture.cachedResponses[cacheKey] = cached

		for key, values := range cached.headers {
			writer.Header()[key] = slices.Clone(values)
		}

		writer.WriteHeader(cached.status)
		_, _ = writer.Write(cached.body)

		return
	}

	backend.ServeHTTP(gitCountingWriter{ResponseWriter: writer, bytes: &fixture.gitBytes}, request)
}
