package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
)

// Work files and artwork live inside the selected library, alongside (but
// separate from) named media. No second finalized media copy is retained.
func libraryWorkDir(j Job) string {
	return filepath.Join(j.DownloadLocation, ".yt-dl-go", j.ID)
}

func libraryFilename(file mediaFile) string { return file.OutputName }

func restoreSubtitlePath(location string, file *mediaFile) {
	if file.Subtitle == nil || !filepath.IsAbs(location) || file.Subtitle.OutputRelativePath == "" {
		return
	}
	file.Subtitle.OutputPath = filepath.Join(location, filepath.FromSlash(file.Subtitle.OutputRelativePath))
}

var errLibraryRootUnavailable = errors.New("library folder is unavailable")

func openLibraryPathInRoot(r *os.Root, relative string, size int64) (*os.File, error) {
	before, err := r.Lstat(filepath.FromSlash(relative))
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() || before.Size() != size {
		return nil, errors.New("library file has changed")
	}
	f, err := r.Open(filepath.FromSlash(relative))
	if err != nil {
		return nil, err
	}
	after, err := f.Stat()
	if err != nil || !os.SameFile(before, after) {
		_ = f.Close()
		return nil, errors.New("library file has changed")
	}
	return f, nil
}

func openLibraryPath(root, relative string, size int64) (*os.File, error) {
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errLibraryRootUnavailable, err)
	}
	defer r.Close()
	return openLibraryPathInRoot(r, relative, size)
}

func openLibraryMedia(j *jobState, file mediaFile) (*os.File, error) {
	if err := validateOutputCopy(j, file); err != nil {
		return nil, err
	}
	return openLibraryPath(j.DownloadLocation, file.OutputRelativePath, file.Size)
}

func openLibrarySubtitle(j *jobState, file subtitleFile) (*os.File, error) {
	if err := validateSubtitleOutputCopy(j, file); err != nil {
		return nil, err
	}
	return openLibraryPath(j.DownloadLocation, file.OutputRelativePath, file.Size)
}

func openCompletedMedia(j *jobState, file mediaFile) (*os.File, error) {
	if file.OutputPath != "" {
		return openLibraryMedia(j, file)
	}
	return openFinal(j.dir, file.Name) // Legacy unfinished jobs only.
}

// reconcileLibrary runs before accepting requests. Missing published files keep
// their metadata until explicitly forgotten; a mount can temporarily appear empty. Metadata-only imports
// intentionally have no local path and are left alone.
func (s *server) reconcileLibrary() error {
	jobs, err := s.store.loadLibraryDiskJobs(nil, true)
	if err != nil {
		return err
	}
	for _, job := range jobs {
		if err := s.reconcileLibraryJob(job); err != nil {
			return err
		}
	}
	return nil
}

