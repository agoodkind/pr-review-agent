package diff_test

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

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
)

type localGoGitSource struct {
	storage *filesystem.Storage
	files   map[string][]byte
	head    plumbing.Hash
}

func newPureGoGitSource(t *testing.T) *localGoGitSource {
	t.Helper()

	store := filesystem.NewStorage(osfs.New(t.TempDir()), gitcache.NewObjectLRUDefault())
	if err := store.Init(); err != nil {
		t.Fatalf("init pure-Go git storage: %v", err)
	}

	return &localGoGitSource{
		storage: store,
		files:   make(map[string][]byte),
	}
}

func (source *localGoGitSource) commit(
	t *testing.T,
	updates map[string][]byte,
	message string,
	when time.Time,
) domain.HeadSHA {
	t.Helper()

	maps.Copy(source.files, updates)

	treeHash := storeGitTree(t, source.storage, source.files)

	var parents []plumbing.Hash
	if !source.head.IsZero() {
		parents = []plumbing.Hash{source.head}
	}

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

func storeGitTree(
	t *testing.T,
	store *filesystem.Storage,
	files map[string][]byte,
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

		current.blobs[parts[len(parts)-1]] = content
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

func (source *localGoGitSource) CompareTrees(
	ctx context.Context,
	_ int64,
	_ domain.Repository,
	base domain.HeadSHA,
	head domain.HeadSHA,
) (githubapp.Comparison, error) {
	if err := ctx.Err(); err != nil {
		return githubapp.Comparison{}, err
	}

	baseCommit, err := object.GetCommit(source.storage, plumbing.NewHash(string(base)))
	if err != nil {
		return githubapp.Comparison{}, err
	}

	headCommit, err := object.GetCommit(source.storage, plumbing.NewHash(string(head)))
	if err != nil {
		return githubapp.Comparison{}, err
	}

	bases, err := baseCommit.MergeBase(headCommit)
	if err != nil {
		return githubapp.Comparison{}, err
	}

	if len(bases) == 0 {
		return githubapp.Comparison{}, errors.New("revisions do not share an ancestor")
	}

	mergeBase := bases[0]

	baseTree, err := mergeBase.Tree()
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
		file, changeErr := changedFileFromObjectChange(change)
		if changeErr != nil {
			return githubapp.Comparison{}, changeErr
		}

		files = append(files, file)
	}

	return githubapp.Comparison{
		MergeBase: domain.HeadSHA(mergeBase.Hash.String()),
		Files:     files,
	}, nil
}

func changedFileFromObjectChange(change *object.Change) (githubapp.ChangedFile, error) {
	file := githubapp.ChangedFile{
		Path:              change.To.Name,
		Status:            "modified",
		PatchPresent:      true,
		ChangeCountsKnown: true,
	}

	switch {
	case change.From.Name == "":
		file.Status = "added"
	case change.To.Name == "":
		file.Status = "removed"
		file.Path = change.From.Name
	case change.From.Name != change.To.Name:
		file.Status = "renamed"
		file.PreviousPath = change.From.Name
	}

	previous, err := readChangeEntryText(change.From)
	if err != nil {
		return githubapp.ChangedFile{}, err
	}

	current, err := readChangeEntryText(change.To)
	if err != nil {
		return githubapp.ChangedFile{}, err
	}

	if !isTextBytes(previous) || !isTextBytes(current) {
		file.Status = "binary"
		file.Patch = "Binary files base and head differ\n"

		return file, nil
	}

	patch, err := udiff.ToUnified(
		"base",
		"head",
		string(previous),
		udiff.Lines(string(previous), string(current)),
		udiff.DefaultContextLines,
	)
	if err != nil {
		return githubapp.ChangedFile{}, err
	}

	file.Patch = patch
	inHunk := false

	for line := range strings.SplitSeq(patch, "\n") {
		if strings.HasPrefix(line, "@@ ") {
			inHunk = true

			continue
		}

		if !inHunk {
			continue
		}

		if strings.HasPrefix(line, "+") {
			file.Additions++
		}

		if strings.HasPrefix(line, "-") {
			file.Deletions++
		}
	}

	return file, nil
}

func readChangeEntryText(entry object.ChangeEntry) ([]byte, error) {
	if entry.Name == "" {
		return nil, nil
	}

	file, err := entry.Tree.TreeEntryFile(&entry.TreeEntry)
	if err != nil {
		return nil, err
	}

	reader, err := file.Reader()
	if err != nil {
		return nil, err
	}

	defer func() { _ = reader.Close() }()

	return io.ReadAll(reader)
}

func isTextBytes(data []byte) bool {
	return utf8.Valid(data) && !strings.ContainsRune(string(data), '\x00')
}

func (source *localGoGitSource) ListLocalCommits(
	ctx context.Context,
	_ int64,
	_ domain.Repository,
	base domain.HeadSHA,
	head domain.HeadSHA,
	limit int,
) ([]githubapp.PullRequestCommit, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if limit <= 0 {
		limit = 500
	}

	baseCommit, err := object.GetCommit(source.storage, plumbing.NewHash(string(base)))
	if err != nil {
		return nil, err
	}

	headCommit, err := object.GetCommit(source.storage, plumbing.NewHash(string(head)))
	if err != nil {
		return nil, err
	}

	bases, err := baseCommit.MergeBase(headCommit)
	if err != nil || len(bases) == 0 {
		return nil, errors.New("merge base unavailable")
	}

	excluded := map[plumbing.Hash]bool{
		bases[0].Hash:   true,
		baseCommit.Hash: true,
	}

	commits := make([]githubapp.PullRequestCommit, 0)
	current := headCommit

	for current != nil && len(commits) < limit {
		if excluded[current.Hash] {
			break
		}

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

		next, parentErr := object.GetCommit(source.storage, current.ParentHashes[0])
		if parentErr != nil {
			return nil, parentErr
		}

		current = next
	}

	return commits, nil
}

func (source *localGoGitSource) ReadFileAtRef(
	ctx context.Context,
	_ int64,
	_ domain.Repository,
	filePath string,
	ref domain.HeadSHA,
) (githubapp.FileContent, error) {
	if err := ctx.Err(); err != nil {
		return githubapp.FileContent{}, err
	}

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

func TestBuildManifestHandles350FilesAnd300Commits(t *testing.T) {
	source := newPureGoGitSource(t)
	baseTime := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	baseSHA := source.commit(
		t,
		map[string][]byte{
			"AGENTS.md": []byte("# Guidance\nPrefer explicit error handling.\n"),
			"README.md": []byte("# Fixture Repo\nLocal manifest integration fixture.\n"),
			".gitattributes": []byte(
				"generated_override.go linguist-generated=false\n" +
					"attr_generated.txt linguist-generated=true\n",
			),
			"pkg/core.go": []byte(
				"package pkg\n\ntype Engine struct{}\n\nfunc (engine *Engine) Run() int {\n\treturn 1\n}\n",
			),
		},
		"Initial base commit",
		baseTime,
	)

	// Create 299 commits adding one Go file each, then a 300th commit adding 51 more files
	// including special files (binary, lockfile, generated header, linguist overrides) for
	// a total of 350 changed files across 300 commits.
	var headSHA domain.HeadSHA

	for commitIndex := 1; commitIndex <= 299; commitIndex++ {
		filePath := fmt.Sprintf("pkg/module_%03d.go", commitIndex)
		content := fmt.Sprintf(
			"package pkg\n\nfunc Module%03d() int {\n\treturn %d\n}\n",
			commitIndex,
			commitIndex,
		)
		headSHA = source.commit(
			t,
			map[string][]byte{filePath: []byte(content)},
			fmt.Sprintf("Add module %03d", commitIndex),
			baseTime.Add(time.Duration(commitIndex)*time.Second),
		)
	}

	finalBatch := make(map[string][]byte, 51)

	for extraIndex := 300; extraIndex <= 344; extraIndex++ {
		filePath := fmt.Sprintf("pkg/module_%03d.go", extraIndex)
		finalBatch[filePath] = []byte(
			fmt.Sprintf(
				"package pkg\n\nfunc Module%03d() int {\n\treturn %d\n}\n",
				extraIndex,
				extraIndex,
			),
		)
	}

	binaryPayload := make([]byte, 16)
	binary.LittleEndian.PutUint64(binaryPayload, 0x0001020304050607)

	finalBatch["pkg/core.go"] = []byte(
		"package pkg\n\ntype Engine struct{\n\tEnabled bool\n}\n\nfunc (engine *Engine) Run() int {\n\treturn 2\n}\n",
	)
	finalBatch["package-lock.json"] = []byte(`{"name":"fixture","lockfileVersion":3}` + "\n")
	finalBatch["assets/blob.bin"] = binaryPayload
	finalBatch["generated_header.go"] = []byte(
		"// Code generated by tool. DO NOT EDIT.\npackage pkg\n\nfunc GeneratedValue() int { return 1 }\n",
	)
	finalBatch["generated_override.go"] = []byte(
		"// Code generated by tool. DO NOT EDIT.\npackage pkg\n\nfunc KeptOverride() int { return 2 }\n",
	)
	finalBatch["attr_generated.txt"] = []byte("generated text artifact\n")

	headSHA = source.commit(
		t,
		finalBatch,
		"Add remaining 51 files including core edit and special files",
		baseTime.Add(300*time.Second),
	)

	policy := policytest.Load(t)
	ref := domain.PullRequestRef{
		InstallationID: 42,
		Repository:     domain.Repository{Owner: "owner", Name: "fixture"},
		Number:         350,
		Head:           headSHA,
	}
	pullRequest := githubapp.PullRequest{
		Number:      350,
		Base:        baseSHA,
		Head:        headSHA,
		Title:       "Scale local manifest beyond REST limits",
		Body:        "Adds 350 files across 300 commits.",
		CommitCount: 300,
	}

	manifest, err := diff.BuildManifest(t.Context(), source, ref, pullRequest, "", policy)
	if err != nil {
		t.Fatalf("BuildManifest failed: %v", err)
	}

	if manifest.MergeBase != baseSHA {
		t.Fatalf("MergeBase = %s, want %s", manifest.MergeBase, baseSHA)
	}

	if len(manifest.Files) != 350 {
		t.Fatalf("len(manifest.Files) = %d, want 350", len(manifest.Files))
	}

	if len(manifest.Commits) != 300 {
		t.Fatalf("len(manifest.Commits) = %d, want 300", len(manifest.Commits))
	}

	if manifest.Commits[0].SHA != headSHA {
		t.Fatalf("newest commit = %s, want %s", manifest.Commits[0].SHA, headSHA)
	}

	if !strings.Contains(manifest.RepoGuidance, "File: AGENTS.md") ||
		!strings.Contains(manifest.RepoGuidance, "Prefer explicit error handling.") ||
		!strings.Contains(manifest.RepoGuidance, "File: README.md") {
		t.Fatalf("RepoGuidance missing expected excerpts: %q", manifest.RepoGuidance)
	}

	filesByPath := make(map[string]diff.ManifestFile, len(manifest.Files))
	for _, file := range manifest.Files {
		if !file.InDelta {
			t.Fatalf("file %s expected InDelta=true on full review", file.Path)
		}

		filesByPath[file.Path] = file
	}

	coreFile, ok := filesByPath["pkg/core.go"]
	if !ok {
		t.Fatal("pkg/core.go missing from manifest")
	}

	if coreFile.AutoSkip {
		t.Fatalf("pkg/core.go unexpectedly auto-skipped: %s", coreFile.AutoSkipReason)
	}

	if len(coreFile.Hunks) == 0 {
		t.Fatal("pkg/core.go expected at least one hunk summary")
	}

	allSymbols := make([]string, 0)

	for _, hunk := range coreFile.Hunks {
		allSymbols = append(allSymbols, hunk.Symbols...)
	}

	if !slices.Contains(allSymbols, "Engine") || !slices.Contains(allSymbols, "Engine.Run") {
		t.Fatalf("pkg/core.go symbols = %v, want Engine and Engine.Run", allSymbols)
	}

	for _, skippedPath := range []string{
		"package-lock.json",
		"assets/blob.bin",
		"generated_header.go",
		"attr_generated.txt",
	} {
		file, exists := filesByPath[skippedPath]
		if !exists {
			t.Fatalf("%s missing from manifest", skippedPath)
		}

		if !file.AutoSkip || file.AutoSkipReason == "" {
			t.Fatalf("%s expected AutoSkip=true with reason, got %+v", skippedPath, file)
		}
	}

	if !filesByPath["assets/blob.bin"].IsBinary {
		t.Fatal("assets/blob.bin expected IsBinary=true")
	}

	if filesByPath["generated_override.go"].AutoSkip {
		t.Fatalf(
			"generated_override.go with linguist-generated=false should not AutoSkip (reason=%q)",
			filesByPath["generated_override.go"].AutoSkipReason,
		)
	}
}

func TestBuildManifestIncrementalRevertPreservesMergeBaseAnchors(t *testing.T) {
	source := newPureGoGitSource(t)
	baseTime := time.Date(2026, 12, 10, 14, 0, 0, 0, time.UTC)

	baseLines := make([]string, 15)
	baseLines[0] = "package fixture"
	baseLines[1] = ""
	baseLines[2] = "func Compute() string {"

	for index := 3; index < 14; index++ {
		baseLines[index] = fmt.Sprintf("\t_ = %d", index)
	}

	baseLines[14] = "\treturn \"base\"\n}"

	// Line 10 (1-based) is baseLines[9] == "\t_ = 9".
	baseContent := strings.Join(baseLines, "\n") + "\n"

	baseSHA := source.commit(
		t,
		map[string][]byte{
			"shared.go": []byte(baseContent),
		},
		"Base commit",
		baseTime,
	)

	// Commit A adds only_a.go and edits shared.go line 4.
	commitALines := slices.Clone(baseLines)
	commitALines[3] = "\t_ = 400 // changed in commit A"

	_ = source.commit(
		t,
		map[string][]byte{
			"only_a.go": []byte("package fixture\n\nfunc OnlyA() int {\n\treturn 1\n}\n"),
			"shared.go": []byte(strings.Join(commitALines, "\n") + "\n"),
		},
		"Commit A edits line 4 and adds only_a.go",
		baseTime.Add(time.Minute),
	)

	// Commit B (last_reviewed) modifies line 10 of shared.go.
	commitBLines := slices.Clone(commitALines)
	commitBLines[9] = "\t_ = 999 // temporary edit in commit B"

	lastReviewedSHA := source.commit(
		t,
		map[string][]byte{
			"shared.go": []byte(strings.Join(commitBLines, "\n") + "\n"),
		},
		"Commit B edits line 10",
		baseTime.Add(2*time.Minute),
	)

	// Commit C (head) reverts line 10 back to the merge_base line while keeping commit A's line 4 edit.
	commitCLines := slices.Clone(commitALines)

	headSHA := source.commit(
		t,
		map[string][]byte{
			"shared.go": []byte(strings.Join(commitCLines, "\n") + "\n"),
		},
		"Commit C reverts line 10 back to base",
		baseTime.Add(3*time.Minute),
	)

	policy := policytest.Load(t)
	ref := domain.PullRequestRef{
		InstallationID: 42,
		Repository:     domain.Repository{Owner: "owner", Name: "fixture"},
		Number:         99,
		Head:           headSHA,
	}
	pullRequest := githubapp.PullRequest{
		Number:      99,
		Base:        baseSHA,
		Head:        headSHA,
		Title:       "Incremental revert anchor preservation",
		Body:        "Verifies merge_base..head coordinates on incremental revert.",
		CommitCount: 3,
	}

	manifest, err := diff.BuildManifest(
		t.Context(),
		source,
		ref,
		pullRequest,
		lastReviewedSHA,
		policy,
	)
	if err != nil {
		t.Fatalf("BuildManifest failed: %v", err)
	}

	if manifest.MergeBase != baseSHA {
		t.Fatalf("MergeBase = %s, want %s", manifest.MergeBase, baseSHA)
	}

	if manifest.LastReviewed != lastReviewedSHA {
		t.Fatalf("LastReviewed = %s, want %s", manifest.LastReviewed, lastReviewedSHA)
	}

	filesByPath := make(map[string]diff.ManifestFile, len(manifest.Files))
	for _, file := range manifest.Files {
		filesByPath[file.Path] = file
	}

	if filesByPath["only_a.go"].InDelta {
		t.Fatal("only_a.go should have InDelta=false because it did not change between B and C")
	}

	if !filesByPath["shared.go"].InDelta {
		t.Fatal("shared.go should have InDelta=true because line 10 changed between B and C")
	}

	// ReadFileDiff must return merge_base..head coordinates (line 4 changed, line 10 NOT changed).
	diffText, rows, err := diff.ReadFileDiff(manifest, "shared.go", 0, 0, 0)
	if err != nil {
		t.Fatalf("ReadFileDiff failed: %v", err)
	}

	if !strings.Contains(diffText, "// changed in commit A") {
		t.Fatalf("ReadFileDiff missing commit A change from merge_base..head:\n%s", diffText)
	}

	if strings.Contains(diffText, "temporary edit in commit B") {
		t.Fatalf("ReadFileDiff leaked commit B reverted line:\n%s", diffText)
	}

	if len(rows) != 1 || rows[0].RightLine != 4 ||
		rows[0].Text != "\t_ = 400 // changed in commit A" {
		t.Fatalf("ReadFileDiff rows = %+v, want single row at line 4", rows)
	}

	if _, hasLine10 := filesByPath["shared.go"].ChangedRightLines[10]; hasLine10 {
		t.Fatal("ChangedRightLines must not include reverted line 10 outside merge_base..head")
	}

	// Verify unreachable/force-pushed lastReviewed marks all PR files InDelta=true.
	unreachable := domain.HeadSHA("ffffffffffffffffffffffffffffffffffffffff")

	fallbackManifest, err := diff.BuildManifest(
		t.Context(),
		source,
		ref,
		pullRequest,
		unreachable,
		policy,
	)
	if err != nil {
		t.Fatalf("BuildManifest with unreachable lastReviewed failed: %v", err)
	}

	for _, file := range fallbackManifest.Files {
		if !file.InDelta {
			t.Fatalf("file %s expected InDelta=true when lastReviewed is unreachable", file.Path)
		}
	}
}
