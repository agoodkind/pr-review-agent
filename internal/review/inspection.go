package review

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/go-enry/go-enry/v2"

	"goodkind.io/gklog"

	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

// Inspector performs read-only evidence operations for one reviewed repository head.
type Inspector interface {
	Inspect(context.Context, InspectionRequest) (string, error)
}

// InspectionSource supplies immutable repository reads and local literal search.
type InspectionSource interface {
	diff.Source
	GetFileContent(
		context.Context,
		int64,
		domain.Repository,
		string,
		domain.HeadSHA,
	) (githubapp.FileContent, error)
	SearchRepository(context.Context, int64, domain.Repository, string) ([]string, error)
}

// ManifestInspectionSource reads pinned files at any commit SHA and searches.
type ManifestInspectionSource interface {
	ReadFileAtRef(
		ctx context.Context,
		installationID int64,
		repo domain.Repository,
		filePath string,
		ref domain.HeadSHA,
	) (githubapp.FileContent, error)
	SearchRepository(
		ctx context.Context,
		installationID int64,
		repo domain.Repository,
		query string,
	) ([]string, error)
}

// ManifestInspector performs read-only evidence operations against a manifest.
type ManifestInspector struct {
	inspector *repositoryInspector
}

type repositoryInspector struct {
	source         InspectionSource
	manifestSource ManifestInspectionSource
	collector      *diff.Collector
	ref            domain.PullRequestRef
	files          []diff.FileContext
	manifest       *diff.Manifest
	policy         reviewrules.Policy
	maximumBytes   int
	maximumResults int
	publicClient   *http.Client
	diffPathsMu    sync.Mutex
	diffPaths      map[string]struct{}
}

type contentRefAdapter struct {
	manifestSource ManifestInspectionSource
	source         InspectionSource
}

func (adapter contentRefAdapter) ReadFileAtRef(
	ctx context.Context,
	installationID int64,
	repo domain.Repository,
	filePath string,
	ref domain.HeadSHA,
) (githubapp.FileContent, error) {
	if adapter.manifestSource != nil {
		content, err := adapter.manifestSource.ReadFileAtRef(
			ctx,
			installationID,
			repo,
			filePath,
			ref,
		)
		if err != nil {
			slog.WarnContext(
				ctx,
				"Read manifest file at revision failed",
				"path",
				filePath,
				"revision",
				ref,
				"err",
				err,
			)

			return githubapp.FileContent{}, fmt.Errorf("read file %s at %s: %w", filePath, ref, err)
		}

		return content, nil
	}

	content, err := adapter.source.GetFileContent(ctx, installationID, repo, filePath, ref)
	if err != nil {
		slog.WarnContext(
			ctx,
			"Read inspection file at revision failed",
			"path",
			filePath,
			"revision",
			ref,
			"err",
			err,
		)

		return githubapp.FileContent{}, fmt.Errorf("read file %s at %s: %w", filePath, ref, err)
	}

	return content, nil
}

var (
	errInspectionExcluded = errors.New("content policy excludes this inspection target")
	errInspectionBytes    = errors.New("inspection source exceeds the configured byte limit")
	errInspectionSource   = errors.New(
		"inspection requires a source and positive byte and result limits",
	)
	errInspectionDiffUnavailable = errors.New(
		"diff inspection requires an attached pull request manifest",
	)
	errInspectionBaseUnavailable = errors.New(
		"base file inspection requires a pull request manifest with a merge base",
	)
	errInspectionNestedSubmodule = errors.New(
		"nested submodule source is outside the parent review scope",
	)
)

