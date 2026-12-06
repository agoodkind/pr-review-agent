// Package diff collects pull request patches and chunks them for review.
package diff

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"goodkind.io/pr-review-agent/internal/domain"
)

var hunkHeaderPattern = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

type parsedPatch struct {
	changedLines map[int]struct{}
	lineHunks    map[int]int
	hunks        []parsedHunk
	complete     bool
}

type parsedHunk struct {
	header      string
	text        string
	coordinates hunkHeader
}

type hunkHeader struct {
	oldStart int
	oldCount int
	newStart int
	newCount int
}

type hunkParser struct {
	result       *parsedPatch
	hunkIndex    int
	hunkLines    []string
	hunkHeader   string
	hunkPosition hunkHeader
	oldLine      int
	newLine      int
	oldRemaining int
	newRemaining int
	inHunk       bool
}

// ChangedRightLines parses a patch and returns added lines with their hunk identities.
func ChangedRightLines(patch string) (map[int]struct{}, map[int]int, error) {
	result, err := parsePatch(patch)
	if err != nil {
		return nil, nil, err
	}

	return result.changedLines, result.lineHunks, nil
}

// ValidatePatchContent excludes deletion rows because they refer to the previous file.
func ValidatePatchContent(patch string, content string) error {
	parsed, err := parsePatch(patch)
	if err != nil {
		return err
	}

	if !parsed.complete || len(parsed.hunks) == 0 {
		return errors.New("patch coverage is incomplete")
	}

	lines := strings.Split(content, "\n")

	for _, hunk := range parsed.hunks {
		lineNumber := hunk.coordinates.newStart
		for _, row := range strings.Split(hunk.text, "\n")[1:] {
			if !strings.HasPrefix(row, " ") && !strings.HasPrefix(row, "+") {
				continue
			}

			if lineNumber < 1 || lineNumber > len(lines) || lines[lineNumber-1] != row[1:] {
				return fmt.Errorf("patch right line %d does not match current content", lineNumber)
			}

			lineNumber++
		}
	}

	return nil
}

// ChangedSourceRow uses original file coordinates or line numbers within one metadata field.
type ChangedSourceRow struct {
	Surface   domain.FindingSurface `json:"surface"`
	CommitSHA domain.HeadSHA        `json:"commit_sha"`
	Path      string                `json:"path"`
	RightLine int                   `json:"right_line"`
	Text      string                `json:"text"`
}

// ChangedSourceRows reads original patch coordinates independently of the display format.
func ChangedSourceRows(chunk Chunk) ([]ChangedSourceRow, error) {
	rows := make([]ChangedSourceRow, 0)

	for _, piece := range chunk.Pieces {
		if !piece.CoverageComplete || piece.Oversized {
			continue
		}

		if piece.Metadata != nil {
			source := piece.Metadata
			for index, text := range strings.Split(source.Text, "\n") {
				rows = append(
					rows,
					ChangedSourceRow{
						Surface:   source.Surface,
						CommitSHA: source.CommitSHA,
						Path:      "",
						RightLine: source.StartLine + index,
						Text:      text,
					},
				)
			}

			continue
		}

		parsed, err := parsePatch(piece.Patch)
		if err != nil {
			return nil, err
		}

		if !parsed.complete {
			return nil, errors.New("changed source rows require complete patch hunks")
		}

		for _, hunk := range parsed.hunks {
			rows = append(rows, changedHunkRows(piece.Path, hunk)...)
		}
	}

	return rows, nil
}

func changedHunkRows(path string, hunk parsedHunk) []ChangedSourceRow {
	rows := make([]ChangedSourceRow, 0)

	lineNumber := hunk.coordinates.newStart
	for _, row := range strings.Split(hunk.text, "\n")[1:] {
		if strings.HasPrefix(row, "+") {
			rows = append(
				rows,
				ChangedSourceRow{
					Surface:   domain.FindingFile,
					CommitSHA: "",
					Path:      path,
					RightLine: lineNumber,
					Text:      row[1:],
				},
			)
		}

		if strings.HasPrefix(row, " ") || strings.HasPrefix(row, "+") {
			lineNumber++
		}
	}

	return rows
}

