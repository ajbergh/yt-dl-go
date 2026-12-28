package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func waitForServerLockRelease(t *testing.T, s *server) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if s.mu.TryLock() {
			s.mu.Unlock()
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("s.mu remained held during filesystem I/O")
}

func closeOnceChannel(ch chan struct{}) func() {
	var once sync.Once
	return func() { once.Do(func() { close(ch) }) }
}

func registerTestJob(t *testing.T, s *server, job *jobState) {
	t.Helper()
	if err := s.store.saveJob(job); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.jobs[job.ID] = job
	s.order = append(s.order, job.ID)
	s.mu.Unlock()
}

func TestDeleteJobReleasesLockDuringManagedCopyRemoval(t *testing.T) {
	s := newPersistenceTestServer(t)
	id := "delete-lock-job"
	dir := filepath.Join(s.cfg.root, id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "managed.mp4"), []byte("managed"), 0600); err != nil {
		t.Fatal(err)
	}
	publishedDir := t.TempDir()
	publishedPath := filepath.Join(publishedDir, "keep.mp4")
	if err := os.WriteFile(publishedPath, []byte("published"), 0600); err != nil {
		t.Fatal(err)
	}
	job := &jobState{Job: Job{
		ID: id, URL: testVideo, Kind: "video", Quality: "best", MediaType: "video", Status: "completed",
		DownloadLocation: publishedDir,
		Files: []mediaFile{{
			ID: "keep", Name: "keep.mp4", Size: int64(len("published")),
			PublishedAvailable: true, OutputName: "keep.mp4", OutputRelativePath: "keep.mp4", OutputPath: publishedPath,
		}},
	}, dir: dir}
	registerTestJob(t, s, job)

	entered, release := make(chan struct{}), make(chan struct{})
	closeEntered := closeOnceChannel(entered)
	closeRelease := closeOnceChannel(release)
	defer closeRelease()
	s.fileRemoveAll = func(path string) error {
		closeEntered()
		<-release
		return os.RemoveAll(path)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- request(s, http.MethodDelete, "/api/jobs/"+id, "", nil) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("delete did not reach filesystem removal")
	}
	waitForServerLockRelease(t, s)
	s.mu.Lock()
	deleting, pending := job.deleting, job.jobRemovalPending
	s.mu.Unlock()
	if !deleting || !pending {
		t.Fatalf("job removal flags not set before unlocked I/O: deleting=%t pending=%t", deleting, pending)
	}
	if response := request(s, http.MethodPost, "/api/jobs/"+id+"/resume", "", nil); response.Code != http.StatusConflict {
		t.Fatalf("concurrent resume during deletion = %d %s", response.Code, response.Body.String())
	}
	if response := request(s, http.MethodDelete, "/api/jobs/"+id+"/history", "", nil); response.Code != http.StatusConflict {
		t.Fatalf("concurrent history delete during deletion = %d %s", response.Code, response.Body.String())
	}
	closeRelease()
	response := <-done
	if response.Code != http.StatusNoContent {
		t.Fatalf("delete job: %d %s", response.Code, response.Body.String())
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("managed directory remains after deletion: %v", err)
	}
	if data, err := os.ReadFile(publishedPath); err != nil || string(data) != "published" {
		t.Fatalf("published library file was not preserved: %q err=%v", data, err)
	}
	s.mu.Lock()
	_, present := s.jobs[id]
	s.mu.Unlock()
	if present {
		t.Fatal("deleted job remained resident")
	}
}

