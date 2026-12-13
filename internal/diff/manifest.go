package diff

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/go-enry/go-enry/v2"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/gitattributes"

	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

const (
	defaultManifestCommitLimit = 500
	maximumGuidanceFileBytes   = 8 * 1024
	submoduleHashHexLength     = 40
	manifestTruncatedSuffix    = "\n[truncated]"
	manifestAttrFalse          = "false"
)

var (
	errManifestSourceRequired   = errors.New("manifest source is required")
	errManifestBaseRequired     = errors.New("pull request base commit is required")
	errManifestHeadRequired     = errors.New("pull request head commit is required")
	errManifestFileNotFound     = errors.New("file is not present in the pull request manifest")
	errManifestInvalidHunkIndex = errors.New("diff hunk index is out of range")
	errManifestInvalidLineRange = errors.New("diff line range is invalid")
	errManifestDiffRangeEmpty   = errors.New("diff does not overlap the requested line range")
)

// FileAtRefReader reads pinned file bytes and metadata at any commit SHA.
type FileAtRefReader interface {
	ReadFileAtRef(
		ctx context.Context,
		installationID int64,
		repo domain.Repository,
		filePath string,
		ref domain.HeadSHA,
	) (githubapp.FileContent, error)
}

// ManifestSource reads local Git comparisons, commit history, and pinned files.
type ManifestSource interface {
	githubapp.SnapshotDiffSource
}

type pullRequestCommitLister interface {
	ListPullRequestCommits(
		ctx context.Context,
		installationID int64,
		repo domain.Repository,
		number int,
	) ([]githubapp.PullRequestCommit, error)
}

// HunkSummary summarizes one unified diff hunk and its changed symbols.
type HunkSummary struct {
	Index    int      `json:"index"`
	Header   string   `json:"header"`
	OldStart int      `json:"old_start"`
	OldCount int      `json:"old_count"`
	NewStart int      `json:"new_start"`
	NewCount int      `json:"new_count"`
	Symbols  []string `json:"symbols,omitempty"`
}

// ManifestFile summarizes one changed file from merge_base to head.
type ManifestFile struct {
	Path              string            `json:"path"`
	PreviousPath      string            `json:"previous_path,omitempty"`
	Status            string            `json:"status"`
	Additions         int               `json:"additions"`
	Deletions         int               `json:"deletions"`
	PatchBytes        int               `json:"patch_bytes"`
	InDelta           bool              `json:"in_delta"`
	IsBinary          bool              `json:"is_binary"`
	IsSubmodule       bool              `json:"is_submodule"`
	Attributes        map[string]string `json:"attributes,omitempty"`
	AutoSkip          bool              `json:"auto_skip"`
	AutoSkipReason    string            `json:"auto_skip_reason,omitempty"`
	Patch             string            `json:"-"`
	ChangedRightLines map[int]struct{}  `json:"-"`
	ChangedRightHunks map[int]int       `json:"-"`
	Hunks             []HunkSummary     `json:"hunks,omitempty"`
}

// Manifest stores the canonical pull request diff summary and repo guidance.
type Manifest struct {
	PullRequest  githubapp.PullRequest         `json:"pull_request"`
	MergeBase    domain.HeadSHA                `json:"merge_base"`
	LastReviewed domain.HeadSHA                `json:"last_reviewed"`
	Files        []ManifestFile                `json:"files"`
	Commits      []githubapp.PullRequestCommit `json:"commits"`
	Metadata     []MetadataSource              `json:"metadata"`
	RepoGuidance string                        `json:"repo_guidance"`
}

type goSymbolSpan struct {
	name      string
	startLine int
	endLine   int
}

type manifestAttributeCache struct {
	reader   FileAtRefReader
	ref      domain.PullRequestRef
	stacks   map[attributesLocation][]gitattributes.MatchAttribute
	contents map[attributesLocation][]byte
}

type manifestBuilder struct {
	source      ManifestSource
	ref         domain.PullRequestRef
	pullRequest githubapp.PullRequest
	mergeBase   domain.HeadSHA
	attrCache   *manifestAttributeCache
	policy      reviewrules.Policy
}

