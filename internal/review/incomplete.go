package review

import (
	"reflect"

	"goodkind.io/pr-review-agent/internal/domain"
)

func incompleteCommentDetail(reason, detail string) (string, error) {
	if reason == "" {
		return detail, nil
	}

	var rendered renderState

	return rendered.finish(
		rendered.capture(renderOutputParts(rendered.capture(renderOutputText(reason)), detail)),
	)
}

// incompleteCheckDetail formats the check summary for a run that left work
// pending without quoting raw provider error messages.
func incompleteCheckDetail(
	failures []chunkFailure,
	summary Summary,
	detail string,
) (string, error) {
	var state renderState

	return state.finish(
		state.capture(
			renderOutputTemplate(
				"output.incomplete-check-detail",
				reflect.ValueOf(
					struct {
						Numbers  string
						Single   bool
						Reason   string
						Statuses string
						Detail   string
						Details  string
					}{
						unreadChunkNumbers(failures),
						len(failures) == 1,
						state.capture(renderOutputText(chunkFailureReason(failures))),
						state.capture(renderProviderStatuses(providerStatuses(failures))),
						detail,
						state.capture(RenderDetails(summary)),
					},
				),
			),
		),
	)
}

// incompleteCheckTitle formats the check title for pending review work.
func incompleteCheckTitle(pending int, reason string) (string, error) {
	var state renderState

	return state.finish(
		state.capture(
			renderOutputTemplate(
				"output.incomplete-check-title",
				reflect.ValueOf(
					struct {
						Chunks string
						Daily  bool
						Mixed  bool
						Label  string
					}{
						state.capture(chunkCount(pending)),
						reason == checkFailureDailyBudget,
						reason == checkFailureMixedUsage,
						domain.RerunReviewLabel,
					},
				),
			),
		),
	)
}