func TestAllDeleteReleasesLockDuringOutputRemovalAndRecoversPartialFailure(t *testing.T) {
	s := newPersistenceTestServer(t)
	id := "all-delete-lock-job"
	dir := filepath.Join(s.cfg.root, id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "managed.mp4"), []byte("managed"), 0600); err != nil {
		t.Fatal(err)
	}
	downloadDir := t.TempDir()
	firstPath := filepath.Join(downloadDir, "first.mp4")
	secondPath := filepath.Join(downloadDir, "second.mp4")
	if err := os.WriteFile(firstPath, []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secondPath, []byte("second"), 0600); err != nil {
		t.Fatal(err)
	}
	job := &jobState{Job: Job{
		ID: id, URL: testVideo, Kind: "video", Quality: "best", MediaType: "video", Status: "completed",
		DownloadLocation: downloadDir,
		Files: []mediaFile{
			{ID: "first", Name: "000001-id.mp4", Size: 5, PublishedAvailable: true, ManagedAvailable: true, OutputName: "first.mp4", OutputRelativePath: "first.mp4", OutputPath: firstPath},
			{ID: "second", Name: "000002-id.mp4", Size: 6, PublishedAvailable: true, ManagedAvailable: true, OutputName: "second.mp4", OutputRelativePath: "second.mp4", OutputPath: secondPath},
		},
	}, dir: dir}
	registerTestJob(t, s, job)

	entered, release := make(chan struct{}), make(chan struct{})
	closeEntered := closeOnceChannel(entered)
	closeRelease := closeOnceChannel(release)
	defer closeRelease()
	var calls atomic.Int32
	s.fileRemove = func(path string) error {
		if calls.Add(1) == 1 {
			closeEntered()
			<-release
			return os.Remove(path)
		}
		return errors.New("forced removal failure")
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- request(s, http.MethodDelete, "/api/jobs/"+id+"/all", "", nil) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("delete all did not reach filesystem removal")
	}
	waitForServerLockRelease(t, s)
	s.mu.Lock()
	deleting, pending := job.deleting, job.jobRemovalPending
	s.mu.Unlock()
	if !deleting || !pending {
		t.Fatalf("job removal flags not set before output removal: deleting=%t pending=%t", deleting, pending)
	}
	if response := request(s, http.MethodPost, "/api/jobs/"+id+"/cancel", "", nil); response.Code != http.StatusConflict {
		t.Fatalf("concurrent cancel during delete = %d %s", response.Code, response.Body.String())
	}
	closeRelease()
	response := <-done
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("partial output removal: %d %s", response.Code, response.Body.String())
	}
	if _, err := os.Stat(firstPath); !os.IsNotExist(err) {
		t.Fatalf("first output was not removed: %v", err)
	}
	if _, err := os.Stat(secondPath); err != nil {
		t.Fatalf("failed second output should remain: %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("managed directory should remain after output failure: %v", err)
	}
	s.mu.Lock()
	deleting, pending = job.deleting, job.jobRemovalPending
	firstAvailable, secondAvailable := job.Files[0].PublishedAvailable, job.Files[1].PublishedAvailable
	s.mu.Unlock()
	if deleting || pending || firstAvailable || !secondAvailable {
		t.Fatalf("partial failure recovery flags/state: deleting=%t pending=%t first=%t second=%t", deleting, pending, firstAvailable, secondAvailable)
	}
	loaded, err := s.store.loadJob(s.cfg.root, id)
	if err != nil || loaded == nil {
		t.Fatalf("load recovered job: loaded=%v err=%v", loaded, err)
	}
	for _, file := range loaded.job.Files {
		switch file.ID {
		case "first":
			if file.PublishedAvailable {
				t.Fatal("removed first file was still persisted as available")
			}
		case "second":
			if !file.PublishedAvailable {
				t.Fatal("preserved second file was persisted as removed")
			}
		}
	}
	s.fileRemove = nil
	response = request(s, http.MethodDelete, "/api/jobs/"+id+"/all", "", nil)
	if response.Code != http.StatusNoContent {
		t.Fatalf("retry delete all: %d %s", response.Code, response.Body.String())
	}
	if _, err := os.Stat(secondPath); !os.IsNotExist(err) {
		t.Fatalf("second output remains after retry: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("managed directory remains after retry: %v", err)
	}
}

func TestCancelReleasesLockWhileDiscardingResumableParts(t *testing.T) {
	for _, bulk := range []bool{false, true} {
		t.Run(fmt.Sprint(bulk), func(t *testing.T) {
			s := newPersistenceTestServer(t)
			job := bulkFixtureJob(t, s, "queued")
			partPath := filepath.Join(job.dir, "unfinished.mp4.part")
			sourcePath := filepath.Join(job.dir, "000001-id.source.mp4")
			for _, path := range []string{partPath, sourcePath} {
				if err := os.WriteFile(path, []byte("partial"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.store.savePart(job.ID, 1, "progressive", downloadPart{Path: partPath}); err != nil {
				t.Fatal(err)
			}
			entered, release := make(chan struct{}), make(chan struct{})
			closeEntered := closeOnceChannel(entered)
			closeRelease := closeOnceChannel(release)
			defer closeRelease()
			s.fileReadDir = func(dir string) ([]os.DirEntry, error) {
				closeEntered()
				<-release
				return os.ReadDir(dir)
			}
			path, body := "/api/jobs/"+job.ID+"/cancel", ""
			if bulk {
				path, body = "/api/jobs/bulk", `{"action":"cancel","jobIds":["`+job.ID+`"]}`
			}
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- request(s, http.MethodPost, path, body, nil) }()
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("cancel did not reach resumable part scan")
			}
			waitForServerLockRelease(t, s)
			s.mu.Lock()
			deleting := job.deleting
			s.mu.Unlock()
			if !deleting {
				t.Fatal("cancel did not mark the job busy before unlocked filesystem I/O")
			}
			if response := request(s, http.MethodPut, "/api/jobs/"+job.ID+"/configuration", `{"quality":"720"}`, nil); response.Code != http.StatusConflict {
				t.Fatalf("concurrent configuration during cancel = %d %s", response.Code, response.Body.String())
			}
			closeRelease()
			response := <-done
			if response.Code != http.StatusOK {
				t.Fatalf("cancel: %d %s", response.Code, response.Body.String())
			}
			for _, path := range []string{partPath, sourcePath} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("resumable file %s survived cancel: %v", path, err)
				}
			}
			if _, err := s.store.loadPart(job.ID, 1, "progressive"); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("resumable checkpoint survived cancel: %v", err)
			}
			s.mu.Lock()
			status, deleting := job.Status, job.deleting
			s.mu.Unlock()
			if status != "cancelled" || deleting {
				t.Fatalf("cancel final state: status=%s deleting=%t", status, deleting)
			}
		})
	}
}

