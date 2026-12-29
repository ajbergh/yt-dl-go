package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

type sseTestWriter struct {
	mu            sync.Mutex
	header        http.Header
	body          bytes.Buffer
	flushed       chan struct{}
	deadlineCalls int
}

func newSSETestWriter() *sseTestWriter {
	return &sseTestWriter{header: make(http.Header), flushed: make(chan struct{}, 1)}
}
func (w *sseTestWriter) Header() http.Header { return w.header }
func (w *sseTestWriter) WriteHeader(int)     {}
func (w *sseTestWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body.Write(p)
}
func (w *sseTestWriter) Flush() {
	select {
	case w.flushed <- struct{}{}:
	default:
	}
}
func (w *sseTestWriter) SetWriteDeadline(time.Time) error {
	w.mu.Lock()
	w.deadlineCalls++
	w.mu.Unlock()
	return nil
}
func (w *sseTestWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body.String()
}

func TestSSERequiresAuthentication(t *testing.T) {
	s := testServer(t, fixtureClient(1), nil)
	response := request(s, http.MethodGet, "/api/events", "", map[string]string{"Authorization": ""})
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated SSE endpoint = %d, want 401", response.Code)
	}
}

func TestSSERouteDoesNotUseShortWriteDeadline(t *testing.T) {
	s := testServer(t, fixtureClient(1), nil)
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/events", nil).WithContext(ctx)
	req.Host = "127.0.0.1:8080"
	req.Header.Set("Authorization", "Bearer "+s.cfg.token)
	writer := newSSETestWriter()
	done := make(chan struct{})
	go func() {
		s.ServeHTTP(writer, req)
		close(done)
	}()
	select {
	case <-writer.flushed:
	case <-time.After(time.Second):
		cancel()
		t.Fatal("SSE route did not flush its initial snapshot")
	}
	writer.mu.Lock()
	deadlineCalls := writer.deadlineCalls
	writer.mu.Unlock()
	if deadlineCalls != 0 {
		cancel()
		t.Fatalf("SSE route installed %d fixed write deadline(s)", deadlineCalls)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("SSE route did not stop after request cancellation")
	}
}

func TestSSEInitialSnapshotAndFraming(t *testing.T) {
	s := testServer(t, fixtureClient(1), nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/events", nil).WithContext(ctx)
	writer := newSSETestWriter()
	done := make(chan struct{})
	go func() {
		s.serveEvents(writer, req)
		close(done)
	}()

	select {
	case <-writer.flushed:
	case <-time.After(time.Second):
		t.Fatal("SSE snapshot was not flushed")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("SSE handler did not stop after cancellation")
	}

	body := writer.String()
	if writer.Header().Get("Content-Type") != "text/event-stream" ||
		!strings.Contains(body, "event: snapshot\n") ||
		!strings.Contains(body, `"type":"snapshot"`) ||
		!strings.Contains(body, `"jobs":[]`) ||
		!strings.Contains(body, `"settings"`) {
		t.Fatalf("invalid initial SSE response: headers=%v body=%q", writer.Header(), body)
	}
}

func TestSSEPublishesCreatedJobSnapshot(t *testing.T) {
	s := testServer(t, fixtureClient(1), nil)
	sub := s.events.subscribe()
	defer s.events.unsubscribe(sub)
	created := createJob(t, s, testVideo)

	deadline := time.After(time.Second)
	for {
		for {
			event, ok := sub.pop()
			if !ok {
				break
			}
			if event.Type != "job-created" {
				continue
			}
			if event.Job == nil || event.Job.ID != created.ID || event.JobID != created.ID {
				t.Fatalf("job-created SSE payload = %+v", event)
			}
			return
		}
		select {
		case <-sub.notify:
		case <-deadline:
			t.Fatal("job-created SSE event was not published")
		}
	}
}

func drainTestEvents(sub *eventSubscription) []serviceEvent {
	var events []serviceEvent
	for {
		event, ok := sub.pop()
		if !ok {
			return events
		}
		events = append(events, event)
	}
}

func receiveTestEvent(t *testing.T, sub *eventSubscription) serviceEvent {
	t.Helper()
	deadline := time.After(time.Second)
	for {
		if event, ok := sub.pop(); ok {
			return event
		}
		select {
		case <-sub.notify:
		case <-deadline:
			t.Fatal("timed out waiting for SSE event")
			return serviceEvent{}
		}
	}
}

func TestJobProgressEventIsCompactDeltaWithoutFullJobSnapshot(t *testing.T) {
	s := &server{events: newEventBroker()}
	sub := s.events.subscribe()
	defer s.events.unsubscribe(sub)
	items := make([]queueItem, 50)
	for index := range items {
		items[index] = queueItem{Index: index + 1, Status: "downloading", Title: strings.Repeat("x", 64)}
	}
	j := &jobState{Job: Job{
		ID: "progress-job", Status: "downloading", Items: items,
		Files:    []mediaFile{{ID: "file", Name: "000001-id.mp4", Size: 100}},
		Failures: []itemFailure{{Index: 2, Error: "fixture failure"}},
	}}
	s.updateProgress(j, 1, 500, 1000)
	event := receiveTestEvent(t, sub)
	if event.Type != "job-progress" || event.JobID != j.ID || event.Job != nil || event.JobProgress == nil {
		t.Fatalf("progress event carried a full job snapshot or missing delta: %+v", event)
	}
	progress := event.JobProgress
	if progress.JobID != j.ID || progress.Status != "downloading" || progress.DownloadedBytes != 500 || progress.TotalBytes != 1000 || progress.ActiveItemCount != 1 {
		t.Fatalf("unexpected job progress delta: %+v", progress)
	}
	if progress.Progress == nil || *progress.Progress != 50 {
		t.Fatalf("unexpected job progress percentage: %+v", progress.Progress)
	}
	if progress.Item == nil || progress.Item.Index != 1 || progress.Item.Status != "downloading" || progress.Item.Progress == nil || *progress.Item.Progress != 50 {
		t.Fatalf("unexpected item progress delta: %+v", progress.Item)
	}
	encoded, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	text := string(encoded)
	for _, forbidden := range []string{`"job":`, `"files":`, `"failures":`, strings.Repeat("x", 64)} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("progress payload unexpectedly contains %q: %s", forbidden, text)
		}
	}
	j.Items[0].Status = "completed"
	if progress.Item.Status != "downloading" {
		t.Fatal("progress delta aliased the live queue item")
	}
}

