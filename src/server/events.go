package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

type serviceEvent struct {
	ID                int64             `json:"id"`
	Type              string            `json:"type"`
	Job               *Job              `json:"job,omitempty"`
	JobID             string            `json:"jobId,omitempty"`
	JobProgress       *jobProgressEvent `json:"jobProgress,omitempty"`
	Jobs              *[]Job            `json:"jobs,omitempty"`
	Settings          *AppSettings      `json:"settings,omitempty"`
	SettingsSources   map[string]string `json:"settingsSources,omitempty"`
	SettingsEffective map[string]any    `json:"settingsEffective,omitempty"`
}

type jobProgressItem struct {
	Index            int      `json:"index"`
	Status           string   `json:"status"`
	Progress         *float64 `json:"progress"`
	DownloadedBytes  int64    `json:"downloadedBytes"`
	TotalBytes       int64    `json:"totalBytes"`
	SpeedBytesPerSec int64    `json:"speedBytesPerSec"`
	ETASeconds       int64    `json:"etaSeconds"`
	Error            string   `json:"error,omitempty"`
	FileID           string   `json:"fileId,omitempty"`
	FileIDs          []string `json:"fileIds,omitempty"`
	WaitingToConvert bool     `json:"waitingToConvert,omitempty"`
}

// jobProgressEvent is the compact incremental progress payload. It updates an
// existing job and at most one queue item without resending files or the full
// playlist on every progress tick.
type jobProgressEvent struct {
	JobID            string           `json:"jobId"`
	Status           string           `json:"status,omitempty"`
	Progress         *float64         `json:"progress"`
	CurrentItem      string           `json:"currentItem,omitempty"`
	DownloadedBytes  int64            `json:"downloadedBytes"`
	TotalBytes       int64            `json:"totalBytes"`
	SpeedBytesPerSec int64            `json:"speedBytesPerSec"`
	ETASeconds       int64            `json:"etaSeconds"`
	ActiveItemCount  int              `json:"activeItemCount"`
	Item             *jobProgressItem `json:"item,omitempty"`
}

const clientEventBuffer = 128