func TestEnqueueReleasesLockDuringDirectoryCreationAndReservesCapacity(t *testing.T) {
	s := testServer(t, fixtureClient(0), func(c *config) { c.maxJobs = 1 })
	entered, release := make(chan struct{}), make(chan struct{})
	closeEntered := closeOnceChannel(entered)
	closeRelease := closeOnceChannel(release)
	defer closeRelease()
	s.fileMkdirAll = func(path string, mode os.FileMode) error {
		if strings.Contains(filepath.ToSlash(path), "/.yt-dl-go/") {
			closeEntered()
			<-release
		}
		return os.MkdirAll(path, mode)
	}
	body := `{"url":"` + testVideo + `","quality":"best","rightsConfirmed":true,"startPaused":true}`
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- request(s, http.MethodPost, "/api/jobs", body, nil) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("enqueue did not reach working directory creation")
	}
	waitForServerLockRelease(t, s)
	s.mu.Lock()
	pending, count := s.pendingEnqueues, len(s.jobs)
	s.mu.Unlock()
	if pending != 1 || count != 0 {
		t.Fatalf("enqueue reservation or visibility during I/O: pending=%d jobs=%d", pending, count)
	}
	list := request(s, http.MethodGet, "/api/jobs", "", nil)
	if list.Code != http.StatusOK || strings.Contains(list.Body.String(), testVideo) {
		t.Fatalf("job became visible before its directory existed: %d %s", list.Code, list.Body.String())
	}
	if second := request(s, http.MethodPost, "/api/jobs", body, nil); second.Code != http.StatusTooManyRequests {
		t.Fatalf("concurrent enqueue exceeded reserved capacity: %d %s", second.Code, second.Body.String())
	}
	closeRelease()
	response := <-done
	if response.Code != http.StatusAccepted {
		t.Fatalf("enqueue: %d %s", response.Code, response.Body.String())
	}
	var created Job
	if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	expectedDir := libraryWorkDir(Job{ID: created.ID, DownloadLocation: s.settings.DownloadLocation})
	if info, err := os.Stat(expectedDir); err != nil || !info.IsDir() {
		t.Fatalf("job directory was not created before enqueue returned: %v", err)
	}
	s.mu.Lock()
	pending = s.pendingEnqueues
	_, present := s.jobs[created.ID]
	s.mu.Unlock()
	if pending != 0 || !present {
		t.Fatalf("enqueue completion state: pending=%d present=%t", pending, present)
	}

	s2 := testServer(t, fixtureClient(0), func(c *config) { c.maxJobs = 1 })
	s2.fileMkdirAll = func(path string, mode os.FileMode) error {
		if strings.Contains(filepath.ToSlash(path), "/.yt-dl-go/") {
			return errors.New("forced mkdir failure")
		}
		return os.MkdirAll(path, mode)
	}
	failed := request(s2, http.MethodPost, "/api/jobs", body, nil)
	if failed.Code != http.StatusInternalServerError || !strings.Contains(failed.Body.String(), "Cannot create download working folder") {
		t.Fatalf("working folder failure: %d %s", failed.Code, failed.Body.String())
	}
	s2.mu.Lock()
	pending = s2.pendingEnqueues
	count = len(s2.jobs)
	s2.mu.Unlock()
	if pending != 0 || count != 0 {
		t.Fatalf("failed enqueue leaked reservation or job: pending=%d jobs=%d", pending, count)
	}
	s2.fileMkdirAll = nil
	if retry := request(s2, http.MethodPost, "/api/jobs", body, nil); retry.Code != http.StatusAccepted {
		t.Fatalf("enqueue after failed mkdir: %d %s", retry.Code, retry.Body.String())
	}
}

