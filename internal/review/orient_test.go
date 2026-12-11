package review

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

type orientGitFixture struct {
	storage *filesystem.Storage
	files   map[string]string
	head    plumbing.Hash
}

func newOrientGitFixture(t *testing.T) *orientGitFixture {
	t.Helper()

	store := filesystem.NewStorage(osfs.New(t.TempDir()), gitcache.NewObjectLRUDefault())
	if err := store.Init(); err != nil {
		t.Fatalf("init pure-Go git storage: %v", err)
	}

	return &orientGitFixture{
		storage: store,
		files:   make(map[string]string),
		head:    plumbing.ZeroHash,
	}
}

func (fixture *orientGitFixture) commit(
	t *testing.T,
	updates map[string]string,
	message string,
	when time.Time,
) domain.HeadSHA {
	t.Helper()

	maps.Copy(fixture.files, updates)

	treeHash := storeOrientGitTree(t, fixture.storage, fixture.files)

	var parents []plumbing.Hash
	if !fixture.head.IsZero() {
		parents = []plumbing.Hash{fixture.head}
	}

	sig := object.Signature{
		Name:  "Orient Fixture",
		Email: "orient@example.test",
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

	encoded := fixture.storage.NewEncodedObject()
	if err := commitObj.Encode(encoded); err != nil {
		t.Fatalf("encode commit %q: %v", message, err)
	}

	hash, err := fixture.storage.SetEncodedObject(encoded)
	if err != nil {
		t.Fatalf("store commit %q: %v", message, err)
	}

	fixture.head = hash

	return domain.HeadSHA(hash.String())
}

type orientTreeNode struct {
	blobs map[string][]byte
	dirs  map[string]*orientTreeNode
}

func storeOrientGitTree(
	t *testing.T,
	store *filesystem.Storage,
	files map[string]string,
) plumbing.Hash {
	t.Helper()

	root := &orientTreeNode{
		blobs: make(map[string][]byte),
		dirs:  make(map[string]*orientTreeNode),
	}

	for filePath, content := range files {
		parts := strings.Split(filePath, "/")
		current := root

		for _, segment := range parts[:len(parts)-1] {
			child := current.dirs[segment]
			if child == nil {
				child = &orientTreeNode{
					blobs: make(map[string][]byte),
					dirs:  make(map[string]*orientTreeNode),
				}
				current.dirs[segment] = child
			}

			current = child
		}

		current.blobs[parts[len(parts)-1]] = []byte(content)
	}

	return writeOrientTreeNode(t, store, root)
}

func writeOrientTreeNode(
	t *testing.T,
	store *filesystem.Storage,
	node *orientTreeNode,
) plumbing.Hash {
	t.Helper()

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
				Hash: writeOrientTreeNode(t, store, child),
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

func (fixture *orientGitFixture) CompareTrees(
	ctx context.Context,
	_ int64,
	_ domain.Repository,
	base domain.HeadSHA,
	head domain.HeadSHA,
) (githubapp.Comparison, error) {
	baseCommit, err := object.GetCommit(fixture.storage, plumbing.NewHash(string(base)))
	if err != nil {
		return githubapp.Comparison{}, err
	}

	headCommit, err := object.GetCommit(fixture.storage, plumbing.NewHash(string(head)))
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
		file, buildErr := buildOrientChangedFile(change)
		if buildErr != nil {
			return githubapp.Comparison{}, buildErr
		}

		files = append(files, file)
	}

	return githubapp.Comparison{
		MergeBase: domain.HeadSHA(bases[0].Hash.String()),
		Files:     files,
	}, nil
}

func buildOrientChangedFile(change *object.Change) (githubapp.ChangedFile, error) {
	previous, err := readOrientChangeEntry(change.From)
	if err != nil {
		return githubapp.ChangedFile{}, err
	}

	current, err := readOrientChangeEntry(change.To)
	if err != nil {
		return githubapp.ChangedFile{}, err
	}

	patch, err := udiff.ToUnified(
		"base",
		"head",
		previous,
		udiff.Lines(previous, current),
		udiff.DefaultContextLines,
	)
	if err != nil {
		return githubapp.ChangedFile{}, err
	}

	file := githubapp.ChangedFile{
		Path:              change.To.Name,
		PreviousPath:      "",
		Oversized:         nil,
		Status:            "modified",
		Patch:             patch,
		PatchPresent:      true,
		Additions:         0,
		Deletions:         0,
		ChangeCountsKnown: false,
	}
	if change.From.Name == "" {
		file.Status = "added"
	} else if change.To.Name == "" {
		file.Status = "removed"
		file.Path = change.From.Name
	}

	return file, nil
}

func readOrientChangeEntry(entry object.ChangeEntry) (string, error) {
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

func (fixture *orientGitFixture) ListLocalCommits(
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
	current, err := object.GetCommit(fixture.storage, plumbing.NewHash(string(head)))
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

		current, err = object.GetCommit(fixture.storage, current.ParentHashes[0])
		if err != nil {
			return nil, err
		}
	}

	return commits, nil
}

func (fixture *orientGitFixture) ReadFileAtRef(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	filePath string,
	ref domain.HeadSHA,
) (githubapp.FileContent, error) {
	commitObj, err := object.GetCommit(fixture.storage, plumbing.NewHash(string(ref)))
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

func (fixture *orientGitFixture) SearchRepository(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	query string,
) ([]string, error) {
	commitObj, err := object.GetCommit(fixture.storage, fixture.head)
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

type fakeHumanReviewModel struct {
	orientPrompts  []string
	areaPrompts    []string
	orientHandler  func(call int, prompt string) (OrientCompletion, error)
	areaHandler    func(call int, prompt string) (AreaCompletion, error)
	orientOverhead int
	areaOverhead   int
}

func (model *fakeHumanReviewModel) Orient(
	_ context.Context,
	prompt string,
) (OrientCompletion, error) {
	call := len(model.orientPrompts) + 1
	model.orientPrompts = append(model.orientPrompts, prompt)

	return model.orientHandler(call, prompt)
}

func (model *fakeHumanReviewModel) ReviewArea(
	_ context.Context,
	prompt string,
) (AreaCompletion, error) {
	call := len(model.areaPrompts) + 1
	model.areaPrompts = append(model.areaPrompts, prompt)

	return model.areaHandler(call, prompt)
}

func (model *fakeHumanReviewModel) AuditProse(
	_ context.Context,
	_ string,
) (ProseCompletion, error) {
	return ProseCompletion{Findings: nil, Model: ""}, errors.New("unexpected AuditProse call")
}

func (model *fakeHumanReviewModel) Synthesize(
	_ context.Context,
	_ string,
) (SynthesisCompletion, error) {
	return SynthesisCompletion{
		Result:             domain.SynthesisResult{},
		InspectionRequests: nil,
		Model:              "",
	}, errors.New("unexpected Synthesize call")
}

func (model *fakeHumanReviewModel) OrientRequestBytes(prompt string) (int, error) {
	return len(prompt) + model.orientOverhead, nil
}

func (model *fakeHumanReviewModel) AreaRequestBytes(prompt string) (int, error) {
	return len(prompt) + model.areaOverhead, nil
}

func (model *fakeHumanReviewModel) ProseRequestBytes(prompt string) (int, error) {
	return len(prompt), nil
}

func (model *fakeHumanReviewModel) SynthesisRequestBytes(prompt string) (int, error) {
	return len(prompt), nil
}

func buildTestManifest(
	t *testing.T,
	fixture *orientGitFixture,
	base domain.HeadSHA,
	head domain.HeadSHA,
	lastReviewed domain.HeadSHA,
	title string,
	body string,
	policy reviewrules.Policy,
) (diff.Manifest, domain.PullRequestRef) {
	t.Helper()

	ref := domain.PullRequestRef{
		Repository:     domain.Repository{Owner: "goodkind", Name: "sample"},
		Number:         42,
		InstallationID: 7,
		Head:           head,
	}
	pullRequest := githubapp.PullRequest{
		EligibilityKnown: true,
		MetadataKnown:    true,
		State:            "open",
		Merged:           false,
		Number:           42,
		Head:             head,
		Base:             base,
		Draft:            false,
		Title:            title,
		Body:             body,
		CommitCount:      0,
	}

	manifest, err := diff.BuildManifest(
		t.Context(),
		fixture,
		ref,
		pullRequest,
		lastReviewed,
		policy,
	)
	if err != nil {
		t.Fatalf("BuildManifest failed: %v", err)
	}

	return manifest, ref
}

func makeManifestFile(
	filePath string,
	additions int,
	deletions int,
	patchBytes int,
	inDelta bool,
	autoSkip bool,
) diff.ManifestFile {
	return diff.ManifestFile{
		Path:              filePath,
		PreviousPath:      "",
		Status:            "modified",
		Additions:         additions,
		Deletions:         deletions,
		PatchBytes:        patchBytes,
		InDelta:           inDelta,
		IsBinary:          false,
		IsSubmodule:       false,
		Attributes:        nil,
		AutoSkip:          autoSkip,
		AutoSkipReason:    "",
		Patch:             "",
		ChangedRightLines: nil,
		ChangedRightHunks: nil,
		Hunks:             nil,
	}
}

func TestIsSmallPullRequestThresholds(t *testing.T) {
	t.Parallel()

	settings := reviewrules.HumanReviewSettings{
		SmallPRMaxFiles:      12,
		SmallPRMaxDiffBytes:  40000,
		MaxDeepAreas:         8,
		MaxSkimAreas:         4,
		InlineAreaDiffBytes:  32000,
		MaxDeepTurns:         6,
		MaxSkimTurns:         2,
		MaxAreaEvidenceBytes: 160000,
		MaxOrientTurns:       2,
		MaxOrientRequests:    6,
		MaxSynthesisRequests: 4,
	}

	atBoundaryFiles := make([]diff.ManifestFile, 0, 14)

	for index := range 12 {
		patchBytes := 3000
		if index == 11 {
			patchBytes = 7000
		}

		atBoundaryFiles = append(
			atBoundaryFiles,
			makeManifestFile(
				"internal/pkg/file_"+strconv.Itoa(index)+".go",
				10,
				2,
				patchBytes,
				true,
				false,
			),
		)
	}

	// AutoSkip and non-delta files must not count toward small PR limits.
	atBoundaryFiles = append(
		atBoundaryFiles,
		makeManifestFile("go.sum", 500, 100, 120000, true, true),
		makeManifestFile("internal/old/prior.go", 200, 50, 90000, false, false),
	)

	var atBoundary diff.Manifest
	atBoundary.Files = atBoundaryFiles

	if !isSmallPullRequest(atBoundary, settings) {
		t.Fatalf("expected manifest at exact 12-file / 40000-byte boundary to be small")
	}

	// Zero settings must fall back to defaults (12 files, 40000 bytes).
	if !isSmallPullRequest(atBoundary, reviewrules.HumanReviewSettings{}) {
		t.Fatalf("expected default thresholds to treat 12-file / 40000-byte manifest as small")
	}

	overFileCount := atBoundary
	overFileCount.Files = append(
		slices.Clone(atBoundaryFiles),
		makeManifestFile("internal/pkg/extra.go", 1, 0, 10, true, false),
	)

	if isSmallPullRequest(overFileCount, settings) {
		t.Fatalf("expected 13 non-skipped delta files to exceed small PR threshold")
	}

	overByteCount := atBoundary
	overByteCount.Files = slices.Clone(atBoundaryFiles)
	overByteCount.Files[0].PatchBytes++

	if isSmallPullRequest(overByteCount, settings) {
		t.Fatalf("expected 40001 non-skipped delta bytes to exceed small PR threshold")
	}
}

func TestNormalizeReviewPlanPreventsSkippingAllSourceFiles(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	fixture := newOrientGitFixture(t)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	base := fixture.commit(
		t,
		map[string]string{
			"internal/util/small.go":    "package util\n\nfunc Small() int { return 1 }\n",
			"internal/engine/core.go":   "package engine\n\nfunc Run() int { return 0 }\n",
			"internal/engine/worker.go": "package engine\n\nfunc Work() int { return 0 }\n",
			"go.sum":                    "example.com/mod v1.0.0 h1:abc=\n",
		},
		"Base commit",
		now,
	)

	head := fixture.commit(
		t,
		map[string]string{
			"internal/util/small.go": "package util\n\nfunc Small() int { return 2 }\n",
			"internal/engine/core.go": strings.Join(
				[]string{
					"package engine",
					"",
					"func Run(n int) int {",
					"\ttotal := 0",
					"\tfor i := range n {",
					"\t\ttotal += i",
					"\t}",
					"\treturn total",
					"}",
					"",
				},
				"\n",
			),
			"internal/engine/worker.go": strings.Join(
				[]string{
					"package engine",
					"",
					"func Work(n int) int {",
					"\tif n <= 0 {",
					"\t\treturn 0",
					"\t}",
					"\treturn Run(n) * 2",
					"}",
					"",
				},
				"\n",
			),
			"go.sum": "example.com/mod v1.0.0 h1:abc=\nexample.com/mod v1.1.0 h1:def=\n",
		},
		"Update engine and util",
		now.Add(time.Minute),
	)

	manifest, _ := buildTestManifest(
		t,
		fixture,
		base,
		head,
		"",
		"Update engine execution",
		"Changes core loop and worker.",
		policy,
	)

	allSkipPlan := domain.ReviewPlan{
		Thesis:            "Updates engine execution logic.",
		CrossCuttingRisks: []string{"Loop bounds may overflow."},
		Areas: []domain.ReviewArea{
			{
				ID:       "skip-everything",
				Title:    "Skipped files",
				Priority: domain.AreaPrioritySkip,
				Files: []string{
					"internal/util/small.go",
					"internal/engine/core.go",
					"internal/engine/worker.go",
					"nonexistent/ghost.go",
				},
				FocusQuestions: nil,
				Rationale:      "Model erroneously marked all files skip.",
			},
			{
				ID:             "duplicate-only",
				Title:          "Duplicate membership",
				Priority:       domain.AreaPrioritySkip,
				Files:          []string{"internal/engine/core.go"},
				FocusQuestions: nil,
				Rationale:      "Duplicate file entry.",
			},
		},
	}

	normalized, err := normalizeReviewPlan(t.Context(), allSkipPlan, manifest, policy.HumanReview())
	if err != nil {
		t.Fatalf("normalizeReviewPlan failed: %v", err)
	}

	var deepAreas []domain.ReviewArea
	seenFiles := make(map[string]int)

	for _, area := range normalized.Areas {
		if area.Priority == domain.AreaPriorityDeep {
			deepAreas = append(deepAreas, area)
		}

		for _, filePath := range area.Files {
			seenFiles[filePath]++
			if filePath == "nonexistent/ghost.go" {
				t.Fatalf("unknown path %q was not removed", filePath)
			}
		}
	}

	if len(deepAreas) != 1 {
		t.Fatalf(
			"got %d deep areas, want 1 promoted directory area: %+v",
			len(deepAreas),
			normalized.Areas,
		)
	}

	if deepAreas[0].ID != fallbackDeepAreaID {
		t.Fatalf("promoted area ID = %q, want %q", deepAreas[0].ID, fallbackDeepAreaID)
	}

	wantPromoted := []string{"internal/engine/core.go", "internal/engine/worker.go"}
	if !slices.Equal(deepAreas[0].Files, wantPromoted) {
		t.Fatalf("promoted files = %v, want %v", deepAreas[0].Files, wantPromoted)
	}

	for filePath, count := range seenFiles {
		if count != 1 {
			t.Fatalf("file %q appeared in %d areas, want 1", filePath, count)
		}
	}

	if seenFiles["go.sum"] != 1 {
		t.Fatalf("expected auto-skipped go.sum to be assigned once, got %d", seenFiles["go.sum"])
	}
}

func TestNormalizeReviewPlanAssignsOmittedFilesToFallbackSkim(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	fixture := newOrientGitFixture(t)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	base := fixture.commit(
		t,
		map[string]string{
			"internal/app/service.go": "package app\n\nfunc Serve() {}\n",
			"internal/app/omitted.go": "package app\n\nfunc Helper() int { return 1 }\n",
			".go-mk-applied-notices":  "notice-1\n",
			"go.sum":                  "example.com/mod v1.0.0 h1:abc=\n",
		},
		"Base commit",
		now,
	)

	head := fixture.commit(
		t,
		map[string]string{
			"internal/app/service.go": "package app\n\nfunc Serve() { _ = Helper() }\n",
			"internal/app/omitted.go": "package app\n\nfunc Helper() int { return 2 }\n",
			".go-mk-applied-notices":  "notice-1\nnotice-2\n",
			"go.sum":                  "example.com/mod v1.0.0 h1:abc=\nexample.com/mod v1.2.0 h1:xyz=\n",
		},
		"Update app and ledger",
		now.Add(time.Minute),
	)

	manifest, _ := buildTestManifest(
		t,
		fixture,
		base,
		head,
		"",
		"Update service behavior",
		"Wires Helper into Serve and updates go-mk ledger.",
		policy,
	)

	plan := domain.ReviewPlan{
		Thesis:            "Connects Helper into Serve.",
		CrossCuttingRisks: nil,
		Areas: []domain.ReviewArea{
			{
				ID:             "core-service",
				Title:          "Service entry point",
				Priority:       domain.AreaPriorityDeep,
				Files:          []string{"internal/app/service.go"},
				FocusQuestions: []string{"Verify Serve handles Helper output."},
				Rationale:      "Primary entry point.",
			},
			{
				ID:             "tooling-ledger",
				Title:          "Tooling ledger",
				Priority:       domain.AreaPrioritySkip,
				Files:          []string{".go-mk-applied-notices"},
				FocusQuestions: nil,
				Rationale:      "Build ledger tracking applied notices.",
			},
		},
	}

	normalized, err := normalizeReviewPlan(t.Context(), plan, manifest, policy.HumanReview())
	if err != nil {
		t.Fatalf("normalizeReviewPlan failed: %v", err)
	}

	priorityByFile := make(map[string]domain.AreaPriority)
	areaIDByFile := make(map[string]string)

	for _, area := range normalized.Areas {
		for _, filePath := range area.Files {
			priorityByFile[filePath] = area.Priority
			areaIDByFile[filePath] = area.ID
		}
	}

	if areaIDByFile["internal/app/omitted.go"] != fallbackSkimAreaID ||
		priorityByFile["internal/app/omitted.go"] != domain.AreaPrioritySkim {
		t.Fatalf(
			"omitted.go assigned to (%q, %q), want (%q, %q)",
			areaIDByFile["internal/app/omitted.go"],
			priorityByFile["internal/app/omitted.go"],
			fallbackSkimAreaID,
			domain.AreaPrioritySkim,
		)
	}

	if priorityByFile[".go-mk-applied-notices"] != domain.AreaPrioritySkip {
		t.Fatalf(
			".go-mk-applied-notices priority = %q, want %q",
			priorityByFile[".go-mk-applied-notices"],
			domain.AreaPrioritySkip,
		)
	}

	if areaIDByFile["go.sum"] != autoSkipAreaID ||
		priorityByFile["go.sum"] != domain.AreaPrioritySkip {
		t.Fatalf(
			"go.sum assigned to (%q, %q), want (%q, %q)",
			areaIDByFile["go.sum"],
			priorityByFile["go.sum"],
			autoSkipAreaID,
			domain.AreaPrioritySkip,
		)
	}
}

func TestNormalizeReviewPlanEnforcesAreaCaps(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	settings := policy.HumanReview()

	manifestFiles := make([]diff.ManifestFile, 0, 15)
	areas := make([]domain.ReviewArea, 0, 15)

	for index := 1; index <= 15; index++ {
		suffix := strconv.Itoa(index)
		if index < 10 {
			suffix = "0" + suffix
		}

		filePath := "pkg/area" + suffix + "/file.go"
		manifestFiles = append(manifestFiles, makeManifestFile(filePath, 10, 2, 300, true, false))
		areas = append(
			areas,
			domain.ReviewArea{
				ID:             "area-" + suffix,
				Title:          "Area " + suffix,
				Priority:       domain.AreaPriorityDeep,
				Files:          []string{filePath},
				FocusQuestions: []string{"Check contracts."},
				Rationale:      "Core package.",
			},
		)
	}

	var manifest diff.Manifest
	manifest.Files = manifestFiles

	plan := domain.ReviewPlan{
		Thesis:            "Updates fifteen packages.",
		CrossCuttingRisks: nil,
		Areas:             areas,
	}

	normalized, err := normalizeReviewPlan(t.Context(), plan, manifest, settings)
	if err != nil {
		t.Fatalf("normalizeReviewPlan failed: %v", err)
	}

	deepCount := 0
	skimCount := 0
	skipCount := 0

	for _, area := range normalized.Areas {
		switch area.Priority {
		case domain.AreaPriorityDeep:
			deepCount++
		case domain.AreaPrioritySkim:
			skimCount++
			if !strings.Contains(area.Rationale, "Demoted from deep to skim") {
				t.Fatalf(
					"demoted skim area %q missing neutral rationale: %q",
					area.ID,
					area.Rationale,
				)
			}
		case domain.AreaPrioritySkip:
			skipCount++
			if !strings.Contains(area.Rationale, "Demoted from deep to skip") {
				t.Fatalf(
					"demoted skip area %q missing neutral rationale: %q",
					area.ID,
					area.Rationale,
				)
			}
		}
	}

	if deepCount != settings.MaxDeepAreas || skimCount != settings.MaxSkimAreas || skipCount != 3 {
		t.Fatalf(
			"priority counts = (deep=%d, skim=%d, skip=%d), want (%d, %d, 3)",
			deepCount,
			skimCount,
			skipCount,
			settings.MaxDeepAreas,
			settings.MaxSkimAreas,
		)
	}
}

func TestOrientPullRequestSupportsBoundedInspectionTurns(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	fixture := newOrientGitFixture(t)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	base := fixture.commit(
		t,
		map[string]string{
			"AGENTS.md":                 "Always validate state transitions before saving.\n",
			"README.md":                 "Sample service repository.\n",
			"internal/core/contract.go": "package core\n\n// ContractToken is checked during orientation.\nconst ContractToken = \"v2-contract\"\n",
			"internal/core/engine.go":   "package core\n\nfunc Execute() string { return \"v1\" }\n",
			"go.sum":                    "example.com/mod v1.0.0 h1:abc=\n",
		},
		"Initial repository",
		now,
	)

	fixture.commit(
		t,
		map[string]string{
			"internal/core/engine.go": "package core\n\nfunc Execute() string { return ContractToken }\n",
		},
		"First commit subject\n\n"+strings.Repeat("older commit body details ", 40),
		now.Add(time.Minute),
	)

	head := fixture.commit(
		t,
		map[string]string{
			"go.sum": "example.com/mod v1.0.0 h1:abc=\nexample.com/mod v1.3.0 h1:zzz=\n",
		},
		"Second commit subject\n\nUpdates checksums.",
		now.Add(2*time.Minute),
	)

	manifest, ref := buildTestManifest(
		t,
		fixture,
		base,
		head,
		"",
		"Switch engine to contract token",
		"Uses ContractToken from contract.go.",
		policy,
	)

	inspector, err := NewManifestInspector(fixture, ref, manifest, policy, 64*1024, 10)
	if err != nil {
		t.Fatalf("NewManifestInspector failed: %v", err)
	}

	model := &fakeHumanReviewModel{
		orientPrompts:  nil,
		areaPrompts:    nil,
		orientOverhead: 256,
		areaOverhead:   0,
		orientHandler: func(call int, prompt string) (OrientCompletion, error) {
			if call == 1 {
				for _, expected := range []string{
					"Switch engine to contract token",
					"First commit subject",
					"Second commit subject",
					"Always validate state transitions",
					"internal/core/engine.go",
					"in_delta=true",
					"auto_skip=true",
					"Open thread on Execute",
				} {
					if !strings.Contains(prompt, expected) {
						t.Fatalf("turn 1 orient prompt missing %q", expected)
					}
				}

				return OrientCompletion{
					Plan: domain.ReviewPlan{},
					InspectionRequests: []InspectionRequest{
						{
							Operation: InspectionReadFile,
							Target:    "internal/core/contract.go",
							Query:     "",
							Ref:       "head",
							HunkIndex: 0,
							StartLine: 1,
							EndLine:   10,
							Reason:    "Inspect ContractToken definition before triaging.",
						},
					},
					Model: "test-orient-model",
				}, nil
			}

			if !strings.Contains(prompt, `ContractToken = "v2-contract"`) {
				t.Fatalf("turn 2 orient prompt missing read_file excerpt from contract.go")
			}

			return OrientCompletion{
				Plan: domain.ReviewPlan{
					Thesis:            "Switches engine Execute to return ContractToken.",
					CrossCuttingRisks: []string{"Callers expecting v1 format may break."},
					Areas: []domain.ReviewArea{
						{
							ID:             "engine-core",
							Title:          "Engine core",
							Priority:       domain.AreaPriorityDeep,
							Files:          []string{"internal/core/engine.go", "ghost/path.go"},
							FocusQuestions: []string{"Verify ContractToken contract."},
							Rationale:      "Core execution change.",
						},
					},
				},
				InspectionRequests: nil,
				Model:              "test-orient-model",
			}, nil
		},
		areaHandler: nil,
	}

	plan, models, requests, err := orientPullRequest(
		t.Context(),
		model,
		inspector,
		manifest,
		"Open thread on Execute: check backward compatibility.",
		policy,
		64*1024,
	)
	if err != nil {
		t.Fatalf("orientPullRequest failed: %v", err)
	}

	if requests != 2 {
		t.Fatalf("requests = %d, want 2", requests)
	}

	if !slices.Equal(models, []string{"test-orient-model"}) {
		t.Fatalf("models = %v, want [test-orient-model]", models)
	}

	if len(plan.Areas) != 2 {
		t.Fatalf("got %d areas, want 2 (engine-core + auto-skip): %+v", len(plan.Areas), plan.Areas)
	}

	if !slices.Equal(plan.Areas[0].Files, []string{"internal/core/engine.go"}) {
		t.Fatalf("engine-core files = %v, want [internal/core/engine.go]", plan.Areas[0].Files)
	}

	if plan.Areas[1].ID != autoSkipAreaID ||
		!slices.Equal(plan.Areas[1].Files, []string{"go.sum"}) {
		t.Fatalf("auto-skip area = %+v, want go.sum", plan.Areas[1])
	}
}

func TestReviewSmallPullRequestFastPath(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	fixture := newOrientGitFixture(t)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	base := fixture.commit(
		t,
		map[string]string{
			"AGENTS.md":               "Check every error return in internal/app.\n",
			"internal/app/service.go": "package app\n\nfunc Run() error {\n\treturn nil\n}\n",
			".go-mk-applied-notices":  "notice-a\n",
		},
		"Base commit",
		now,
	)

	head := fixture.commit(
		t,
		map[string]string{
			"internal/app/service.go": "package app\n\nfunc Run(input string) error {\n\tif input == \"\" {\n\t\treturn nil\n\t}\n\treturn nil\n}\n",
			".go-mk-applied-notices":  "notice-a\nnotice-b\n",
		},
		"Add input parameter to Run",
		now.Add(time.Minute),
	)

	manifest, ref := buildTestManifest(
		t,
		fixture,
		base,
		head,
		"",
		"Validate input in Run",
		"Adds input check to Run and records go-mk notice.",
		policy,
	)

	if !isSmallPullRequest(manifest, policy.HumanReview()) {
		t.Fatalf("expected small pull request manifest to qualify for fast path")
	}

	inspector, err := NewManifestInspector(fixture, ref, manifest, policy, 64*1024, 10)
	if err != nil {
		t.Fatalf("NewManifestInspector failed: %v", err)
	}

	technicalRules := policy.Catalog().TechnicalIDs()
	if len(technicalRules) == 0 {
		t.Fatalf("expected non-empty technical rule IDs")
	}

	proseRules := policy.Catalog().ProseIDs()
	if len(proseRules) == 0 {
		t.Fatalf("expected non-empty prose rule IDs")
	}

	areaSystemPrompt, err := AreaPolicy(policy, 7, nil)
	if err != nil {
		t.Fatalf("AreaPolicy failed: %v", err)
	}

	for _, proseID := range proseRules {
		if strings.Contains(areaSystemPrompt, string(proseID)) {
			t.Fatalf("AreaPolicy must exclude prose rule %q", proseID)
		}
	}

	validFinding := domain.Finding{
		Surface:          domain.FindingFile,
		CommitSHA:        "",
		Path:             "internal/app/service.go",
		StartLine:        4,
		EndLine:          5,
		Title:            "Empty input returns nil error",
		Body:             "`Run` returns `nil` when `input` is empty instead of rejecting invalid input.",
		Evidence:         `if input == "" {`,
		Claim:            "Run silently accepts empty input.",
		RuleID:           technicalRules[0],
		Importance:       8,
		Deduplication:    reviewrules.DeduplicateDefect,
		CorrectionAction: domain.CorrectionNone,
		Suggestion:       "",
	}

	hallucinatedFinding := domain.Finding{
		Surface:          domain.FindingFile,
		CommitSHA:        "",
		Path:             "internal/app/service.go",
		StartLine:        99,
		EndLine:          99,
		Title:            "Fabricated panic",
		Body:             "`Run` panics on line 99.",
		Evidence:         "panic(\"never existed\")",
		Claim:            "Run panics.",
		RuleID:           technicalRules[0],
		Importance:       9,
		Deduplication:    reviewrules.DeduplicateDefect,
		CorrectionAction: domain.CorrectionNone,
		Suggestion:       "",
	}

	model := &fakeHumanReviewModel{
		orientPrompts:  nil,
		areaPrompts:    nil,
		orientOverhead: 0,
		areaOverhead:   512,
		orientHandler:  nil,
		areaHandler: func(call int, prompt string) (AreaCompletion, error) {
			if call != 1 {
				t.Fatalf("expected 1 unified ReviewArea call, got call %d", call)
			}

			for _, expected := range []string{
				"Validate input in Run",
				"Add input parameter to Run",
				"Check every error return in internal/app.",
				"internal/app/service.go",
				".go-mk-applied-notices",
				"Changed source rows:",
				`if input == \"\" {`,
			} {
				if !strings.Contains(prompt, expected) {
					t.Fatalf("small PR prompt missing %q", expected)
				}
			}

			for _, proseID := range proseRules {
				if strings.Contains(prompt, string(proseID)) {
					t.Fatalf("small PR prompt must exclude prose rule %q", proseID)
				}
			}

			return AreaCompletion{
				Result: domain.AreaResult{
					AreaID:         "small-pr",
					Summary:        "Run now accepts an input string while .go-mk-applied-notices records a tooling notice.",
					Findings:       []domain.Finding{validFinding, hallucinatedFinding},
					CrossAreaNotes: nil,
					FilesInspected: nil,
				},
				InspectionRequests: nil,
				Model:              "test-area-model",
			}, nil
		},
	}

	result, err := reviewSmallPullRequest(
		t.Context(),
		model,
		inspector,
		manifest,
		"",
		policy,
		64*1024,
		7,
	)
	if err != nil {
		t.Fatalf("reviewSmallPullRequest failed: %v", err)
	}

	if result.Requests != 1 {
		t.Fatalf("Requests = %d, want 1", result.Requests)
	}

	if !slices.Equal(result.Models, []string{"test-area-model"}) {
		t.Fatalf("Models = %v, want [test-area-model]", result.Models)
	}

	if len(result.Findings) != 1 || result.Findings[0].Title != validFinding.Title {
		t.Fatalf(
			"Findings = %+v, want only grounded finding %q",
			result.Findings,
			validFinding.Title,
		)
	}

	wantInspected := []string{".go-mk-applied-notices", "internal/app/service.go"}
	if !slices.Equal(result.FilesInspected, wantInspected) {
		t.Fatalf("FilesInspected = %v, want %v", result.FilesInspected, wantInspected)
	}
}

func TestOrientPullRequestTruncatesCommitsAndGuidanceWithinPromptBudget(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	fixture := newOrientGitFixture(t)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	base := fixture.commit(
		t,
		map[string]string{
			"AGENTS.md":            strings.Repeat("Repository rule line.\n", 80),
			"internal/api/http.go": "package api\n\nfunc Serve() {}\n",
		},
		"Base commit",
		now,
	)

	fixture.commit(
		t,
		map[string]string{
			"internal/api/http.go": "package api\n\nfunc Serve() int { return 1 }\n",
		},
		"Oldest commit subject\n\n"+strings.Repeat("older commit body noise ", 35),
		now.Add(time.Minute),
	)

	head := fixture.commit(
		t,
		map[string]string{
			"internal/api/http.go": "package api\n\nfunc Serve() int { return 2 }\n",
		},
		"Newest commit subject\n\nShort newest body.",
		now.Add(2*time.Minute),
	)

	manifest, _ := buildTestManifest(
		t,
		fixture,
		base,
		head,
		"",
		"Update Serve return value",
		"Adjusts Serve return code.",
		policy,
	)

	const (
		overheadBytes = 1024
		budgetBytes   = 3200
	)

	model := &fakeHumanReviewModel{
		orientPrompts:  nil,
		areaPrompts:    nil,
		orientOverhead: overheadBytes,
		areaOverhead:   0,
		orientHandler: func(_ int, prompt string) (OrientCompletion, error) {
			if len(prompt)+overheadBytes > budgetBytes {
				t.Fatalf(
					"orient request bytes = %d, exceeds budget %d",
					len(prompt)+overheadBytes,
					budgetBytes,
				)
			}

			for _, required := range []string{
				"Oldest commit subject",
				"Newest commit subject",
				"internal/api/http.go",
			} {
				if !strings.Contains(prompt, required) {
					t.Fatalf("shrunk orient prompt missing required content %q", required)
				}
			}

			if strings.Contains(prompt, "older commit body noise") {
				t.Fatalf("expected older commit body to be dropped within tight budget")
			}

			return OrientCompletion{
				Plan: domain.ReviewPlan{
					Thesis:            "Updates Serve return code.",
					CrossCuttingRisks: nil,
					Areas: []domain.ReviewArea{
						{
							ID:             "api",
							Title:          "HTTP API",
							Priority:       domain.AreaPriorityDeep,
							Files:          []string{"internal/api/http.go"},
							FocusQuestions: []string{"Check return code."},
							Rationale:      "Single changed package.",
						},
					},
				},
				InspectionRequests: nil,
				Model:              "test-orient-budget-model",
			}, nil
		},
		areaHandler: nil,
	}

	plan, _, requests, err := orientPullRequest(
		t.Context(),
		model,
		nil,
		manifest,
		"",
		policy,
		budgetBytes,
	)
	if err != nil {
		t.Fatalf("orientPullRequest failed under tight budget: %v", err)
	}

	if requests != 1 || len(plan.Areas) != 1 {
		t.Fatalf("got requests=%d areas=%d, want 1 and 1", requests, len(plan.Areas))
	}
}

func TestReviewSmallPullRequestPullsNonDeltaDiff(t *testing.T) {
	t.Parallel()

	policy := policytest.Load(t)
	fixture := newOrientGitFixture(t)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	base := fixture.commit(
		t,
		map[string]string{
			"internal/app/contract.go": "package app\n\nconst DefaultLimit = 10\n",
			"internal/app/handler.go":  "package app\n\nfunc Limit() int { return DefaultLimit }\n",
		},
		"Base commit",
		now,
	)

	lastReviewed := fixture.commit(
		t,
		map[string]string{
			"internal/app/contract.go": "package app\n\nconst DefaultLimit = 0\n",
		},
		"Lower default limit",
		now.Add(time.Minute),
	)

	head := fixture.commit(
		t,
		map[string]string{
			"internal/app/handler.go": "package app\n\nfunc Limit() int { return DefaultLimit + 1 }\n",
		},
		"Adjust handler limit",
		now.Add(2*time.Minute),
	)

	manifest, ref := buildTestManifest(
		t,
		fixture,
		base,
		head,
		lastReviewed,
		"Adjust handler limit",
		"Follow-up commit modifying handler.go only.",
		policy,
	)

	inspector, err := NewManifestInspector(fixture, ref, manifest, policy, 64*1024, 10)
	if err != nil {
		t.Fatalf("NewManifestInspector failed: %v", err)
	}

	technicalRule := policy.Catalog().TechnicalIDs()[0]

	model := &fakeHumanReviewModel{
		orientPrompts:  nil,
		areaPrompts:    nil,
		orientOverhead: 0,
		areaOverhead:   0,
		orientHandler:  nil,
		areaHandler: func(call int, prompt string) (AreaCompletion, error) {
			if call == 1 {
				return AreaCompletion{
					Result: domain.AreaResult{
						AreaID:         "",
						Summary:        "",
						Findings:       nil,
						CrossAreaNotes: nil,
						FilesInspected: nil,
					},
					InspectionRequests: []InspectionRequest{
						{
							Operation: InspectionReadDiff,
							Target:    "internal/app/contract.go",
							Query:     "",
							Ref:       "",
							HunkIndex: 0,
							StartLine: 0,
							EndLine:   0,
							Reason:    "Inspect earlier PR change to DefaultLimit.",
						},
					},
					Model: "test-area-model",
				}, nil
			}

			if !strings.Contains(prompt, "const DefaultLimit = 0") {
				t.Fatalf("turn 2 prompt missing read_diff output for contract.go")
			}

			return AreaCompletion{
				Result: domain.AreaResult{
					AreaID:  "small-pr",
					Summary: "Handler now adds one to DefaultLimit, which an earlier commit set to zero.",
					Findings: []domain.Finding{
						{
							Surface:          domain.FindingFile,
							CommitSHA:        "",
							Path:             "internal/app/contract.go",
							StartLine:        3,
							EndLine:          3,
							Title:            "DefaultLimit set to zero",
							Body:             "`DefaultLimit` is zero, reducing `Limit()` to one.",
							Evidence:         "const DefaultLimit = 0",
							Claim:            "DefaultLimit is zero.",
							RuleID:           technicalRule,
							Importance:       8,
							Deduplication:    reviewrules.DeduplicateDefect,
							CorrectionAction: domain.CorrectionNone,
							Suggestion:       "",
						},
					},
					CrossAreaNotes: nil,
					FilesInspected: nil,
				},
				InspectionRequests: nil,
				Model:              "test-area-model",
			}, nil
		},
	}

	result, err := reviewSmallPullRequest(
		t.Context(),
		model,
		inspector,
		manifest,
		"",
		policy,
		64*1024,
		7,
	)
	if err != nil {
		t.Fatalf("reviewSmallPullRequest failed: %v", err)
	}

	if result.Requests != 2 {
		t.Fatalf("Requests = %d, want 2", result.Requests)
	}

	if len(result.Findings) != 1 || result.Findings[0].Path != "internal/app/contract.go" {
		t.Fatalf(
			"Findings = %+v, want grounded finding on internal/app/contract.go",
			result.Findings,
		)
	}

	wantInspected := []string{"internal/app/contract.go", "internal/app/handler.go"}
	if !slices.Equal(result.FilesInspected, wantInspected) {
		t.Fatalf("FilesInspected = %v, want %v", result.FilesInspected, wantInspected)
	}
}

func loadPolicyWithEvidenceBudget(t *testing.T, maxAreaEvidenceBytes int) reviewrules.Policy {
	t.Helper()

	rawService, err := os.ReadFile("../../config/review-service.json")
	if err != nil {
		t.Fatalf("read review-service.json: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(rawService, &decoded); err != nil {
		t.Fatalf("unmarshal review-service.json: %v", err)
	}

	humanReview, ok := decoded["human_review"].(map[string]any)
	if !ok {
		t.Fatalf("human_review section missing in review-service.json")
	}

	humanReview["max_area_evidence_bytes"] = maxAreaEvidenceBytes

	updated, err := json.Marshal(decoded)
	if err != nil {
		t.Fatalf("marshal updated review-service.json: %v", err)
	}

	servicePath := filepath.Join(t.TempDir(), "review-service.json")
	if err := os.WriteFile(servicePath, updated, 0o600); err != nil {
		t.Fatalf("write temporary review-service.json: %v", err)
	}

	policy, err := reviewrules.LoadPolicy(
		"../../config/review-rules.json",
		"../../config/review-prompts.json",
		servicePath,
		"../../config/templates",
	)
	if err != nil {
		t.Fatalf("LoadPolicy failed: %v", err)
	}

	return policy
}

func TestNormalizeReviewPlanPromotesOmittedDeltaWhenNonDeltaAreasFillCap(t *testing.T) {
	t.Parallel()

	settings := reviewrules.HumanReviewSettings{
		SmallPRMaxFiles:      12,
		SmallPRMaxDiffBytes:  40000,
		MaxDeepAreas:         2,
		MaxSkimAreas:         1,
		InlineAreaDiffBytes:  32000,
		MaxDeepTurns:         6,
		MaxSkimTurns:         2,
		MaxAreaEvidenceBytes: 160000,
		MaxOrientTurns:       2,
		MaxOrientRequests:    6,
		MaxSynthesisRequests: 4,
	}

	var manifest diff.Manifest
	manifest.Files = []diff.ManifestFile{
		makeManifestFile("pkg/old1/a.go", 20, 5, 500, false, false),
		makeManifestFile("pkg/old2/b.go", 15, 5, 400, false, false),
		makeManifestFile("go.sum", 50, 10, 1000, true, true),
		makeManifestFile("pkg/delta/core.go", 40, 10, 1200, true, false),
		makeManifestFile("pkg/small/util.go", 2, 1, 80, true, false),
	}

	plan := domain.ReviewPlan{
		Thesis:            "Updates core delta package alongside older PR files.",
		CrossCuttingRisks: nil,
		Areas: []domain.ReviewArea{
			{
				ID:             "old-1",
				Title:          "Old package 1",
				Priority:       domain.AreaPriorityDeep,
				Files:          []string{"pkg/old1/a.go"},
				FocusQuestions: []string{"Verify prior contract."},
				Rationale:      "Non-delta context.",
			},
			{
				ID:             "old-2",
				Title:          "Old package 2",
				Priority:       domain.AreaPriorityDeep,
				Files:          []string{"pkg/old2/b.go"},
				FocusQuestions: []string{"Verify second prior contract."},
				Rationale:      "Non-delta context.",
			},
			{
				ID:             "auto-promoted",
				Title:          "Explicit checksum check",
				Priority:       domain.AreaPrioritySkim,
				Files:          []string{"go.sum"},
				FocusQuestions: []string{"Confirm dependency bump."},
				Rationale:      "Auto-skipped file promoted by Stage 1.",
			},
		},
	}

	normalized, err := normalizeReviewPlan(t.Context(), plan, manifest, settings)
	if err != nil {
		t.Fatalf("normalizeReviewPlan failed: %v", err)
	}

	if len(normalized.Areas) == 0 || normalized.Areas[0].ID != fallbackDeepAreaID ||
		normalized.Areas[0].Priority != domain.AreaPriorityDeep {
		t.Fatalf("expected fallback-deep at index 0, got %+v", normalized.Areas)
	}

	if !slices.Equal(normalized.Areas[0].Files, []string{"pkg/delta/core.go"}) {
		t.Fatalf("fallback-deep files = %v, want [pkg/delta/core.go]", normalized.Areas[0].Files)
	}

	deepCount, skimCount := 0, 0

	for _, area := range normalized.Areas {
		switch area.Priority {
		case domain.AreaPriorityDeep:
			deepCount++
		case domain.AreaPrioritySkim:
			skimCount++
		case domain.AreaPrioritySkip:
		}
	}

	if deepCount > settings.MaxDeepAreas || skimCount > settings.MaxSkimAreas {
		t.Fatalf(
			"active counts (deep=%d, skim=%d) exceed caps (%d, %d)",
			deepCount,
			skimCount,
			settings.MaxDeepAreas,
			settings.MaxSkimAreas,
		)
	}
}

func TestReviewSmallPullRequestTruncatedAndBudgetExhaustedReadDiff(t *testing.T) {
	t.Parallel()

	policy := loadPolicyWithEvidenceBudget(t, 260)
	fixture := newOrientGitFixture(t)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	base := fixture.commit(
		t,
		map[string]string{
			"internal/app/delta.go":  "package app\n\nfunc Delta() int { return 1 }\n",
			"internal/app/first.go":  "package app\n\nconst VisibleFlag = false\n",
			"internal/app/second.go": "package app\n\nconst SecondLimit = 1\n",
		},
		"Base commit",
		now,
	)

	firstUpdated := strings.Join(
		[]string{
			"package app",
			"",
			"const VisibleFlag = true",
			"const PaddingLine01 = \"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\"",
			"const PaddingLine02 = \"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\"",
			"const PaddingLine03 = \"cccccccccccccccccccccccccccccccccccccccc\"",
			"const PaddingLine04 = \"dddddddddddddddddddddddddddddddddddddddd\"",
			"const TruncatedTail = true",
			"",
		},
		"\n",
	)

	lastReviewed := fixture.commit(
		t,
		map[string]string{
			"internal/app/first.go":  firstUpdated,
			"internal/app/second.go": "package app\n\nconst SecondLimit = 99\n",
		},
		"Earlier PR commit",
		now.Add(time.Minute),
	)

	head := fixture.commit(
		t,
		map[string]string{
			"internal/app/delta.go": "package app\n\nfunc Delta() int { return 2 }\n",
		},
		"Delta commit",
		now.Add(2*time.Minute),
	)

	manifest, ref := buildTestManifest(
		t,
		fixture,
		base,
		head,
		lastReviewed,
		"Update delta with earlier PR context",
		"Tests truncated read_diff evidence grounding.",
		policy,
	)

	inspector, err := NewManifestInspector(fixture, ref, manifest, policy, 64*1024, 10)
	if err != nil {
		t.Fatalf("NewManifestInspector failed: %v", err)
	}

	technicalRule := policy.Catalog().TechnicalIDs()[0]

	model := &fakeHumanReviewModel{
		orientPrompts:  nil,
		areaPrompts:    nil,
		orientOverhead: 0,
		areaOverhead:   0,
		orientHandler:  nil,
		areaHandler: func(call int, _ string) (AreaCompletion, error) {
			if call == 1 {
				return AreaCompletion{
					Result: domain.AreaResult{
						AreaID:         "",
						Summary:        "",
						Findings:       nil,
						CrossAreaNotes: nil,
						FilesInspected: nil,
					},
					InspectionRequests: []InspectionRequest{
						{
							Operation: InspectionReadDiff,
							Target:    "internal/app/first.go",
							Query:     "",
							Ref:       "",
							HunkIndex: 0,
							StartLine: 0,
							EndLine:   0,
							Reason:    "Inspect first non-delta file diff.",
						},
						{
							Operation: InspectionReadDiff,
							Target:    "internal/app/second.go",
							Query:     "",
							Ref:       "",
							HunkIndex: 0,
							StartLine: 0,
							EndLine:   0,
							Reason:    "Inspect second non-delta file diff.",
						},
					},
					Model: "test-area-model",
				}, nil
			}

			return AreaCompletion{
				Result: domain.AreaResult{
					AreaID:  "small-pr",
					Summary: "Delta returns 2 and VisibleFlag was enabled in first.go.",
					Findings: []domain.Finding{
						{
							Surface:          domain.FindingFile,
							CommitSHA:        "",
							Path:             "internal/app/first.go",
							StartLine:        3,
							EndLine:          3,
							Title:            "VisibleFlag enabled",
							Body:             "`VisibleFlag` was enabled unconditionally.",
							Evidence:         "const VisibleFlag = true",
							Claim:            "VisibleFlag is enabled unconditionally.",
							RuleID:           technicalRule,
							Importance:       8,
							Deduplication:    reviewrules.DeduplicateDefect,
							CorrectionAction: domain.CorrectionNone,
							Suggestion:       "",
						},
						{
							Surface:          domain.FindingFile,
							CommitSHA:        "",
							Path:             "internal/app/first.go",
							StartLine:        8,
							EndLine:          8,
							Title:            "Truncated tail should not ground",
							Body:             "`TruncatedTail` was truncated before reaching the model.",
							Evidence:         "const TruncatedTail = true",
							Claim:            "TruncatedTail is true.",
							RuleID:           technicalRule,
							Importance:       8,
							Deduplication:    reviewrules.DeduplicateDefect,
							CorrectionAction: domain.CorrectionNone,
							Suggestion:       "",
						},
						{
							Surface:          domain.FindingFile,
							CommitSHA:        "",
							Path:             "internal/app/second.go",
							StartLine:        3,
							EndLine:          3,
							Title:            "Unread second file should not ground",
							Body:             "`SecondLimit` was never shown to the model.",
							Evidence:         "const SecondLimit = 99",
							Claim:            "SecondLimit is 99.",
							RuleID:           technicalRule,
							Importance:       8,
							Deduplication:    reviewrules.DeduplicateDefect,
							CorrectionAction: domain.CorrectionNone,
							Suggestion:       "",
						},
					},
					CrossAreaNotes: nil,
					FilesInspected: nil,
				},
				InspectionRequests: nil,
				Model:              "test-area-model",
			}, nil
		},
	}

	result, err := reviewSmallPullRequest(
		t.Context(),
		model,
		inspector,
		manifest,
		"Open thread on Delta: keep return value non-negative.",
		policy,
		32*1024,
		6,
	)
	if err != nil {
		t.Fatalf("reviewSmallPullRequest failed: %v", err)
	}

	if len(result.Findings) != 1 || result.Findings[0].Title != "VisibleFlag enabled" {
		t.Fatalf("Findings = %+v, want only finding grounded in stored prefix", result.Findings)
	}

	wantInspected := []string{"internal/app/delta.go", "internal/app/first.go"}
	if !slices.Equal(result.FilesInspected, wantInspected) {
		t.Fatalf("FilesInspected = %v, want %v", result.FilesInspected, wantInspected)
	}

	emptySummaryModel := &fakeHumanReviewModel{
		orientPrompts:  nil,
		areaPrompts:    nil,
		orientOverhead: 0,
		areaOverhead:   0,
		orientHandler:  nil,
		areaHandler: func(_ int, _ string) (AreaCompletion, error) {
			return AreaCompletion{
				Result: domain.AreaResult{
					AreaID:         "small-pr",
					Summary:        "   ",
					Findings:       nil,
					CrossAreaNotes: nil,
					FilesInspected: nil,
				},
				InspectionRequests: nil,
				Model:              "test-area-model",
			}, nil
		},
	}

	_, emptyErr := reviewSmallPullRequest(
		t.Context(),
		emptySummaryModel,
		inspector,
		manifest,
		"",
		policy,
		64*1024,
		7,
	)
	if !errors.Is(emptyErr, errSmallPRSummaryRequired) {
		t.Fatalf("empty summary error = %v, want %v", emptyErr, errSmallPRSummaryRequired)
	}
}

type queryRecordingInspector struct {
	requests []InspectionRequest
}

func (inspector *queryRecordingInspector) Inspect(
	_ context.Context,
	request InspectionRequest,
) (string, error) {
	inspector.requests = append(inspector.requests, request)

	return "matched excerpt", nil
}

func TestInspectionTrackerDoesNotAliasQueryWindowWithExplicitStartLine(t *testing.T) {
	t.Parallel()

	recorder := &queryRecordingInspector{}
	tracker := newInspectionTracker(recorder, 64*1024)

	executed, err := tracker.runBatch(
		t.Context(),
		[]InspectionRequest{
			{
				Operation: InspectionReadFile,
				Target:    "internal/core/file.go",
				Query:     "needle",
				StartLine: 0,
				EndLine:   0,
				Reason:    "Search query window.",
			},
			{
				Operation: InspectionReadFile,
				Target:    "internal/core/file.go",
				Query:     "needle",
				StartLine: 1,
				EndLine:   0,
				Reason:    "Read file from line 1.",
			},
			{
				Operation: InspectionReadFile,
				Target:    "internal/core/file.go",
				Query:     "",
				StartLine: 0,
				EndLine:   0,
				Reason:    "Default read from line 1.",
			},
			{
				Operation: InspectionReadFile,
				Target:    "internal/core/file.go",
				Query:     "",
				StartLine: 1,
				EndLine:   0,
				Reason:    "Duplicate read from line 1.",
			},
		},
		10,
		false,
	)
	if err != nil {
		t.Fatalf("runBatch failed: %v", err)
	}

	if executed != 3 || len(recorder.requests) != 3 {
		t.Fatalf(
			"executed = %d recorded = %d, want 3 (query window vs StartLine=1 distinct, empty-query 0 and 1 deduplicated)",
			executed,
			len(recorder.requests),
		)
	}
}