// ValidRange reports whether every line in the inclusive range is a changed right-side line
// from the same unified diff hunk.
func ValidRange(changed map[int]struct{}, hunks map[int]int, startLine, endLine int) bool {
	if startLine < 1 || endLine < startLine {
		return false
	}

	if endLine == startLine {
		_, ok := changed[startLine]
		return ok
	}

	if hunks == nil {
		return false
	}

	firstHunk, ok := hunks[startLine]
	if !ok {
		return false
	}

	for line := startLine; line <= endLine; line++ {
		if _, exists := changed[line]; !exists {
			return false
		}

		if hunks[line] != firstHunk {
			return false
		}
	}

	return true
}

// TextEdits returns the changed lines of a complete patch, including line ending markers.
func TextEdits(patch string) ([]string, bool) {
	parsed, err := parsePatch(patch)
	if err != nil || !parsed.complete {
		return nil, false
	}

	var edits []string

	for _, hunk := range parsed.hunks {
		_, body, _ := strings.Cut(hunk.text, "\n")
		for line := range strings.SplitSeq(body, "\n") {
			if strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") ||
				strings.HasPrefix(line, "\\ ") {
				edits = append(edits, line)
			}
		}
	}

	return edits, true
}

func parsePatch(patch string) (parsedPatch, error) {
	lines := strings.Split(patch, "\n")
	result := parsedPatch{
		changedLines: make(map[int]struct{}),
		lineHunks:    make(map[int]int),
		hunks:        make([]parsedHunk, 0),
		complete:     true,
	}
	parser := hunkParser{
		result:       &result,
		hunkIndex:    -1,
		hunkLines:    nil,
		hunkHeader:   "",
		hunkPosition: hunkHeader{oldStart: 0, oldCount: 0, newStart: 0, newCount: 0},
		oldLine:      0,
		newLine:      0,
		oldRemaining: 0,
		newRemaining: 0,
		inHunk:       false,
	}

	for _, line := range lines {
		if strings.HasPrefix(line, "@@") {
			parser.finishHunk()

			header, err := parseHunkHeader(line)
			if err != nil {
				return parsedPatch{}, err
			}

			parser.startHunk(line, header)

			continue
		}

		parser.applyLine(line)
	}

	parser.finishHunk()

	return result, nil
}

func parseHunkHeader(line string) (hunkHeader, error) {
	matches := hunkHeaderPattern.FindStringSubmatch(line)
	if matches == nil {
		return hunkHeader{}, errors.New("malformed hunk header")
	}

	oldStart, err := strconv.Atoi(matches[1])
	if err != nil {
		return hunkHeader{}, errors.New("malformed hunk header")
	}

	oldCount := 1
	if matches[2] != "" {
		oldCount, err = strconv.Atoi(matches[2])
		if err != nil {
			return hunkHeader{}, errors.New("malformed hunk header")
		}
	}

	newStart, err := strconv.Atoi(matches[3])
	if err != nil {
		return hunkHeader{}, errors.New("malformed hunk header")
	}

	newCount := 1
	if matches[4] != "" {
		newCount, err = strconv.Atoi(matches[4])
		if err != nil {
			return hunkHeader{}, errors.New("malformed hunk header")
		}
	}

	if oldCount == 0 && newCount == 0 {
		return hunkHeader{}, errors.New("malformed hunk header")
	}

	return hunkHeader{
		oldStart: oldStart,
		oldCount: oldCount,
		newStart: newStart,
		newCount: newCount,
	}, nil
}

func (parser *hunkParser) startHunk(line string, header hunkHeader) {
	parser.hunkIndex++
	parser.hunkHeader = line
	parser.hunkPosition = header
	parser.hunkLines = []string{line}
	parser.inHunk = true
	parser.oldLine = header.oldStart
	parser.newLine = header.newStart
	parser.oldRemaining = header.oldCount
	parser.newRemaining = header.newCount
}

func (parser *hunkParser) finishHunk() {
	if !parser.inHunk {
		return
	}

	if parser.oldRemaining != 0 || parser.newRemaining != 0 {
		parser.result.complete = false
	}

	parser.result.hunks = append(
		parser.result.hunks,
		parsedHunk{
			header:      parser.hunkHeader,
			text:        strings.Join(parser.hunkLines, "\n"),
			coordinates: parser.hunkPosition,
		},
	)
	parser.inHunk = false
	parser.hunkLines = nil
}