func TestUpdateProgressStillThrottlesAt200ms(t *testing.T) {
	s := &server{events: newEventBroker()}
	sub := s.events.subscribe()
	defer s.events.unsubscribe(sub)
	j := &jobState{Job: Job{ID: "throttle-job", Status: "downloading", Items: []queueItem{{Index: 1, Status: "downloading"}}}}
	s.updateProgress(j, 1, 100, 10000)
	if event := receiveTestEvent(t, sub); event.Type != "job-progress" {
		t.Fatalf("first progress event = %+v", event)
	}
	s.updateProgress(j, 1, 200, 10000)
	if events := drainTestEvents(sub); len(events) != 0 {
		t.Fatalf("progress was not throttled within 200ms: %+v", events)
	}
	s.mu.Lock()
	j.progressEventAt = time.Now().Add(-201 * time.Millisecond)
	s.mu.Unlock()
	s.updateProgress(j, 1, 300, 10000)
	if event := receiveTestEvent(t, sub); event.JobProgress == nil || event.JobProgress.Item == nil || event.JobProgress.Item.DownloadedBytes != 300 {
		t.Fatalf("post-throttle progress event = %+v", event)
	}
	s.updateProgress(j, 1, 10000, 10000)
	if event := receiveTestEvent(t, sub); event.JobProgress == nil || event.JobProgress.Item == nil || event.JobProgress.Item.Progress == nil || *event.JobProgress.Item.Progress != 100 {
		t.Fatalf("completion progress was throttled: %+v", event)
	}
}

