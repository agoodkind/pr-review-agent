package githubapp_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-git/v5/plumbing"
	gitcache "github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/storage/filesystem"

	"goodkind.io/pr-review-agent/internal/config"
	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/testgit"
)

const (
	gitHistoryUnknownRevision = "ffffffffffffffffffffffffffffffffffffffff"
	gitHistoryAddedPath       = "intermediate.txt"
	gitHistoryCrisscrossPath  = "crisscross.txt"
)

func openGitFixtureReview(
	t *testing.T,
	fixture *gitFixture,
) (context.Context, githubapp.PullRequest, domain.PullRequestRef) {
	t.Helper()

	ctx, closeSnapshot, err := fixture.client.OpenRepositorySnapshot(
		t.Context(),
		77,
		fixture.repo,
		fixture.head,
	)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = closeSnapshot() })

	pullRequest, err := fixture.client.GetPullRequest(ctx, 77, fixture.repo, 7)
	if err != nil {
		t.Fatal(err)
	}

	ref := domain.PullRequestRef{
		InstallationID: 77,
		Repository:     fixture.repo,
		Number:         7,
		Head:           fixture.head,
	}

	return ctx, pullRequest, ref
}

// TestGitIncrementalReviewRecoversUnavailableHistory verifies full collection
// without requesting an unknown previous commit.
func TestGitIncrementalReviewRecoversUnavailableHistory(t *testing.T) {
	fixture := newGitFixture(t)
	ctx, pullRequest, ref := openGitFixtureReview(t, fixture)
	previous := domain.HeadSHA(gitHistoryUnknownRevision)

	_, err := fixture.client.CompareIncremental(
		ctx,
		ref.InstallationID,
		ref.Repository,
		previous,
		pullRequest,
	)

	unavailable, matches := errors.AsType[*githubapp.IncrementalHistoryUnavailableError](err)
	if !matches || unavailable.Revision != previous {
		t.Fatalf("unavailable history condition = %v", err)
	}

	input, err := diff.NewCollector(fixture.client).CollectRange(ctx, ref, pullRequest, previous)
	if err != nil {
		t.Fatal(err)
	}

	assertGitCollectedFiles(t, input)
	fixture.mutex.Lock()
	defer fixture.mutex.Unlock()

	if slices.Contains(fixture.wants, plumbing.NewHash(gitHistoryUnknownRevision)) {
		t.Fatal("The current review requested an unknown previous SHA")
	}

	if fixture.contentRequests != 0 || fixture.metadataRequests != 1 {
		t.Fatalf(
			"content API requests=%d, metadata requests=%d",
			fixture.contentRequests,
			fixture.metadataRequests,
		)
	}

	t.Log(
		"The collector completed the full current PR with zero content API requests and zero wants for the unknown SHA",
	)
}

// TestGitIncrementalReviewUsesReachableColdHistory verifies that a cold cache
// still supplies the ordinary incremental review.
func TestGitIncrementalReviewUsesReachableColdHistory(t *testing.T) {
	fixture := newGitFixture(t)
	previous := fixture.head
	writeGitFixtureFile(t, fixture.directory, gitHistoryAddedPath, "intermediate change\n")
	gitCommand(t, fixture.directory, "add", gitHistoryAddedPath)
	gitCommand(t, fixture.directory, "commit", "-m", "Add an intermediate change")
	writeGitFixtureFile(
		t,
		fixture.directory,
		gitFixtureSourcePath,
		"package fixture\nvar Value = 3\n",
	)
	gitCommand(t, fixture.directory, "add", gitFixtureSourcePath)
	gitCommand(t, fixture.directory, "commit", "-m", "Update the current source")
	fixture.head = domain.HeadSHA(gitCommand(t, fixture.directory, "rev-parse", "HEAD"))
	ctx, pullRequest, ref := openGitFixtureReview(t, fixture)

	input, err := diff.NewCollector(fixture.client).CollectRange(ctx, ref, pullRequest, previous)
	if err != nil {
		t.Fatal(err)
	}

	paths := make([]string, 0, len(input.Files))
	for _, file := range input.Files {
		paths = append(paths, file.Path)
	}

	if !slices.Equal(paths, []string{gitHistoryAddedPath, gitFixtureSourcePath}) ||
		input.MergeBase != previous {
		t.Fatalf(
			"incremental paths=%v, merge base=%s, previous=%s",
			paths,
			input.MergeBase,
			previous,
		)
	}

	fixture.mutex.Lock()
	defer fixture.mutex.Unlock()

	if fixture.contentRequests != 0 || fixture.metadataRequests != 1 {
		t.Fatalf(
			"content API requests=%d, metadata requests=%d",
			fixture.contentRequests,
			fixture.metadataRequests,
		)
	}

	t.Log("The cold cache retained the reachable previous SHA and reviewed only the two new paths")
}