// BuildManifest builds a lightweight pull request manifest from a snapshot.
//
// Canonical patches and line coordinates always use merge_base..head. When
// lastReviewed is an ancestor of head, only files changed since lastReviewed
// set InDelta to true.
//
// Example:
//
//	manifest, err := BuildManifest(
//		ctx,
//		source,
//		ref,
//		pullRequest,
//		lastReviewed,
//		policy,
//	)
//	if err != nil {
//		return err
//	}
//	_ = manifest.Files
func BuildManifest(
	ctx context.Context,
	source ManifestSource,
	ref domain.PullRequestRef,
	pullRequest githubapp.PullRequest,
	lastReviewed domain.HeadSHA,
	policy reviewrules.Policy,
) (Manifest, error) {
	if source == nil {
		return Manifest{}, errManifestSourceRequired
	}

	if pullRequest.Base == "" {
		return Manifest{}, errManifestBaseRequired
	}

	if pullRequest.Head == "" {
		return Manifest{}, errManifestHeadRequired
	}

	comparison, err := source.CompareTrees(
		ctx,
		ref.InstallationID,
		ref.Repository,
		pullRequest.Base,
		pullRequest.Head,
	)
	if err != nil {
		slog.WarnContext(ctx, "Compare pull request trees failed", "err", err)

		return Manifest{}, fmt.Errorf("compare pull request trees: %w", err)
	}

	mergeBase := comparison.MergeBase
	if mergeBase == "" {
		mergeBase = pullRequest.Base
	}

	builder := &manifestBuilder{
		source:      source,
		ref:         ref,
		pullRequest: pullRequest,
		mergeBase:   mergeBase,
		attrCache:   newManifestAttributeCache(source, ref),
		policy:      policy,
	}

	allInDelta, deltaPaths, err := builder.resolveDelta(ctx, lastReviewed)
	if err != nil {
		return Manifest{}, err
	}

	commits, err := builder.loadCommits(ctx)
	if err != nil {
		return Manifest{}, err
	}

	sortedFiles := slices.Clone(comparison.Files)
	slices.SortFunc(
		sortedFiles,
		func(left githubapp.ChangedFile, right githubapp.ChangedFile) int {
			return strings.Compare(left.Path, right.Path)
		},
	)

	manifestFiles := make([]ManifestFile, 0, len(sortedFiles))

	for _, changedFile := range sortedFiles {
		inDelta := allInDelta
		if !allInDelta {
			_, inDelta = deltaPaths[changedFile.Path]
		}

		manifestFile, buildErr := builder.buildFile(ctx, changedFile, inDelta)
		if buildErr != nil {
			return Manifest{}, buildErr
		}

		manifestFiles = append(manifestFiles, manifestFile)
	}

	repoGuidance, err := builder.loadRepoGuidance(ctx)
	if err != nil {
		return Manifest{}, err
	}

	return Manifest{
		PullRequest:  pullRequest,
		MergeBase:    mergeBase,
		LastReviewed: lastReviewed,
		Files:        manifestFiles,
		Commits:      commits,
		Metadata:     PullRequestMetadata(pullRequest, commits),
		RepoGuidance: repoGuidance,
	}, nil
}

// BuildIncrementalDiff builds a manifest containing only the files to review.
//
// When lastReviewed is non-empty and is an ancestor of pullRequest.Head, the
// function compares lastReviewed..pullRequest.Head directly and constructs
// ManifestFile entries only for files changed in that delta. When lastReviewed
// is empty, unreachable, or not an ancestor of pullRequest.Head, the function
// falls back to comparing merge_base..pullRequest.Head.
//
// Example:
//
//	manifest, err := BuildIncrementalDiff(
//		ctx,
//		source,
//		ref,
//		pullRequest,
//		lastReviewed,
//		policy,
//	)
//	if err != nil {
//		return err
//	}
//	_ = manifest.Files
func BuildIncrementalDiff(
	ctx context.Context,
	source ManifestSource,
	ref domain.PullRequestRef,
	pullRequest githubapp.PullRequest,
	lastReviewed domain.HeadSHA,
	policy reviewrules.Policy,
) (Manifest, error) {
	if source == nil {
		return Manifest{}, errManifestSourceRequired
	}

	if pullRequest.Base == "" {
		return Manifest{}, errManifestBaseRequired
	}

	if pullRequest.Head == "" {
		return Manifest{}, errManifestHeadRequired
	}

	comparison, useIncremental, err := compareIncrementalOrFull(
		ctx,
		source,
		ref,
		pullRequest,
		lastReviewed,
	)
	if err != nil {
		return Manifest{}, err
	}

	mergeBase := comparison.MergeBase
	if mergeBase == "" {
		if useIncremental {
			mergeBase = lastReviewed
		} else {
			mergeBase = pullRequest.Base
		}
	}

	builder := &manifestBuilder{
		source:      source,
		ref:         ref,
		pullRequest: pullRequest,
		mergeBase:   mergeBase,
		attrCache:   newManifestAttributeCache(source, ref),
		policy:      policy,
	}

	commits, err := builder.loadCommits(ctx)
	if err != nil {
		return Manifest{}, err
	}

	sortedFiles := slices.Clone(comparison.Files)
	slices.SortFunc(
		sortedFiles,
		func(left githubapp.ChangedFile, right githubapp.ChangedFile) int {
			return strings.Compare(left.Path, right.Path)
		},
	)

	manifestFiles := make([]ManifestFile, 0, len(sortedFiles))

	for _, changedFile := range sortedFiles {
		manifestFile, buildErr := builder.buildFile(ctx, changedFile, true)
		if buildErr != nil {
			return Manifest{}, buildErr
		}

		manifestFiles = append(manifestFiles, manifestFile)
	}

	repoGuidance, err := builder.loadRepoGuidance(ctx)
	if err != nil {
		return Manifest{}, err
	}

	return Manifest{
		PullRequest:  pullRequest,
		MergeBase:    mergeBase,
		LastReviewed: lastReviewed,
		Files:        manifestFiles,
		Commits:      commits,
		Metadata:     PullRequestMetadata(pullRequest, commits),
		RepoGuidance: repoGuidance,
	}, nil
}