// NewManifestInspector creates an inspector backed by a pull request manifest.
//
// The inspector serves read_diff from the manifest, reads files at either head
// or merge base, searches the snapshot, and records read diff paths.
//
// Example:
//
//	inspector, err := NewManifestInspector(
//		source,
//		ref,
//		manifest,
//		policy,
//		byteLimit,
//		resultLimit,
//	)
//	if err != nil {
//		return err
//	}
//	_ = inspector.InspectedDiffPaths()
func NewManifestInspector(
	source ManifestInspectionSource,
	ref domain.PullRequestRef,
	manifest diff.Manifest,
	policy reviewrules.Policy,
	maximumBytes int,
	maximumResults int,
) (*ManifestInspector, error) {
	if source == nil || maximumBytes <= 0 || maximumResults <= 0 {
		return nil, errInspectionSource
	}

	if _, err := domain.ParseHeadSHA(string(ref.Head)); err != nil {
		slog.Warn("Inspection head validation failed", "err", err)
		return nil, fmt.Errorf("inspection requires an immutable reviewed head: %w", err)
	}

	if manifest.MergeBase != "" {
		if _, err := domain.ParseHeadSHA(string(manifest.MergeBase)); err != nil {
			slog.Warn("Inspection merge base validation failed", "err", err)
			return nil, fmt.Errorf("inspection requires an immutable merge base: %w", err)
		}
	}

	manifestCopy := manifest
	manifestCopy.Files = slices.Clone(manifest.Files)

	return &ManifestInspector{
		inspector: &repositoryInspector{
			source:         nil,
			manifestSource: source,
			collector:      nil,
			ref:            ref,
			files:          nil,
			manifest:       &manifestCopy,
			policy:         policy,
			maximumBytes:   maximumBytes,
			maximumResults: maximumResults,
			publicClient:   newPublicInspectionClient(),
			diffPathsMu:    sync.Mutex{},
			diffPaths:      make(map[string]struct{}),
		},
	}, nil
}

// Inspect executes one read-only evidence request against the manifest.
//
// Supported operations are read_diff, read_file, search_repository, and
// read_url.
//
// Example:
//
//	evidence, err := inspector.Inspect(ctx, request)
//	if err != nil {
//		return err
//	}
//	_ = evidence
func (inspector *ManifestInspector) Inspect(
	ctx context.Context,
	request InspectionRequest,
) (string, error) {
	return inspector.inspector.Inspect(ctx, request)
}

// InspectedDiffPaths returns the sorted unique file paths read via read_diff.
//
// The returned slice is a fresh copy safe for concurrent callers.
//
// Example:
//
//	paths := inspector.InspectedDiffPaths()
//	fmt.Println(paths) // ["service.go"]
func (inspector *ManifestInspector) InspectedDiffPaths() []string {
	return inspector.inspector.InspectedDiffPaths()
}

// NewInspector creates an inspector for one immutable review head.
//
// The inspector restricts source operations to the supplied repository,
// content policy, byte limit, and result limit.
//
// For example:
//
//	inspector, err := NewInspector(
//		source,
//		ref,
//		files,
//		policy,
//		byteLimit,
//		resultLimit,
//	)
//	if err != nil {
//		return err
//	}
//	fmt.Println(inspector != nil)
func NewInspector(
	source InspectionSource,
	ref domain.PullRequestRef,
	files []diff.FileContext,
	policy reviewrules.Policy,
	maximumBytes int,
	maximumResults int,
) (Inspector, error) {
	if source == nil || maximumBytes <= 0 || maximumResults <= 0 {
		return nil, errors.New("inspection requires a source and positive byte and result limits")
	}

	if _, err := domain.ParseHeadSHA(string(ref.Head)); err != nil {
		slog.Warn("Inspection head validation failed", "err", err)
		return nil, fmt.Errorf("inspection requires an immutable reviewed head: %w", err)
	}

	return &repositoryInspector{
		source:         source,
		manifestSource: nil,
		collector:      diff.NewCollector(source),
		ref:            ref,
		files:          slices.Clone(files),
		manifest:       nil,
		policy:         policy,
		maximumBytes:   maximumBytes,
		maximumResults: maximumResults,
		publicClient:   newPublicInspectionClient(),
		diffPathsMu:    sync.Mutex{},
		diffPaths:      make(map[string]struct{}),
	}, nil
}

