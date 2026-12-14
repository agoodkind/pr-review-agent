// Package testgit serves temporary Git repositories through real smart HTTP.
package testgit

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/cgi" // #nosec G504 -- Go removes the Proxy header before creating CGI variables.
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-git/v5/plumbing"
	gitcache "github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

// Command runs Git against a temporary fixture repository.
//
// Command fixes the author and commit time for repeatable commit identifiers.
//
// Example:
//
//	status := Command(t, directory, "status", "--short")
//	fmt.Println(status)
func Command(t *testing.T, directory string, arguments ...string) string {
	t.Helper()
	slog.Debug("Run temporary repository Git command")

	command := exec.CommandContext(t.Context(), "git", arguments...)
	command.Dir = directory

	command.Env = append(
		os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=Fixture",
		"GIT_AUTHOR_EMAIL=fixture@example.test",
		"GIT_COMMITTER_NAME=Fixture",
		"GIT_COMMITTER_EMAIL=fixture@example.test",
		"GIT_AUTHOR_DATE=2026-01-01T00:00:00Z",
		"GIT_COMMITTER_DATE=2026-01-01T00:00:00Z",
	)

	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s: %v", arguments, output, err)
	}

	return strings.TrimSpace(string(output))
}

// New creates a private repository without hooks or external configuration.
//
// The test cleanup removes the repository after the test finishes.
//
// Example:
//
//	directory := New(t)
//	fmt.Println(directory)
func New(t *testing.T) string {
	t.Helper()
	slog.Debug("Create temporary fixture Git repository")

	directory := t.TempDir()
	gitDir := filepath.Join(directory, ".git")

	store := filesystem.NewStorage(osfs.New(gitDir), gitcache.NewObjectLRUDefault())
	if err := store.Init(); err != nil {
		t.Fatalf("init git storage: %v", err)
	}

	headRef := plumbing.NewSymbolicReference(
		plumbing.HEAD,
		plumbing.ReferenceName("refs/heads/main"),
	)
	if err := store.SetReference(headRef); err != nil {
		t.Fatalf("set HEAD: %v", err)
	}

	repoConfig := strings.Join(
		[]string{
			"[core]",
			"\trepositoryformatversion = 0",
			"\tfilemode = true",
			"\tbare = false",
			"\thooksPath = /dev/null",
			"[commit]",
			"\tgpgsign = false",
			"[uploadpack]",
			"\tallowAnySHA1InWant = true",
			"",
		},
		"\n",
	)
	if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte(repoConfig), 0o600); err != nil {
		t.Fatalf("write git config: %v", err)
	}

	return directory
}

var fixtureCommitTime = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// Commit saves the complete file and gitlink trees and returns the actual SHA.
//
// Commit replaces the previous tree and accepts an empty tree.
//
// Example:
//
//	head := Commit(t, directory, "Add source", files, gitlinks)
//	fmt.Println(head)
func Commit(t *testing.T, directory, subject string, files, gitlinks map[string]string) string {
	t.Helper()
	slog.Debug("Create temporary repository Git commit", "subject", subject)

	gitDir := filepath.Join(directory, ".git")
	store := filesystem.NewStorage(osfs.New(gitDir), gitcache.NewObjectLRUDefault())

	treeHash := storeFixtureTree(t, store, files, gitlinks)

	headRef, err := store.Reference(plumbing.HEAD)
	if err != nil {
		t.Fatalf("read HEAD: %v", err)
	}

	targetRef := headRef.Target()
	if headRef.Type() != plumbing.SymbolicReference {
		targetRef = plumbing.ReferenceName("refs/heads/main")
	}

	var parents []plumbing.Hash
	if existing, refErr := store.Reference(targetRef); refErr == nil && !existing.Hash().IsZero() {
		parents = []plumbing.Hash{existing.Hash()}
	}

	sig := object.Signature{
		Name:  "Fixture",
		Email: "fixture@example.test",
		When:  fixtureCommitTime,
	}
	commit := &object.Commit{
		Author:       sig,
		Committer:    sig,
		Message:      subject + "\n",
		TreeHash:     treeHash,
		ParentHashes: parents,
	}

	encoded := store.NewEncodedObject()
	if err := commit.Encode(encoded); err != nil {
		t.Fatalf("encode commit: %v", err)
	}

	commitHash, err := store.SetEncodedObject(encoded)
	if err != nil {
		t.Fatalf("store commit: %v", err)
	}

	if err := store.SetReference(plumbing.NewHashReference(targetRef, commitHash)); err != nil {
		t.Fatalf("update ref %s: %v", targetRef, err)
	}

	return commitHash.String()
}

type fixtureTreeNode struct {
	blobs    map[string]string
	gitlinks map[string]plumbing.Hash
	dirs     map[string]*fixtureTreeNode
}

func newFixtureTreeNode() *fixtureTreeNode {
	return &fixtureTreeNode{
		blobs:    make(map[string]string),
		gitlinks: make(map[string]plumbing.Hash),
		dirs:     make(map[string]*fixtureTreeNode),
	}
}