func compareIncrementalOrFull(
	ctx context.Context,
	source ManifestSource,
	ref domain.PullRequestRef,
	pullRequest githubapp.PullRequest,
	lastReviewed domain.HeadSHA,
) (githubapp.Comparison, bool, error) {
	if lastReviewed != "" {
		var (
			delta githubapp.Comparison
			err   error
		)

		if incremental, available := source.(incrementalSource); available {
			delta, err = incremental.CompareIncremental(
				ctx,
				ref.InstallationID,
				ref.Repository,
				lastReviewed,
				pullRequest,
			)
		} else {
			delta, err = source.CompareTrees(
				ctx,
				ref.InstallationID,
				ref.Repository,
				lastReviewed,
				pullRequest.Head,
			)
		}

		if err == nil {
			if delta.MergeBase == lastReviewed {
				return delta, true, nil
			}

			slog.WarnContext(
				ctx,
				"Previous reviewed commit diverged from head; falling back to full pull request diff",
				slog.String("last_reviewed", string(lastReviewed)),
				slog.String("merge_base", string(delta.MergeBase)),
			)
		} else {
			if ctx.Err() != nil {
				return githubapp.Comparison{}, false, fmt.Errorf("compare incremental delta: %w", err)
			}

			if !manifestBaseUnreachable(err) {
				return githubapp.Comparison{}, false, fmt.Errorf("compare incremental delta: %w", err)
			}

			slog.WarnContext(
				ctx,
				"Previous reviewed commit is unreachable; falling back to full pull request diff",
				slog.String("last_reviewed", string(lastReviewed)),
				slog.String("err", err.Error()),
			)
		}
	}

	comparison, err := source.CompareTrees(
		ctx,
		ref.InstallationID,
		ref.Repository,
		pullRequest.Base,
		pullRequest.Head,
	)
	if err != nil {
		slog.WarnContext(ctx, "Compare pull request trees failed", "err", err)

		return githubapp.Comparison{}, false, fmt.Errorf("compare pull request trees: %w", err)
	}

	return comparison, false, nil
}

// ReadFileDiff formats a manifest file's unified diff and returns its anchors.
//
// Pass hunkIndex, startLine, and endLine as zero to read the complete patch.
// A positive hunkIndex selects one 1-based hunk. Positive line bounds select
// hunks overlapping that right-side line range.
//
// Example:
//
//	text, rows, err := ReadFileDiff(manifest, "main.go", 1, 0, 0)
//	if err != nil {
//		return err
//	}
//	_, _ = text, rows
func ReadFileDiff(
	manifest Manifest,
	filePath string,
	hunkIndex int,
	startLine int,
	endLine int,
) (string, []ChangedSourceRow, error) {
	if hunkIndex < 0 {
		return "", nil, errManifestInvalidHunkIndex
	}

	if startLine < 0 || endLine < 0 || (endLine > 0 && endLine < startLine) {
		return "", nil, errManifestInvalidLineRange
	}

	file, found := findManifestFile(manifest.Files, filePath)
	if !found {
		slog.Warn("Manifest file diff target not found", "path", filePath)

		return "", nil, fmt.Errorf("%w: %s", errManifestFileNotFound, filePath)
	}

	header := formatManifestDiffHeader(manifest, file)
	if file.IsBinary {
		if hunkIndex > 0 {
			return "", nil, errManifestInvalidHunkIndex
		}

		return header + "Binary file; unified text diff is unavailable.\n",
			[]ChangedSourceRow{}, nil
	}

	if strings.TrimSpace(file.Patch) == "" {
		if hunkIndex > 0 {
			return "", nil, errManifestInvalidHunkIndex
		}

		return header + "The file does not contain textual diff hunks.\n", []ChangedSourceRow{}, nil
	}

	parsed, err := parsePatch(file.Patch)
	if err != nil {
		slog.Warn("Parse manifest patch failed", "path", file.Path, "err", err)

		return "", nil, fmt.Errorf("parse manifest patch for %s: %w", file.Path, err)
	}

	selected, err := selectManifestHunks(parsed.hunks, hunkIndex, startLine, endLine)
	if err != nil {
		return "", nil, err
	}

	var output strings.Builder
	output.WriteString(header)

	rows := make([]ChangedSourceRow, 0)

	for index, hunk := range selected {
		if index > 0 {
			output.WriteByte('\n')
		}

		output.WriteString(hunk.text)
		output.WriteByte('\n')

		rows = append(rows, changedHunkRows(file.Path, hunk)...)
	}

	return output.String(), rows, nil
}

