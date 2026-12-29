package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"sort"
)

func (s *server) orderedQueuedJobsLocked() []*jobState {
	queued := make([]*jobState, 0)
	for _, job := range s.jobs {
		if job != nil && job.Status == "queued" {
			queued = append(queued, job)
		}
	}
	sort.SliceStable(queued, func(i, j int) bool {
		left, right := queued[i], queued[j]
		if left.QueuePosition <= 0 && right.QueuePosition > 0 {
			return false
		}
		if right.QueuePosition <= 0 && left.QueuePosition > 0 {
			return true
		}
		if left.QueuePosition != right.QueuePosition {
			return left.QueuePosition < right.QueuePosition
		}
		leftCreated, rightCreated := normalizeLibraryTimestamp(left.CreatedAt), normalizeLibraryTimestamp(right.CreatedAt)
		if leftCreated != rightCreated {
			return leftCreated < rightCreated
		}
		return left.ID < right.ID
	})
	return queued
}

func (s *server) nextQueuedJobLocked() *jobState {
	if s.queueOrderPending > 0 {
		return nil
	}
	queued := s.orderedQueuedJobsLocked()
	for _, job := range queued {
		if job.persistencePending == 0 && !job.deleting {
			return job
		}
	}
	return nil
}

func (s *server) nextQueuePositionLocked() int64 {
	maxPosition := s.queuePositionSerial
	for _, job := range s.jobs {
		if job != nil && job.QueuePosition > maxPosition {
			maxPosition = job.QueuePosition
		}
	}
	s.queuePositionSerial = maxPosition + 1
	return s.queuePositionSerial
}

func queueSnapshots(jobs []*jobState) []Job {
	result := make([]Job, 0, len(jobs))
	for _, job := range jobs {
		result = append(result, snapshot(job))
	}
	return result
}

func validateExactJobOrder(queued []*jobState, requested []string) error {
	if len(requested) != len(queued) {
		return errors.New("queue order must contain every currently queued job exactly once")
	}
	expected := make(map[string]struct{}, len(queued))
	for _, job := range queued {
		expected[job.ID] = struct{}{}
	}
	seen := make(map[string]struct{}, len(requested))
	for _, id := range requested {
		if id == "" {
			return errors.New("queue order contains an empty job ID")
		}
		if _, ok := expected[id]; !ok {
			return errors.New("queue order contains a job that is not currently queued")
		}
		if _, duplicate := seen[id]; duplicate {
			return errors.New("queue order contains a duplicate job")
		}
		seen[id] = struct{}{}
	}
	return nil
}

func (s *server) applyQueueOrderLocked(jobIDs []string) error {
	ids := append([]string(nil), jobIDs...)
	previous := make(map[string]int64, len(ids))
	for _, id := range ids {
		if job := s.jobs[id]; job != nil {
			previous[id] = job.QueuePosition
		}
	}
	s.queueOrderRevision++
	revision := s.queueOrderRevision
	s.queueOrderPending++
	for index, id := range ids {
		if job := s.jobs[id]; job != nil {
			job.QueuePosition = int64(index + 1)
		}
	}
	err := s.persistOperationLocked("save queue order", "", func(store *jobStore) error {
		return store.saveQueueOrder(ids)
	})
	if s.queueOrderPending > 0 {
		s.queueOrderPending--
	}
	if err != nil {
		s.recordPersistenceFailure("save queue order", "", err)
		if s.queueOrderRevision == revision {
			current := s.orderedQueuedJobsLocked()
			matches := len(current) == len(ids)
			for index, job := range current {
				if !matches || job.ID != ids[index] {
					matches = false
					break
				}
			}
			if matches {
				for id, position := range previous {
					if job := s.jobs[id]; job != nil {
						job.QueuePosition = position
					}
				}
			}
		}
		s.notifySchedulerLocked()
		return err
	}
	s.recordPersistenceSuccess()
	s.notifySchedulerLocked()
	for _, id := range ids {
		if job := s.jobs[id]; job != nil {
			s.publishJobEventLocked("job-status", job)
		}
	}
	return nil
}

