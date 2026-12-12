package review

import (
	"reflect"
	"strings"
	"unicode/utf8"

	"goodkind.io/pr-review-agent/internal/runlog"
)

// maximumListedUnreadHunks bounds the list a notice prints.
const maximumListedUnreadHunks = 40

// maximumUnreadHunkLabelBytes bounds one line of that list.
const maximumUnreadHunkLabelBytes = 220

// renderUnreadHunks lists each unread hunk as inert code text.
func renderUnreadHunks(hunks []unreadHunk) (string, error) {
	var state renderState

	listed := hunks

	omitted := 0
	if len(listed) > maximumListedUnreadHunks {
		omitted = len(listed) - maximumListedUnreadHunks
		listed = listed[:maximumListedUnreadHunks]
	}

	lines := make([]string, 0, len(listed))

	for _, hunk := range listed {
		lines = append(lines, state.capture(describeUnreadHunk(hunk)))
	}

	return state.finish(
		state.capture(
			renderOutputTemplate(
				"output.unread-hunks",
				reflect.ValueOf(
					struct {
						Lines   []string
						Omitted int
					}{
						lines,
						omitted,
					},
				),
			),
		),
	)
}

// describeUnreadHunk formats the source and reason for an unread fragment.
func describeUnreadHunk(hunk unreadHunk) (string, error) {
	var state renderState

	label := state.capture(
		renderOutputTemplate(
			"output.unread-hunk-label",
			reflect.ValueOf([]string{
				escapeUnreadHunkText(state.capture(hunk.sourceLabel())),
				escapeUnreadHunkText(hunk.Header),
			}),
		),
	)

	if len(label) > maximumUnreadHunkLabelBytes {
		label = state.capture(
			renderOutputTemplate(
				"output.truncated-label",
				reflect.ValueOf(truncateUTF8(label, maximumUnreadHunkLabelBytes)),
			),
		)
	}

	return state.finish(
		state.capture(
			renderOutputTemplate(
				"output.unread-hunk-reason",
				reflect.ValueOf([]string{label, state.capture(hunk.displayReason())}),
			),
		),
	)
}

// truncateUTF8 keeps the byte limit without splitting a rune.
func truncateUTF8(text string, maximumBytes int) string {
	end := min(len(text), maximumBytes)
	for end > 0 && !utf8.ValidString(text[:end]) {
		end--
	}

	return text[:end]
}

// escapeUnreadHunkText prevents repository text from closing the code fence.
func escapeUnreadHunkText(text string) string {
	withoutLines := runlog.EscapeLineBreaks(text)

	return strings.ReplaceAll(withoutLines, "`", "ˋ")
}