// FileAttributesAtRef resolves effective .gitattributes values at one revision.
//
// The helper treats missing .gitattributes files as empty so a repository
// without attribute files returns an empty map without error.
//
// Example:
//
//	attrs, err := FileAttributesAtRef(ctx, reader, ref, "src/app.go", head)
//	if err != nil {
//		return err
//	}
//	_ = attrs
func FileAttributesAtRef(
	ctx context.Context,
	reader FileAtRefReader,
	ref domain.PullRequestRef,
	filePath string,
	revision domain.HeadSHA,
) (map[string]string, error) {
	cache := newManifestAttributeCache(reader, ref)

	return cache.forPath(ctx, filePath, revision)
}

// SetSourceMetadata records repository metadata outside the file bytes.
//
// Submodule pointers store their repository URL metadata so IsSubmodule
// reports true when inspection loads pinned files outside Collect.
//
// Example:
//
//	file := &FileContext{Path: "vendor/sub"}
//	file.SetSourceMetadata("Submodule repository: https://github.com/org/sub")
//	fmt.Println(file.IsSubmodule())
//	// Output:
//	// true
func (file *FileContext) SetSourceMetadata(metadata string) {
	file.sourceMetadata = metadata
}

func (builder *manifestBuilder) resolveDelta(
	ctx context.Context,
	lastReviewed domain.HeadSHA,
) (bool, map[string]struct{}, error) {
	if lastReviewed == "" {
		return true, nil, nil
	}

	var (
		comparison githubapp.Comparison
		err        error
	)

	if incremental, available := builder.source.(incrementalSource); available {
		comparison, err = incremental.CompareIncremental(
			ctx,
			builder.ref.InstallationID,
			builder.ref.Repository,
			lastReviewed,
			builder.pullRequest,
		)
	} else {
		comparison, err = builder.source.CompareTrees(
			ctx,
			builder.ref.InstallationID,
			builder.ref.Repository,
			lastReviewed,
			builder.pullRequest.Head,
		)
	}

	if err != nil {
		if ctx.Err() != nil {
			return false, nil, fmt.Errorf("compare incremental delta: %w", err)
		}

		if manifestBaseUnreachable(err) {
			slog.WarnContext(
				ctx,
				"Previous reviewed commit is unreachable; marking all manifest files in delta",
				slog.String("last_reviewed", string(lastReviewed)),
				slog.String("err", err.Error()),
			)

			return true, nil, nil
		}

		return false, nil, fmt.Errorf("compare incremental delta: %w", err)
	}

	if comparison.MergeBase != lastReviewed {
		slog.WarnContext(
			ctx,
			"Previous reviewed commit diverged from head; marking all manifest files in delta",
			slog.String("last_reviewed", string(lastReviewed)),
			slog.String("merge_base", string(comparison.MergeBase)),
		)

		return true, nil, nil
	}

	deltaPaths := make(map[string]struct{}, len(comparison.Files))
	for _, file := range comparison.Files {
		deltaPaths[file.Path] = struct{}{}
	}

	return false, deltaPaths, nil
}

func manifestBaseUnreachable(err error) bool {
	if _, unavailable := errors.AsType[*githubapp.IncrementalHistoryUnavailableError](
		err,
	); unavailable {
		return true
	}

	if errors.Is(err, plumbing.ErrObjectNotFound) {
		return true
	}

	if apiErr, ok := errors.AsType[githubapp.APIError](err); ok {
		return apiErr.StatusCode == http.StatusNotFound ||
			apiErr.StatusCode == http.StatusUnprocessableEntity
	}

	return false
}

func (builder *manifestBuilder) loadCommits(
	ctx context.Context,
) ([]githubapp.PullRequestCommit, error) {
	commits, err := builder.source.ListLocalCommits(
		ctx,
		builder.ref.InstallationID,
		builder.ref.Repository,
		builder.mergeBase,
		builder.pullRequest.Head,
		defaultManifestCommitLimit,
	)
	if err == nil {
		return commits, nil
	}

	if ctx.Err() != nil {
		return nil, fmt.Errorf("list local pull request commits: %w", err)
	}

	lister, ok := builder.source.(pullRequestCommitLister)
	if !ok {
		return nil, fmt.Errorf("list local pull request commits: %w", err)
	}

	slog.WarnContext(
		ctx,
		"Local commit walk failed; falling back to pull request commits endpoint",
		slog.String("err", err.Error()),
	)

	fallback, fallbackErr := lister.ListPullRequestCommits(
		ctx,
		builder.ref.InstallationID,
		builder.ref.Repository,
		builder.ref.Number,
	)
	if fallbackErr != nil {
		return nil, fmt.Errorf("list fallback pull request commits: %w", fallbackErr)
	}

	if len(fallback) > defaultManifestCommitLimit {
		fallback = fallback[:defaultManifestCommitLimit]
	}

	return fallback, nil
}

