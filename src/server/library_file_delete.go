package main

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// libraryPathSharedLocked checks both durable owners and active jobs whose
// finalized files may still be waiting for persistence. An empty fileID excludes
// the entire target job; otherwise only the selected item is excluded.
func (s *server) libraryPathSharedLocked(jobID, fileID, path string) (bool, error) {
	key := strings.ReplaceAll(filepath.Clean(path), `\`, "/")
	for _, job := range s.jobs {
		for _, file := range job.Files {
			if job.ID == jobID && (fileID == "" || file.ID == fileID) {
				continue
			}
			paths := []string{file.OutputPath}
			if file.Subtitle != nil {
				captionPath := file.Subtitle.OutputPath
				if captionPath == "" && file.Subtitle.OutputRelativePath != "" {
					captionPath = filepath.Join(job.DownloadLocation, filepath.FromSlash(file.Subtitle.OutputRelativePath))
				}
				paths = append(paths, captionPath)
			}
			for _, candidate := range paths {
				if candidate != "" && strings.EqualFold(strings.ReplaceAll(filepath.Clean(candidate), `\`, "/"), key) {
					return true, nil
				}
			}
		}
	}
	var shared bool
	err := s.store.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM library_items li
		LEFT JOIN library_sources j ON j.source_job_id=li.source_job_id
		WHERE (li.source_job_id<>? OR (?<>'' AND li.file_id<>?)) AND (
			replace(li.output_path,char(92),'/')=? COLLATE NOCASE OR
			(rtrim(replace(j.download_location,char(92),'/'),'/') || '/' || json_extract(li.file_json,'$.subtitle.outputRelativePath'))=? COLLATE NOCASE))`,
		jobID, fileID, fileID, key, key).Scan(&shared)
	return shared, err
}

