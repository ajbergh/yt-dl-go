package main

import (
	"context"
	"os"
	"runtime"
	"strconv"
)

// Downloading is network bound and converting is CPU bound, so they queue
// separately. An item gives up its download slot the moment its source is on
// disk, letting the next item start downloading while finished sources wait for
// (or use) a conversion slot. Waiting sources are bounded by the worker pool.
const maxConversionSlots = 4

func (s *server) conversionLimit() int {
	if s.convertSlots > 0 {
		return s.convertSlots
	}
	if value, err := strconv.Atoi(os.Getenv("CONVERT_SLOTS")); err == nil && value >= 1 && value <= 16 {
		return value
	}
	return max(1, min(maxConversionSlots, runtime.NumCPU()/2))
}

// releaseDownloadSlot hands back the item's download slot (and single-video job
// slot) once network transfer finishes so queued downloads can start while
// metadata tagging, sidecar fetching, or publication runs. Safe to call more
// than once for the same item.
func (s *server) releaseDownloadSlot(j *jobState, index int) {
	s.mu.Lock()
	s.releaseDownloadSlotLocked(j, index)
	s.mu.Unlock()
}

func (s *server) releaseDownloadSlotLocked(j *jobState, index int) {
	if s.scheduleChanged == nil {
		s.scheduleChanged = make(chan struct{})
	}
	if j != nil && j.itemProgress != nil {
		if progress := j.itemProgress[index]; progress != nil && !progress.slotReleased {
			progress.slotReleased = true
			if s.activeItems > 0 {
				s.activeItems--
			}
			// Release single-video job download capacity so the next queued job
			// can start downloading immediately while this item converts/muxes/publishes.
			if j.Kind == "video" && j.holdsJobSlot {
				j.holdsJobSlot = false
				if s.activeDownloadJobs > 0 {
					s.activeDownloadJobs--
				}
			}
			s.notifySchedulerLocked()
		}
	}
}

// beginConversion frees the item's download slot, then waits for a conversion
// slot. It returns false (with the slot state consistent) when ctx ends first.
// Callers pair a true result with endConversion.
func (s *server) beginConversion(ctx context.Context, j *jobState, index int) bool {
	s.mu.Lock()
	s.releaseDownloadSlotLocked(j, index)
	if j != nil && j.itemProgress != nil {
		if progress := j.itemProgress[index]; progress != nil {
			progress.waiting, progress.speed = true, 0
			s.refreshQueueItemLocked(j, index)
			s.publishJobEventLocked("job-status", j)
		}
	}
	s.mu.Unlock()
	for {
		s.mu.Lock()
		if ctx.Err() != nil {
			s.mu.Unlock()
			return false
		}
		if s.activeConversions < s.conversionLimit() {
			s.activeConversions++
			if j != nil && j.itemProgress != nil {
				if progress := j.itemProgress[index]; progress != nil {
					progress.waiting = false
					s.refreshQueueItemLocked(j, index)
					s.publishJobEventLocked("job-status", j)
				}
			}
			s.mu.Unlock()
			return true
		}
		changed := s.scheduleChanged
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return false
		case <-changed:
		}
	}
}

// acquireConversionSlot waits for a conversion slot without modifying download
// slots or emitting extra job status snapshots (used to throttle large disk-I/O
// container metadata rewrites).
func (s *server) acquireConversionSlot(ctx context.Context) bool {
	for {
		s.mu.Lock()
		if ctx.Err() != nil {
			s.mu.Unlock()
			return false
		}
		if s.scheduleChanged == nil {
			s.scheduleChanged = make(chan struct{})
		}
		if s.activeConversions < s.conversionLimit() {
			s.activeConversions++
			s.mu.Unlock()
			return true
		}
		changed := s.scheduleChanged
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return false
		case <-changed:
		}
	}
}

func (s *server) endConversion() {
	s.mu.Lock()
	if s.activeConversions > 0 {
		s.activeConversions--
	}
	s.notifySchedulerLocked()
	s.mu.Unlock()
}