func (inspector *repositoryInspector) Inspect(
	ctx context.Context,
	request InspectionRequest,
) (string, error) {
	if err := request.Validate(); err != nil {
		return "", err
	}

	switch request.Operation {
	case InspectionReadDiff:
		return inspector.readDiff(ctx, request)
	case InspectionReadFile:
		return inspector.readFile(ctx, request)
	case InspectionSearchRepository:
		return inspector.search(ctx, request)
	case InspectionReadURL:
		return inspector.readURL(ctx, request)
	default:
		return "", errors.New("unsupported inspection operation")
	}
}

func (inspector *repositoryInspector) InspectedDiffPaths() []string {
	inspector.diffPathsMu.Lock()
	defer inspector.diffPathsMu.Unlock()

	paths := make([]string, 0, len(inspector.diffPaths))
	for filePath := range inspector.diffPaths {
		paths = append(paths, filePath)
	}

	slices.Sort(paths)

	return paths
}

func (inspector *repositoryInspector) recordDiffPath(filePath string) {
	inspector.diffPathsMu.Lock()
	defer inspector.diffPathsMu.Unlock()

	inspector.diffPaths[filePath] = struct{}{}
}

func (inspector *repositoryInspector) readDiff(
	ctx context.Context,
	request InspectionRequest,
) (string, error) {
	if inspector.manifest == nil {
		return "", errInspectionDiffUnavailable
	}

	if err := inspectionPath(request.Target, false); err != nil {
		return "", err
	}

	diffText, rows, err := diff.ReadFileDiff(
		*inspector.manifest,
		request.Target,
		request.HunkIndex,
		request.StartLine,
		request.EndLine,
	)
	if err != nil {
		slog.WarnContext(ctx, "Read manifest diff failed", "path", request.Target, "err", err)

		return "", fmt.Errorf("read manifest diff %s: %w", request.Target, err)
	}

	anchors, err := json.Marshal(rows)
	if err != nil {
		slog.WarnContext(ctx, "Encode manifest diff anchors failed", "err", err)

		return "", fmt.Errorf("encode manifest diff anchors: %w", err)
	}

	output := diffText + "\nChanged source rows:\n" + string(anchors) + "\n"
	if len(output) > inspector.maximumBytes {
		return "", errInspectionBytes
	}

	inspector.recordDiffPath(request.Target)

	return output, nil
}

func inspectionPath(filePath string, allowRoot bool) error {
	if allowRoot && (filePath == "" || filePath == ".") {
		return nil
	}

	if filePath == "" || filePath == "." || path.IsAbs(filePath) ||
		path.Clean(filePath) != filePath ||
		strings.HasPrefix(filePath, "../") ||
		strings.ContainsAny(filePath, "\\\r\n\x00") {
		return errors.New("inspection requires an exact repository-relative path")
	}

	return nil
}

func (inspector *repositoryInspector) loadFile(
	ctx context.Context,
	filePath string,
) (diff.FileContext, error) {
	if inspector.manifestSource != nil && inspector.collector == nil {
		return inspector.loadFileAtRef(ctx, filePath, inspector.ref.Head)
	}

	logger := gklog.L(ctx)

	if err := inspectionPath(filePath, false); err != nil {
		return diff.FileContext{}, err
	}

	if err := inspector.checkSubmoduleNesting(filePath); err != nil {
		return diff.FileContext{}, err
	}

	for _, file := range inspector.files {
		if file.Path == filePath && file.Status != "removed" && file.CoverageComplete {
			if err := inspector.checkContent(file); err != nil {
				return diff.FileContext{}, err
			}

			return file, nil
		}
	}

	file, err := inspector.collector.CollectInspectionFile(ctx, inspector.ref, filePath)
	if err != nil {
		logger.WarnContext(
			ctx,
			"Load supporting repository source failed",
			"path",
			filePath,
			"err",
			err,
		)

		return diff.FileContext{}, fmt.Errorf(
			"collect pinned inspection source %s: %w",
			filePath,
			err,
		)
	}

	if err := inspector.checkContent(file); err != nil {
		return diff.FileContext{}, err
	}

	return file, nil
}