// TestGitIncrementalReviewPreservesAcquisitionFailures verifies that current
// Git authorization and transport failures cannot trigger history recovery.
func TestGitIncrementalReviewPreservesAcquisitionFailures(t *testing.T) {
	statuses := []int{
		http.StatusUnauthorized,
		http.StatusForbidden,
		http.StatusTooManyRequests,
		http.StatusServiceUnavailable,
	}
	for _, status := range statuses {
		t.Run(
			http.StatusText(status),
			func(t *testing.T) {
				fixture := newGitFixture(t)
				fixture.gitStatus = status
				ctx, pullRequest, ref := openGitFixtureReview(t, fixture)
				_, err := diff.NewCollector(fixture.client).CollectRange(
					ctx,
					ref,
					pullRequest,
					domain.HeadSHA(gitHistoryUnknownRevision),
				)

				_, unavailable := errors.AsType[*githubapp.IncrementalHistoryUnavailableError](err)
				if err == nil || unavailable {
					t.Fatalf("current Git status %d returned %v", status, err)
				}
			},
		)
	}
}

// TestGitIncrementalReviewPreservesCancellation verifies cancellation before
// the current legitimate history can load.
func TestGitIncrementalReviewPreservesCancellation(t *testing.T) {
	fixture := newGitFixture(t)
	ctx, pullRequest, ref := openGitFixtureReview(t, fixture)
	canceled, cancel := context.WithCancel(ctx)
	cancel()

	_, err := diff.NewCollector(fixture.client).CollectRange(
		canceled,
		ref,
		pullRequest,
		domain.HeadSHA(gitHistoryUnknownRevision),
	)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("incremental cancellation = %v", err)
	}
}

// TestGitComparisonAcceptsCrisscrossMergeBases verifies deterministic selection
// from native Git's valid best-base set and consistent review anchors.
func TestGitComparisonAcceptsCrisscrossMergeBases(t *testing.T) {
	fixture := newGitFixture(t)
	leftTree := gitCommand(t, fixture.directory, "rev-parse", string(fixture.base)+"^{tree}")
	left := gitCommand(
		t,
		fixture.directory,
		"commit-tree",
		leftTree,
		"-p",
		string(fixture.base),
		"-p",
		string(fixture.head),
		"-m",
		"Merge both branches on the left",
	)
	writeGitFixtureFile(
		t,
		fixture.directory,
		gitHistoryCrisscrossPath,
		"review this added source\n",
	)
	gitCommand(t, fixture.directory, "add", gitHistoryCrisscrossPath)
	rightTree := gitCommand(t, fixture.directory, "write-tree")
	right := gitCommand(
		t,
		fixture.directory,
		"commit-tree",
		rightTree,
		"-p",
		string(fixture.head),
		"-p",
		string(fixture.base),
		"-m",
		"Merge both branches on the right",
	)
	gitCommand(t, fixture.directory, "update-ref", "refs/heads/crisscross-left", left)
	gitCommand(t, fixture.directory, "update-ref", "refs/heads/crisscross-right", right)

	bestBases := strings.Fields(
		gitCommand(t, fixture.directory, "merge-base", "--all", left, right),
	)
	if len(bestBases) != 2 {
		t.Fatalf("native Git best bases = %v", bestBases)
	}

	fixture.base, fixture.head = domain.HeadSHA(left), domain.HeadSHA(right)
	ctx, pullRequest, ref := openGitFixtureReview(t, fixture)

	comparison, err := fixture.client.Compare(
		ctx,
		ref.InstallationID,
		ref.Repository,
		fixture.base,
		fixture.head,
	)
	if err != nil || !slices.Contains(bestBases, string(comparison.MergeBase)) {
		t.Fatalf("selected base=%s, native bases=%v: %v", comparison.MergeBase, bestBases, err)
	}

	previous, err := fixture.client.GetFile(
		ctx,
		ref.InstallationID,
		ref.Repository,
		gitFixtureSourcePath,
		comparison.MergeBase,
	)
	if err != nil {
		t.Fatal(err)
	}

	expected := gitCommand(
		t,
		fixture.directory,
		"show",
		string(comparison.MergeBase)+":"+gitFixtureSourcePath,
	)
	if strings.TrimSpace(string(previous)) != expected {
		t.Fatal("The selected merge base did not supply the old file bytes")
	}

	input, err := diff.NewCollector(fixture.client).Collect(ctx, ref, pullRequest)
	if err != nil {
		t.Fatal(err)
	}

	assertCrisscrossAddedAnchor(t, input)

	repeated, err := fixture.client.Compare(
		ctx,
		ref.InstallationID,
		ref.Repository,
		fixture.base,
		fixture.head,
	)
	if err != nil || repeated.MergeBase != comparison.MergeBase {
		t.Fatalf(
			"repeated base=%s, first base=%s: %v",
			repeated.MergeBase,
			comparison.MergeBase,
			err,
		)
	}

	fixture.mutex.Lock()
	defer fixture.mutex.Unlock()

	if fixture.contentRequests != 0 {
		t.Fatalf("crisscross content API requests=%d", fixture.contentRequests)
	}
}