func TestPruneReleasesLockDuringManagedCopyRemoval(t *testing.T) {
	s := newPersistenceTestServer(t)
	id := "prune-lock-job"
	dir := filepath.Join(s.cfg.root, id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "managed.mp4"), []byte("managed"), 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	job := &jobState{Job: Job{
		ID: id, URL: testVideo, Kind: "video", Quality: "best", MediaType: "video", Status: "failed", Error: "fixture",
		CreatedAt: now.UTC().Format(time.RFC3339Nano), Items: []queueItem{{Index: 1, Status: "failed"}},
	}, dir: dir, done: now.Add(-2 * time.Minute)}
	if err := s.store.saveJob(job); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	closeEntered := closeOnceChannel(entered)
	closeRelease := closeOnceChannel(release)
	defer closeRelease()
	s.fileRemoveAll = func(path string) error {
		closeEntered()
		<-release
		return os.RemoveAll(path)
	}
	done := make(chan struct{})
	go func() {
		s.prune(now)
		close(done)
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("prune did not reach managed directory removal")
	}
	waitForServerLockRelease(t, s)
	s.mu.Lock()
	hydrated := s.jobs[id]
	deleting := hydrated != nil && hydrated.deleting
	s.mu.Unlock()
	if !deleting {
		t.Fatal("prune did not mark the hydrated job busy before unlocked filesystem I/O")
	}
	if response := request(s, http.MethodDelete, "/api/jobs/"+id, "", nil); response.Code != http.StatusConflict {
		t.Fatalf("concurrent delete during prune = %d %s", response.Code, response.Body.String())
	}
	closeRelease()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("prune did not finish after filesystem release")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("prune did not remove managed directory: %v", err)
	}
	s.mu.Lock()
	_, present := s.jobs[id]
	s.mu.Unlock()
	if present {
		t.Fatal("prune retained hydrated job after successful cleanup")
	}
	if response := request(s, http.MethodGet, "/api/jobs/"+id, "", nil); response.Code != http.StatusNotFound {
		t.Fatalf("pruned job still available: %d %s", response.Code, response.Body.String())
	}
}

func TestPruneFilesystemFailureClearsDeletingAndKeepsHistory(t *testing.T) {
	s := newPersistenceTestServer(t)
	id := "prune-failure-job"
	dir := filepath.Join(s.cfg.root, id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "managed.mp4"), []byte("managed"), 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	job := &jobState{Job: Job{
		ID: id, URL: testVideo, Kind: "video", Quality: "best", MediaType: "video", Status: "failed", Error: "fixture",
		CreatedAt: now.UTC().Format(time.RFC3339Nano), Items: []queueItem{{Index: 1, Status: "failed"}},
	}, dir: dir, done: now.Add(-2 * time.Minute)}
	if err := s.store.saveJob(job); err != nil {
		t.Fatal(err)
	}
	s.fileRemoveAll = func(string) error { return errors.New("forced removal failure") }
	s.prune(now)
	s.mu.Lock()
	_, present := s.jobs[id]
	s.mu.Unlock()
	if present {
		t.Fatal("prune retained hydrated job after filesystem failure")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("failed removal should preserve directory: %v", err)
	}
	loaded, err := s.store.loadJob(s.cfg.root, id)
	if err != nil || loaded == nil {
		t.Fatalf("prune filesystem failure lost history: loaded=%v err=%v", loaded, err)
	}
	s.fileRemoveAll = nil
	if response := request(s, http.MethodDelete, "/api/jobs/"+id, "", nil); response.Code != http.StatusNoContent {
		t.Fatalf("delete after prune failure: %d %s", response.Code, response.Body.String())
	}
}

type libraryDeleteFixture struct {
	job                 *jobState
	fileID              string
	downloadDir         string
	workDir             string
	publishedMedia      string
	publishedCaption    string
	managedMedia        string
	managedCaption      string
	managedThumbnail    string
	publishedMediaRel   string
	publishedCaptionRel string
}

