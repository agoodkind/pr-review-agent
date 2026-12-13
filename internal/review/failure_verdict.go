package review

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"

	"goodkind.io/gklog"
	"goodkind.io/pr-review-agent/internal/config"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

type reportedFailureError struct{ cause error }

func (failure *reportedFailureError) Error() string { return failure.cause.Error() }
func (failure *reportedFailureError) Unwrap() error { return failure.cause }

type (
	joinedFailure          interface{ Unwrap() []error }
	wrappedFailure         interface{ Unwrap() error }
	providerFailureStatus  interface{ ProviderStatus() ProviderStatus }
	providerFailureDetails interface{ ProviderFailureDetails() (int, string) }
)

const checkFailurePanic = "output.failure_panic"

const unreportedFailureField = "not reported"

var errFailureTemplateRender = errors.New("review service could not render failure details")

func (service *Service) finalizeFailure(
	ctx context.Context,
	job domain.ReviewJob,
	checkRunID int64,
	progress *reviewProgress,
	runErr *error,
) {
	var reported *reportedFailureError
	if *runErr == nil || errors.As(*runErr, &reported) || failureInterrupted(ctx, *runErr) {
		return
	}

	if recorder, ok := ctx.Value(outcomeKey{}).(*outcomeRecorder); ok &&
		recorder.outcome.Disposition == domain.AssessmentInterrupted {
		return
	}

	*runErr = service.reportFailedCheck(
		ctx,
		job,
		checkRunID,
		progress.summary(service.now()),
		checkFailurePublish,
		service.presentedConclusion(failureClassesOf(*runErr), "failure"),
		*runErr,
	)
}

// SetFailureVerdictPolicy treats an empty policy as dismiss_latest_block.
func (service *Service) SetFailureVerdictPolicy(policy config.FailureVerdictPolicy) {
	if policy == "" {
		policy = config.DismissLatestFailureVerdict
	}

	service.failureVerdicts = policy
}

func unexpectedFailure(cause error) bool {
	return slices.ContainsFunc(failureClassesOf(cause), unexpectedFailureClass)
}

func unexpectedFailureClass(class config.FailureClass) bool {
	switch class {
	case config.FailureUnavailable,
		config.FailureDeadline,
		config.FailurePanic,
		config.FailureOther:
		return true
	case config.FailureDailyBudget, config.FailureUsageExceeded, config.FailureRateLimited:
		return false
	}

	return false
}

func (service *Service) dismissFailureVerdict(
	_ context.Context,
	_ domain.ReviewJob,
	_ error,
) error {
	return nil
}

func failureInterrupted(ctx context.Context, cause error) bool {
	if errors.Is(cause, errHeadMoved) {
		return true
	}

	shutdown := shutdownFrom(ctx)

	return shutdown != nil && shutdown.Err() != nil
}

type terminalProviderFailure struct {
	status     ProviderStatus
	class      config.FailureClass
	httpStatus int
	code       string
}

func collectTerminalProviderFailures(cause error, failures *[]terminalProviderFailure) {
	if joined, ok := cause.(joinedFailure); ok {
		for _, child := range joined.Unwrap() {
			collectTerminalProviderFailures(child, failures)
		}

		return
	}

	if reported, ok := cause.(providerFailureStatus); ok {
		failure := terminalProviderFailure{
			status:     reported.ProviderStatus(),
			class:      failureClassOf(cause),
			httpStatus: 0,
			code:       "",
		}

		var details providerFailureDetails
		if errors.As(cause, &details) {
			failure.httpStatus, failure.code = details.ProviderFailureDetails()
		}

		*failures = append(*failures, failure)

		return
	}

	if wrapped, ok := cause.(wrappedFailure); ok {
		collectTerminalProviderFailures(wrapped.Unwrap(), failures)
	}
}