func (inspector *repositoryInspector) checkSubmoduleNesting(filePath string) error {
	for _, file := range inspector.files {
		if file.IsSubmodule() && strings.HasPrefix(filePath, file.Path+"/") {
			return errInspectionNestedSubmodule
		}
	}

	if inspector.manifest != nil {
		for _, file := range inspector.manifest.Files {
			if file.IsSubmodule && strings.HasPrefix(filePath, file.Path+"/") {
				return errInspectionNestedSubmodule
			}
		}
	}

	return nil
}

func (inspector *repositoryInspector) fileReader() contentRefAdapter {
	return contentRefAdapter{
		manifestSource: inspector.manifestSource,
		source:         inspector.source,
	}
}

func (inspector *repositoryInspector) loadFileAtRef(
	ctx context.Context,
	filePath string,
	revision domain.HeadSHA,
) (diff.FileContext, error) {
	logger := gklog.L(ctx)

	if err := inspectionPath(filePath, false); err != nil {
		return diff.FileContext{}, err
	}

	if err := inspector.checkSubmoduleNesting(filePath); err != nil {
		return diff.FileContext{}, err
	}

	reader := inspector.fileReader()

	content, err := reader.ReadFileAtRef(
		ctx,
		inspector.ref.InstallationID,
		inspector.ref.Repository,
		filePath,
		revision,
	)
	if err != nil {
		logger.WarnContext(
			ctx,
			"Read pinned inspection source at revision failed",
			"path",
			filePath,
			"revision",
			revision,
			"err",
			err,
		)

		return diff.FileContext{}, fmt.Errorf(
			"read pinned inspection source %s at %s: %w",
			filePath,
			revision,
			err,
		)
	}

	attributes, err := diff.FileAttributesAtRef(ctx, reader, inspector.ref, filePath, revision)
	if err != nil {
		logger.WarnContext(
			ctx,
			"Read pinned inspection attributes at revision failed",
			"path",
			filePath,
			"revision",
			revision,
			"err",
			err,
		)

		return diff.FileContext{}, fmt.Errorf(
			"read pinned inspection attributes %s at %s: %w",
			filePath,
			revision,
			err,
		)
	}

	file := diff.FileContext{
		Path:              filePath,
		Status:            "context",
		Patch:             "",
		CurrentContent:    string(content.Data),
		Oversized:         nil,
		OversizedPreview:  "",
		Attributes:        attributes,
		ChangedRightLines: nil,
		ChangedRightHunks: nil,
		CoverageComplete:  true,
		Gap:               diff.CoverageGapNone,
	}
	file.SetSourceMetadata(content.Metadata)

	if err := inspector.checkContent(file); err != nil {
		return diff.FileContext{}, err
	}

	return file, nil
}

func (inspector *repositoryInspector) checkContent(file diff.FileContext) error {
	if !utf8.ValidString(file.CurrentContent) || enry.IsBinary([]byte(file.CurrentContent)) {
		slog.Warn(
			"Binary inspection content requires another inspection method",
			"path",
			file.Path,
			"err",
			errInspectionExcluded,
		)

		return fmt.Errorf(
			"%w: binary content requires another inspection method",
			errInspectionExcluded,
		)
	}

	if excluded, _ := diff.ShouldAutoSkipFile(
		file.Path,
		file.Gap == diff.CoverageGapBinary,
		file.IsSubmodule(),
		file.CurrentContent,
		file.Attributes,
		inspector.policy,
	); excluded {
		return errInspectionExcluded
	}

	if !inspector.policy.RequiresFileContentReview(file.Path) {
		for _, prefix := range inspector.policy.FileClassification().UncertainContentPrefixes {
			if strings.HasPrefix(strings.TrimSpace(file.CurrentContent), prefix) {
				slog.Warn(
					"Opaque inspection content does not establish source behavior",
					"path",
					file.Path,
					"err",
					errInspectionExcluded,
				)

				return fmt.Errorf(
					"%w: opaque content does not establish source behavior",
					errInspectionExcluded,
				)
			}
		}
	}

	return nil
}

