package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPublishOutputEmptySanitizedFolderUsesValidRelativePath(t *testing.T) {
	for _, test := range []struct {
		name       string
		sorting    string
		category   string
		wantFolder string
	}{
		{name: "channel", sorting: "channel", wantFolder: "Unknown Channel"},
		{name: "category", sorting: "category", category: "...", wantFolder: "General"},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newPersistenceTestServer(t)
			j := &jobState{Job: Job{
				DownloadLocation: filepath.Join(s.cfg.root, "published"),
				NamingPattern:    "{title}.{ext}",
				SubfolderSorting: test.sorting,
				OutputFileMode:   "0644",
				OutputFolderMode: "0755",
				Category:         test.category,
				StorageMode:      "managed-published",
			}, dir: filepath.Join(s.cfg.root, "managed")}
			if err := os.MkdirAll(j.dir, 0700); err != nil {
				t.Fatal(err)
			}
			const managedName = "000001-dQw4w9WgXcQ.mp4"
			if err := os.WriteFile(filepath.Join(j.dir, managedName), []byte(fixtureData), 0600); err != nil {
				t.Fatal(err)
			}
			file := mediaFile{
				Name: managedName, Size: int64(len(fixtureData)), Title: "A title", Author: "...",
				naming: namingValues{ID: "dQw4w9WgXcQ"},
			}
			if err := s.publishOutput(j, &file); err != nil {
				t.Fatalf("publishOutput: %v", err)
			}
			if !file.PublishedAvailable || file.OutputRelativePath != test.wantFolder+"/A title.mp4" {
				t.Fatalf("published metadata = available=%t relative=%q", file.PublishedAvailable, file.OutputRelativePath)
			}
			if err := validateOutputCopy(j, file); err != nil {
				t.Fatalf("validateOutputCopy rejected published file: %v", err)
			}
			if _, err := os.Stat(file.OutputPath); err != nil {
				t.Fatalf("published file missing: %v", err)
			}
		})
	}
}