func assertCrisscrossAddedAnchor(t *testing.T, input diff.ReviewInput) {
	t.Helper()

	for _, file := range input.Files {
		if file.Path != gitHistoryCrisscrossPath {
			continue
		}

		_, anchored := file.ChangedRightLines[1]
		if !anchored || !file.CoverageComplete ||
			file.CurrentContent != "review this added source\n" {
			t.Fatalf("crisscross source anchor = %+v", file)
		}

		return
	}

	t.Fatal("The crisscross review omitted its changed source")
}

type pureGoSmartHTTPFixture struct {
	storage    *filesystem.Storage
	client     *githubapp.Client
	repo       domain.Repository
	headRef    plumbing.Hash
	mu         sync.Mutex
	transfers  int
	wants      []plumbing.Hash
	restCalls  int
	servedSHAs map[plumbing.Hash]bool
}

func newPureGoSmartHTTPFixture(t *testing.T) *pureGoSmartHTTPFixture {
	t.Helper()

	store := filesystem.NewStorage(osfs.New(t.TempDir()), gitcache.NewObjectLRUDefault())
	if err := store.Init(); err != nil {
		t.Fatalf("init pure-Go git storage: %v", err)
	}

	fixture := &pureGoSmartHTTPFixture{
		storage:    store,
		repo:       domain.Repository{Owner: "owner", Name: "purego"},
		servedSHAs: make(map[plumbing.Hash]bool),
	}

	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			switch {
			case strings.HasPrefix(request.URL.Path, "/app/installations/"):
				writer.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(writer).Encode(map[string]string{
					gitFixtureTokenKey:     "fixture",
					gitFixtureExpiresAtKey: time.Now().Add(time.Hour).Format(time.RFC3339),
				})
			case strings.HasSuffix(request.URL.Path, "/info/refs"):
				fixture.serveInfoRefs(t, writer)
			case strings.HasSuffix(request.URL.Path, "/git-upload-pack"):
				fixture.serveUploadPack(t, writer, request)
			default:
				fixture.mu.Lock()
				fixture.restCalls++
				fixture.mu.Unlock()
				http.Error(
					writer,
					"unexpected REST request: "+request.URL.Path,
					http.StatusForbidden,
				)
			}
		}),
	)
	t.Cleanup(server.Close)

	address, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}

	var cfg config.Config

	cfg.GitHubAppID, cfg.GitHubPrivateKey, cfg.GitHubAPIBaseURL = 12345, testPrivateKey(t), address

	fixture.client = githubapp.NewClient(
		cfg,
		testgit.Client(t, server),
		time.Now,
		slog.New(slog.DiscardHandler),
	)
	t.Cleanup(func() {
		if closeErr := fixture.client.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})

	return fixture
}