func (inspector *repositoryInspector) readFile(
	ctx context.Context,
	request InspectionRequest,
) (string, error) {
	targetRef := inspector.ref.Head
	identityLabel := "Head"

	var (
		file diff.FileContext
		err  error
	)

	if request.Ref == "base" {
		if inspector.manifest == nil || inspector.manifest.MergeBase == "" {
			return "", errInspectionBaseUnavailable
		}

		targetRef = inspector.manifest.MergeBase
		identityLabel = "Base"
		file, err = inspector.loadFileAtRef(ctx, request.Target, targetRef)
	} else {
		file, err = inspector.loadFile(ctx, request.Target)
	}

	if errors.Is(err, githubapp.ErrSnapshotFileNotFound) {
		result, marshalErr := json.Marshal(
			struct {
				Status string         `json:"status"`
				Path   string         `json:"path"`
				Ref    string         `json:"ref,omitempty"`
				Head   domain.HeadSHA `json:"head"`
			}{
				Status: "not_found",
				Path:   request.Target,
				Ref:    request.Ref,
				Head:   targetRef,
			},
		)
		if marshalErr != nil {
			slog.WarnContext(ctx, "Encode missing inspection source", "err", marshalErr)
			return "", fmt.Errorf("encode missing inspection source: %w", marshalErr)
		}

		if len(result) > inspector.maximumBytes {
			return "", errInspectionBytes
		}

		return string(result), nil
	}

	if err != nil {
		return "", err
	}

	identity := "Repository file: " + file.Path + "\n" + identityLabel + ": " + string(targetRef)

	start, end, err := inspectionQueryRange(file.CurrentContent, request)
	if err != nil {
		return "", err
	}

	return inspectionExcerpt(
		identity,
		file.CurrentContent,
		start,
		end,
		inspector.maximumBytes,
		false,
	)
}

func (inspector *repositoryInspector) search(
	ctx context.Context,
	request InspectionRequest,
) (string, error) {
	logger := gklog.L(ctx)

	if err := inspectionPath(request.Target, true); err != nil {
		return "", err
	}

	if strings.TrimSpace(request.Query) == "" || strings.ContainsAny(request.Query, "\r\n\x00") {
		return "", errors.New("repository search requires a nonempty literal query")
	}

	paths, err := inspector.searchRepository(ctx, request.Query)
	if err != nil {
		logger.WarnContext(ctx, "Discover repository inspection candidates failed", "err", err)
		return "", fmt.Errorf("discover repository inspection candidates: %w", err)
	}

	candidates := inspector.candidatePaths(paths, request)

	var output strings.Builder
	output.WriteString(
		"Repository search checks the private snapshot at the reviewed head. " +
			"Content policy and result limits restrict the returned evidence.\n",
	)
	fmt.Fprintf(
		&output,
		"Literal query: %s\nVerified head: %s\n",
		request.Query,
		inspector.ref.Head,
	)

	if output.Len() > inspector.maximumBytes {
		return "", errors.New("inspection search metadata exceeds the configured byte limit")
	}

	matched := 0

	for _, candidate := range candidates {
		excerpt, err := inspector.searchMatch(
			ctx,
			candidate,
			request.Query,
			inspector.maximumBytes-output.Len()-1,
		)
		if err != nil {
			if matched > 0 && errors.Is(err, errInspectionBytes) {
				return output.String(), nil
			}

			return "", err
		}

		if excerpt == "" {
			continue
		}

		output.WriteString(excerpt + "\n")

		matched++
	}

	if matched == 0 {
		output.WriteString(
			"The bounded candidate checks did not establish a reviewable match. Excluded or unchecked candidates may still match.\n",
		)
	}

	if output.Len() > inspector.maximumBytes {
		return "", errors.New("inspection search metadata exceeds the configured byte limit")
	}

	return output.String(), nil
}