func (builder *manifestBuilder) buildFile(
	ctx context.Context,
	changedFile githubapp.ChangedFile,
	inDelta bool,
) (ManifestFile, error) {
	isBinary := fileLooksBinary(changedFile.Status, changedFile.Patch)

	content, err := builder.readFileContent(ctx, changedFile, isBinary)
	if err != nil {
		return ManifestFile{}, err
	}

	if changedFile.Status != githubapp.FileStatusRemoved &&
		path.Base(changedFile.Path) == ".gitattributes" &&
		len(content.Data) > 0 {
		builder.attrCache.remember(changedFile.Path, builder.pullRequest.Head, content.Data)
	}

	isSubmodule := manifestFileIsSubmodule(changedFile.Patch, content)
	if !isBinary && !isSubmodule && len(content.Data) > 0 &&
		(!utf8.Valid(content.Data) || enry.IsBinary(content.Data)) {
		isBinary = true
	}

	attrPath, attrRev := builder.attributeTarget(changedFile)

	attributes, err := builder.attrCache.forPath(ctx, attrPath, attrRev)
	if err != nil {
		return ManifestFile{}, err
	}

	contentText := ""
	if !isBinary {
		contentText = string(content.Data)
	}

	additions := changedFile.Additions
	deletions := changedFile.Deletions
	changedRightLines := map[int]struct{}{}
	changedRightHunks := map[int]int{}
	hunks := make([]HunkSummary, 0)

	if !isBinary && strings.TrimSpace(changedFile.Patch) != "" {
		parsed, parseErr := parsePatch(changedFile.Patch)
		if parseErr == nil {
			changedRightLines = parsed.changedLines
			changedRightHunks = parsed.lineHunks

			if !changedFile.ChangeCountsKnown {
				additions, deletions = countParsedPatchLines(parsed.hunks)
			}

			hunks = buildHunkSummaries(
				changedFile.Path,
				changedFile.Status,
				contentText,
				parsed.hunks,
			)
		}
	}

	autoSkip, autoSkipReason := evaluateManifestAutoSkip(
		changedFile.Path,
		isBinary,
		isSubmodule,
		contentText,
		attributes,
		builder.policy,
	)

	return ManifestFile{
		Path:              changedFile.Path,
		PreviousPath:      changedFile.PreviousPath,
		Status:            changedFile.Status,
		Additions:         additions,
		Deletions:         deletions,
		PatchBytes:        len(changedFile.Patch),
		InDelta:           inDelta,
		IsBinary:          isBinary,
		IsSubmodule:       isSubmodule,
		Attributes:        attributes,
		AutoSkip:          autoSkip,
		AutoSkipReason:    autoSkipReason,
		Patch:             changedFile.Patch,
		ChangedRightLines: changedRightLines,
		ChangedRightHunks: changedRightHunks,
		Hunks:             hunks,
	}, nil
}

func (builder *manifestBuilder) readFileContent(
	ctx context.Context,
	changedFile githubapp.ChangedFile,
	isBinary bool,
) (githubapp.FileContent, error) {
	if isBinary || changedFile.Oversized != nil {
		return githubapp.FileContent{Data: nil, Metadata: ""}, nil
	}

	targetPath, targetRef := builder.attributeTarget(changedFile)

	content, err := builder.source.ReadFileAtRef(
		ctx,
		builder.ref.InstallationID,
		builder.ref.Repository,
		targetPath,
		targetRef,
	)
	if err == nil {
		return content, nil
	}

	if manifestFileNotFound(err) {
		return githubapp.FileContent{Data: nil, Metadata: ""}, nil
	}

	slog.WarnContext(ctx, "Read manifest file failed", "path", targetPath, "err", err)

	return githubapp.FileContent{}, fmt.Errorf(
		"read manifest file %s at %s: %w",
		targetPath,
		targetRef,
		err,
	)
}

func (builder *manifestBuilder) attributeTarget(
	changedFile githubapp.ChangedFile,
) (string, domain.HeadSHA) {
	if changedFile.Status != githubapp.FileStatusRemoved {
		return changedFile.Path, builder.pullRequest.Head
	}

	if changedFile.PreviousPath != "" {
		return changedFile.PreviousPath, builder.mergeBase
	}

	return changedFile.Path, builder.mergeBase
}

func manifestFileIsSubmodule(patch string, content githubapp.FileContent) bool {
	if strings.HasPrefix(content.Metadata, "Submodule repository: ") {
		return true
	}

	for line := range strings.SplitSeq(patch, "\n") {
		trimmed := strings.TrimPrefix(strings.TrimPrefix(line, "+"), "-")
		if after, ok := strings.CutPrefix(trimmed, "Subproject commit "); ok {
			if len(strings.TrimSpace(after)) == submoduleHashHexLength {
				return true
			}
		}
	}

	return false
}

func countParsedPatchLines(hunks []parsedHunk) (int, int) {
	additions := 0
	deletions := 0

	for _, hunk := range hunks {
		for _, row := range strings.Split(hunk.text, "\n")[1:] {
			switch {
			case strings.HasPrefix(row, "+"):
				additions++
			case strings.HasPrefix(row, "-"):
				deletions++
			}
		}
	}

	return additions, deletions
}