func (service *Service) terminalFailureDetail(
	ctx context.Context,
	job domain.ReviewJob,
	cause error,
) (string, error) {
	var rendering renderState
	detail := rendering.capture(publicFailureDetail(job))
	if cause == nil || !unexpectedFailure(cause) {
		return rendering.finish(detail)
	}

	var failures []terminalProviderFailure
	collectTerminalProviderFailures(cause, &failures)
	visible := rendering.capture(service.terminalFailureLead(ctx, cause))

	var rows strings.Builder

	for _, failure := range failures {
		row, err := service.terminalFailureData(failure)
		if err != nil {
			return "", err
		}

		row.FailureClass = rendering.capture(service.failureClassLabel(ctx, row.FailureClass))
		rows.WriteString(rendering.capture(service.renderFailureTemplate(ctx, "failure.row", row)))
	}

	if rows.Len() > 0 {
		var data reviewrules.PromptData

		data.Input = rows.String()
		visible = rendering.capture(
			renderOutputParts(
				visible,
				rendering.capture(service.renderFailureTemplate(ctx, "failure.details", data)),
			),
		)
	}

	return rendering.finish(rendering.capture(renderOutputParts(visible, detail)))
}

func terminalFailureClass(cause error) config.FailureClass {
	return failureClassOf(terminalFailureCause(cause))
}

func terminalFailureCause(cause error) error {
	for current := cause; current != nil; {
		if joined, ok := current.(joinedFailure); ok {
			for _, child := range slices.Backward(joined.Unwrap()) {
				if child != nil {
					return terminalFailureCause(child)
				}
			}
		}

		if _, ok := current.(providerFailureStatus); ok {
			return current
		}

		wrapped, ok := current.(wrappedFailure)
		if !ok {
			break
		}

		current = wrapped.Unwrap()
	}

	return cause
}

func (service *Service) terminalFailureLead(ctx context.Context, cause error) (string, error) {
	var rendering renderState
	terminal := terminalFailureCause(cause)

	var failures []terminalProviderFailure
	collectTerminalProviderFailures(terminal, &failures)

	var data reviewrules.PromptData

	data.FailureClass = string(failureClassOf(terminal))
	data.FailureStatus = unreportedFailureField

	var githubFailure githubapp.APIError
	if errors.As(terminal, &githubFailure) {
		data.FailureStatus = rendering.capture(
			renderOutputTemplate("output.http_status", reflect.ValueOf(githubFailure.StatusCode)),
		)
	}

	template := "failure.service"

	if len(failures) > 0 {
		var err error
		data, err = service.terminalFailureData(failures[len(failures)-1])
		if err != nil {
			return "", err
		}

		template = "failure.provider"
	}

	data.FailureClass = rendering.capture(service.failureClassLabel(ctx, data.FailureClass))

	return rendering.finish(rendering.capture(service.renderFailureTemplate(ctx, template, data)))
}

func (service *Service) failureClassLabel(ctx context.Context, class string) (string, error) {
	var data reviewrules.PromptData
	return service.renderFailureTemplate(ctx, "failure.class."+class, data)
}

func (service *Service) terminalFailureData(
	failure terminalProviderFailure,
) (reviewrules.PromptData, error) {
	var data reviewrules.PromptData
	var rendering renderState

	data.Provider = rendering.capture(usageModelCell(failure.status.ProviderID))
	data.Model = rendering.capture(usageModelCell(failure.status.Model))
	data.FailureClass = string(failure.class)

	data.FailureStatus = unreportedFailureField
	if failure.httpStatus >= 100 && failure.httpStatus <= 599 {
		data.FailureStatus = rendering.capture(
			renderOutputTemplate("output.http_status", reflect.ValueOf(failure.httpStatus)),
		)
	}

	data.FailureCode = unreportedFailureField
	if service.reviewPolicy.RecognizesFailureCode(failure.code) {
		data.FailureCode = failure.code
	}

	return data, rendering.err
}

func (service *Service) renderFailureTemplate(
	ctx context.Context,
	name string,
	data reviewrules.PromptData,
) (string, error) {
	text, err := service.reviewPolicy.Render(name, data)
	if err != nil {
		logger := gklog.L(ctx)
		logger.WarnContext(
			ctx,
			"render failure details",
			slog.String("template", name),
			slog.String("err", err.Error()),
		)

		return "", fmt.Errorf("%w: %w", errFailureTemplateRender, err)
	}

	return text, nil
}