func setupLibraryDeleteFixture(t *testing.T, s *server, id string) libraryDeleteFixture {
	t.Helper()
	downloadDir := t.TempDir()
	workDir := filepath.Join(s.cfg.root, id)
	if err := os.MkdirAll(workDir, 0700); err != nil {
		t.Fatal(err)
	}
	mediaName := "000001-abcdefghijk.mp4"
	subtitleName := "000001-abcdefghijk.en.vtt"
	fileID := "library-delete-file"
	thumbnail := ".thumbnail-" + fileID + ".bin"

	publishedMedia := filepath.Join(downloadDir, "clip.mp4")
	publishedCaption := filepath.Join(downloadDir, "clip.en.vtt")
	managedMedia := filepath.Join(workDir, mediaName)
	managedCaption := filepath.Join(workDir, subtitleName)
	managedThumbnail := filepath.Join(workDir, thumbnail)
	mediaData := []byte("published-and-managed-media")
	captionData := []byte("published-and-managed-caption")
	files := map[string][]byte{
		publishedMedia:   mediaData,
		publishedCaption: captionData,
		managedMedia:     mediaData,
		managedCaption:   captionData,
		managedThumbnail: []byte("managed-thumbnail"),
	}
	for path, data := range files {
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	job := &jobState{Job: Job{
		ID: id, URL: testVideo, Kind: "video", Quality: "best", MediaType: "video", Status: "completed",
		DownloadLocation: downloadDir,
		CreatedAt:        time.Now().UTC().Format(time.RFC3339Nano),
		Files: []mediaFile{{
			ID: fileID, Name: mediaName, Size: int64(len(files[managedMedia])), SourceItemIndex: 1,
			OutputName: "clip.mp4", OutputRelativePath: "clip.mp4", OutputPath: publishedMedia,
			PublishedAvailable: true, ManagedAvailable: true, ThumbnailLocalAvailable: true,
			Subtitle: &subtitleFile{
				LanguageCode: "en", Label: "English", Format: "vtt", Name: subtitleName,
				Size:       int64(len(files[managedCaption])),
				OutputName: "clip.en.vtt", OutputRelativePath: "clip.en.vtt", OutputPath: publishedCaption,
				PublishedAvailable: true, ManagedAvailable: true,
			},
		}},
	}, dir: workDir}
	registerTestJob(t, s, job)
	return libraryDeleteFixture{
		job: job, fileID: fileID, downloadDir: downloadDir, workDir: workDir,
		publishedMedia: publishedMedia, publishedCaption: publishedCaption,
		managedMedia: managedMedia, managedCaption: managedCaption, managedThumbnail: managedThumbnail,
		publishedMediaRel: "clip.mp4", publishedCaptionRel: "clip.en.vtt",
	}
}

func TestSingleLibraryFileDeleteReleasesLockDuringFilesystemRemoval(t *testing.T) {
	cases := []struct {
		name  string
		block func(s *server, fixture libraryDeleteFixture, entered, release chan struct{})
	}{
		{
			name: "caption",
			block: func(s *server, fixture libraryDeleteFixture, entered, release chan struct{}) {
				closeEntered := closeOnceChannel(entered)
				s.fileRootRemove = func(root *os.Root, path string) error {
					if filepath.ToSlash(path) == fixture.publishedCaptionRel {
						closeEntered()
						<-release
					}
					return root.Remove(path)
				}
			},
		},
		{
			name: "media",
			block: func(s *server, fixture libraryDeleteFixture, entered, release chan struct{}) {
				closeEntered := closeOnceChannel(entered)
				s.fileRootRemove = func(root *os.Root, path string) error {
					if filepath.ToSlash(path) == fixture.publishedMediaRel {
						closeEntered()
						<-release
					}
					return root.Remove(path)
				}
			},
		},
		{
			name: "managed-copy",
			block: func(s *server, fixture libraryDeleteFixture, entered, release chan struct{}) {
				closeEntered := closeOnceChannel(entered)
				s.fileRemove = func(path string) error {
					if filepath.Clean(path) == filepath.Clean(fixture.managedMedia) {
						closeEntered()
						<-release
					}
					return os.Remove(path)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newPersistenceTestServer(t)
			fixture := setupLibraryDeleteFixture(t, s, "single-library-delete-lock")
			entered, release := make(chan struct{}), make(chan struct{})
			closeRelease := closeOnceChannel(release)
			defer closeRelease()
			tc.block(s, fixture, entered, release)
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				done <- request(s, http.MethodDelete, "/api/jobs/"+fixture.job.ID+"/library-files/"+fixture.fileID, "", nil)
			}()
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("single library delete did not reach filesystem removal")
			}
			waitForServerLockRelease(t, s)
			s.mu.Lock()
			deleting := fixture.job.deleting
			s.mu.Unlock()
			if !deleting {
				t.Fatal("single library delete did not mark deleting before unlocked filesystem I/O")
			}
			for _, mutation := range []struct{ method, path string }{
				{http.MethodPost, "/api/jobs/" + fixture.job.ID + "/resume"},
				{http.MethodDelete, "/api/jobs/" + fixture.job.ID + "/library-items/" + fixture.fileID},
				{http.MethodDelete, "/api/jobs/" + fixture.job.ID + "/history"},
				{http.MethodPut, "/api/jobs/" + fixture.job.ID + "/configuration"},
			} {
				body := ""
				if mutation.method == http.MethodPut {
					body = `{"quality":"720"}`
				}
				if response := request(s, mutation.method, mutation.path, body, nil); response.Code != http.StatusConflict {
					t.Fatalf("concurrent %s %s during deletion = %d %s", mutation.method, mutation.path, response.Code, response.Body.String())
				}
			}
			closeRelease()
			response := <-done
			if response.Code != http.StatusNoContent {
				t.Fatalf("single library delete: %d %s", response.Code, response.Body.String())
			}
			for _, path := range []string{fixture.publishedMedia, fixture.publishedCaption, fixture.managedMedia, fixture.managedCaption, fixture.managedThumbnail} {
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("deleted file %s survived: %v", path, err)
				}
			}
			exists, err := s.store.hasLibraryItem(fixture.job.ID, fixture.fileID)
			if err != nil || exists {
				t.Fatalf("library item remained after deletion: exists=%t err=%v", exists, err)
			}
			s.mu.Lock()
			deleting = fixture.job.deleting
			file := fixture.job.Files[0]
			s.mu.Unlock()
			if deleting {
				t.Fatal("deleting flag remained after successful deletion")
			}
			if file.PublishedAvailable || file.ManagedAvailable || file.ThumbnailLocalAvailable || file.Subtitle == nil || file.Subtitle.PublishedAvailable || file.Subtitle.ManagedAvailable {
				t.Fatalf("live file flags were not updated after deletion: %+v subtitle=%+v", file, file.Subtitle)
			}
		})
	}
}