func (parser *hunkParser) applyLine(line string) {
	if !parser.inHunk {
		return
	}

	parser.hunkLines = append(parser.hunkLines, line)
	if line == `\ No newline at end of file` {
		return
	}

	if line == "" {
		if parser.oldRemaining > 0 || parser.newRemaining > 0 {
			parser.result.complete = false
		}

		return
	}

	switch {
	case strings.HasPrefix(line, " "):
		parser.applyContextLine()
	case strings.HasPrefix(line, "-"):
		parser.applyDeletionLine()
	case strings.HasPrefix(line, "+"):
		parser.applyAdditionLine()
	default:
		parser.result.complete = false
	}
}

func (parser *hunkParser) applyContextLine() {
	if parser.oldRemaining == 0 || parser.newRemaining == 0 {
		parser.result.complete = false
		return
	}

	parser.oldLine++
	parser.newLine++
	parser.oldRemaining--
	parser.newRemaining--
}

func (parser *hunkParser) applyDeletionLine() {
	if parser.oldRemaining == 0 {
		parser.result.complete = false
		return
	}

	parser.oldLine++
	parser.oldRemaining--
}

func (parser *hunkParser) applyAdditionLine() {
	if parser.newRemaining == 0 {
		parser.result.complete = false
		return
	}

	parser.result.changedLines[parser.newLine] = struct{}{}
	parser.result.lineHunks[parser.newLine] = parser.hunkIndex
	parser.newLine++
	parser.newRemaining--
}

// hunkCoordinates is the "@@ -a,b +c,d @@" prefix of a hunk header.
//
// The trailing text git appends to that prefix is a line of the file itself, so
// it is dropped here: this value is published on a pull request to name a hunk
// nobody could read, and it must carry no source the reader did not ask for.
func hunkCoordinates(header string) string {
	return hunkHeaderPattern.FindString(header)
}

func formatHunkChunk(
	path string,
	status string,
	content string,
	hunk parsedHunk,
	maximumBytes int,
) string {
	prefix := "File: " + path + "\nStatus: " + status + "\n\nCurrent content:\n"
	suffix := "\n\nDiff hunk:\n" + hunk.text
	contentBudget := maximumBytes - len(prefix) - len(suffix)
	currentContent := boundedCurrentContent(content, hunk.coordinates, contentBudget)

	return prefix + currentContent + suffix
}

// boundedCurrentContent keeps the full file when it fits. Larger files use
// the widest contiguous line range around the hunk that fits.
func boundedCurrentContent(content string, coordinates hunkHeader, maximumBytes int) string {
	if content == "" || len(content) <= maximumBytes {
		return content
	}

	if maximumBytes <= 0 {
		return ""
	}

	lines := strings.SplitAfter(content, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	start := coordinates.newStart
	if coordinates.newCount > 0 {
		start--
	}

	end := start + coordinates.newCount
	if start < 0 || start > len(lines) || end < start || end > len(lines) {
		// A mismatch means the patch and fetched source disagree. Keep the
		// over-budget source so the caller refuses to review without evidence.
		return content
	}

	selectedBytes := 0

	for _, line := range lines[start:end] {
		selectedBytes += len(line)
	}

	if selectedBytes > maximumBytes {
		// The hunk's own current lines do not fit, so the caller marks it oversized.
		return strings.Join(lines[start:end], "")
	}

	left := start
	right := end

	for {
		added := false

		if left > 0 && selectedBytes+len(lines[left-1]) <= maximumBytes {
			left--
			selectedBytes += len(lines[left])
			added = true
		}

		if right < len(lines) && selectedBytes+len(lines[right]) <= maximumBytes {
			selectedBytes += len(lines[right])
			right++
			added = true
		}

		if !added {
			break
		}
	}

	return strings.Join(lines[left:right], "")
}

func formatOversizedHunkChunk(path string, maxSize int) string {
	return fmt.Sprintf(
		"File: %s\n[coverage incomplete: hunk exceeds maximum chunk size %d bytes]",
		path,
		maxSize,
	)
}
