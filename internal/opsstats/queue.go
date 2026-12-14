package opsstats

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"goodkind.io/pr-review-agent/internal/clock"
	"goodkind.io/pr-review-agent/internal/cloudflareops"
	"goodkind.io/pr-review-agent/internal/reassessment"
)

const (
	queueQueryTimeout         = 30 * time.Second
	reassessmentsEndpointPath = "/internal/v1/reassessments"
)

var errQueueNoRedirects = errors.New("queue queries do not follow redirects")

type queuePayload struct {
	Records     json.RawMessage `json:"records"`
	NextAlarmMS json.RawMessage `json:"next_alarm_ms"`
}

func jsonArray(value json.RawMessage) bool {
	trimmed := bytes.TrimSpace(value)
	return len(trimmed) > 0 && trimmed[0] == '['
}

func jsonNull(value json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(value), []byte("null"))
}

// ReadQueueSnapshot preserves unavailable legacy fields instead of reporting empty diagnostics.
func ReadQueueSnapshot(data []byte, capturedAt time.Time, status int) QueueSnapshot {
	var snapshot QueueSnapshot

	snapshot.CapturedAt, snapshot.HTTPStatus = capturedAt, status

	var payload queuePayload
	if json.Unmarshal(data, &payload) != nil {
		snapshot.UnavailableReason = "The queue response could not be decoded."
		return snapshot
	}

	snapshot.Known = jsonArray(payload.Records) &&
		json.Unmarshal(payload.Records, &snapshot.Records) == nil
	if !snapshot.Known {
		snapshot.UnavailableReason = "The queue response does not contain a valid records array."
	}

	readAlarm(&snapshot, payload.NextAlarmMS)

	return snapshot
}

func readAlarm(snapshot *QueueSnapshot, value json.RawMessage) {
	if jsonNull(value) {
		snapshot.AlarmKnown = true
		return
	}

	var alarm int64
	if len(value) == 0 || json.Unmarshal(value, &alarm) != nil || alarm < 0 {
		snapshot.UnknownFields = append(snapshot.UnknownFields, "next_alarm_ms")
		return
	}

	snapshot.NextAlarmMS, snapshot.AlarmKnown = &alarm, true
}

type queuePhase string

const (
	queueWaiting    queuePhase = "waiting"
	queueRunning    queuePhase = "running"
	queueConfirming queuePhase = "confirming"
	queueTerminal   queuePhase = "terminal"
)

func queueMatches(item Revisit, record reassessment.Record) bool {
	if record.Job.Repository.Owner+"/"+record.Job.Repository.Name != item.Target.Repository ||
		int64(record.Job.Number) != item.Target.Number {
		return false
	}

	for _, trigger := range item.Triggers {
		if trigger.CurrentHead && trigger.Head == string(record.Head) &&
			trigger.RunID == record.OriginDeliveryID {
			return true
		}
	}

	return false
}

func applyQueueRecord(item *Revisit, record reassessment.Record) {
	if !queueMatches(*item, record) {
		return
	}

	item.QueueRecordIDs = append(item.QueueRecordIDs, record.ID)
	switch queuePhase(record.Phase) {
	case queueWaiting:
		item.Status = "reassessment_queued"
		if record.Reason == "quota_wait" {
			item.Status = "reassessment_deferred_by_quota"
		}
	case queueRunning:
		item.Status = "reassessment_running"
	case queueConfirming:
		item.Status = "reassessment_confirming"
	case queueTerminal:
		return
	}
}

// CaptureQueue reads the live reassessment queue when enabled at runtime.
//
// When REASSESSMENT.enabled is false in runtimeData, CaptureQueue returns a
// snapshot marked Disabled without querying the Worker endpoint.
//
// Example:
//
//	cfg := []byte(`{"REASSESSMENT":{"enabled":false}}`)
//	snapshot := CaptureQueue(ctx, cfg, tokenPath)
//	fmt.Println(snapshot.Disabled) // true
func CaptureQueue(ctx context.Context, runtimeData []byte, tokenFile string) QueueSnapshot {
	var snapshot QueueSnapshot

	snapshot.CapturedAt = clock.System().UTC()

	var runtime struct {
		URL          string `json:"PROVIDER_BUDGET_URL"`
		Reassessment struct {
			Enabled bool `json:"enabled"`
		} `json:"REASSESSMENT"`
	}
	if json.Unmarshal(runtimeData, &runtime) != nil {
		snapshot.UnavailableReason = "The runtime queue origin could not be decoded."

		return snapshot
	}

	if !runtime.Reassessment.Enabled {
		snapshot.Disabled = true

		return snapshot
	}

	endpoint, err := url.Parse(runtime.URL)
	if err != nil || !validQueueURL(endpoint) {
		snapshot.UnavailableReason = "The runtime queue origin requires an HTTPS URL."

		return snapshot
	}

	endpoint.Path = reassessmentsEndpointPath
	endpoint.RawPath, endpoint.RawQuery, endpoint.Fragment = "", "", ""

	return queryQueueEndpoint(ctx, endpoint.String(), tokenFile, snapshot)
}