func TestSlowClientRetainsStateEventsAndCoalescesProgress(t *testing.T) {
	b := newEventBroker()
	sub := b.subscribe()
	defer b.unsubscribe(sub)
	for value := 0; value < 130; value++ {
		progress := float64(value)
		b.publish(serviceEvent{Type: "job-progress", JobID: "job-a", JobProgress: &jobProgressEvent{JobID: "job-a", Progress: &progress, DownloadedBytes: int64(value)}})
	}
	stateTypes := []string{"job-created", "job-status", "job-deleted", "settings-changed", "job-file-finalized"}
	for _, eventType := range stateTypes {
		b.publish(serviceEvent{Type: eventType, JobID: "state-" + eventType, Job: &Job{ID: "state-" + eventType}})
	}
	events := drainTestEvents(sub)
	seenState := map[string]bool{}
	seenStateOrder := make([]string, 0, len(stateTypes))
	progressCount, latestProgress := 0, int64(-1)
	for index, event := range events {
		if index > 0 && event.ID <= events[index-1].ID {
			t.Fatalf("retained events are not ordered by monotonic ID: %+v", events)
		}
		if event.Type == "job-progress" {
			progressCount++
			if event.JobProgress != nil && event.JobProgress.DownloadedBytes > latestProgress {
				latestProgress = event.JobProgress.DownloadedBytes
			}
			continue
		}
		seenState[event.Type] = true
		seenStateOrder = append(seenStateOrder, event.Type)
	}
	for _, eventType := range stateTypes {
		if !seenState[eventType] {
			t.Fatalf("slow client lost state event %s: %+v", eventType, events)
		}
	}
	for index, eventType := range stateTypes {
		if seenStateOrder[index] != eventType {
			t.Fatalf("state event order changed: got=%v want=%v", seenStateOrder, stateTypes)
		}
	}
	if progressCount > 2 || latestProgress != 129 {
		t.Fatalf("progress was not coalesced to the latest update: count=%d latest=%d events=%+v", progressCount, latestProgress, events)
	}

	b2 := newEventBroker()
	sub2 := b2.subscribe()
	defer b2.unsubscribe(sub2)
	for index := 0; index < 120; index++ {
		b2.publish(serviceEvent{Type: "job-status", JobID: fmt.Sprintf("state-%03d", index)})
	}
	for index := 0; index < 40; index++ {
		progress := float64(index)
		jobID := fmt.Sprintf("job-%d", index%2)
		b2.publish(serviceEvent{Type: "job-progress", JobID: jobID, JobProgress: &jobProgressEvent{JobID: jobID, Progress: &progress}})
	}
	events2 := drainTestEvents(sub2)
	stateCount, progressCount2 := 0, 0
	for index, event := range events2 {
		if index > 0 && event.ID <= events2[index-1].ID {
			t.Fatalf("state-burst retained events are not ordered by monotonic ID: %+v", events2)
		}
		switch event.Type {
		case "job-progress":
			progressCount2++
		case "job-status":
			stateCount++
		}
	}
	if len(events2) > clientEventBuffer || stateCount != 120 || progressCount2 > clientEventBuffer-120 {
		t.Fatalf("state events were evicted for progress: total=%d state=%d progress=%d", len(events2), stateCount, progressCount2)
	}
}

func TestSlowClientCoalescesProgressPerJobItemAndPreservesOrder(t *testing.T) {
	b := newEventBroker()
	sub := b.subscribe()
	defer b.unsubscribe(sub)
	for index := 0; index <= 128; index++ {
		progress := float64(index)
		itemIndex := 1 + index%2
		b.publish(serviceEvent{Type: "job-progress", JobID: "job-a", JobProgress: &jobProgressEvent{
			JobID: "job-a", Progress: &progress,
			Item: &jobProgressItem{Index: itemIndex, Progress: &progress, DownloadedBytes: int64(index)},
		}})
	}
	events := drainTestEvents(sub)
	if len(events) == 0 {
		t.Fatal("progress burst produced no events")
	}
	var item1Downloaded, item2Downloaded int64 = -1, -1
	var item1ID, item2ID int64
	var latestJobProgress float64 = -1
	for index, event := range events {
		if index > 0 && event.ID <= events[index-1].ID {
			t.Fatalf("coalesced events are not ordered by monotonic ID: %+v", events)
		}
		if event.JobProgress == nil || event.JobProgress.Item == nil {
			continue
		}
		if event.JobProgress.Progress != nil {
			latestJobProgress = *event.JobProgress.Progress
		}
		switch event.JobProgress.Item.Index {
		case 1:
			item1Downloaded, item1ID = event.JobProgress.Item.DownloadedBytes, event.ID
		case 2:
			item2Downloaded, item2ID = event.JobProgress.Item.DownloadedBytes, event.ID
		}
	}
	if item1Downloaded != 128 || item2Downloaded != 127 {
		t.Fatalf("distinct playlist item deltas were lost: item1=%d item2=%d events=%+v", item1Downloaded, item2Downloaded, events)
	}
	if item2ID >= item1ID {
		t.Fatalf("coalesced item deltas changed order: item2 id=%d item1 id=%d", item2ID, item1ID)
	}
	if latestJobProgress != 128 {
		t.Fatalf("job-level progress did not keep the latest value: %v events=%+v", latestJobProgress, events)
	}
}