func (inspector *repositoryInspector) searchRepository(
	ctx context.Context,
	query string,
) ([]string, error) {
	if inspector.manifestSource != nil {
		paths, err := inspector.manifestSource.SearchRepository(
			ctx,
			inspector.ref.InstallationID,
			inspector.ref.Repository,
			query,
		)
		if err != nil {
			slog.WarnContext(ctx, "Search manifest snapshot failed", "err", err)

			return nil, fmt.Errorf("search manifest snapshot: %w", err)
		}

		return paths, nil
	}

	paths, err := inspector.source.SearchRepository(
		ctx,
		inspector.ref.InstallationID,
		inspector.ref.Repository,
		query,
	)
	if err != nil {
		slog.WarnContext(ctx, "Search inspection snapshot failed", "err", err)

		return nil, fmt.Errorf("search inspection snapshot: %w", err)
	}

	return paths, nil
}

func (inspector *repositoryInspector) candidatePaths(
	discovered []string,
	request InspectionRequest,
) []string {
	if inspector.manifest == nil {
		return inspectionCandidatePaths(
			inspector.files,
			discovered,
			request,
			inspector.maximumResults,
		)
	}

	discoveredSet := make(map[string]struct{}, len(discovered))
	for _, filePath := range discovered {
		discoveredSet[filePath] = struct{}{}
	}

	candidates := make(
		[]string,
		0,
		min(len(discovered)+len(inspector.manifest.Files), inspector.maximumResults),
	)

	for _, file := range inspector.manifest.Files {
		if file.Status == githubapp.FileStatusRemoved ||
			!inspectionWithinPath(request.Target, file.Path) {
			continue
		}

		_, inDiscovered := discoveredSet[file.Path]
		if !inDiscovered && !strings.Contains(file.Patch, request.Query) {
			continue
		}

		if !slices.Contains(candidates, file.Path) {
			candidates = append(candidates, file.Path)
		}
	}

	for _, filePath := range discovered {
		if !slices.Contains(candidates, filePath) &&
			inspectionWithinPath(request.Target, filePath) {
			candidates = append(candidates, filePath)
		}
	}

	return candidates[:min(len(candidates), inspector.maximumResults)]
}

func inspectionCandidatePaths(
	files []diff.FileContext,
	discovered []string,
	request InspectionRequest,
	maximum int,
) []string {
	var candidates []string

	for _, file := range files {
		if file.Status != "removed" &&
			(strings.Contains(
				file.CurrentContent,
				request.Query,
			) || strings.Contains(file.Patch, request.Query)) &&
			inspectionWithinPath(request.Target, file.Path) {
			candidates = append(candidates, file.Path)
		}
	}

	for _, filePath := range discovered {
		if !slices.Contains(candidates, filePath) &&
			inspectionWithinPath(request.Target, filePath) {
			candidates = append(candidates, filePath)
		}
	}

	return candidates[:min(len(candidates), maximum)]
}

func inspectionWithinPath(prefix, filePath string) bool {
	return prefix == "" || prefix == "." || filePath == prefix ||
		strings.HasPrefix(filePath, prefix+"/")
}