func (fixture *pureGoSmartHTTPFixture) commit(
	t *testing.T,
	files map[string]string,
	parents []plumbing.Hash,
	message string,
	when time.Time,
) plumbing.Hash {
	t.Helper()

	treeHash := storePureGoTree(t, fixture.storage, files)
	sig := object.Signature{
		Name:  "PureGo Fixture",
		Email: "purego@example.test",
		When:  when,
	}
	commit := &object.Commit{
		Author:       sig,
		Committer:    sig,
		Message:      message,
		TreeHash:     treeHash,
		ParentHashes: parents,
	}

	encoded := fixture.storage.NewEncodedObject()
	if err := commit.Encode(encoded); err != nil {
		t.Fatalf("encode commit %q: %v", message, err)
	}

	hash, err := fixture.storage.SetEncodedObject(encoded)
	if err != nil {
		t.Fatalf("store commit %q: %v", message, err)
	}

	fixture.headRef = hash

	return hash
}

func storePureGoTree(
	t *testing.T,
	store *filesystem.Storage,
	files map[string]string,
) plumbing.Hash {
	t.Helper()

	entries := make([]object.TreeEntry, 0, len(files))

	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}

	slices.Sort(names)

	for _, name := range names {
		data := []byte(files[name])
		blobObj := store.NewEncodedObject()
		blobObj.SetType(plumbing.BlobObject)
		blobObj.SetSize(int64(len(data)))

		writer, err := blobObj.Writer()
		if err != nil {
			t.Fatalf("open blob writer: %v", err)
		}

		if _, err := writer.Write(data); err != nil {
			t.Fatalf("write blob: %v", err)
		}

		if err := writer.Close(); err != nil {
			t.Fatalf("close blob: %v", err)
		}

		blobHash, err := store.SetEncodedObject(blobObj)
		if err != nil {
			t.Fatalf("store blob: %v", err)
		}

		entries = append(
			entries,
			object.TreeEntry{
				Name: name,
				Mode: filemode.Regular,
				Hash: blobHash,
			},
		)
	}

	tree := &object.Tree{Entries: entries}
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

func (fixture *pureGoSmartHTTPFixture) serveInfoRefs(
	t *testing.T,
	writer http.ResponseWriter,
) {
	t.Helper()

	writer.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
	encoder := pktline.NewEncoder(writer)
	if err := encoder.Encodef("# service=git-upload-pack\n"); err != nil {
		t.Fatalf("encode service header: %v", err)
	}

	if err := encoder.Flush(); err != nil {
		t.Fatalf("flush service header: %v", err)
	}

	adv := packp.NewAdvRefs()
	_ = adv.Capabilities.Set(capability.Shallow)
	_ = adv.Capabilities.Set(capability.OFSDelta)
	_ = adv.Capabilities.Set(capability.NoProgress)

	head := fixture.headRef
	adv.Head = &head
	adv.References["refs/heads/main"] = head

	if err := adv.Encode(writer); err != nil {
		t.Fatalf("encode adv refs: %v", err)
	}
}