func cloneProgress(value *float64) *float64 {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

type eventBroker struct {
	mu        sync.Mutex
	nextID    int64
	clients   map[*eventSubscription]struct{}
	done      chan struct{}
	closeOnce sync.Once
}

// eventSubscription owns the pending events for one SSE client. The broker
// appends and compacts events under the subscription mutex while the SSE
// handler drains them with pop, so a slow reader never races with compaction
// and events are always delivered in publish order. notify wakes the reader
// when new events are queued.
type eventSubscription struct {
	mu     sync.Mutex
	queue  []serviceEvent
	notify chan struct{}
	closed bool
}

func newEventSubscription() *eventSubscription {
	return &eventSubscription{notify: make(chan struct{}, 1)}
}

func (sub *eventSubscription) signal() {
	select {
	case sub.notify <- struct{}{}:
	default:
	}
}

func (sub *eventSubscription) enqueue(event serviceEvent, capacity int) {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	if sub.closed {
		return
	}
	sub.queue = append(sub.queue, event)
	if len(sub.queue) > capacity {
		retained, overflow := compactClientEvents(sub.queue, capacity)
		if overflow {
			// More state changes are pending than the bounded client queue can
			// hold. Disconnect the slow client instead of silently dropping
			// state; the browser reconnects and receives a fresh snapshot.
			sub.closed = true
			sub.queue = nil
		} else {
			sub.queue = retained
		}
	}
	sub.signal()
}

func (sub *eventSubscription) pop() (serviceEvent, bool) {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	if len(sub.queue) == 0 {
		return serviceEvent{}, false
	}
	event := sub.queue[0]
	sub.queue[0] = serviceEvent{}
	sub.queue = sub.queue[1:]
	return event, true
}

func (sub *eventSubscription) isClosed() bool {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	return sub.closed
}

func newEventBroker() *eventBroker {
	return &eventBroker{clients: make(map[*eventSubscription]struct{}), done: make(chan struct{})}
}

func (b *eventBroker) close() { b.closeOnce.Do(func() { close(b.done) }) }

func (b *eventBroker) subscribe() *eventSubscription {
	sub := newEventSubscription()
	b.mu.Lock()
	b.clients[sub] = struct{}{}
	b.mu.Unlock()
	return sub
}

func (b *eventBroker) unsubscribe(sub *eventSubscription) {
	if b == nil || sub == nil {
		return
	}
	b.mu.Lock()
	delete(b.clients, sub)
	sub.mu.Lock()
	sub.closed = true
	sub.queue = nil
	sub.mu.Unlock()
	b.mu.Unlock()
}

func progressEventJobID(event serviceEvent) string {
	if event.JobProgress != nil && event.JobProgress.JobID != "" {
		return event.JobProgress.JobID
	}
	if event.JobID != "" {
		return event.JobID
	}
	if event.Job != nil {
		return event.Job.ID
	}
	return ""
}

type progressCoalesceKey struct {
	jobID     string
	itemIndex int
}

func progressEventKey(event serviceEvent) progressCoalesceKey {
	key := progressCoalesceKey{jobID: progressEventJobID(event)}
	if event.JobProgress != nil && event.JobProgress.Item != nil {
		key.itemIndex = event.JobProgress.Item.Index
	}
	return key
}

// compactClientEvents keeps slow clients bounded without losing state changes
// to progress bursts. Duplicate pending progress for the same job item is
// coalesced to its latest update, then older progress is dropped before any
// state event. If more than capacity state events are pending, overflow is
// reported so the caller can disconnect the slow client instead of dropping
// state transitions.
func compactClientEvents(events []serviceEvent, capacity int) ([]serviceEvent, bool) {
	keep := make([]bool, len(events))
	latestProgress := make(map[progressCoalesceKey]int)
	for index, event := range events {
		keep[index] = true
		if event.Type == "job-progress" {
			key := progressEventKey(event)
			if previous, ok := latestProgress[key]; ok {
				keep[previous] = false
			}
			latestProgress[key] = index
		}
	}
	retained := make([]serviceEvent, 0, len(events))
	stateCount := 0
	for index, event := range events {
		if keep[index] {
			retained = append(retained, event)
			if event.Type != "job-progress" {
				stateCount++
			}
		}
	}
	if stateCount > capacity {
		return nil, true
	}
	if excess := len(retained) - capacity; excess > 0 {
		filtered := make([]serviceEvent, 0, capacity)
		for _, event := range retained {
			if excess > 0 && event.Type == "job-progress" {
				excess--
				continue
			}
			filtered = append(filtered, event)
		}
		retained = filtered
	}
	return retained, false
}

func (b *eventBroker) publish(event serviceEvent) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.nextID++
	event.ID = b.nextID
	for sub := range b.clients {
		// Preserve state changes for a slow client rather than blocking all
		// workers on a UI connection. Progress is coalesced or dropped first.
		sub.enqueue(event, clientEventBuffer)
	}
	b.mu.Unlock()
}

func (b *eventBroker) hasClients() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	has := len(b.clients) > 0
	b.mu.Unlock()
	return has
}

func (s *server) publishJobEventLocked(eventType string, j *jobState) {
	if s == nil || s.events == nil || j == nil || !s.events.hasClients() {
		return
	}
	job := snapshot(j)
	s.events.publish(serviceEvent{Type: eventType, Job: &job, JobID: j.ID})
}