func buildHunkSummaries(
	filePath string,
	status string,
	content string,
	hunks []parsedHunk,
) []HunkSummary {
	var goSpans []goSymbolSpan
	if strings.HasSuffix(filePath, ".go") && content != "" {
		goSpans = parseGoSymbolSpans(filePath, content)
	}

	summaries := make([]HunkSummary, 0, len(hunks))

	for index, hunk := range hunks {
		var symbols []string
		if len(goSpans) > 0 {
			symbols = matchGoHunkSymbols(goSpans, hunk, status == githubapp.FileStatusRemoved)
		}

		if len(symbols) == 0 {
			if contextLabel := hunkHeaderContext(hunk.header); contextLabel != "" {
				symbols = []string{contextLabel}
			}
		}

		summaries = append(
			summaries,
			HunkSummary{
				Index:    index + 1,
				Header:   hunk.header,
				OldStart: hunk.coordinates.oldStart,
				OldCount: hunk.coordinates.oldCount,
				NewStart: hunk.coordinates.newStart,
				NewCount: hunk.coordinates.newCount,
				Symbols:  symbols,
			},
		)
	}

	return summaries
}

func parseGoSymbolSpans(filePath string, content string) []goSymbolSpan {
	fileSet := token.NewFileSet()

	parsedFile, err := parser.ParseFile(fileSet, filePath, content, 0)
	if err != nil {
		return nil
	}

	spans := make([]goSymbolSpan, 0, len(parsedFile.Decls))

	for _, decl := range parsedFile.Decls {
		switch typed := decl.(type) {
		case *ast.FuncDecl:
			spans = append(
				spans,
				goSymbolSpan{
					name:      goFuncSymbolName(typed),
					startLine: fileSet.Position(typed.Pos()).Line,
					endLine:   fileSet.Position(typed.End()).Line,
				},
			)
		case *ast.GenDecl:
			if typed.Tok != token.TYPE {
				continue
			}

			for _, spec := range typed.Specs {
				typeSpec, ok := spec.(*ast.TypeSpec)
				if !ok || typeSpec.Name == nil {
					continue
				}

				spans = append(
					spans,
					goSymbolSpan{
						name:      typeSpec.Name.Name,
						startLine: fileSet.Position(typeSpec.Pos()).Line,
						endLine:   fileSet.Position(typeSpec.End()).Line,
					},
				)
			}
		}
	}

	return spans
}

func goFuncSymbolName(decl *ast.FuncDecl) string {
	if decl.Name == nil {
		return ""
	}

	if decl.Recv == nil || len(decl.Recv.List) == 0 {
		return decl.Name.Name
	}

	receiverName := goExprTypeName(decl.Recv.List[0].Type)
	if receiverName == "" {
		return decl.Name.Name
	}

	return receiverName + "." + decl.Name.Name
}

func goExprTypeName(expr ast.Expr) string {
	switch typed := expr.(type) {
	case *ast.Ident:
		return typed.Name
	case *ast.StarExpr:
		return goExprTypeName(typed.X)
	case *ast.IndexExpr:
		return goExprTypeName(typed.X)
	case *ast.IndexListExpr:
		return goExprTypeName(typed.X)
	default:
		return ""
	}
}

func matchGoHunkSymbols(spans []goSymbolSpan, hunk parsedHunk, removed bool) []string {
	touched := hunkEditedLines(hunk, removed)
	if len(touched) == 0 {
		return nil
	}

	symbols := make([]string, 0)

	for _, span := range spans {
		if span.name == "" {
			continue
		}

		if spanOverlapsLines(span, touched) && !slices.Contains(symbols, span.name) {
			symbols = append(symbols, span.name)
		}
	}

	return symbols
}

func hunkEditedLines(hunk parsedHunk, removed bool) []int {
	oldLine := hunk.coordinates.oldStart
	newLine := hunk.coordinates.newStart
	lines := make([]int, 0)

	for _, row := range strings.Split(hunk.text, "\n")[1:] {
		switch {
		case strings.HasPrefix(row, "+"):
			if !removed {
				lines = append(lines, newLine)
			}

			newLine++
		case strings.HasPrefix(row, "-"):
			if removed {
				lines = append(lines, oldLine)
			} else if newLine > 0 {
				lines = append(lines, newLine)
			}

			oldLine++
		case strings.HasPrefix(row, " "):
			oldLine++
			newLine++
		}
	}

	if len(lines) > 0 {
		return lines
	}

	if removed && hunk.coordinates.oldStart > 0 {
		return []int{hunk.coordinates.oldStart}
	}

	if hunk.coordinates.newStart > 0 {
		return []int{hunk.coordinates.newStart}
	}

	return nil
}

func spanOverlapsLines(span goSymbolSpan, lines []int) bool {
	for _, line := range lines {
		if line >= span.startLine && line <= span.endLine {
			return true
		}
	}

	return false
}

func hunkHeaderContext(header string) string {
	prefix := hunkHeaderPattern.FindString(header)
	if prefix == "" {
		return ""
	}

	return strings.TrimSpace(strings.TrimPrefix(header, prefix))
}

