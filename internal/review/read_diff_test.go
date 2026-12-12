package review_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	udiff "github.com/aymanbagabas/go-udiff"
	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-git/v5/plumbing"
	gitcache "github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/filesystem"

	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/policytest"
	"goodkind.io/pr-review-agent/internal/review"
)

type manifestTestGitSource struct {
	storage *filesystem.Storage
	files   map[string]string
	head    plumbing.Hash
}

func newPureGoInspectionSource(t *testing.T) *manifestTestGitSource {
	t.Helper()

	store := filesystem.NewStorage(osfs.New(t.TempDir()), gitcache.NewObjectLRUDefault())
	if err := store.Init(); err != nil {
		t.Fatalf("init pure-Go git storage: %v", err)
	}

	return &manifestTestGitSource{
		storage: store,
		files:   make(map[string]string),
	}
}

func (source *manifestTestGitSource) commit(
	t *testing.T,
	updates map[string]string,
	message string,
	when time.Time,
) domain.HeadSHA {
	t.Helper()

	maps.Copy(source.files, updates)

	treeHash := storeInspectionGitTree(t, source.storage, source.files)

	var parents []plumbing.Hash
	if !source.head.IsZero() {
		parents = []plumbing.Hash{source.head}
	}

	sig := object.Signature{
		Name:  "Inspection Fixture",
		Email: "inspection@example.test",
		When:  when,
	}
	commit := &object.Commit{
		Author:       sig,
		Committer:    sig,
		Message:      message,
		TreeHash:     treeHash,
		ParentHashes: parents,
	}

	encoded := source.storage.NewEncodedObject()
	if err := commit.Encode(encoded); err != nil {
		t.Fatalf("encode commit %q: %v", message, err)
	}

	hash, err := source.storage.SetEncodedObject(encoded)
	if err != nil {
		t.Fatalf("store commit %q: %v", message, err)
	}

	source.head = hash

	return domain.HeadSHA(hash.String())
}