func (inspector *repositoryInspector) searchMatch(
	ctx context.Context,
	filePath string,
	query string,
	maximumBytes int,
) (string, error) {
	logger := gklog.L(ctx)

	file, err := inspector.loadFile(ctx, filePath)
	if err != nil {
		if errors.Is(err, errInspectionExcluded) ||
			errors.Is(err, githubapp.ErrSnapshotFileNotFound) {
			return "", nil
		}

		logger.WarnContext(
			ctx,
			"Verify repository inspection candidate failed",
			"path",
			filePath,
			"err",
			err,
		)

		return "", fmt.Errorf("verify repository search candidate %s: %w", filePath, err)
	}

	for index, line := range strings.Split(file.CurrentContent, "\n") {
		if strings.Contains(line, query) {
			identity := "Verified repository match: " + filePath + "\nHead: " + string(
				inspector.ref.Head,
			)

			return inspectionExcerpt(
				identity,
				file.CurrentContent,
				index+1,
				index+1,
				maximumBytes,
				false,
			)
		}
	}

	return "", nil
}

func inspectionExcerpt(
	identity string,
	content string,
	startLine int,
	endLine int,
	maximumBytes int,
	bodyTruncated bool,
) (string, error) {
	lines, startLine, endLine, err := inspectionLineRange(content, startLine, endLine)
	if err != nil {
		return "", err
	}

	provenance := fmt.Sprintf(
		"%s\nSHA-256 of inspected text: %x\nInspected text bytes: %d\n",
		identity,
		sha256.Sum256([]byte(content)),
		len(content),
	)

	var excerpt strings.Builder

	returnedEnd := max(0, startLine-1)
	for index := startLine; index > 0 && index <= endLine; index++ {
		line := lines[index-1] + "\n"

		metadata := inspectionMetadata(
			provenance,
			startLine,
			index,
			len(lines),
			bodyTruncated || index < endLine,
		)
		if len(metadata)+excerpt.Len()+len(line) > maximumBytes {
			break
		}

		excerpt.WriteString(line)

		returnedEnd = index
	}

	if returnedEnd < startLine && endLine >= startLine {
		return "", errInspectionBytes
	}

	metadata := inspectionMetadata(
		provenance,
		startLine,
		returnedEnd,
		len(lines),
		bodyTruncated || returnedEnd < endLine,
	)
	if len(metadata)+excerpt.Len() > maximumBytes {
		return "", errInspectionBytes
	}

	return metadata + excerpt.String(), nil
}

func inspectionLineRange(content string, startLine, endLine int) ([]string, int, int, error) {
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	if content == "" {
		lines = nil
	}

	if startLine == 0 {
		startLine = 1
	}

	if endLine == 0 || endLine > len(lines) {
		endLine = len(lines)
	}

	if len(lines) == 0 && startLine == 1 && endLine == 0 {
		return lines, 0, 0, nil
	}

	if startLine < 1 || startLine > len(lines) || endLine < startLine {
		return nil, 0, 0, errors.New(
			"the requested source range does not exist in the retrieved content",
		)
	}

	return lines, startLine, endLine, nil
}

func inspectionMetadata(provenance string, start, end, total int, truncated bool) string {
	return fmt.Sprintf(
		"%sLines: %d-%d of %d\nTruncated: %t\nContent:\n",
		provenance,
		start,
		end,
		total,
		truncated,
	)
}

func inspectionQueryRange(content string, request InspectionRequest) (int, int, error) {
	if request.Query == "" || request.StartLine != 0 || request.EndLine != 0 {
		return request.StartLine, request.EndLine, nil
	}

	const contextLines = 8

	lines := strings.Split(content, "\n")
	for index, line := range lines {
		if strings.Contains(line, request.Query) {
			return max(1, index+1-contextLines), min(len(lines), index+1+contextLines), nil
		}
	}

	return 0, 0, errors.New("the requested literal query did not match the retrieved source")
}

func (inspector *repositoryInspector) readURL(
	ctx context.Context,
	request InspectionRequest,
) (string, error) {
	address, err := url.Parse(request.Target)
	if err != nil {
		return "", errors.New("inspection requires a valid public HTTPS URL")
	}

	if err := validatePublicInspectionURL(address); err != nil {
		return "", err
	}

	return inspector.readPublicURL(ctx, address, request)
}