func evaluateManifestAutoSkip(
	filePath string,
	isBinary bool,
	isSubmodule bool,
	content string,
	attributes map[string]string,
	policy reviewrules.Policy,
) (bool, string) {
	if isSubmodule || policy.RequiresFileContentReview(filePath) {
		return false, ""
	}

	settings := policy.FileClassification()
	generatedSuppressed := attributes["linguist-generated"] == manifestAttrFalse

	for _, detector := range settings.TrustedDetectors {
		if generatedSuppressed && detector.Kind == reviewrules.ContentGenerated {
			continue
		}

		if !policy.AllowsContentExclusion(detector.Kind) {
			continue
		}

		if matchManifestDetector(detector, filePath, isBinary, content, attributes, policy) {
			return true, detector.Reason
		}
	}

	for _, exclusion := range settings.PathExclusions {
		if generatedSuppressed && exclusion.Kind == reviewrules.ContentGenerated {
			continue
		}

		if !policy.AllowsContentExclusion(exclusion.Kind) {
			continue
		}

		if manifestPathMatches(exclusion.Pattern, filePath) {
			return true, exclusion.Reason
		}
	}

	return false, ""
}

func matchManifestDetector(
	detector reviewrules.FileDetector,
	filePath string,
	isBinary bool,
	content string,
	attributes map[string]string,
	policy reviewrules.Policy,
) bool {
	settings := policy.FileClassification()

	switch detector.Detector {
	case reviewrules.DetectorGenerated:
		return enry.IsGenerated(filePath, []byte(content))
	case reviewrules.DetectorHeader:
		return policy.MatchesFileClassificationHeader(
			truncateUTF8ByBytes(content, settings.MaximumHeaderBytes),
		)
	case reviewrules.DetectorVendor:
		return attributes["linguist-vendored"] != manifestAttrFalse && enry.IsVendor(filePath)
	case reviewrules.DetectorBinary:
		return isBinary || enry.IsBinary([]byte(content))
	case reviewrules.DetectorGeneratedAttribute, reviewrules.DetectorVendorAttribute:
		return attributes[string(detector.Detector)] == "true"
	default:
		return false
	}
}

func manifestPathMatches(pattern string, filePath string) bool {
	if strings.Contains(pattern, "/") {
		matched, _ := path.Match(pattern, filePath)

		return matched
	}

	matched, _ := path.Match(pattern, path.Base(filePath))

	return matched
}

func truncateUTF8ByBytes(text string, limit int) string {
	if limit <= 0 || len(text) <= limit {
		return text
	}

	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}

	return text[:cut]
}

func (builder *manifestBuilder) loadRepoGuidance(ctx context.Context) (string, error) {
	sections := make([]string, 0)

	agentSection, found, err := builder.readGuidanceFile(ctx, "AGENTS.md")
	if err != nil {
		return "", err
	}

	if found {
		sections = append(sections, agentSection)
	} else {
		claudeSection, claudeFound, claudeErr := builder.readGuidanceFile(ctx, "CLAUDE.md")
		if claudeErr != nil {
			return "", claudeErr
		}

		if claudeFound {
			sections = append(sections, claudeSection)
		}
	}

	readmeSection, readmeFound, err := builder.readGuidanceFile(ctx, "README.md")
	if err != nil {
		return "", err
	}

	if readmeFound {
		sections = append(sections, readmeSection)
	}

	return strings.Join(sections, "\n\n"), nil
}

func (builder *manifestBuilder) readGuidanceFile(
	ctx context.Context,
	filePath string,
) (string, bool, error) {
	content, err := builder.source.ReadFileAtRef(
		ctx,
		builder.ref.InstallationID,
		builder.ref.Repository,
		filePath,
		builder.pullRequest.Head,
	)
	if err != nil {
		if manifestFileNotFound(err) {
			return "", false, nil
		}

		slog.WarnContext(ctx, "Read repository guidance failed", "path", filePath, "err", err)

		return "", false, fmt.Errorf("read repository guidance %s: %w", filePath, err)
	}

	if !utf8.Valid(content.Data) || enry.IsBinary(content.Data) {
		return "", false, nil
	}

	text := strings.TrimSpace(string(content.Data))
	if text == "" {
		return "", false, nil
	}

	if len(text) > maximumGuidanceFileBytes {
		budget := max(0, maximumGuidanceFileBytes-len(manifestTruncatedSuffix))
		text = truncateUTF8ByBytes(text, budget) + manifestTruncatedSuffix
	}

	return "File: " + filePath + "\n" + text, true, nil
}

func manifestFileNotFound(err error) bool {
	if errors.Is(err, githubapp.ErrSnapshotFileNotFound) || errors.Is(err, os.ErrNotExist) {
		return true
	}

	if apiErr, ok := errors.AsType[githubapp.APIError](err); ok {
		return apiErr.StatusCode == http.StatusNotFound
	}

	return false
}