func (fixture *pureGoSmartHTTPFixture) serveUploadPack(
	t *testing.T,
	writer http.ResponseWriter,
	request *http.Request,
) {
	t.Helper()

	uploadReq := packp.NewUploadPackRequest()
	if err := uploadReq.Decode(request.Body); err != nil {
		http.Error(writer, "decode upload-pack request: "+err.Error(), http.StatusBadRequest)

		return
	}

	depth := 1
	if depthCommits, ok := uploadReq.Depth.(packp.DepthCommits); ok && int(depthCommits) > 0 {
		depth = int(depthCommits)
	}

	haves := make(map[plumbing.Hash]bool, len(uploadReq.Haves))
	for _, hash := range uploadReq.Haves {
		haves[hash] = true
	}

	type queueItem struct {
		hash  plumbing.Hash
		level int
	}

	queue := make([]queueItem, 0, len(uploadReq.Wants))
	for _, want := range uploadReq.Wants {
		queue = append(queue, queueItem{hash: want, level: 1})
	}

	includedCommits := make(map[plumbing.Hash]*object.Commit)
	shallows := make([]plumbing.Hash, 0)

	for len(queue) > 0 {
		item := queue[0]
		queue = queue[1:]

		if haves[item.hash] {
			continue
		}

		if _, seen := includedCommits[item.hash]; seen {
			continue
		}

		commit, err := object.GetCommit(fixture.storage, item.hash)
		if err != nil {
			http.Error(writer, "unknown commit: "+item.hash.String(), http.StatusBadRequest)

			return
		}

		includedCommits[item.hash] = commit

		if item.level >= depth {
			if len(commit.ParentHashes) > 0 {
				shallows = append(shallows, item.hash)
			}

			continue
		}

		for _, parent := range commit.ParentHashes {
			queue = append(queue, queueItem{hash: parent, level: item.level + 1})
		}
	}

	objectSet := make(map[plumbing.Hash]struct{})

	for hash, commit := range includedCommits {
		objectSet[hash] = struct{}{}

		tree, err := commit.Tree()
		if err != nil {
			t.Fatalf("load commit tree: %v", err)
		}

		collectTreeObjectHashes(t, tree, objectSet)
	}

	objectHashes := make([]plumbing.Hash, 0, len(objectSet))
	for hash := range objectSet {
		objectHashes = append(objectHashes, hash)
	}

	fixture.mu.Lock()
	fixture.transfers++
	fixture.wants = append(fixture.wants, uploadReq.Wants...)

	for hash := range includedCommits {
		fixture.servedSHAs[hash] = true
	}

	fixture.mu.Unlock()

	writer.Header().Set("Content-Type", "application/x-git-upload-pack-result")
	encoder := pktline.NewEncoder(writer)

	if uploadReq.Depth != nil {
		for _, shallowHash := range shallows {
			if err := encoder.Encodef("shallow %s\n", shallowHash.String()); err != nil {
				t.Fatalf("encode shallow line: %v", err)
			}
		}

		for _, prevShallow := range uploadReq.Shallows {
			commit, ok := includedCommits[prevShallow]
			if !ok || slices.Contains(shallows, prevShallow) {
				continue
			}

			if len(commit.ParentHashes) > 0 {
				if err := encoder.Encodef("unshallow %s\n", prevShallow.String()); err != nil {
					t.Fatalf("encode unshallow line: %v", err)
				}
			}
		}

		if err := encoder.Flush(); err != nil {
			t.Fatalf("flush shallow lines: %v", err)
		}
	}

	if err := encoder.EncodeString("NAK\n"); err != nil {
		t.Fatalf("encode NAK: %v", err)
	}

	packEncoder := packfile.NewEncoder(writer, fixture.storage, false)
	if _, err := packEncoder.Encode(objectHashes, 0); err != nil {
		t.Fatalf("encode packfile: %v", err)
	}
}

func collectTreeObjectHashes(
	t *testing.T,
	tree *object.Tree,
	hashes map[plumbing.Hash]struct{},
) {
	t.Helper()

	hashes[tree.Hash] = struct{}{}
	for _, entry := range tree.Entries {
		hashes[entry.Hash] = struct{}{}
		if entry.Mode == filemode.Dir {
			subTree, err := tree.Tree(entry.Name)
			if err != nil {
				t.Fatalf("load subtree %s: %v", entry.Name, err)
			}

			collectTreeObjectHashes(t, subTree, hashes)
		}
	}
}