func storeInspectionGitTree(
	t *testing.T,
	store *filesystem.Storage,
	files map[string]string,
) plumbing.Hash {
	t.Helper()

	type treeNode struct {
		blobs map[string][]byte
		dirs  map[string]*treeNode
	}

	root := &treeNode{
		blobs: make(map[string][]byte),
		dirs:  make(map[string]*treeNode),
	}

	for filePath, content := range files {
		parts := strings.Split(filePath, "/")
		current := root

		for _, segment := range parts[:len(parts)-1] {
			child := current.dirs[segment]
			if child == nil {
				child = &treeNode{
					blobs: make(map[string][]byte),
					dirs:  make(map[string]*treeNode),
				}
				current.dirs[segment] = child
			}

			current = child
		}

		current.blobs[parts[len(parts)-1]] = []byte(content)
	}

	var writeNode func(node *treeNode) plumbing.Hash
	writeNode = func(node *treeNode) plumbing.Hash {
		entries := make([]object.TreeEntry, 0, len(node.blobs)+len(node.dirs))

		for name, content := range node.blobs {
			blobObj := store.NewEncodedObject()
			blobObj.SetType(plumbing.BlobObject)
			blobObj.SetSize(int64(len(content)))

			writer, err := blobObj.Writer()
			if err != nil {
				t.Fatalf("open blob writer for %s: %v", name, err)
			}

			if _, err := writer.Write(content); err != nil {
				t.Fatalf("write blob %s: %v", name, err)
			}

			if err := writer.Close(); err != nil {
				t.Fatalf("close blob %s: %v", name, err)
			}

			blobHash, err := store.SetEncodedObject(blobObj)
			if err != nil {
				t.Fatalf("store blob %s: %v", name, err)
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

		for name, child := range node.dirs {
			entries = append(
				entries,
				object.TreeEntry{
					Name: name,
					Mode: filemode.Dir,
					Hash: writeNode(child),
				},
			)
		}

		slices.SortFunc(
			entries,
			func(left object.TreeEntry, right object.TreeEntry) int {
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

		hash, err := store.SetEncodedObject(encoded)
		if err != nil {
			t.Fatalf("store tree: %v", err)
		}

		return hash
	}

	return writeNode(root)
}

func (source *manifestTestGitSource) CompareTrees(
	ctx context.Context,
	_ int64,
	_ domain.Repository,
	base domain.HeadSHA,
	head domain.HeadSHA,
) (githubapp.Comparison, error) {
	baseCommit, err := object.GetCommit(source.storage, plumbing.NewHash(string(base)))
	if err != nil {
		return githubapp.Comparison{}, err
	}

	headCommit, err := object.GetCommit(source.storage, plumbing.NewHash(string(head)))
	if err != nil {
		return githubapp.Comparison{}, err
	}

	bases, err := baseCommit.MergeBase(headCommit)
	if err != nil || len(bases) == 0 {
		return githubapp.Comparison{}, errors.New("merge base unavailable")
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
		previous, readErr := readTreeEntryContent(change.From)
		if readErr != nil {
			return githubapp.Comparison{}, readErr
		}

		current, readErr := readTreeEntryContent(change.To)
		if readErr != nil {
			return githubapp.Comparison{}, readErr
		}

		patch, patchErr := udiff.ToUnified(
			"base",
			"head",
			previous,
			udiff.Lines(previous, current),
			udiff.DefaultContextLines,
		)
		if patchErr != nil {
			return githubapp.Comparison{}, patchErr
		}

		file := githubapp.ChangedFile{
			Path:         change.To.Name,
			Status:       "modified",
			Patch:        patch,
			PatchPresent: true,
		}
		if change.From.Name == "" {
			file.Status = "added"
		} else if change.To.Name == "" {
			file.Status = "removed"
			file.Path = change.From.Name
		}

		files = append(files, file)
	}

	return githubapp.Comparison{
		MergeBase: domain.HeadSHA(bases[0].Hash.String()),
		Files:     files,
	}, nil
}

func readTreeEntryContent(entry object.ChangeEntry) (string, error) {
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

func (source *manifestTestGitSource) ListLocalCommits(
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
	current, err := object.GetCommit(source.storage, plumbing.NewHash(string(head)))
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

		current, err = object.GetCommit(source.storage, current.ParentHashes[0])
		if err != nil {
			return nil, err
		}
	}

	return commits, nil
}

func (source *manifestTestGitSource) ReadFileAtRef(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	filePath string,
	ref domain.HeadSHA,
) (githubapp.FileContent, error) {
	commit, err := object.GetCommit(source.storage, plumbing.NewHash(string(ref)))
	if err != nil {
		return githubapp.FileContent{}, err
	}

	tree, err := commit.Tree()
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

	return githubapp.FileContent{Data: data}, nil
}

func (source *manifestTestGitSource) SearchRepository(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	query string,
) ([]string, error) {
	commit, err := object.GetCommit(source.storage, source.head)
	if err != nil {
		return nil, err
	}

	tree, err := commit.Tree()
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

func TestInspectorReadDiffAndBaseReadFile(t *testing.T) {
	source := newPureGoInspectionSource(t)
	baseTime := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)

	baseService := strings.Join(
		[]string{
			"package svc",
			"",
			"func Alpha() string {",
			"\treturn \"alpha-base\"",
			"}",
			"",
			"func filler1() {}",
			"func filler2() {}",
			"func filler3() {}",
			"func filler4() {}",
			"func filler5() {}",
			"func filler6() {}",
			"func filler7() {}",
			"func filler8() {}",
			"",
			"func Beta() string {",
			"\treturn \"beta-base\"",
			"}",
			"",
		},
		"\n",
	)

	baseSHA := source.commit(
		t,
		map[string]string{
			"service.go": baseService,
			"helper.go":  "package svc\n\nfunc Helper() string { return \"unchanged\" }\n",
		},
		"Base service files",
		baseTime,
	)

	headService := strings.Replace(baseService, `"alpha-base"`, `"alpha-head"`, 1)
	headService = strings.Replace(headService, `"beta-base"`, `"beta-head"`, 1)

	headSHA := source.commit(
		t,
		map[string]string{
			"service.go":     headService,
			"new_feature.go": "package svc\n\nfunc Feature() string {\n\treturn \"feature-head\"\n}\n",
		},
		"Update Alpha and Beta and add Feature",
		baseTime.Add(time.Minute),
	)

	policy := policytest.Load(t)
	ref := domain.PullRequestRef{
		InstallationID: 77,
		Repository:     domain.Repository{Owner: "owner", Name: "svc"},
		Number:         12,
		Head:           headSHA,
	}
	pullRequest := githubapp.PullRequest{
		Number:      12,
		Base:        baseSHA,
		Head:        headSHA,
		Title:       "Update service methods",
		Body:        "Updates Alpha and Beta and adds Feature.",
		CommitCount: 1,
	}

	manifest, err := diff.BuildManifest(t.Context(), source, ref, pullRequest, "", policy)
	if err != nil {
		t.Fatalf("BuildManifest failed: %v", err)
	}

	inspector, err := review.NewManifestInspector(source, ref, manifest, policy, 64*1024, 10)
	if err != nil {
		t.Fatalf("NewManifestInspector failed: %v", err)
	}

	// Read hunk 2 of service.go and verify formatted hunk + changed source rows.
	hunk2Output, err := inspector.Inspect(
		t.Context(),
		review.InspectionRequest{
			Operation: review.InspectionReadDiff,
			Target:    "service.go",
			HunkIndex: 2,
			Reason:    "Inspect the second hunk modifying Beta",
		},
	)
	if err != nil {
		t.Fatalf("read_diff hunk 2 failed: %v", err)
	}

	if !strings.Contains(hunk2Output, "+\treturn \"beta-head\"") ||
		strings.Contains(hunk2Output, "alpha-head") {
		t.Fatalf("hunk 2 output unexpected:\n%s", hunk2Output)
	}

	_, anchorsSection, hasAnchors := strings.Cut(hunk2Output, "Changed source rows:\n")
	if !hasAnchors {
		t.Fatalf("hunk 2 output missing Changed source rows section:\n%s", hunk2Output)
	}

	var rows []diff.ChangedSourceRow
	if err := json.Unmarshal([]byte(strings.TrimSpace(anchorsSection)), &rows); err != nil {
		t.Fatalf("decode changed source rows: %v", err)
	}

	if len(rows) != 1 || rows[0].Path != "service.go" || rows[0].RightLine != 17 ||
		rows[0].Text != "\treturn \"beta-head\"" {
		t.Fatalf("decoded rows = %+v, want Beta edit at line 17", rows)
	}

	// Read new_feature.go diff and verify InspectedDiffPaths is deterministic and sorted.
	_, err = inspector.Inspect(
		t.Context(),
		review.InspectionRequest{
			Operation: review.InspectionReadDiff,
			Target:    "new_feature.go",
			Reason:    "Inspect newly added Feature implementation",
		},
	)
	if err != nil {
		t.Fatalf("read_diff new_feature.go failed: %v", err)
	}

	// Repeat read_diff on service.go to verify deduplication.
	_, err = inspector.Inspect(
		t.Context(),
		review.InspectionRequest{
			Operation: review.InspectionReadDiff,
			Target:    "service.go",
			HunkIndex: 1,
			Reason:    "Inspect first hunk modifying Alpha",
		},
	)
	if err != nil {
		t.Fatalf("read_diff hunk 1 failed: %v", err)
	}

	wantPaths := []string{"new_feature.go", "service.go"}
	if got := inspector.InspectedDiffPaths(); !slices.Equal(got, wantPaths) {
		t.Fatalf("InspectedDiffPaths() = %v, want %v", got, wantPaths)
	}

	// Verify read_diff rejects files outside the manifest.
	_, err = inspector.Inspect(
		t.Context(),
		review.InspectionRequest{
			Operation: review.InspectionReadDiff,
			Target:    "helper.go",
			Reason:    "Check unchanged file rejection",
		},
	)
	if err == nil {
		t.Fatal("read_diff unexpectedly succeeded for unchanged file helper.go")
	}

	// Verify read_file with ref="base" returns merge_base content.
	baseOutput, err := inspector.Inspect(
		t.Context(),
		review.InspectionRequest{
			Operation: review.InspectionReadFile,
			Target:    "service.go",
			Ref:       "base",
			StartLine: 1,
			EndLine:   6,
			Reason:    "Compare Alpha implementation against merge base",
		},
	)
	if err != nil {
		t.Fatalf("read_file base failed: %v", err)
	}

	if !strings.Contains(baseOutput, "Base: "+string(baseSHA)) ||
		!strings.Contains(baseOutput, `"alpha-base"`) ||
		strings.Contains(baseOutput, `"alpha-head"`) {
		t.Fatalf("base read_file output unexpected:\n%s", baseOutput)
	}

	// Verify read_file with ref="head" returns head content.
	headOutput, err := inspector.Inspect(
		t.Context(),
		review.InspectionRequest{
			Operation: review.InspectionReadFile,
			Target:    "service.go",
			Ref:       "head",
			StartLine: 1,
			EndLine:   6,
			Reason:    "Read Alpha implementation at head",
		},
	)
	if err != nil {
		t.Fatalf("read_file head failed: %v", err)
	}

	if !strings.Contains(headOutput, "Head: "+string(headSHA)) ||
		!strings.Contains(headOutput, `"alpha-head"`) {
		t.Fatalf("head read_file output unexpected:\n%s", headOutput)
	}

	// Verify read_file at base for a newly added file reports not_found.
	missingBaseOutput, err := inspector.Inspect(
		t.Context(),
		review.InspectionRequest{
			Operation: review.InspectionReadFile,
			Target:    "new_feature.go",
			Ref:       "base",
			Reason:    "Confirm new_feature.go did not exist at merge base",
		},
	)
	if err != nil {
		t.Fatalf("read_file missing base file failed: %v", err)
	}

	if !strings.Contains(missingBaseOutput, `"status":"not_found"`) ||
		!strings.Contains(missingBaseOutput, `"ref":"base"`) {
		t.Fatalf("expected not_found JSON with ref=base, got: %s", missingBaseOutput)
	}

	// Verify search_repository prioritizes changed pull request files from manifest.Files.
	searchOutput, err := inspector.Inspect(
		t.Context(),
		review.InspectionRequest{
			Operation: review.InspectionSearchRepository,
			Target:    "",
			Query:     "package svc",
			Reason:    "Confirm manifest search prioritizes changed pull request files",
		},
	)
	if err != nil {
		t.Fatalf("search_repository failed: %v", err)
	}

	featurePos := strings.Index(searchOutput, "Verified repository match: new_feature.go")
	helperPos := strings.Index(searchOutput, "Verified repository match: helper.go")
	if featurePos < 0 || helperPos < 0 || featurePos > helperPos {
		t.Fatalf(
			"expected changed file new_feature.go before unchanged helper.go:\n%s",
			searchOutput,
		)
	}

	// Verify request validation rejects invalid ref and mismatched hunk_index.
	invalidRef := review.InspectionRequest{
		Operation: review.InspectionReadFile,
		Target:    "service.go",
		Ref:       "origin/main",
		Reason:    "Check invalid ref rejection",
	}
	if err := invalidRef.Validate(); err == nil {
		t.Fatal("expected Validate() to reject invalid ref")
	}

	invalidHunk := review.InspectionRequest{
		Operation: review.InspectionReadFile,
		Target:    "service.go",
		HunkIndex: 1,
		Reason:    "Check hunk_index rejected on read_file",
	}
	if err := invalidHunk.Validate(); err == nil {
		t.Fatal("expected Validate() to reject hunk_index on read_file")
	}
}