func (s *server) reconcileLibraryJob(job Job) (resultErr error) {
	var created []string
	defer func() {
		if resultErr != nil {
			for _, path := range created {
				_ = os.Remove(path)
			}
		}
	}()
	if filepath.Base(job.ID) != job.ID || job.ID == "." || job.ID == ".." {
		return errors.New("unsafe library source id")
	}
	loaded, err := s.store.loadJob(s.cfg.root, job.ID)
	if err != nil {
		return err
	}
	j := &jobState{Job: job, dir: filepath.Join(s.cfg.root, job.ID)}
	if loaded != nil {
		j = &jobState{Job: loaded.job, dir: loaded.dir, done: loaded.done, fileItems: fileIndexes(loaded.items), fileGroups: fileGroupIndexes(loaded.items)}
	} else {
		j.NamingPattern, j.SubfolderSorting = s.settings.NamingPattern, s.settings.SubfolderSorting
		j.OutputFileMode, j.OutputFolderMode = s.settings.OutputFileMode, s.settings.OutputFolderMode
	}
	var libraryRoot *os.Root
	var libraryRootErr error
	rootOpened := false
	defer func() {
		if libraryRoot != nil {
			_ = libraryRoot.Close()
		}
	}()
	openRoot := func() (*os.Root, error) {
		if !rootOpened {
			libraryRoot, libraryRootErr = os.OpenRoot(j.DownloadLocation)
			rootOpened = true
			if libraryRootErr != nil {
				libraryRootErr = fmt.Errorf("%w: %w", errLibraryRootUnavailable, libraryRootErr)
			}
		}
		return libraryRoot, libraryRootErr
	}
	openMedia := func(file mediaFile) (*os.File, error) {
		if err := validateOutputCopy(j, file); err != nil {
			return nil, err
		}
		root, err := openRoot()
		if err != nil {
			return nil, err
		}
		return openLibraryPathInRoot(root, file.OutputRelativePath, file.Size)
	}
	openSubtitle := func(file subtitleFile) (*os.File, error) {
		if err := validateSubtitleOutputCopy(j, file); err != nil {
			return nil, err
		}
		root, err := openRoot()
		if err != nil {
			return nil, err
		}
		return openLibraryPathInRoot(root, file.OutputRelativePath, file.Size)
	}
	var obsolete []string
	var updates []mediaFile
	dirty := false
	for _, tracked := range job.Files {
		original := tracked
		if tracked.Subtitle != nil {
			caption := *tracked.Subtitle
			original.Subtitle = &caption
		}
		file := tracked
		migrated := false
		if file.OutputPath == "" && !file.ManagedAvailable && !file.PublishedAvailable {
			continue
		}
		// Only legacy managed-only files get moved. A missing canonical file
		// must never be restored from an obsolete private duplicate.
		if file.OutputPath == "" && file.ManagedAvailable {
			if _, statErr := os.Lstat(filepath.Join(j.dir, file.Name)); errors.Is(statErr, os.ErrNotExist) {
				file.ManagedAvailable = false
				syncStoredFile(j, file)
				if err := s.store.deleteLibraryItem(j, file.ID); err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				dirty = true
				continue
			}
			if err := s.finalizeLibraryOutput(j, &file, false); err != nil {
				return fmt.Errorf("migrate library file: %w", err)
			}
			created = append(created, file.OutputPath)
			migrated = true
		}
		f, openErr := openMedia(file)
		if migrated && openErr != nil {
			return fmt.Errorf("validate migrated library file: %w", openErr)
		}
		if errors.Is(openErr, errLibraryRootUnavailable) || (openErr != nil && !errors.Is(openErr, os.ErrNotExist)) {
			// An unavailable volume, permission failure or changed file is not
			// evidence that the user deleted it. Preserve its metadata.
			continue
		}
		if f != nil {
			_ = f.Close()
		}
		if openErr != nil {
			file.PublishedAvailable, file.ManagedAvailable = false, false
		} else {
			// Discard an old app copy only after validating the folder file.
			if file.ManagedAvailable {
				if outputName.MatchString(file.Name) {
					obsolete = append(obsolete, filepath.Join(j.dir, file.Name))
				}
			}
			file.ManagedAvailable, file.PublishedAvailable = false, true
			if file.Subtitle != nil {
				if file.Subtitle.OutputPath == "" && file.Subtitle.ManagedAvailable {
					// Captions are optional. Missing or invalid legacy sidecars must
					// not prevent the media migration or the application startup.
					if err := publishSubtitleOutput(j, &file); err != nil {
						file.SubtitleError = "The legacy caption sidecar could not be migrated."
						file.Subtitle = nil
					} else {
						created = append(created, file.Subtitle.OutputPath)
					}
				}
				if file.Subtitle != nil {
					caption, err := openSubtitle(*file.Subtitle)
					if err == nil {
						_ = caption.Close()
						if file.Subtitle.ManagedAvailable && validateSubtitleManagedName(file.Subtitle.Name, file.Subtitle.Format) == nil {
							obsolete = append(obsolete, filepath.Join(j.dir, file.Subtitle.Name))
						}
						file.Subtitle.ManagedAvailable = false
						file.Subtitle.PublishedAvailable = true
					} else if errors.Is(err, errLibraryRootUnavailable) {
						// Preserve metadata while the volume is unavailable.
					} else if errors.Is(err, os.ErrNotExist) {
						file.Subtitle = nil
					} else {
						file.Subtitle.PublishedAvailable = false
					}
				}
			}
		}
		if !reflect.DeepEqual(original, file) {
			syncStoredFile(j, file)
			for i := range j.Files {
				if j.Files[i].ID == file.ID {
					j.Files[i] = file
				}
			}
			updates = append(updates, file)
			dirty = true
		}
	}
	if loaded != nil && dirty {
		if err := s.store.saveJobPreservingLibrary(j); err != nil {
			return err
		}
	}
	if len(updates) > 0 {
		tx, err := s.store.db.Begin()
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		for _, file := range updates {
			data, err := json.Marshal(file)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE library_items SET file_json=?,output_path=? WHERE source_job_id=? AND file_id=?`, string(data), file.OutputPath, j.ID, file.ID); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	// The new paths are durable. Cleanup failures must never roll them back or
	// prevent startup; a locked leftover copy can be retried by a future run.
	created = nil
	for _, path := range obsolete {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("could not remove obsolete library copy %s: %v", path, err)
		}
	}
	return nil
}

// Availability is checked only for the requested page, never by mutating a
// snapshot reader. Files and volumes can return later; metadata is retained.
func revalidateLibraryAvailability(jobs []Job) {
	for i := range jobs {
		state := &jobState{Job: jobs[i]}
		for k := range jobs[i].Files {
			file := &jobs[i].Files[k]
			if file.OutputPath == "" {
				if file.Subtitle != nil {
					file.Subtitle.PublishedAvailable = false
				}
				continue
			}
			opened, err := openLibraryMedia(state, *file)
			file.PublishedAvailable = err == nil
			if opened != nil {
				_ = opened.Close()
			}
			if file.Subtitle == nil {
				continue
			}
			if file.Subtitle.OutputPath == "" {
				file.Subtitle.PublishedAvailable = false
				continue
			}
			caption, captionErr := openLibrarySubtitle(state, *file.Subtitle)
			file.Subtitle.PublishedAvailable = captionErr == nil
			if caption != nil {
				_ = caption.Close()
			}
		}
	}
}