func (s *server) handleQueueOrder(w http.ResponseWriter, r *http.Request) {
	var request struct {
		JobIDs []string `json:"jobIds"`
	}
	if !decodeWithLimit(w, r, &request, 128<<10, "128 KiB") {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	queued := s.orderedQueuedJobsLocked()
	if err := validateExactJobOrder(queued, request.JobIDs); err != nil {
		fail(w, http.StatusConflict, err.Error())
		return
	}
	if err := s.applyQueueOrderLocked(request.JobIDs); err != nil {
		fail(w, http.StatusInternalServerError, "Could not persist queue order")
		return
	}
	reply(w, http.StatusOK, map[string]any{"jobs": queueSnapshots(s.orderedQueuedJobsLocked())})
}

func (s *server) handleDownloadNext(w http.ResponseWriter, r *http.Request, jobID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	target := s.jobs[jobID]
	if target == nil {
		fail(w, http.StatusNotFound, "Job not found")
		return
	}
	if target.deleting || target.jobRemovalPending {
		fail(w, http.StatusConflict, "This job is being removed or updated")
		return
	}
	if target.Status != "queued" {
		fail(w, http.StatusConflict, "Only queued jobs can be moved next")
		return
	}
	queued := s.orderedQueuedJobsLocked()
	ids := make([]string, 0, len(queued))
	ids = append(ids, target.ID)
	for _, job := range queued {
		if job.ID != target.ID {
			ids = append(ids, job.ID)
		}
	}
	if err := s.applyQueueOrderLocked(ids); err != nil {
		fail(w, http.StatusInternalServerError, "Could not persist queue priority")
		return
	}
	reply(w, http.StatusOK, map[string]any{"jobs": queueSnapshots(s.orderedQueuedJobsLocked())})
}

func (s *server) handleItemOrder(w http.ResponseWriter, r *http.Request, jobID string) {
	var request struct {
		PlaylistIndexes []int `json:"playlistIndexes"`
	}
	if !decodeWithLimit(w, r, &request, 128<<10, "128 KiB") {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	job := s.jobs[jobID]
	if job == nil {
		fail(w, http.StatusNotFound, "Job not found")
		return
	}
	if job.deleting || job.jobRemovalPending {
		fail(w, http.StatusConflict, "This job is being removed or updated")
		return
	}
	if job.Status != "queued" || job.Kind != "playlist" {
		fail(w, http.StatusConflict, "Only queued playlist items can be reordered")
		return
	}
	if len(request.PlaylistIndexes) != len(job.Items) || len(job.Items) < 2 {
		fail(w, http.StatusConflict, "Item order must contain every queued playlist item exactly once")
		return
	}
	byOriginalIndex := make(map[int]queueItem, len(job.Items))
	seenQueueIndexes := make(map[int]struct{}, len(job.Items))
	for _, item := range job.Items {
		if item.PlaylistIndex < 1 {
			fail(w, http.StatusConflict, "This playlist job does not have durable original item indexes")
			return
		}
		if _, duplicate := byOriginalIndex[item.PlaylistIndex]; duplicate {
			fail(w, http.StatusConflict, "Queued playlist metadata contains duplicate original indexes")
			return
		}
		if item.Index < 1 {
			fail(w, http.StatusConflict, "Queued playlist metadata contains an invalid queue index")
			return
		}
		if _, duplicate := seenQueueIndexes[item.Index]; duplicate {
			fail(w, http.StatusConflict, "Queued playlist metadata contains duplicate queue indexes")
			return
		}
		seenQueueIndexes[item.Index] = struct{}{}
		byOriginalIndex[item.PlaylistIndex] = item
	}
	reordered := make([]queueItem, 0, len(job.Items))
	seen := make(map[int]struct{}, len(request.PlaylistIndexes))
	oldToNew := make(map[int]int, len(job.Items))
	for _, playlistIndex := range request.PlaylistIndexes {
		item, ok := byOriginalIndex[playlistIndex]
		if !ok {
			fail(w, http.StatusConflict, "Item order contains an item that is not currently queued")
			return
		}
		if _, duplicate := seen[playlistIndex]; duplicate {
			fail(w, http.StatusConflict, "Item order contains a duplicate playlist item")
			return
		}
		seen[playlistIndex] = struct{}{}
		newIndex := len(reordered) + 1
		oldToNew[item.Index] = newIndex
		item.Index = newIndex
		reordered = append(reordered, item)
	}
	previous := job.Items
	previousFiles := job.Files
	previousCompletedCount := job.CompletedCount
	previousFileItems := job.fileItems
	previousFileGroups := job.fileGroups
	previousFailures := job.Failures
	previousItemProgress := job.itemProgress
	job.Items = reordered
	if job.fileItems != nil {
		remapped := make(map[int]mediaFile, len(job.fileItems))
		for oldIndex, file := range job.fileItems {
			if newIndex, ok := oldToNew[oldIndex]; ok {
				file.SourceItemIndex = newIndex
				remapped[newIndex] = file
			}
		}
		job.fileItems = remapped
	}
	if job.fileGroups != nil {
		remapped := make(map[int][]mediaFile, len(job.fileGroups))
		for oldIndex, files := range job.fileGroups {
			if newIndex, ok := oldToNew[oldIndex]; ok {
				updated := make([]mediaFile, len(files))
				copy(updated, files)
				for index := range updated {
					updated[index].SourceItemIndex = newIndex
				}
				remapped[newIndex] = updated
			}
		}
		job.fileGroups = remapped
	}
	if len(job.fileItems) > 0 || len(job.fileGroups) > 0 {
		s.rebuildFilesLocked(job)
	}
	if len(job.Failures) > 0 {
		failures := make([]itemFailure, 0, len(job.Failures))
		for _, failure := range job.Failures {
			if newIndex, ok := oldToNew[failure.Index]; ok {
				failure.Index = newIndex
				failures = append(failures, failure)
			}
		}
		sort.SliceStable(failures, func(i, j int) bool { return failures[i].Index < failures[j].Index })
		job.Failures = failures
	}
	if job.itemProgress != nil {
		remapped := make(map[int]*itemProgress, len(job.itemProgress))
		for oldIndex, progress := range job.itemProgress {
			if newIndex, ok := oldToNew[oldIndex]; ok {
				remapped[newIndex] = progress
			}
		}
		job.itemProgress = remapped
	}
	revision := job.persistenceRevision + 1
	if err := s.persistJobSnapshotLocked(job, "save playlist item order"); err != nil {
		if job.persistenceRevision == revision {
			job.Items = previous
			job.Files = previousFiles
			job.CompletedCount = previousCompletedCount
			job.fileItems = previousFileItems
			job.fileGroups = previousFileGroups
			job.Failures = previousFailures
			job.itemProgress = previousItemProgress
		}
		fail(w, http.StatusInternalServerError, "Could not persist playlist item order")
		return
	}
	s.publishJobEventLocked("job-status", job)
	reply(w, http.StatusOK, snapshot(job))
}

// marshalQueueOrder is used only by tests that need a compact validated body.
func marshalQueueOrder(ids []string) string {
	body, _ := json.Marshal(map[string]any{"jobIds": ids})
	return string(body)
}