// verifyTrackedFileForRemoval verifies a regular file with the recorded size
// using a rooted filesystem handle. Neither a symbolic link nor an escaped
// output path is accepted for permanent deletion.
func (s *server) verifyTrackedFileForRemoval(root *os.Root, relative string, size int64) error {
	if relative == "" || size < 0 {
		return errors.New("missing tracked file metadata")
	}
	path := filepath.FromSlash(relative)
	info, err := s.rootLstat(root, path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != size {
		return errors.New("tracked library file was replaced or changed")
	}
	file, err := s.rootOpen(root, path)
	if err != nil {
		return err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return errors.New("tracked library file changed while validating")
	}
	return nil
}

// singlePublishedFileRemovalPlan contains a detached copy of the selected
// file's publication metadata, computed while s.mu is held. The filesystem
// validation and unlinking run from this plan without the global mutex.
type singlePublishedFileRemovalPlan struct {
	fileID            string
	downloadLocation  string
	mediaRelativePath string
	mediaSize         int64
	subtitlePublished bool
	subtitleRelative  string
	subtitleSize      int64
}

type singlePublishedFileRemovalOutcome struct {
	subtitleUnavailable bool
	mediaUnavailable    bool
}

// planSinglePublishedFileRemoval and performSinglePublishedFileRemoval are
// intentionally not removeOutputCopies: they may unlink only the selected file
// and its own tracked caption sidecar.
func planSinglePublishedFileRemoval(j *jobState, file mediaFile) (singlePublishedFileRemovalPlan, error) {
	plan := singlePublishedFileRemovalPlan{fileID: file.ID}
	if j == nil || !file.PublishedAvailable {
		return plan, errors.New("the selected library file is unavailable")
	}
	if err := validateOutputCopy(j, file); err != nil {
		return plan, err
	}
	if file.Subtitle != nil && file.Subtitle.PublishedAvailable {
		if err := validateSubtitleOutputCopy(j, *file.Subtitle); err != nil {
			return plan, err
		}
	}
	// Disallow deleting a path referenced by another file or its caption.
	// This also protects against a stale job with accidentally shared paths.
	targets := map[string]bool{file.OutputRelativePath: true}
	if file.Subtitle != nil && file.Subtitle.PublishedAvailable {
		targets[file.Subtitle.OutputRelativePath] = true
	}
	for _, sibling := range j.Files {
		if sibling.ID == file.ID {
			continue
		}
		if targets[sibling.OutputRelativePath] {
			return plan, errors.New("a different library item refers to the same file")
		}
		if sibling.Subtitle != nil && targets[sibling.Subtitle.OutputRelativePath] {
			return plan, errors.New("a different library item refers to the same caption")
		}
	}
	plan.downloadLocation = j.DownloadLocation
	plan.mediaRelativePath = file.OutputRelativePath
	plan.mediaSize = file.Size
	if file.Subtitle != nil && file.Subtitle.PublishedAvailable {
		plan.subtitlePublished = true
		plan.subtitleRelative = file.Subtitle.OutputRelativePath
		plan.subtitleSize = file.Subtitle.Size
	}
	return plan, nil
}

func (s *server) performSinglePublishedFileRemoval(plan singlePublishedFileRemovalPlan) (singlePublishedFileRemovalOutcome, error) {
	var outcome singlePublishedFileRemovalOutcome
	root, err := s.openRoot(plan.downloadLocation)
	if err != nil {
		return outcome, fmt.Errorf("open library root: %w", err)
	}
	defer root.Close()
	captionRemovable := false
	if plan.subtitlePublished {
		// Captions are optional. A missing or externally changed caption is
		// marked unavailable without blocking deletion of the selected media;
		// only unsafe paths or symlinks still fail the operation.
		captionPath := filepath.FromSlash(plan.subtitleRelative)
		info, lstatErr := s.rootLstat(root, captionPath)
		switch {
		case errors.Is(lstatErr, os.ErrNotExist):
			outcome.subtitleUnavailable = true
		case lstatErr != nil:
			return outcome, fmt.Errorf("validate selected caption: %w", lstatErr)
		case info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular():
			return outcome, errors.New("validate selected caption: tracked caption is not a regular file")
		case info.Size() != plan.subtitleSize:
			outcome.subtitleUnavailable = true
		default:
			caption, openErr := s.rootOpen(root, captionPath)
			if openErr != nil {
				if errors.Is(openErr, os.ErrNotExist) {
					outcome.subtitleUnavailable = true
					break
				}
				return outcome, fmt.Errorf("validate selected caption: %w", openErr)
			}
			opened, statErr := caption.Stat()
			closeErr := caption.Close()
			if statErr != nil || closeErr != nil || !os.SameFile(info, opened) {
				outcome.subtitleUnavailable = true
				break
			}
			captionRemovable = true
		}
	}
	if err := s.verifyTrackedFileForRemoval(root, plan.mediaRelativePath, plan.mediaSize); err != nil {
		return outcome, fmt.Errorf("validate selected media: %w", err)
	}
	// Caption and media are prevalidated before either removal, minimizing
	// partial operations. Update the outcome after each successful removal so
	// failed later steps cannot claim that a deleted file is still on disk.
	if captionRemovable {
		if err := s.rootRemove(root, filepath.FromSlash(plan.subtitleRelative)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return outcome, fmt.Errorf("remove selected caption: %w", err)
		}
	}
	if plan.subtitlePublished {
		outcome.subtitleUnavailable = true
	}
	if err := s.rootRemove(root, filepath.FromSlash(plan.mediaRelativePath)); err != nil {
		return outcome, fmt.Errorf("remove selected media: %w", err)
	}
	outcome.mediaUnavailable = true
	return outcome, nil
}

func applySinglePublishedRemovalLocked(j *jobState, fileID string, outcome singlePublishedFileRemovalOutcome) bool {
	if j == nil || fileID == "" {
		return false
	}
	for index := range j.Files {
		file := &j.Files[index]
		if file.ID != fileID {
			continue
		}
		if outcome.subtitleUnavailable && file.Subtitle != nil {
			file.Subtitle.PublishedAvailable = false
		}
		if outcome.mediaUnavailable {
			file.PublishedAvailable = false
		}
		return true
	}
	return false
}

func (s *server) handleSingleLibraryFileDelete(w http.ResponseWriter, jobID, fileID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[jobID]
	if j == nil {
		fail(w, http.StatusNotFound, "Library item not found")
		return
	}
	if !terminal(j.Status) || j.deleting || j.readers > 0 {
		fail(w, http.StatusConflict, "The Library item is in use or not finalized")
		return
	}
	fileIndex := -1
	for i := range j.Files {
		if j.Files[i].ID == fileID {
			fileIndex = i
			break
		}
	}
	if fileIndex < 0 {
		fail(w, http.StatusNotFound, "Library item not found")
		return
	}
	exists, err := s.store.hasLibraryItem(jobID, fileID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Could not check the Library item")
		return
	}
	if !exists {
		fail(w, http.StatusNotFound, "Library item not found")
		return
	}
	file := j.Files[fileIndex]
	// A second indexed item must never lose its file through an alias to the
	// same destination, including case-only path differences on Windows.
	paths := []string{file.OutputPath}
	if file.Subtitle != nil && file.Subtitle.PublishedAvailable {
		paths = append(paths, file.Subtitle.OutputPath)
	}
	for _, path := range paths {
		if path == "" {
			continue
		}
		shared, err := s.libraryPathSharedLocked(jobID, fileID, path)
		if err != nil {
			fail(w, http.StatusInternalServerError, "Could not verify library file ownership")
			return
		}
		if shared {
			fail(w, http.StatusConflict, "Another Library item refers to the same output path")
			return
		}
	}
	j.deleting = true
	// Partial filesystem failures are persisted in the job record so a restart
	// can reconcile the remaining file safely. Never delete another item.
	recoverItem := func() {
		syncStoredFile(j, j.Files[fileIndex])
		s.invalidateJobTicketsLocked(j.ID)
		if saveErr := s.persistJobLocked(j); saveErr != nil {
			s.recordPersistenceFailure("recover single file deletion", j.ID, saveErr)
		}
		j.deleting = false
	}
	publishedPlan, err := planSinglePublishedFileRemoval(j, file)
	if err != nil {
		recoverItem()
		fail(w, http.StatusConflict, "Could not safely delete the selected library file")
		return
	}
	managedPlan := planManagedCopyRemoval(j, file)
	s.mu.Unlock()
	publishedOutcome, publishedErr := s.performSinglePublishedFileRemoval(publishedPlan)
	var managedOutcome managedCopyRemovalOutcome
	var managedErr error
	if publishedErr == nil {
		managedOutcome, managedErr = s.performManagedCopyRemoval(managedPlan)
	}
	s.mu.Lock()
	liveJob := s.jobs[j.ID]
	if liveJob != j {
		// The job was replaced or removed while I/O ran. Never mutate a stale
		// job's file flags or the replacement job's state.
		j.deleting = false
		log.Printf("delete selected library file job=%s file=%s: job replaced during filesystem removal", jobID, fileID)
		fail(w, http.StatusInternalServerError, "Could not delete the selected library file")
		return
	}
	if j.removed {
		j.deleting = false
		log.Printf("delete selected library file job=%s file=%s: job removed during filesystem removal", jobID, fileID)
		fail(w, http.StatusInternalServerError, "Could not delete the selected library file")
		return
	}
	if fileIndex >= len(j.Files) || j.Files[fileIndex].ID != fileID {
		// Same job pointer, but its file identity/index changed. Apply only
		// partial outcomes to an existing matching file without re-adding it,
		// then persist that state defensively.
		applied := applySinglePublishedRemovalLocked(j, fileID, publishedOutcome)
		applied = applyManagedCopyRemovalLocked(j, fileID, managedOutcome) || applied
		if applied {
			for i := range j.Files {
				if j.Files[i].ID == fileID {
					syncStoredFile(j, j.Files[i])
					break
				}
			}
			s.invalidateJobTicketsLocked(j.ID)
			if saveErr := s.persistJobLocked(j); saveErr != nil {
				s.recordPersistenceFailure("recover single file deletion identity mismatch", j.ID, saveErr)
			}
		}
		j.deleting = false
		log.Printf("delete selected library file job=%s file=%s: file changed during filesystem removal", jobID, fileID)
		fail(w, http.StatusInternalServerError, "Could not delete the selected library file")
		return
	}
	applySinglePublishedRemovalLocked(j, fileID, publishedOutcome)
	applyManagedCopyRemovalLocked(j, fileID, managedOutcome)
	if publishedErr != nil {
		recoverItem()
		fail(w, http.StatusConflict, "Could not safely delete the selected library file")
		return
	}
	if managedErr != nil {
		recoverItem()
		fail(w, http.StatusConflict, "The selected published file was deleted, but its private working copy could not be removed")
		return
	}
	syncStoredFile(j, j.Files[fileIndex])
	s.invalidateJobTicketsLocked(j.ID)
	snapshot := cloneJobStateForPersistence(j)
	if err := s.persistOperationLocked("delete selected Library file", j.ID, func(store *jobStore) error {
		return store.deleteLibraryItem(snapshot, fileID)
	}); err != nil {
		s.recordPersistenceFailure("delete selected Library file", j.ID, err)
		recoverItem()
		fail(w, http.StatusInternalServerError, "File was deleted, but the Library index could not be updated")
		return
	}
	s.recordPersistenceSuccess()
	if j.libraryOnly {
		j.Files = append(j.Files[:fileIndex], j.Files[fileIndex+1:]...)
		j.deleting = false
		s.evictTerminalJobLocked(j)
	} else {
		j.deleting = false
		s.publishJobEventLocked("job-status", j)
	}
	w.WriteHeader(http.StatusNoContent)
}