func TestClientSnapshotDiffSourceLinear260Commits(t *testing.T) {
	fixture := newPureGoSmartHTTPFixture(t)
	baseTime := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)

	files := map[string]string{
		"main.go":   "package app\n\nfunc Version() int { return 0 }\n",
		"shared.go": "package app\n\nconst Shared = \"base\"\n",
	}
	baseHash := fixture.commit(t, files, nil, "Initial base commit", baseTime)

	currentHash := baseHash

	for index := 1; index <= 260; index++ {
		nextFiles := maps.Clone(files)
		nextFiles["main.go"] = fmt.Sprintf(
			"package app\n\nfunc Version() int { return %d }\n",
			index,
		)
		files = nextFiles
		currentHash = fixture.commit(
			t,
			files,
			[]plumbing.Hash{currentHash},
			fmt.Sprintf("Commit %03d", index),
			baseTime.Add(time.Duration(index)*time.Second),
		)
	}

	baseSHA := domain.HeadSHA(baseHash.String())
	headSHA := domain.HeadSHA(currentHash.String())

	ctx, closeSnapshot, err := fixture.client.OpenRepositorySnapshot(
		t.Context(),
		77,
		fixture.repo,
		headSHA,
	)
	if err != nil {
		t.Fatalf("OpenRepositorySnapshot: %v", err)
	}

	t.Cleanup(func() { _ = closeSnapshot() })

	comparison, err := fixture.client.CompareTrees(ctx, 77, fixture.repo, baseSHA, headSHA)
	if err != nil {
		t.Fatalf("CompareTrees: %v", err)
	}

	if comparison.MergeBase != baseSHA {
		t.Fatalf("MergeBase = %s, want %s", comparison.MergeBase, baseSHA)
	}

	if len(comparison.Files) != 1 || comparison.Files[0].Path != "main.go" {
		t.Fatalf("CompareTrees files = %+v, want [main.go]", comparison.Files)
	}

	baseContent, err := fixture.client.ReadFileAtRef(ctx, 77, fixture.repo, "main.go", baseSHA)
	if err != nil {
		t.Fatalf("ReadFileAtRef base: %v", err)
	}

	if !strings.Contains(string(baseContent.Data), "return 0") {
		t.Fatalf("base main.go = %q, want return 0", string(baseContent.Data))
	}

	headContent, err := fixture.client.ReadFileAtRef(ctx, 77, fixture.repo, "main.go", headSHA)
	if err != nil {
		t.Fatalf("ReadFileAtRef head: %v", err)
	}

	if !strings.Contains(string(headContent.Data), "return 260") {
		t.Fatalf("head main.go = %q, want return 260", string(headContent.Data))
	}

	commits, err := fixture.client.ListLocalCommits(ctx, 77, fixture.repo, baseSHA, headSHA, 500)
	if err != nil {
		t.Fatalf("ListLocalCommits(500): %v", err)
	}

	if len(commits) != 260 {
		t.Fatalf("len(commits) = %d, want 260", len(commits))
	}

	if commits[0].SHA != headSHA || commits[0].Message != "Commit 260" {
		t.Fatalf("newest commit = %+v, want Commit 260 (%s)", commits[0], headSHA)
	}

	if commits[259].Message != "Commit 001" {
		t.Fatalf("oldest PR commit = %+v, want Commit 001", commits[259])
	}

	bounded, err := fixture.client.ListLocalCommits(ctx, 77, fixture.repo, baseSHA, headSHA, 50)
	if err != nil {
		t.Fatalf("ListLocalCommits(50): %v", err)
	}

	if len(bounded) != 50 || bounded[0].Message != "Commit 260" ||
		bounded[49].Message != "Commit 211" {
		t.Fatalf(
			"bounded commits len=%d first=%+v last=%+v",
			len(bounded),
			bounded[0],
			bounded[len(bounded)-1],
		)
	}

	fixture.mu.Lock()
	restCalls := fixture.restCalls
	transfers := fixture.transfers
	fixture.mu.Unlock()

	if restCalls != 0 {
		t.Fatalf("unexpected REST calls = %d, want 0", restCalls)
	}

	if transfers > 20 {
		t.Fatalf("expected batched ancestry fetches, got %d transfers for 260 commits", transfers)
	}
}