func TestLibraryItemDeleteReleasesLockDuringManagedCopyRemoval(t *testing.T) {
	s := newPersistenceTestServer(t)
	fixture := setupLibraryDeleteFixture(t, s, "library-item-delete-lock")
	entered, release := make(chan struct{}), make(chan struct{})
	closeEntered := closeOnceChannel(entered)
	closeRelease := closeOnceChannel(release)
	defer closeRelease()
	s.fileRemove = func(path string) error {
		if filepath.Clean(path) == filepath.Clean(fixture.managedMedia) {
			closeEntered()
			<-release
		}
		return os.Remove(path)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- request(s, http.MethodDelete, "/api/jobs/"+fixture.job.ID+"/library-items/"+fixture.fileID, "", nil)
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("library item delete did not reach managed copy removal")
	}
	waitForServerLockRelease(t, s)
	s.mu.Lock()
	deleting := fixture.job.deleting
	s.mu.Unlock()
	if !deleting {
		t.Fatal("library item delete did not mark deleting before unlocked filesystem I/O")
	}
	if response := request(s, http.MethodDelete, "/api/jobs/"+fixture.job.ID+"/library-files/"+fixture.fileID, "", nil); response.Code != http.StatusConflict {
		t.Fatalf("concurrent single file delete during library removal = %d %s", response.Code, response.Body.String())
	}
	if response := request(s, http.MethodPost, "/api/jobs/"+fixture.job.ID+"/resume", "", nil); response.Code != http.StatusConflict {
		t.Fatalf("concurrent resume during library removal = %d %s", response.Code, response.Body.String())
	}
	closeRelease()
	response := <-done
	if response.Code != http.StatusNoContent {
		t.Fatalf("library item delete: %d %s", response.Code, response.Body.String())
	}
	for _, path := range []string{fixture.managedMedia, fixture.managedCaption, fixture.managedThumbnail} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("managed file %s survived: %v", path, err)
		}
	}
	for _, path := range []string{fixture.publishedMedia, fixture.publishedCaption} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("published file %s was removed: %v", path, err)
		}
	}
	s.mu.Lock()
	deleting = fixture.job.deleting
	file := fixture.job.Files[0]
	s.mu.Unlock()
	if deleting || file.ManagedAvailable || file.ThumbnailLocalAvailable || file.Subtitle == nil || file.Subtitle.ManagedAvailable {
		t.Fatalf("library item live flags after removal: deleting=%t file=%+v", deleting, file)
	}
	if !file.PublishedAvailable || file.Subtitle == nil || !file.Subtitle.PublishedAvailable {
		t.Fatalf("library item removal changed published flags: file=%+v", file)
	}
	exists, err := s.store.hasLibraryItem(fixture.job.ID, fixture.fileID)
	if err != nil || exists {
		t.Fatalf("library item remained after removal: exists=%t err=%v", exists, err)
	}
}

