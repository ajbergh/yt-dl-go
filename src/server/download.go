// download.go validates finalized library files and serves ticket-scoped
// file or ZIP responses, including single-range support for individual files.
package main

import (
	"archive/zip"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var outputName = regexp.MustCompile(`^[0-9]{6,}-[A-Za-z0-9_-]{11}(-c[0-9]{3})?\.(mp4|webm|mkv|ts|mp3|m4a)$`)

// openFinal opens a finalized filename only if it is a safe child of the job
// directory and is a regular file rather than a symlink or other file type.
func openFinal(dir, name string) (*os.File, error) {
	if !outputName.MatchString(name) || filepath.Base(name) != name {
		return nil, errors.New("invalid media name")
	}
	path := filepath.Join(dir, name)
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() || before.Size() == 0 {
		return nil, errors.New("media unavailable")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("media unavailable")
	}
	after, err := f.Stat()
	if err != nil || !os.SameFile(before, after) {
		_ = f.Close()
		return nil, errors.New("media changed")
	}
	return f, nil
}

// validRange allows no Range header or one satisfiable `bytes` range for a
// non-empty file. It rejects multi-range headers and bounds it cannot parse or
// use to select any bytes; serving clamps an oversized end to the file's end.
func validRange(value string, size int64) bool {
	if value == "" {
		return true
	}
	if !strings.HasPrefix(value, "bytes=") || strings.Contains(value, ",") || size == 0 {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(value, "bytes="), "-")
	if len(parts) != 2 {
		return false
	}
	if parts[0] == "" {
		suffix, err := strconv.ParseInt(parts[1], 10, 64)
		return err == nil && suffix > 0
	}
	start, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || start < 0 || start >= size {
		return false
	}
	if parts[1] == "" {
		return true
	}
	end, err := strconv.ParseInt(parts[1], 10, 64)
	return err == nil && end >= start
}

// download serves a valid unexpired ticket as one finalized file or a streamed
// ZIP. Individual files support one HTTP byte range; archives do not. Tickets
// are the authorization capability for this route, so no API bearer is needed.
func (s *server) download(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		fail(w, 405, "Method not allowed")
		return
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		fail(w, 429, "Too many active downloads")
		return
	}
	ticketKey := strings.TrimPrefix(r.URL.Path, "/api/downloads/")
	s.mu.Lock()
	t, ok := s.tickets[ticketKey]
	if !ok || !time.Now().Before(t.expires) {
		s.mu.Unlock()
		fail(w, 404, "Download ticket is invalid or expired")
		return
	}
	s.mu.Unlock()

	j, hydrated, loadErr := s.hydrateTerminalJob(t.jobID)
	if loadErr == nil && j == nil {
		j, hydrated, loadErr = s.hydrateLibraryJob(t.jobID)
	}
	if loadErr != nil {
		fail(w, http.StatusInternalServerError, "Could not load the saved download")
		return
	}
	evictHydrated := func() {
		if !hydrated || j == nil {
			return
		}
		s.mu.Lock()
		if s.jobs[j.ID] == j {
			s.evictTerminalJobLocked(j)
		}
		s.mu.Unlock()
	}
	if j == nil {
		fail(w, 404, "Download ticket is invalid or expired")
		return
	}
	// Pin the job before loading retained Library rows so eviction or deletion
	// cannot replace it while the unlocked database/filesystem work runs.
	s.mu.Lock()
	current, stillValid := s.tickets[ticketKey]
	if !stillValid || !time.Now().Before(current.expires) || current.jobID != t.jobID ||
		s.jobs[j.ID] != j || j.removed || j.deleting || (!terminal(j.Status) && t.fileID == "") {
		s.mu.Unlock()
		evictHydrated()
		fail(w, 404, "Download ticket is invalid or expired")
		return
	}
	mergeNeeded := terminal(j.Status)
	if mergeNeeded {
		j.activeRequests++
	}
	s.mu.Unlock()
	if mergeNeeded {
		loadErr = s.mergeRetainedLibraryFiles(j)
		s.mu.Lock()
		j.activeRequests--
		s.mu.Unlock()
		if loadErr != nil {
			evictHydrated()
			fail(w, http.StatusInternalServerError, "Could not load the saved download")
			return
		}
	}

	s.mu.Lock()
	current, stillValid = s.tickets[ticketKey]
	if !stillValid || !time.Now().Before(current.expires) || current.jobID != t.jobID ||
		s.jobs[j.ID] != j || j.removed || j.deleting || (!terminal(j.Status) && t.fileID == "") {
		s.mu.Unlock()
		evictHydrated()
		fail(w, 404, "Download ticket is invalid or expired")
		return
	}
	files := []mediaFile{}
	unavailable := false
	selectedIDs := make(map[string]struct{}, len(t.fileIDs))
	for _, id := range t.fileIDs {
		selectedIDs[id] = struct{}{}
	}
	for _, f := range j.Files {
		_, selected := selectedIDs[f.ID]
		if (t.fileID == "" && len(selectedIDs) == 0) || t.fileID == f.ID || selected {
			if !f.PublishedAvailable {
				unavailable = true
				continue
			}
			files = append(files, f)
		}
	}
	if unavailable {
		if hydrated {
			s.evictTerminalJobLocked(j)
		}
		s.mu.Unlock()
		fail(w, 409, "The library file is no longer available")
		return
	}
	j.readers++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		j.readers--
		if hydrated {
			s.evictTerminalJobLocked(j)
		}
		s.mu.Unlock()
	}()
	if len(files) == 0 {
		fail(w, 404, "Finalized output is unavailable")
		return
	}
	// Validate before sending headers; retention cannot remove an active transfer.
	for _, entry := range files {
		f, err := openLibraryMedia(j, entry)
		if err != nil {
			fail(w, 409, "Finalized output is no longer available")
			return
		}
		info, err := f.Stat()
		_ = f.Close()
		if err != nil || info.Size() != entry.Size {
			fail(w, 409, "Finalized output has changed")
			return
		}
		if t.fileID == "" && entry.Subtitle != nil && entry.Subtitle.PublishedAvailable {
			sidecar, sidecarErr := openLibrarySubtitle(j, *entry.Subtitle)
			if sidecarErr != nil {
				fail(w, 409, "Caption sidecar is no longer available")
				return
			}
			_ = sidecar.Close()
		}
	}
	deadline := time.Time{}
	if s.cfg.timeout > 0 {
		deadline = time.Now().Add(s.cfg.timeout)
	}
	// Override the short JSON-route deadline even when transfers are unlimited.
	// Native save dialogs may remain open before the client starts reading bytes.
	_ = http.NewResponseController(w).SetWriteDeadline(deadline)
	if t.fileID != "" {
		f, err := openLibraryMedia(j, files[0])
		if err != nil {
			fail(w, 409, "Finalized output is unavailable")
			return
		}
		defer f.Close()
		if t.inline && files[0].MimeType == "audio/mpeg" {
			s.serveMP3Preview(w, r, f, libraryFilename(files[0]))
			return
		}
		if !validRange(r.Header.Get("Range"), files[0].Size) {
			w.Header().Set("Content-Range", "bytes */"+strconv.FormatInt(files[0].Size, 10))
			fail(w, 416, "Only one valid byte range is supported")
			return
		}
		contentType := files[0].MimeType
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		w.Header().Set("Content-Type", contentType)
		disposition := "attachment"
		if t.inline {
			disposition = "inline"
		}
		w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": libraryFilename(files[0])}))
		http.ServeContent(w, r, libraryFilename(files[0]), time.Time{}, f)
		return
	}
	if r.Header.Get("Range") != "" {
		fail(w, 416, "Byte ranges are supported for individual files, not streaming archives")
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="youtube-`+j.ID+`.zip"`)
	archive := zip.NewWriter(w)
	for _, entry := range files {
		f, err := openLibraryMedia(j, entry)
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		out, err := archive.CreateHeader(&zip.FileHeader{Name: libraryFilename(entry), Method: zip.Store})
		if err == nil {
			_, err = io.Copy(out, f)
		}
		_ = f.Close()
		if err != nil {
			// Never send a valid-looking, silently incomplete ZIP after a stream error.
			panic(http.ErrAbortHandler)
		}
		if entry.Subtitle != nil && entry.Subtitle.PublishedAvailable {
			sidecar, sidecarErr := openLibrarySubtitle(j, *entry.Subtitle)
			if sidecarErr != nil {
				panic(http.ErrAbortHandler)
			}
			sidecarOut, sidecarErr := archive.CreateHeader(&zip.FileHeader{Name: entry.Subtitle.OutputName, Method: zip.Deflate})
			if sidecarErr == nil {
				_, sidecarErr = io.Copy(sidecarOut, sidecar)
			}
			_ = sidecar.Close()
			if sidecarErr != nil {
				panic(http.ErrAbortHandler)
			}
		}
	}
	if archive.Close() != nil {
		panic(http.ErrAbortHandler)
	}
}