func TestClientListLocalCommitsShallowMergeDoesNotLeakBase(t *testing.T) {
	fixture := newPureGoSmartHTTPFixture(t)
	baseTime := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)

	// Build 20 deep root commits behind branchPoint so we can assert they are never walked.
	deepHistory := make([]plumbing.Hash, 0, 20)
	var parent plumbing.Hash

	for index := 1; index <= 20; index++ {
		var parents []plumbing.Hash
		if !parent.IsZero() {
			parents = []plumbing.Hash{parent}
		}

		parent = fixture.commit(
			t,
			map[string]string{"base.txt": fmt.Sprintf("root-%02d\n", index)},
			parents,
			fmt.Sprintf("Root %02d", index),
			baseTime.Add(time.Duration(index)*time.Second),
		)
		deepHistory = append(deepHistory, parent)
	}

	branchPoint := fixture.commit(
		t,
		map[string]string{"base.txt": "branch-point\n", "feature.txt": "initial\n"},
		[]plumbing.Hash{parent},
		"Branch point B0",
		baseTime.Add(21*time.Second),
	)

	// Advance base branch by 25 commits past B0 (beyond initialAncestryDepth=16).
	baseCursor := branchPoint
	var mergedBaseCommit plumbing.Hash

	for index := 1; index <= 25; index++ {
		baseCursor = fixture.commit(
			t,
			map[string]string{
				"base.txt":    fmt.Sprintf("base-%02d\n", index),
				"feature.txt": "initial\n",
			},
			[]plumbing.Hash{baseCursor},
			fmt.Sprintf("Base commit B%02d", index),
			baseTime.Add(time.Duration(21+index)*time.Second),
		)
		if index == 20 {
			mergedBaseCommit = baseCursor
		}
	}

	baseTip := baseCursor

	// Build feature commits from B0, then merge newer base commit B20, then add C3.
	c1 := fixture.commit(
		t,
		map[string]string{"base.txt": "branch-point\n", "feature.txt": "c1\n"},
		[]plumbing.Hash{branchPoint},
		"PR commit C1",
		baseTime.Add(25*time.Second),
	)
	c2 := fixture.commit(
		t,
		map[string]string{"base.txt": "branch-point\n", "feature.txt": "c2\n"},
		[]plumbing.Hash{c1},
		"PR commit C2",
		baseTime.Add(30*time.Second),
	)
	mergeCommit := fixture.commit(
		t,
		map[string]string{"base.txt": "base-20\n", "feature.txt": "c2\n"},
		[]plumbing.Hash{c2, mergedBaseCommit},
		"Merge base B20 into feature",
		baseTime.Add(60*time.Second),
	)
	c3 := fixture.commit(
		t,
		map[string]string{"base.txt": "base-20\n", "feature.txt": "c3\n"},
		[]plumbing.Hash{mergeCommit},
		"PR commit C3",
		baseTime.Add(70*time.Second),
	)

	baseSHA := domain.HeadSHA(baseTip.String())
	headSHA := domain.HeadSHA(c3.String())
	mergeBaseSHA := domain.HeadSHA(mergedBaseCommit.String())

	ctx, closeSnapshot, err := fixture.client.OpenRepositorySnapshot(
		t.Context(),
		77,
		fixture.repo,
		headSHA,
	)
	if err != nil {
		t.Fatalf("OpenRepositorySnapshot: %v", err)
	}

	t.Cleanup(func() { _ = closeSnapshot() })

	// Warm only the shallow merge-base window first via CompareTrees.
	comparison, err := fixture.client.CompareTrees(ctx, 77, fixture.repo, baseSHA, headSHA)
	if err != nil {
		t.Fatalf("CompareTrees: %v", err)
	}

	if comparison.MergeBase != mergeBaseSHA {
		t.Fatalf("MergeBase = %s, want %s", comparison.MergeBase, mergeBaseSHA)
	}

	// Verify ReadFileAtRef at merge_base and head.
	mbContent, err := fixture.client.ReadFileAtRef(
		ctx,
		77,
		fixture.repo,
		"feature.txt",
		mergeBaseSHA,
	)
	if err != nil || string(mbContent.Data) != "initial\n" {
		t.Fatalf("ReadFileAtRef merge_base = %q: %v", mbContent.Data, err)
	}

	headContent, err := fixture.client.ReadFileAtRef(ctx, 77, fixture.repo, "feature.txt", headSHA)
	if err != nil || string(headContent.Data) != "c3\n" {
		t.Fatalf("ReadFileAtRef head = %q: %v", headContent.Data, err)
	}

	// Snapshot wants from CompareTrees so we verify ListLocalCommits itself
	// does not request deep base history behind B0.
	fixture.mu.Lock()
	wantsBeforeList := len(fixture.wants)
	fixture.mu.Unlock()

	// Walk local commits under shallow cache; must return ONLY [C3, Merge, C2, C1].
	commits, err := fixture.client.ListLocalCommits(ctx, 77, fixture.repo, baseSHA, headSHA, 500)
	if err != nil {
		t.Fatalf("ListLocalCommits: %v", err)
	}

	gotMessages := make([]string, 0, len(commits))
	for _, commit := range commits {
		gotMessages = append(gotMessages, commit.Message)
	}

	wantMessages := []string{
		"PR commit C3",
		"Merge base B20 into feature",
		"PR commit C2",
		"PR commit C1",
	}
	if !slices.Equal(gotMessages, wantMessages) {
		t.Fatalf("ListLocalCommits messages = %v, want %v", gotMessages, wantMessages)
	}

	// Assert ListLocalCommits never requested deep history behind B0 as a want.
	fixture.mu.Lock()
	listWants := slices.Clone(fixture.wants[wantsBeforeList:])
	restCalls := fixture.restCalls
	fixture.mu.Unlock()

	if restCalls != 0 {
		t.Fatalf("unexpected REST calls = %d, want 0", restCalls)
	}

	for _, deepHash := range deepHistory {
		if slices.Contains(listWants, deepHash) {
			t.Fatalf("ListLocalCommits unexpectedly walked past branch point to %s", deepHash)
		}
	}
}