func TestLibraryDeletePartialFailurePersistsRemovedStateAndDoesNotResurrect(t *testing.T) {
	t.Run("single-file-media-failure", func(t *testing.T) {
		s := newPersistenceTestServer(t)
		fixture := setupLibraryDeleteFixture(t, s, "single-delete-partial")
		s.fileRootRemove = func(root *os.Root, path string) error {
			if filepath.ToSlash(path) == fixture.publishedMediaRel {
				return errors.New("forced media removal failure")
			}
			return root.Remove(path)
		}
		response := request(s, http.MethodDelete, "/api/jobs/"+fixture.job.ID+"/library-files/"+fixture.fileID, "", nil)
		if response.Code != http.StatusConflict {
			t.Fatalf("partial single deletion: %d %s", response.Code, response.Body.String())
		}
		if _, err := os.Lstat(fixture.publishedCaption); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("removed caption still exists: %v", err)
		}
		if _, err := os.Stat(fixture.publishedMedia); err != nil {
			t.Fatalf("failed media should remain: %v", err)
		}
		s.mu.Lock()
		deleting := fixture.job.deleting
		file := fixture.job.Files[0]
		s.mu.Unlock()
		if deleting || !file.PublishedAvailable || file.Subtitle == nil || file.Subtitle.PublishedAvailable {
			t.Fatalf("partial single deletion flags: deleting=%t file=%+v", deleting, file)
		}
		loaded, err := s.store.loadJob(s.cfg.root, fixture.job.ID)
		if err != nil || loaded == nil {
			t.Fatalf("load recovered job: loaded=%v err=%v", loaded, err)
		}
		if !loaded.job.Files[0].PublishedAvailable || loaded.job.Files[0].Subtitle == nil || loaded.job.Files[0].Subtitle.PublishedAvailable {
			t.Fatalf("partial single deletion was not persisted: %+v", loaded.job.Files[0])
		}
		exists, err := s.store.hasLibraryItem(fixture.job.ID, fixture.fileID)
		if err != nil || !exists {
			t.Fatalf("library item lost after failed deletion: exists=%t err=%v", exists, err)
		}
		s.fileRootRemove = nil
		if response := request(s, http.MethodDelete, "/api/jobs/"+fixture.job.ID+"/library-files/"+fixture.fileID, "", nil); response.Code != http.StatusNoContent {
			t.Fatalf("retry single deletion: %d %s", response.Code, response.Body.String())
		}
		for _, path := range []string{fixture.publishedMedia, fixture.managedMedia, fixture.managedCaption, fixture.managedThumbnail} {
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("retry left %s: %v", path, err)
			}
		}
		s.mu.Lock()
		active := s.jobs[fixture.job.ID]
		if active != nil {
			if err := s.persistJobLocked(active); err != nil {
				s.mu.Unlock()
				t.Fatal(err)
			}
		}
		s.mu.Unlock()
		jobs, err := s.store.loadLibraryJobs()
		if err != nil || len(jobs) != 0 {
			t.Fatalf("job save resurrected deleted library item: jobs=%+v err=%v", jobs, err)
		}
	})
	t.Run("library-item-caption-failure", func(t *testing.T) {
		s := newPersistenceTestServer(t)
		fixture := setupLibraryDeleteFixture(t, s, "library-item-delete-partial")
		s.fileRemove = func(path string) error {
			if filepath.Clean(path) == filepath.Clean(fixture.managedCaption) {
				return errors.New("forced managed caption removal failure")
			}
			return os.Remove(path)
		}
		response := request(s, http.MethodDelete, "/api/jobs/"+fixture.job.ID+"/library-items/"+fixture.fileID, "", nil)
		if response.Code != http.StatusConflict {
			t.Fatalf("partial library item deletion: %d %s", response.Code, response.Body.String())
		}
		if _, err := os.Lstat(fixture.managedMedia); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("removed managed media still exists: %v", err)
		}
		if _, err := os.Stat(fixture.managedCaption); err != nil {
			t.Fatalf("failed managed caption should remain: %v", err)
		}
		s.mu.Lock()
		deleting := fixture.job.deleting
		file := fixture.job.Files[0]
		s.mu.Unlock()
		if deleting || file.ManagedAvailable || file.Subtitle == nil || !file.Subtitle.ManagedAvailable {
			t.Fatalf("partial library item flags: deleting=%t file=%+v", deleting, file)
		}
		loaded, err := s.store.loadJob(s.cfg.root, fixture.job.ID)
		if err != nil || loaded == nil {
			t.Fatalf("load recovered job: loaded=%v err=%v", loaded, err)
		}
		if loaded.job.Files[0].ManagedAvailable || loaded.job.Files[0].Subtitle == nil || !loaded.job.Files[0].Subtitle.ManagedAvailable {
			t.Fatalf("partial library item removal was not persisted: %+v", loaded.job.Files[0])
		}
		s.fileRemove = nil
		if response := request(s, http.MethodDelete, "/api/jobs/"+fixture.job.ID+"/library-items/"+fixture.fileID, "", nil); response.Code != http.StatusNoContent {
			t.Fatalf("retry library item deletion: %d %s", response.Code, response.Body.String())
		}
		for _, path := range []string{fixture.managedMedia, fixture.managedCaption, fixture.managedThumbnail} {
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("retry left %s: %v", path, err)
			}
		}
		exists, err := s.store.hasLibraryItem(fixture.job.ID, fixture.fileID)
		if err != nil || exists {
			t.Fatalf("library item remained after retry: exists=%t err=%v", exists, err)
		}
	})
	t.Run("single-file-managed-failure", func(t *testing.T) {
		s := newPersistenceTestServer(t)
		fixture := setupLibraryDeleteFixture(t, s, "single-delete-managed-partial")
		s.fileRemove = func(path string) error {
			if filepath.Clean(path) == filepath.Clean(fixture.managedMedia) {
				return errors.New("forced managed media removal failure")
			}
			return os.Remove(path)
		}
		response := request(s, http.MethodDelete, "/api/jobs/"+fixture.job.ID+"/library-files/"+fixture.fileID, "", nil)
		if response.Code != http.StatusConflict {
			t.Fatalf("single deletion with managed failure: %d %s", response.Code, response.Body.String())
		}
		for _, path := range []string{fixture.publishedMedia, fixture.publishedCaption} {
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("published file %s should be removed: %v", path, err)
			}
		}
		if _, err := os.Stat(fixture.managedMedia); err != nil {
			t.Fatalf("failed managed media should remain: %v", err)
		}
		s.mu.Lock()
		deleting := fixture.job.deleting
		file := fixture.job.Files[0]
		s.mu.Unlock()
		if deleting || file.PublishedAvailable || !file.ManagedAvailable || file.Subtitle == nil || file.Subtitle.PublishedAvailable {
			t.Fatalf("single deletion managed failure flags: deleting=%t file=%+v", deleting, file)
		}
		loaded, err := s.store.loadJob(s.cfg.root, fixture.job.ID)
		if err != nil || loaded == nil {
			t.Fatalf("load recovered job: loaded=%v err=%v", loaded, err)
		}
		loadedFile := loaded.job.Files[0]
		if loadedFile.PublishedAvailable || !loadedFile.ManagedAvailable || loadedFile.Subtitle == nil || loadedFile.Subtitle.PublishedAvailable {
			t.Fatalf("single deletion managed failure was not persisted: %+v", loadedFile)
		}
		exists, err := s.store.hasLibraryItem(fixture.job.ID, fixture.fileID)
		if err != nil || !exists {
			t.Fatalf("library item lost after managed failure: exists=%t err=%v", exists, err)
		}
		s.fileRemove = nil
		if response := request(s, http.MethodDelete, "/api/jobs/"+fixture.job.ID+"/library-items/"+fixture.fileID, "", nil); response.Code != http.StatusNoContent {
			t.Fatalf("retry library item removal after managed failure: %d %s", response.Code, response.Body.String())
		}
		for _, path := range []string{fixture.managedMedia, fixture.managedCaption, fixture.managedThumbnail} {
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("retry left %s: %v", path, err)
			}
		}
		exists, err = s.store.hasLibraryItem(fixture.job.ID, fixture.fileID)
		if err != nil || exists {
			t.Fatalf("library item remained after retry: exists=%t err=%v", exists, err)
		}
	})
}