func insertFixtureParent(root *fixtureTreeNode, filePath string) (*fixtureTreeNode, string) {
	parts := strings.Split(filePath, "/")
	current := root

	for _, segment := range parts[:len(parts)-1] {
		child := current.dirs[segment]
		if child == nil {
			child = newFixtureTreeNode()
			current.dirs[segment] = child
		}

		current = child
	}

	return current, parts[len(parts)-1]
}

func storeFixtureBlob(t *testing.T, store *filesystem.Storage, name, content string) plumbing.Hash {
	t.Helper()

	blobObj := store.NewEncodedObject()
	blobObj.SetType(plumbing.BlobObject)
	blobObj.SetSize(int64(len(content)))

	writer, err := blobObj.Writer()
	if err != nil {
		t.Fatalf("open blob writer for %s: %v", name, err)
	}

	if _, err := writer.Write([]byte(content)); err != nil {
		t.Fatalf("write blob %s: %v", name, err)
	}

	if err := writer.Close(); err != nil {
		t.Fatalf("close blob %s: %v", name, err)
	}

	blobHash, err := store.SetEncodedObject(blobObj)
	if err != nil {
		t.Fatalf("store blob %s: %v", name, err)
	}

	return blobHash
}

func writeFixtureTreeNode(
	t *testing.T,
	store *filesystem.Storage,
	node *fixtureTreeNode,
) plumbing.Hash {
	t.Helper()

	entries := make([]object.TreeEntry, 0, len(node.blobs)+len(node.gitlinks)+len(node.dirs))

	for name, content := range node.blobs {
		entries = append(
			entries,
			object.TreeEntry{
				Name: name,
				Mode: filemode.Regular,
				Hash: storeFixtureBlob(t, store, name, content),
			},
		)
	}

	for name, hash := range node.gitlinks {
		entries = append(
			entries,
			object.TreeEntry{
				Name: name,
				Mode: filemode.Submodule,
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
				Hash: writeFixtureTreeNode(t, store, child),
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

	tree := &object.Tree{Entries: entries}
	encoded := store.NewEncodedObject()
	if err := tree.Encode(encoded); err != nil {
		t.Fatalf("encode tree: %v", err)
	}

	treeHash, err := store.SetEncodedObject(encoded)
	if err != nil {
		t.Fatalf("store tree: %v", err)
	}

	return treeHash
}

func storeFixtureTree(
	t *testing.T,
	store *filesystem.Storage,
	files map[string]string,
	gitlinks map[string]string,
) plumbing.Hash {
	t.Helper()

	root := newFixtureTreeNode()

	for name, content := range files {
		parent, base := insertFixtureParent(root, name)
		parent.blobs[base] = content
	}

	for name, hash := range gitlinks {
		parent, base := insertFixtureParent(root, name)
		parent.gitlinks[base] = plumbing.NewHash(hash)
	}

	return writeFixtureTreeNode(t, store, root)
}

// Handler uses the installed Git server only inside test fixtures.
//
// Handler serves the supplied repository through native Git smart HTTP.
//
// Example:
//
//	gitHandler := Handler(t, directory)
//	server := httptest.NewServer(gitHandler)
//	defer server.Close()
func Handler(t *testing.T, directory string) http.Handler {
	t.Helper()

	configPath := filepath.Join(directory, ".git", "config")
	if data, err := os.ReadFile(configPath); err != nil ||
		!strings.Contains(string(data), "allowAnySHA1InWant") {
		Command(t, directory, "config", "uploadpack.allowAnySHA1InWant", "true")
	}

	gitBinary, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}

	backend := &cgi.Handler{
		Path: gitBinary,
		Args: []string{"http-backend"},
		Env: []string{
			"GIT_PROJECT_ROOT=" + filepath.Dir(directory),
			"GIT_HTTP_EXPORT_ALL=1",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
		},
	}

	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, suffix, found := strings.Cut(request.URL.Path, ".git/")
		if !found {
			http.Error(writer, "Git fixture path is invalid", http.StatusNotFound)

			return
		}

		rewritten := request.Clone(request.Context())
		address := *request.URL
		address.Path = "/" + filepath.Base(directory) + "/" + suffix
		rewritten.URL = &address
		backend.ServeHTTP(writer, rewritten)
	})
}

type fixtureTransport struct {
	target    *url.URL
	transport http.RoundTripper
}

func (transport fixtureTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	rewritten := request.Clone(request.Context())
	address := *request.URL
	address.Scheme, address.Host = transport.target.Scheme, transport.target.Host
	rewritten.URL, rewritten.Host = &address, address.Host

	response, err := transport.transport.RoundTrip(rewritten)
	if response != nil {
		response.Request = request
	}

	if err != nil {
		slog.Warn("Request temporary Git server failed", "err", err)

		return nil, fmt.Errorf("request temporary Git server: %w", err)
	}

	return response, nil
}

// Client directs Git HTTPS requests to the local test server.
//
// Client preserves the original response request for Git authentication checks.
//
// Example:
//
//	httpClient := Client(t, server)
//	response, err := httpClient.Get("https://github.com/owner/repo.git/info/refs")
//	if err != nil {
//		t.Fatal(err)
//	}
//	_ = response.Body.Close()
func Client(t *testing.T, server *httptest.Server) *http.Client {
	t.Helper()

	address, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}

	return &http.Client{
		Transport: fixtureTransport{target: address, transport: server.Client().Transport},
	}
}