func TestPersistenceWriterRecoversFromPanic(t *testing.T) {
	writer := newPersistenceWriter(nil)
	defer writer.close()
	done := writer.enqueue(func(*jobStore) error { panic("boom") })
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "panicked") {
			t.Fatalf("panic result = %v, want panic error", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("persistence writer blocked after panic")
	}
	next := writer.enqueue(func(*jobStore) error { return nil })
	select {
	case err := <-next:
		if err != nil {
			t.Fatalf("writer did not recover after panic: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("persistence writer died after panic")
	}
}

func TestTerminalPersistenceFailureKeepsCompletedStatus(t *testing.T) {
	s := newPersistenceTestServer(t)
	j := &jobState{Job: Job{
		ID: "terminal-persist-failure", URL: testVideo, Kind: "video", Quality: "best",
		Status: "completed", CreatedAt: time.Now().UTC().Format(libraryTimestampLayout),
		Files: []mediaFile{{ID: "file-1", Name: "000001-dQw4w9WgXcQ.mp4", Size: 10}},
	}, dir: filepath.Join(s.cfg.root, "terminal-persist-failure")}
	if err := s.store.saveJob(j); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.db.Exec(`CREATE TRIGGER reject_terminal_updates BEFORE UPDATE ON jobs BEGIN SELECT RAISE(FAIL, 'forced persistence failure'); END`); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	err := s.persistJobLocked(j)
	s.mu.Unlock()
	if err == nil {
		t.Fatal("persistJobLocked succeeded despite rejecting trigger")
	}
	if j.Status != "completed" || j.Error != "" {
		t.Fatalf("terminal job was downgraded: status=%q error=%q", j.Status, j.Error)
	}
	if !j.persistenceFailed {
		t.Fatal("failed terminal persistence did not mark persistenceFailed")
	}
}

func TestRetryRemovesStaleFinalizedFilesBeforeRefresh(t *testing.T) {
	s := newPersistenceTestServer(t)
	job := &jobState{Job: Job{
		ID: "retry-stale-files", URL: testPlaylist, Kind: "playlist", Quality: "best",
		Status: "failed", CreatedAt: time.Now().UTC().Format(libraryTimestampLayout),
		Items:    []queueItem{{Index: 1, PlaylistIndex: 1, VideoID: "dQw4w9WgXcQ", Status: "failed", Error: "failed one"}},
		Failures: []itemFailure{{Index: 1, Error: "failed one"}},
	}, dir: filepath.Join(s.cfg.root, "retry-stale-files")}
	// A missing published file must not be persisted or broadcast as a completed
	// item when the failed entry is retried.
	stale := mediaFile{ID: "stale-file", Name: "000001-dQw4w9WgXcQ.mp4", Size: 10, SourceItemIndex: 1, PublishedAvailable: true,
		OutputName: "stale.mp4", OutputPath: filepath.Join(s.cfg.root, "missing.mp4"), OutputRelativePath: "missing.mp4"}
	job.fileItems = map[int]mediaFile{1: stale}
	job.fileGroups = map[int][]mediaFile{1: {stale}}
	job.Files = []mediaFile{stale}
	if err := s.store.saveJob(job); err != nil {
		t.Fatal(err)
	}
	s.jobs[job.ID] = job
	s.order = append(s.order, job.ID)

	response := request(s, http.MethodPost, "/api/jobs/"+job.ID+"/retry-item", `{"index":1}`, nil)
	if response.Code != http.StatusAccepted {
		t.Fatalf("retry response: %d %s", response.Code, response.Body.String())
	}
	if job.Status != "queued" {
		t.Fatalf("retry status = %q, want queued", job.Status)
	}
	if len(job.Files) != 0 || len(job.fileItems) != 0 || len(job.fileGroups) != 0 {
		t.Fatalf("stale finalized files survived retry: files=%+v fileItems=%+v", job.Files, job.fileItems)
	}
	if item := job.Items[0]; item.Status == "completed" || item.FileID != "" {
		t.Fatalf("retried item retained completed stale state: %+v", item)
	}
	loaded, err := s.store.loadJob(s.cfg.root, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded != nil && len(loaded.job.Files) != 0 {
		t.Fatalf("persisted job retained stale files: %+v", loaded.job.Files)
	}
}

func TestQueueSnapshotNormalizesMixedTimestamps(t *testing.T) {
	s := newPersistenceTestServer(t)
	older := &jobState{Job: Job{ID: "older", Status: "failed", CreatedAt: "2026-01-01T00:00:00.123Z"}}
	newer := &jobState{Job: Job{ID: "newer", Status: "failed", CreatedAt: "2026-01-01T00:00:00.123000001Z"}}
	s.mu.Lock()
	s.jobs[older.ID] = older
	s.jobs[newer.ID] = newer
	s.order = append(s.order, older.ID, newer.ID)
	jobs, ok := s.queueSnapshotLocked(nil, s.queueEpoch)
	s.mu.Unlock()
	if !ok || len(jobs) != 2 {
		t.Fatalf("snapshot = %v ok=%t", jobs, ok)
	}
	if jobs[0].ID != "newer" || jobs[1].ID != "older" {
		t.Fatalf("mixed-precision timestamps sorted incorrectly: %s, %s", jobs[0].ID, jobs[1].ID)
	}
}

func TestDeletingJobRejectsQueueMutations(t *testing.T) {
	s := newPersistenceTestServer(t)
	job := &jobState{Job: Job{
		ID: "deleting-queue", URL: testPlaylist, Kind: "playlist", Quality: "best", Status: "queued",
		CreatedAt: time.Now().UTC().Format(libraryTimestampLayout),
		Items: []queueItem{
			{Index: 1, PlaylistIndex: 1, VideoID: "one", Status: "queued"},
			{Index: 2, PlaylistIndex: 2, VideoID: "two", Status: "queued"},
		},
	}, deleting: true}
	s.mu.Lock()
	s.jobs[job.ID] = job
	s.order = append(s.order, job.ID)
	s.mu.Unlock()

	response := httptest.NewRecorder()
	s.handleDownloadNext(response, httptest.NewRequest(http.MethodPost, "/", nil), job.ID)
	if response.Code != http.StatusConflict {
		t.Fatalf("download next during removal = %d, want 409", response.Code)
	}
	body := strings.NewReader(`{"playlistIndexes":[2,1]}`)
	request := httptest.NewRequest(http.MethodPut, "/", body)
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	s.handleItemOrder(response, request, job.ID)
	if response.Code != http.StatusConflict {
		t.Fatalf("item order during removal = %d, want 409", response.Code)
	}
	if job.Items[0].PlaylistIndex != 1 || job.Items[1].PlaylistIndex != 2 {
		t.Fatalf("deleting job items were reordered: %+v", job.Items)
	}
}

func TestReuseLibraryAudioRejectsPathPendingDeletion(t *testing.T) {
	s := newPersistenceTestServer(t)
	downloadLocation := filepath.Join(s.cfg.root, "published")
	if err := os.MkdirAll(downloadLocation, 0700); err != nil {
		t.Fatal(err)
	}
	relative := "000001-dQw4w9WgXcQ.mp3"
	outputPath := filepath.Join(downloadLocation, relative)
	if err := os.WriteFile(outputPath, []byte("audio"), 0600); err != nil {
		t.Fatal(err)
	}
	job := &jobState{Job: Job{
		ID: "reuse-deleting-path", URL: testPlaylist, Kind: "playlist", Quality: "best",
		Status: "downloading", MediaType: "audio", AudioFormat: "mp3", AudioBitrate: "192k",
		DownloadLocation: downloadLocation, CreatedAt: time.Now().UTC().Format(libraryTimestampLayout),
		Items: []queueItem{{Index: 1, PlaylistIndex: 1, VideoID: "dQw4w9WgXcQ", Status: "queued"}},
	}, dir: filepath.Join(s.cfg.root, "reuse-deleting-path"), fileItems: map[int]mediaFile{}, fileGroups: map[int][]mediaFile{}}
	s.mu.Lock()
	s.jobs[job.ID] = job
	s.order = append(s.order, job.ID)
	s.markDeletingPathsLocked(outputPath)
	s.mu.Unlock()
	existing := mediaFile{
		ID: "existing", Name: relative, Size: 5, MediaType: "audio", PublishedAvailable: true,
		OutputName: relative, OutputPath: outputPath, OutputRelativePath: relative,
	}
	if s.reuseLibraryAudio(context.Background(), job, existing, 1) {
		t.Fatal("reused audio file that was pending deletion")
	}
	s.mu.Lock()
	files := len(itemFiles(job, 1))
	s.mu.Unlock()
	if files != 0 {
		t.Fatalf("job recorded %d files for pending-deletion path", files)
	}
}
