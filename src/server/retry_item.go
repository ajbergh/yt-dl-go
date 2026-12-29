package main

import (
	"net/http"
	"time"
)

func (s *server) handleRetryItem(w http.ResponseWriter, r *http.Request, jobID string) {
	var request struct {
		Index int `json:"index"`
	}
	if !decode(w, r, &request) {
		return
	}
	s.retryPlaylistItems(w, jobID, &request.Index)
}

func (s *server) handleRetryFailed(w http.ResponseWriter, _ *http.Request, jobID string) {
	s.retryPlaylistItems(w, jobID, nil)
}

type retryCandidate struct {
	itemIndex int
	files     []mediaFile
}

func (s *server) retryPlaylistItems(w http.ResponseWriter, jobID string, requestedIndex *int) {
	// Phase 1: validate the job and collect candidate items/files while holding
	// the lock. Filesystem validation happens in phase 2 without s.mu.
	s.mu.Lock()
	job := s.jobs[jobID]
	if job == nil {
		s.mu.Unlock()
		fail(w, http.StatusNotFound, "Job not found")
		return
	}
	if job.deleting || job.jobRemovalPending {
		s.mu.Unlock()
		fail(w, http.StatusConflict, "This job is being removed or updated")
		return
	}
	if job.Kind != "playlist" || (job.Status != "partial" && job.Status != "failed" && job.Status != "cancelled") {
		s.mu.Unlock()
		fail(w, http.StatusConflict, "Item retry is available only for stopped playlist jobs")
		return
	}
	if requestedIndex != nil && (*requestedIndex < 1 || *requestedIndex > len(job.Items)) {
		s.mu.Unlock()
		fail(w, http.StatusBadRequest, "index must identify one playlist queue item")
		return
	}
	revision := job.persistenceRevision
	itemCount := len(job.Items)
	var candidates []retryCandidate
	for itemIndex, item := range job.Items {
		index := item.Index
		if requestedIndex != nil && index != *requestedIndex {
			continue
		}
		if index < 1 || index > len(job.Items) || item.Index != itemIndex+1 || (item.Status != "failed" && item.Status != "cancelled") {
			continue
		}
		candidates = append(candidates, retryCandidate{itemIndex: itemIndex, files: cloneMediaFiles(itemFiles(job, index))})
	}
	s.mu.Unlock()

	// Phase 2: validate recorded finalized media outside the global lock.
	retryIndexes := make(map[int]struct{})
	for _, candidate := range candidates {
		validFinalized := len(candidate.files) > 0
		for _, file := range candidate.files {
			if !s.validCompletedFile(job, file) {
				validFinalized = false
				break
			}
		}
		if !validFinalized {
			retryIndexes[candidate.itemIndex] = struct{}{}
		}
	}
	if len(retryIndexes) == 0 {
		if requestedIndex != nil {
			fail(w, http.StatusConflict, "Only failed or cancelled playlist items without valid finalized media can be retried")
		} else {
			fail(w, http.StatusConflict, "This playlist has no failed items available to retry")
		}
		return
	}

	// Phase 3: re-validate the job and apply the retry while holding the lock.
	s.mu.Lock()
	defer s.mu.Unlock()
	job = s.jobs[jobID]
	if job == nil || job.removed {
		fail(w, http.StatusNotFound, "Job not found")
		return
	}
	if job.deleting || job.jobRemovalPending {
		fail(w, http.StatusConflict, "This job is being removed or updated")
		return
	}
	if job.Kind != "playlist" || (job.Status != "partial" && job.Status != "failed" && job.Status != "cancelled") ||
		job.persistenceRevision != revision || len(job.Items) != itemCount {
		fail(w, http.StatusConflict, "Job state changed while preparing the retry; try again")
		return
	}
	for itemIndex := range retryIndexes {
		if itemIndex < 0 || itemIndex >= len(job.Items) {
			fail(w, http.StatusConflict, "Job state changed while preparing the retry; try again")
			return
		}
		item := job.Items[itemIndex]
		if item.Index != itemIndex+1 || (item.Status != "failed" && item.Status != "cancelled") {
			fail(w, http.StatusConflict, "Job state changed while preparing the retry; try again")
			return
		}
	}
	if s.activeJobCountLocked() >= s.cfg.maxJobs {
		fail(w, http.StatusTooManyRequests, "Active job capacity reached; wait for a job to finish or cancel one")
		return
	}

	previous := cloneJobStateForPersistence(job)
	job.deleting = true
	defer func() {
		job.deleting = false
		s.notifySchedulerLocked()
	}()

	retryItemIndexes := make(map[int]struct{}, len(retryIndexes))
	for itemIndex := range retryIndexes {
		retryItemIndexes[job.Items[itemIndex].Index] = struct{}{}
		// Remove stale finalized metadata before refreshing statuses so the
		// retried item is never persisted or broadcast as completed with files
		// that failed validation.
		delete(job.fileItems, itemIndex+1)
		delete(job.fileGroups, itemIndex+1)
	}
	if len(job.fileItems) > 0 || len(job.fileGroups) > 0 || len(previous.Files) > 0 {
		s.rebuildFilesLocked(job)
	}
	for index := range job.Items {
		_, job.Items[index].RetryRequested = retryIndexes[index]
	}
	failures := job.Failures[:0]
	for _, failure := range job.Failures {
		if _, retrying := retryItemIndexes[failure.Index]; !retrying {
			failures = append(failures, failure)
		}
	}
	job.Failures = failures
	job.Status, job.Error, job.CurrentItem = "queued", "", ""
	job.Progress = nil
	job.DownloadedBytes, job.TotalBytes, job.SpeedBytesPerSec, job.ETASeconds, job.ActiveItemCount = 0, 0, 0, 0, 0
	job.done = time.Time{}
	job.cancelRequested, job.pauseRequested = false, false
	job.persistenceFailed = false
	job.processingItems = 0
	job.itemProgress = nil
	job.QueuePosition = s.nextQueuePositionLocked()
	s.refreshAllQueueItemsLocked(job)

	persistRevision := job.persistenceRevision + 1
	if err := s.persistJobSnapshotLocked(job, "save item retry state"); err != nil {
		if job.persistenceRevision == persistRevision {
			*job = *previous
		}
		fail(w, http.StatusInternalServerError, "Could not persist item retry state")
		return
	}
	s.publishJobEventLocked("job-status", job)
	s.notifySchedulerLocked()
	reply(w, http.StatusAccepted, snapshot(job))
}