func queryQueueEndpoint(
	ctx context.Context,
	endpointURL string,
	tokenFile string,
	snapshot QueueSnapshot,
) QueueSnapshot {
	token, err := cloudflareops.ReadCredential(tokenFile)
	if err != nil {
		snapshot.UnavailableReason = "The operator credential file could not be read."

		return snapshot
	}

	body, err := json.Marshal(
		struct {
			Action string `json:"action"`
			Key    string `json:"key"`
		}{
			Action: "query",
			Key:    "",
		},
	)
	if err != nil {
		snapshot.UnavailableReason = "The queue query could not be encoded."

		return snapshot
	}

	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		endpointURL,
		bytes.NewReader(body),
	)
	if err != nil {
		snapshot.UnavailableReason = "The queue query could not be constructed."

		return snapshot
	}

	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+string(token))

	var client http.Client
	client.Timeout = queueQueryTimeout
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return errQueueNoRedirects
	}

	response, err := client.Do(request)
	if err != nil {
		snapshot.UnavailableReason = "The queue query failed."

		return snapshot
	}

	defer func() { _ = response.Body.Close() }()

	snapshot.HTTPStatus = response.StatusCode
	if response.StatusCode != http.StatusOK {
		snapshot.UnavailableReason = "The queue endpoint did not return a current snapshot."

		return snapshot
	}

	data, err := io.ReadAll(response.Body)
	if err != nil {
		snapshot.UnavailableReason = "The queue response could not be read."

		return snapshot
	}

	return ReadQueueSnapshot(data, snapshot.CapturedAt, response.StatusCode)
}

func validQueueURL(endpoint *url.URL) bool {
	if endpoint == nil || endpoint.Host == "" || endpoint.User != nil {
		return false
	}

	if endpoint.Scheme == "https" {
		return true
	}

	if endpoint.Scheme != "http" {
		return false
	}

	if endpoint.Hostname() == "localhost" {
		return true
	}

	address := net.ParseIP(endpoint.Hostname())

	return address != nil && address.IsLoopback()
}

// ApplyQueue excludes confirmed waiting retries from missing reassessment counts.
func ApplyQueue(report *Report, snapshot QueueSnapshot) {
	if snapshot.Disabled {
		return
	}

	report.CurrentQueue = &snapshot
	if !snapshot.Known {
		return
	}

	for index := range report.Revisits {
		item := &report.Revisits[index]
		if item.Resolved || item.PullRequestState != "OPEN" || item.Draft {
			continue
		}

		for _, record := range snapshot.Records {
			applyQueueRecord(item, record)
		}
	}

	report.Totals.OpenReviewsWithoutRecordedReassessment = 0
	report.Totals.OpenThreadsWithoutRecordedDecision = 0

	report.Totals.OpenItemsWithoutTerminalEvidence = 0
	for _, item := range report.Revisits {
		report.recordMissingItem(item)
	}
}

// WriteQueueDiagnostics writes queue phase counts and alarm diagnostics.
//
// When queue is nil, WriteQueueDiagnostics returns nil without writing.
// When queue.Known is false, it writes the HTTP status instead of counts.
//
// Example:
//
//	var buf bytes.Buffer
//	err := WriteQueueDiagnostics(&buf, nil)
//	fmt.Println(err, buf.Len()) // <nil> 0
func WriteQueueDiagnostics(output io.Writer, queue *QueueSnapshot) error {
	text := formatQueueDiagnostics(queue)
	if text == "" {
		return nil
	}

	if _, err := io.WriteString(output, text); err != nil {
		slog.Warn("write queue diagnostics", slog.String("err", err.Error()))
		return fmt.Errorf("write queue diagnostics: %w", err)
	}

	return nil
}

func formatQueueDiagnostics(queue *QueueSnapshot) string {
	if queue == nil {
		return ""
	}

	if !queue.Known {
		return fmt.Sprintf(
			"Current reassessment queue is unavailable. HTTP status: %d.\n",
			queue.HTTPStatus,
		)
	}

	phases := make(map[string]int)

	for _, record := range queue.Records {
		phases[record.Phase]++
	}

	var builder strings.Builder

	fmt.Fprintf(
		&builder,
		"Current reassessment queue has %d waiting records, %d running records, "+
			"%d confirming records, and %d terminal records.\n",
		phases["waiting"],
		phases["running"],
		phases["confirming"],
		phases["terminal"],
	)
	builder.WriteString(formatAlarmDiagnostics(queue))

	return builder.String()
}

func formatAlarmDiagnostics(queue *QueueSnapshot) string {
	if !queue.AlarmKnown {
		return "The next alarm time is unavailable.\n"
	}

	if queue.NextAlarmMS == nil {
		return "The Worker has no scheduled alarm.\n"
	}

	return fmt.Sprintf(
		"The next alarm is scheduled for %s.\n",
		time.UnixMilli(*queue.NextAlarmMS).UTC().Format(time.RFC3339),
	)
}