func newManifestAttributeCache(
	reader FileAtRefReader,
	ref domain.PullRequestRef,
) *manifestAttributeCache {
	return &manifestAttributeCache{
		reader:   reader,
		ref:      ref,
		stacks:   make(map[attributesLocation][]gitattributes.MatchAttribute),
		contents: make(map[attributesLocation][]byte),
	}
}

func (cache *manifestAttributeCache) remember(
	filePath string,
	revision domain.HeadSHA,
	content []byte,
) {
	location := attributesLocation{revision: revision, directory: path.Dir(filePath)}
	cache.contents[location] = slices.Clone(content)
}

func (cache *manifestAttributeCache) forPath(
	ctx context.Context,
	filePath string,
	revision domain.HeadSHA,
) (map[string]string, error) {
	stack, err := cache.stack(ctx, path.Dir(filePath), revision)
	if err != nil {
		return nil, err
	}

	return effectiveAttributes(stack, strings.Split(filePath, "/")), nil
}

func (cache *manifestAttributeCache) stack(
	ctx context.Context,
	directory string,
	revision domain.HeadSHA,
) ([]gitattributes.MatchAttribute, error) {
	location := attributesLocation{revision: revision, directory: directory}
	if existing, ok := cache.stacks[location]; ok {
		return existing, nil
	}

	var (
		stack      []gitattributes.MatchAttribute
		domainPath []string
	)

	if directory != "." {
		parent, err := cache.stack(ctx, path.Dir(directory), revision)
		if err != nil {
			return nil, err
		}

		stack = append(stack, parent...)
		domainPath = strings.Split(directory, "/")
	}

	attributePath := path.Join(directory, ".gitattributes")

	content, exists := cache.contents[location]
	if !exists {
		loaded, err := cache.reader.ReadFileAtRef(
			ctx,
			cache.ref.InstallationID,
			cache.ref.Repository,
			attributePath,
			revision,
		)
		if err != nil {
			if manifestFileNotFound(err) {
				cache.stacks[location] = stack

				return stack, nil
			}

			slog.WarnContext(
				ctx,
				"Load manifest attributes failed",
				"path",
				attributePath,
				"err",
				err,
			)

			return nil, fmt.Errorf("load attributes %s at %s: %w", attributePath, revision, err)
		}

		content = loaded.Data
	}

	patterns, err := gitattributes.ReadAttributes(
		bytes.NewReader(content),
		domainPath,
		directory == ".",
	)
	if err != nil {
		slog.WarnContext(ctx, "Parse manifest attributes failed", "path", attributePath, "err", err)

		return nil, fmt.Errorf("parse attributes %s at %s: %w", attributePath, revision, err)
	}

	stack = append(stack, patterns...)
	cache.stacks[location] = stack

	return stack, nil
}

func findManifestFile(files []ManifestFile, filePath string) (ManifestFile, bool) {
	for _, file := range files {
		if file.Path == filePath {
			return file, true
		}
	}

	var empty ManifestFile

	return empty, false
}

func formatManifestDiffHeader(manifest Manifest, file ManifestFile) string {
	var header strings.Builder
	header.WriteString("File: " + file.Path + "\nStatus: " + file.Status + "\n")

	if file.PreviousPath != "" {
		header.WriteString("Previous path: " + file.PreviousPath + "\n")
	}

	if manifest.MergeBase != "" {
		header.WriteString("Merge base: " + string(manifest.MergeBase) + "\n")
	}

	if manifest.PullRequest.Head != "" {
		header.WriteString("Head: " + string(manifest.PullRequest.Head) + "\n")
	}

	return header.String()
}

func selectManifestHunks(
	hunks []parsedHunk,
	hunkIndex int,
	startLine int,
	endLine int,
) ([]parsedHunk, error) {
	if hunkIndex > 0 {
		if hunkIndex > len(hunks) {
			return nil, errManifestInvalidHunkIndex
		}

		selected := hunks[hunkIndex-1]
		if (startLine > 0 || endLine > 0) && !hunkOverlapsRange(selected, startLine, endLine) {
			return nil, errManifestDiffRangeEmpty
		}

		return []parsedHunk{selected}, nil
	}

	if startLine == 0 && endLine == 0 {
		return hunks, nil
	}

	selected := make([]parsedHunk, 0)

	for _, hunk := range hunks {
		if hunkOverlapsRange(hunk, startLine, endLine) {
			selected = append(selected, hunk)
		}
	}

	if len(selected) == 0 {
		return nil, errManifestDiffRangeEmpty
	}

	return selected, nil
}

func hunkOverlapsRange(hunk parsedHunk, startLine int, endLine int) bool {
	effectiveStart := max(1, startLine)

	effectiveEnd := endLine
	if effectiveEnd == 0 {
		effectiveEnd = math.MaxInt
	}

	hunkStart := hunk.coordinates.newStart
	hunkEnd := hunk.coordinates.newStart + max(hunk.coordinates.newCount-1, 0)

	return hunkEnd >= effectiveStart && hunkStart <= effectiveEnd
}