func jobProgressSnapshotLocked(j *jobState, index int) *jobProgressEvent {
	progress := &jobProgressEvent{
		JobID:            j.ID,
		Status:           j.Status,
		Progress:         cloneProgress(j.Progress),
		CurrentItem:      j.CurrentItem,
		DownloadedBytes:  j.DownloadedBytes,
		TotalBytes:       j.TotalBytes,
		SpeedBytesPerSec: j.SpeedBytesPerSec,
		ETASeconds:       j.ETASeconds,
		ActiveItemCount:  j.ActiveItemCount,
	}
	if index >= 1 && index <= len(j.Items) {
		item := &j.Items[index-1]
		progress.Item = &jobProgressItem{
			Index:            item.Index,
			Status:           item.Status,
			Progress:         cloneProgress(item.Progress),
			DownloadedBytes:  item.DownloadedBytes,
			TotalBytes:       item.TotalBytes,
			SpeedBytesPerSec: item.SpeedBytesPerSec,
			ETASeconds:       item.ETASeconds,
			Error:            item.Error,
			FileID:           item.FileID,
			FileIDs:          append([]string(nil), item.FileIDs...),
			WaitingToConvert: item.WaitingToConvert,
		}
	}
	return progress
}

func (s *server) publishJobProgressLocked(j *jobState, index int) {
	if s == nil || s.events == nil || j == nil || !s.events.hasClients() {
		return
	}
	s.events.publish(serviceEvent{
		Type: "job-progress", JobID: j.ID, JobProgress: jobProgressSnapshotLocked(j, index),
	})
}

func (s *server) publishDeletedEventLocked(jobID string) {
	if s == nil || s.events == nil || jobID == "" {
		return
	}
	s.events.publish(serviceEvent{Type: "job-deleted", JobID: jobID})
}

func (s *server) publishSettingsEventLocked(settings AppSettings) {
	if s == nil || s.events == nil {
		return
	}
	copy := settings
	copy.UserCategories = append([]string(nil), settings.UserCategories...)
	s.events.publish(serviceEvent{
		Type: "settings-changed", Settings: &copy, SettingsSources: runtimeSettingSources(settings, s.cfg),
		SettingsEffective: runtimeSettingEffectiveValues(s.cfg),
	})
}

func writeSSE(w http.ResponseWriter, event serviceEvent) error {
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	if event.ID > 0 {
		if _, err := fmt.Fprintf(w, "id: %d\n", event.ID); err != nil {
			return err
		}
	}
	if event.Type != "" {
		if _, err := fmt.Fprintf(w, "event: %s\n", event.Type); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintf(w, "data: %s\n\n", data)
	return err
}

func (s *server) serveEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		fail(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		fail(w, http.StatusInternalServerError, "Streaming responses are unavailable")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	sub := s.events.subscribe()
	defer s.events.unsubscribe(sub)

	var jobs []Job
	var settings AppSettings
	var settingsSources map[string]string
	var settingsEffective map[string]any
	for {
		s.mu.Lock()
		epoch := s.queueEpoch
		s.mu.Unlock()
		stored, err := s.loadRetryableQueueJobs()
		if err != nil {
			fail(w, http.StatusInternalServerError, "Could not load download queue")
			return
		}
		s.mu.Lock()
		var ok bool
		jobs, ok = s.queueSnapshotLocked(stored, epoch)
		if !ok {
			s.mu.Unlock()
			continue
		}
		settings = mergeAppSettings(defaultAppSettings(), s.settings)
		settingsSources = runtimeSettingSources(settings, s.cfg)
		settingsEffective = runtimeSettingEffectiveValues(s.cfg)
		s.mu.Unlock()
		break
	}
	initial := serviceEvent{
		Type: "snapshot", Jobs: &jobs, Settings: &settings, SettingsSources: settingsSources,
		SettingsEffective: settingsEffective,
	}
	if err := writeSSE(w, initial); err != nil {
		return
	}
	flusher.Flush()

	heartbeat := time.NewTicker(20 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-s.events.done:
			return
		case <-r.Context().Done():
			return
		case <-sub.notify:
			for {
				event, ok := sub.pop()
				if !ok {
					break
				}
				if err := writeSSE(w, event); err != nil {
					return
				}
				flusher.Flush()
			}
			if sub.isClosed() {
				return
			}
		case <-heartbeat.C:
			if _, err := fmt.Fprint(w, ": keep-alive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}
