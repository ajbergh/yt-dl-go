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