func TestSlowClientConcurrentPublishAndReaderPreservesOrder(t *testing.T) {
	b := newEventBroker()
	sub := b.subscribe()
	defer b.unsubscribe(sub)

	const stateEvents = 20
	const progressEvents = 500
	expectedState := make([]string, 0, stateEvents)
	publishDone := make(chan struct{})
	readerDone := make(chan struct{})
	var received []serviceEvent
	go func() {
		defer close(readerDone)
		for {
			if event, ok := sub.pop(); ok {
				received = append(received, event)
				runtime.Gosched()
				continue
			}
			select {
			case <-sub.notify:
			case <-publishDone:
				for {
					event, ok := sub.pop()
					if !ok {
						return
					}
					received = append(received, event)
				}
			}
		}
	}()

	for index := 0; index < progressEvents+stateEvents; index++ {
		if index%26 == 25 && len(expectedState) < stateEvents {
			jobID := fmt.Sprintf("state-%02d", len(expectedState))
			expectedState = append(expectedState, jobID)
			b.publish(serviceEvent{Type: "job-status", JobID: jobID})
			continue
		}
		progress := float64(index)
		b.publish(serviceEvent{Type: "job-progress", JobID: "job-a", JobProgress: &jobProgressEvent{JobID: "job-a", Progress: &progress, DownloadedBytes: int64(index)}})
	}
	close(publishDone)
	select {
	case <-readerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("slow reader did not finish")
	}
	if sub.isClosed() {
		t.Fatal("slow client disconnected despite bounded state events")
	}
	gotState := make([]string, 0, stateEvents)
	var latestProgress int64 = -1
	for index, event := range received {
		if index > 0 && event.ID <= received[index-1].ID {
			t.Fatalf("concurrent reader received events out of order: index=%d id=%d previous=%d events=%+v", index, event.ID, received[index-1].ID, received)
		}
		if event.Type == "job-status" {
			gotState = append(gotState, event.JobID)
		}
		if event.Type == "job-progress" && event.JobProgress != nil {
			if event.JobProgress.DownloadedBytes > latestProgress {
				latestProgress = event.JobProgress.DownloadedBytes
			}
		}
	}
	if len(gotState) != len(expectedState) {
		t.Fatalf("slow client lost state events: got=%v want=%v", gotState, expectedState)
	}
	for index := range expectedState {
		if gotState[index] != expectedState[index] {
			t.Fatalf("state event order changed: got=%v want=%v", gotState, expectedState)
		}
	}
	if latestProgress != 518 {
		t.Fatalf("slow client did not retain the latest progress: got=%d want=518", latestProgress)
	}
}

func TestSlowClientDisconnectsInsteadOfDroppingStateEvents(t *testing.T) {
	b := newEventBroker()
	exact := b.subscribe()
	for index := 0; index < clientEventBuffer; index++ {
		b.publish(serviceEvent{Type: "job-status", JobID: fmt.Sprintf("exact-%03d", index)})
	}
	if exact.isClosed() {
		t.Fatal("client disconnected at exactly the state event capacity")
	}
	exactEvents := drainTestEvents(exact)
	if len(exactEvents) != clientEventBuffer {
		t.Fatalf("retained state events = %d, want %d", len(exactEvents), clientEventBuffer)
	}
	for index, event := range exactEvents {
		if index > 0 && event.ID <= exactEvents[index-1].ID {
			t.Fatalf("state events are not ordered: %+v", exactEvents)
		}
		if event.JobID != fmt.Sprintf("exact-%03d", index) {
			t.Fatalf("state event %d changed order: %s", index, event.JobID)
		}
	}
	b.unsubscribe(exact)

	overflow := b.subscribe()
	defer b.unsubscribe(overflow)
	for index := 0; index < clientEventBuffer+1; index++ {
		b.publish(serviceEvent{Type: "job-status", JobID: fmt.Sprintf("over-%03d", index)})
	}
	if !overflow.isClosed() {
		t.Fatal("expected state event overflow to disconnect the slow client instead of dropping state")
	}
	if events := drainTestEvents(overflow); len(events) != 0 {
		t.Fatalf("disconnected slow client retained %d events", len(events))
	}
}