func TestLibraryDeleteIdentityMismatchDoesNotCorruptLiveJob(t *testing.T) {
	s := newPersistenceTestServer(t)
	fixture := setupLibraryDeleteFixture(t, s, "library-delete-identity")
	entered, release := make(chan struct{}), make(chan struct{})
	closeEntered := closeOnceChannel(entered)
	closeRelease := closeOnceChannel(release)
	defer closeRelease()
	s.fileRemove = func(path string) error {
		if filepath.Clean(path) == filepath.Clean(fixture.managedMedia) {
			closeEntered()
			<-release
		}
		return os.Remove(path)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- request(s, http.MethodDelete, "/api/jobs/"+fixture.job.ID+"/library-items/"+fixture.fileID, "", nil)
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("library item delete did not reach managed copy removal")
	}
	replacement := &jobState{Job: fixture.job.Job}
	replacement.Files = cloneMediaFiles(fixture.job.Files)
	s.mu.Lock()
	s.jobs[fixture.job.ID] = replacement
	s.mu.Unlock()
	closeRelease()
	response := <-done
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("identity mismatch deletion = %d %s", response.Code, response.Body.String())
	}
	s.mu.Lock()
	live := s.jobs[fixture.job.ID]
	staleDeleting := fixture.job.deleting
	s.mu.Unlock()
	if live != replacement || live.Files[0].ID != fixture.fileID || !live.Files[0].ManagedAvailable || live.deleting {
		t.Fatalf("replacement job was corrupted: same=%t deleting=%t file=%+v", live == replacement, live.deleting, live.Files[0])
	}
	if staleDeleting {
		t.Fatal("stale job kept deleting flag after identity mismatch")
	}
}

func TestSingleLibraryFileDeleteIdentityMismatchDoesNotCorruptLiveJob(t *testing.T) {
	s := newPersistenceTestServer(t)
	fixture := setupLibraryDeleteFixture(t, s, "single-library-delete-identity")
	entered, release := make(chan struct{}), make(chan struct{})
	closeEntered := closeOnceChannel(entered)
	closeRelease := closeOnceChannel(release)
	defer closeRelease()
	s.fileRootRemove = func(root *os.Root, path string) error {
		if filepath.ToSlash(path) == fixture.publishedCaptionRel {
			closeEntered()
			<-release
		}
		return root.Remove(path)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- request(s, http.MethodDelete, "/api/jobs/"+fixture.job.ID+"/library-files/"+fixture.fileID, "", nil)
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("single library file delete did not reach filesystem removal")
	}
	replacement := &jobState{Job: fixture.job.Job}
	replacement.Files = cloneMediaFiles(fixture.job.Files)
	s.mu.Lock()
	s.jobs[fixture.job.ID] = replacement
	s.mu.Unlock()
	closeRelease()
	response := <-done
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("identity mismatch single deletion = %d %s", response.Code, response.Body.String())
	}
	s.mu.Lock()
	live := s.jobs[fixture.job.ID]
	staleDeleting := fixture.job.deleting
	staleFile := fixture.job.Files[0]
	s.mu.Unlock()
	if live != replacement || live.Files[0].ID != fixture.fileID || !live.Files[0].PublishedAvailable || !live.Files[0].ManagedAvailable || live.deleting {
		t.Fatalf("replacement job was corrupted: same=%t deleting=%t file=%+v", live == replacement, live.deleting, live.Files[0])
	}
	if staleDeleting {
		t.Fatal("stale job kept deleting flag after identity mismatch")
	}
	if !staleFile.PublishedAvailable || !staleFile.ManagedAvailable || staleFile.Subtitle == nil || !staleFile.Subtitle.PublishedAvailable || !staleFile.Subtitle.ManagedAvailable {
		t.Fatalf("stale job file flags were mutated after identity mismatch: %+v", staleFile)
	}
}
