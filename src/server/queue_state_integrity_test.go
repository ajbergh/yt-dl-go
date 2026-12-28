package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kkdai/youtube/v2"
)

func TestPlaylistItemOrderRemapsAssociations(t *testing.T) {
	s := newPersistenceTestServer(t)
	job := &jobState{Job: Job{
		ID: "reorder-associations", URL: testPlaylist, Kind: "playlist", Quality: "best", Status: "queued",
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Items: []queueItem{
			{Index: 1, PlaylistIndex: 1, VideoID: "one", Status: "completed", FileID: "file-1"},
			{Index: 2, PlaylistIndex: 2, VideoID: "two", Status: "failed", Error: "item two failed"},
			{Index: 3, PlaylistIndex: 3, VideoID: "three", Status: "failed", Error: "item three failed"},
		},
	}, dir: filepath.Join(s.cfg.root, "reorder-associations")}
	if err := s.store.saveJob(job); err != nil {
		t.Fatal(err)
	}
	job.fileItems = map[int]mediaFile{
		1: {ID: "file-1", SourceItemIndex: 1},
		2: {ID: "file-2", SourceItemIndex: 2},
		3: {ID: "file-3", SourceItemIndex: 3},
	}
	job.fileGroups = map[int][]mediaFile{
		1: {{ID: "file-1", SourceItemIndex: 1}},
		2: {{ID: "file-2", SourceItemIndex: 2}, {ID: "file-2b", SourceItemIndex: 2}},
		3: {{ID: "file-3", SourceItemIndex: 3}},
	}
	job.Failures = []itemFailure{{Index: 2, Error: "item two failed"}, {Index: 3, Error: "item three failed"}}
	job.itemProgress = map[int]*itemProgress{2: {title: "two"}}
	s.jobs[job.ID] = job
	s.order = append(s.order, job.ID)

	response := request(s, http.MethodPut, "/api/jobs/"+job.ID+"/items", `{"playlistIndexes":[3,1,2]}`, nil)
	if response.Code != http.StatusOK {
		t.Fatalf("reorder response: %d %s", response.Code, response.Body.String())
	}
	for position, wantPlaylist := range []int{3, 1, 2} {
		item := job.Items[position]
		if item.Index != position+1 || item.PlaylistIndex != wantPlaylist {
			t.Fatalf("item %d = %+v", position, item)
		}
	}
	// Old index 3 -> new 1, old index 1 -> new 2, old index 2 -> new 3.
	if job.fileItems[1].ID != "file-3" || job.fileItems[2].ID != "file-1" || job.fileItems[3].ID != "file-2" {
		t.Fatalf("fileItems were not remapped: %+v", job.fileItems)
	}
	for index, file := range job.fileItems {
		if file.SourceItemIndex != index {
			t.Fatalf("fileItems[%d] retained SourceItemIndex %d", index, file.SourceItemIndex)
		}
	}
	if len(job.fileGroups[1]) != 1 || job.fileGroups[1][0].ID != "file-3" ||
		len(job.fileGroups[2]) != 1 || job.fileGroups[2][0].ID != "file-1" ||
		len(job.fileGroups[3]) != 2 || job.fileGroups[3][0].ID != "file-2" {
		t.Fatalf("fileGroups were not remapped: %+v", job.fileGroups)
	}
	for index, files := range job.fileGroups {
		for _, file := range files {
			if file.SourceItemIndex != index {
				t.Fatalf("fileGroups[%d] retained SourceItemIndex %d", index, file.SourceItemIndex)
			}
		}
	}
	if len(job.Files) != 4 {
		t.Fatalf("rebuilt Files count = %d, want 4: %+v", len(job.Files), job.Files)
	}
	wantFiles := []struct {
		id    string
		index int
	}{{"file-3", 1}, {"file-1", 2}, {"file-2", 3}, {"file-2b", 3}}
	for position, want := range wantFiles {
		if job.Files[position].ID != want.id || job.Files[position].SourceItemIndex != want.index {
			t.Fatalf("Files[%d] = %+v, want id=%s sourceIndex=%d", position, job.Files[position], want.id, want.index)
		}
	}
	if len(job.Failures) != 2 || job.Failures[0] != (itemFailure{Index: 1, Error: "item three failed"}) ||
		job.Failures[1] != (itemFailure{Index: 3, Error: "item two failed"}) {
		t.Fatalf("failures were not remapped in index order: %+v", job.Failures)
	}
	if job.itemProgress[3] == nil || job.itemProgress[3].title != "two" || job.itemProgress[2] != nil {
		t.Fatalf("item progress was not remapped: %+v", job.itemProgress)
	}
}

func TestPlaylistItemOrderRejectsInvalidQueueIndexes(t *testing.T) {
	s := newPersistenceTestServer(t)
	job := &jobState{Job: Job{
		ID: "reorder-invalid-index", URL: testPlaylist, Kind: "playlist", Quality: "best", Status: "queued",
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Items: []queueItem{
			{Index: 0, PlaylistIndex: 1, VideoID: "one", Status: "queued"},
			{Index: 2, PlaylistIndex: 2, VideoID: "two", Status: "queued"},
		},
	}, dir: filepath.Join(s.cfg.root, "reorder-invalid-index")}
	if err := s.store.saveJob(job); err != nil {
		t.Fatal(err)
	}
	s.jobs[job.ID], s.order = job, []string{job.ID}
	response := request(s, http.MethodPut, "/api/jobs/"+job.ID+"/items", `{"playlistIndexes":[2,1]}`, nil)
	if response.Code != http.StatusConflict {
		t.Fatalf("invalid queue index was accepted: %d %s", response.Code, response.Body.String())
	}
}

func TestQueueOrderPersistenceFailureWakesScheduler(t *testing.T) {
	s := newPersistenceTestServer(t)
	first := &jobState{Job: Job{
		ID: "queue-order-first", URL: testVideo, Kind: "video", Quality: "best", Status: "queued",
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano), QueuePosition: 1,
	}, dir: filepath.Join(s.cfg.root, "queue-order-first")}
	second := &jobState{Job: Job{
		ID: "queue-order-second", URL: testVideo, Kind: "video", Quality: "best", Status: "queued",
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano), QueuePosition: 2,
	}, dir: filepath.Join(s.cfg.root, "queue-order-second")}
	for _, job := range []*jobState{first, second} {
		if err := s.store.saveJob(job); err != nil {
			t.Fatal(err)
		}
		s.jobs[job.ID] = job
		s.order = append(s.order, job.ID)
	}
	if _, err := s.store.db.Exec(`CREATE TRIGGER reject_queue_order BEFORE UPDATE OF queue_position ON jobs BEGIN SELECT RAISE(FAIL, 'forced queue order failure'); END`); err != nil {
		t.Fatal(err)
	}
	oldChanged := s.scheduleChanged
	s.mu.Lock()
	err := s.applyQueueOrderLocked([]string{second.ID, first.ID})
	pending := s.queueOrderPending
	s.mu.Unlock()
	if err == nil {
		t.Fatal("applyQueueOrderLocked succeeded despite rejecting trigger")
	}
	if pending != 0 {
		t.Fatalf("queueOrderPending = %d after failure, want 0", pending)
	}
	select {
	case <-oldChanged:
	default:
		t.Fatal("scheduler was not notified after queue order persistence failure")
	}
	if first.QueuePosition != 1 || second.QueuePosition != 2 {
		t.Fatalf("queue positions were not rolled back: first=%d second=%d", first.QueuePosition, second.QueuePosition)
	}
}

func TestQueueSnapshotRejectsStaleStoredHistoryAfterDelete(t *testing.T) {
	s := newPersistenceTestServer(t)
	job := &jobState{Job: Job{
		ID: "stale-snapshot-history", URL: testVideo, Kind: "video", Quality: "best", Status: "failed",
		Title: "Stale history", Error: "failed", CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}, dir: filepath.Join(s.cfg.root, "stale-snapshot-history")}
	if err := s.store.saveJob(job); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	oldEpoch := s.queueEpoch
	s.mu.Unlock()
	stored, err := s.loadRetryableQueueJobs()
	if err != nil || len(stored) != 1 {
		t.Fatalf("load retryable history: stored=%d err=%v", len(stored), err)
	}
	if err := s.store.deleteJob(job.ID); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.forgetJobLocked(job)
	_, ok := s.queueSnapshotLocked(stored, oldEpoch)
	s.mu.Unlock()
	if ok {
		t.Fatal("stale stored snapshot was accepted after deletion epoch changed")
	}
	history, err := s.queueSnapshot()
	if err != nil || len(history) != 0 {
		t.Fatalf("fresh queue snapshot returned deleted history: jobs=%+v err=%v", history, err)
	}
}

func TestDeleteFailureAfterPendingRestoresTerminalJobState(t *testing.T) {
	s := newPersistenceTestServer(t)
	job := &jobState{Job: Job{
		ID: "failed-delete-terminal", URL: testVideo, Kind: "video", Quality: "best", Status: "downloading",
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Items:     []queueItem{{Index: 1, Status: "downloading"}},
	}, dir: filepath.Join(s.cfg.root, "failed-delete-terminal")}
	if err := s.store.saveJob(job); err != nil {
		t.Fatal(err)
	}
	s.jobs[job.ID], s.order = job, []string{job.ID}
	job.cancelRequested = true
	job.jobRemovalPending = true
	s.finish(context.Background(), job, nil)
	loaded, err := s.store.loadJob(s.cfg.root, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded == nil || loaded.job.Status == "cancelled" || !loaded.done.IsZero() {
		t.Fatalf("finish unexpectedly persisted terminal state while removal pending: %+v", loaded)
	}
	if _, err := s.store.db.Exec(`CREATE TRIGGER reject_delete_job BEFORE DELETE ON jobs BEGIN SELECT RAISE(FAIL, 'forced delete failure'); END`); err != nil {
		t.Fatal(err)
	}
	response := request(s, http.MethodDelete, "/api/jobs/"+job.ID, "", nil)
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("delete failure response: %d %s", response.Code, response.Body.String())
	}
	loaded, err = s.store.loadJob(s.cfg.root, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded == nil || loaded.job.Status != "cancelled" || loaded.done.IsZero() {
		t.Fatalf("delete failure did not persist terminal finish state: %+v", loaded)
	}
	if job.deleting || job.jobRemovalPending {
		t.Fatalf("job removal flags survived failure: deleting=%t pending=%t", job.deleting, job.jobRemovalPending)
	}
}

func TestRefreshQueueItemsPreservesFirstDuplicateFailure(t *testing.T) {
	job := &jobState{Job: Job{
		Status: "partial",
		Items:  []queueItem{{Index: 1, Status: "failed"}},
		Failures: []itemFailure{
			{Index: 1, Error: "first failure"},
			{Index: 1, Error: "second failure"},
		},
	}}
	s := &server{}
	s.refreshAllQueueItemsLocked(job)
	if job.Items[0].Error != "first failure" {
		t.Fatalf("duplicate failure selected %q, want first failure", job.Items[0].Error)
	}
}

func TestFinishDoesNotResurrectConcurrentlyDeletedJob(t *testing.T) {
	s := newPersistenceTestServer(t)
	job := &jobState{Job: Job{
		ID: "finish-delete-race", URL: testVideo, Kind: "video", Quality: "best", Status: "downloading",
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Items:     []queueItem{{Index: 1, Status: "downloading"}},
	}, dir: filepath.Join(s.cfg.root, "finish-delete-race")}
	if err := s.store.saveJob(job); err != nil {
		t.Fatal(err)
	}
	s.jobs[job.ID], s.order = job, []string{job.ID}
	job.cancelRequested = true

	release := make(chan struct{})
	started := make(chan struct{})
	var releaseOnce bool
	closeRelease := func() {
		if !releaseOnce {
			releaseOnce = true
			close(release)
		}
	}
	defer closeRelease()
	s.persistenceWriter.enqueue(func(*jobStore) error {
		close(started)
		<-release
		return nil
	})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("persistence writer did not start the blocking request")
	}
	finishDone := make(chan struct{})
	go func() {
		s.finish(context.Background(), job, nil)
		close(finishDone)
	}()
	waitQueueLength := func(want int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			s.persistenceWriter.mu.Lock()
			size := len(s.persistenceWriter.queue)
			s.persistenceWriter.mu.Unlock()
			if size >= want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("persistence queue length did not reach %d", want)
			}
			time.Sleep(time.Millisecond)
		}
	}
	waitQueueLength(1) // finish queued deletePartsForJob behind the blocker.
	deleteDone := make(chan struct{})
	go func() {
		response := request(s, http.MethodDelete, "/api/jobs/"+job.ID, "", nil)
		if response.Code != http.StatusNoContent && response.Code != http.StatusConflict {
			t.Errorf("delete response: %d %s", response.Code, response.Body.String())
		}
		close(deleteDone)
	}()
	waitQueueLength(2) // delete queued deleteJob after finish's deletePartsForJob.
	closeRelease()
	select {
	case <-finishDone:
	case <-time.After(5 * time.Second):
		t.Fatal("finish did not return")
	}
	select {
	case <-deleteDone:
	case <-time.After(5 * time.Second):
		t.Fatal("delete did not return")
	}
	loaded, err := s.store.loadJob(s.cfg.root, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded != nil || s.jobs[job.ID] != nil {
		t.Fatalf("deleted job was resurrected: stored=%+v resident=%+v", loaded, s.jobs[job.ID])
	}
}

func TestRetryAndResumeClearPersistenceFailed(t *testing.T) {
	s := newPersistenceTestServer(t)
	retryJob := &jobState{Job: Job{
		ID: "retry-clear", URL: testPlaylist, Kind: "playlist", Quality: "best", Status: "failed",
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Items: []queueItem{
			{Index: 1, PlaylistIndex: 1, VideoID: "one", Status: "failed", Error: "failed one"},
			{Index: 2, PlaylistIndex: 2, VideoID: "two", Status: "completed", FileID: "kept"},
		},
		Failures: []itemFailure{{Index: 1, Error: "failed one"}},
	}, dir: filepath.Join(s.cfg.root, "retry-clear"), persistenceFailed: true}
	if err := s.store.saveJob(retryJob); err != nil {
		t.Fatal(err)
	}
	s.jobs[retryJob.ID], s.order = retryJob, append(s.order, retryJob.ID)
	response := request(s, http.MethodPost, "/api/jobs/"+retryJob.ID+"/retry-item", `{"index":1}`, nil)
	if response.Code != http.StatusAccepted {
		t.Fatalf("retry response: %d %s", response.Code, response.Body.String())
	}
	if retryJob.persistenceFailed || retryJob.Status != "queued" {
		t.Fatalf("retry did not clear persistence failure: status=%s failed=%t", retryJob.Status, retryJob.persistenceFailed)
	}

	resumeJob := &jobState{Job: Job{
		ID: "resume-clear", URL: testVideo, Kind: "video", Quality: "best", Status: "paused",
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Items:     []queueItem{{Index: 1, Status: "paused"}},
	}, dir: filepath.Join(s.cfg.root, "resume-clear"), persistenceFailed: true}
	if err := s.store.saveJob(resumeJob); err != nil {
		t.Fatal(err)
	}
	s.jobs[resumeJob.ID], s.order = resumeJob, append(s.order, resumeJob.ID)
	response = request(s, http.MethodPost, "/api/jobs/"+resumeJob.ID+"/resume", "", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("resume response: %d %s", response.Code, response.Body.String())
	}
	if resumeJob.persistenceFailed || resumeJob.Status != "queued" {
		t.Fatalf("resume did not clear persistence failure: status=%s failed=%t", resumeJob.Status, resumeJob.persistenceFailed)
	}
}

func TestSnapshotDeepCopiesFilePointers(t *testing.T) {
	subtitle := &subtitleFile{LanguageCode: "en", Label: "English", Name: "en.vtt"}
	chapters := []mediaChapter{{StartMs: 0, EndMs: 1000, Title: "Intro"}}
	job := &jobState{Job: Job{
		Files: []mediaFile{{ID: "file-1", Subtitle: subtitle, Chapters: chapters}},
		Items: []queueItem{},
	}}
	got := snapshot(job)
	if got.Files[0].Subtitle == subtitle || &got.Files[0].Chapters[0] == &chapters[0] {
		t.Fatal("snapshot retained file pointer aliases")
	}
	got.Files[0].Subtitle.Label = "Changed"
	got.Files[0].Subtitle.Name = "changed.vtt"
	got.Files[0].Chapters[0].Title = "Changed chapter"
	if subtitle.Label != "English" || subtitle.Name != "en.vtt" || chapters[0].Title != "Intro" {
		t.Fatalf("editing snapshot mutated live file metadata: subtitle=%+v chapters=%+v", subtitle, chapters)
	}
	subtitle.LanguageCode = "fr"
	chapters[0].Title = "New intro"
	if got.Files[0].Subtitle.LanguageCode != "en" || got.Files[0].Chapters[0].Title != "Changed chapter" {
		t.Fatalf("live mutation changed snapshot: subtitle=%+v chapters=%+v", got.Files[0].Subtitle, got.Files[0].Chapters)
	}
}

func TestAdaptiveRangesRejectsCorruptedNativePartial(t *testing.T) {
	payload := []byte("corrupted-native-prefix-check")
	var requestedRange string
	serverHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestedRange = r.Header.Get("Range")
		start, end := int64(0), int64(0)
		if _, err := fmt.Sscanf(requestedRange, "bytes=%d-%d", &start, &end); err != nil {
			t.Errorf("invalid Range header %q: %v", requestedRange, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[start : end+1])
	}))
	defer serverHTTP.Close()

	s := newPersistenceTestServer(t)
	job := &jobState{Job: Job{ID: "job-corrupt-native", URL: testVideo, Kind: "video", Quality: "best", Status: "queued", CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}}
	if err := s.store.saveJob(job); err != nil {
		t.Fatal(err)
	}
	video := &youtube.Video{ID: "corrupt-native-video"}
	format := &youtube.Format{ItagNo: 18, URL: serverHTTP.URL, MimeType: "video/mp4", ContentLength: int64(len(payload))}
	path := filepath.Join(t.TempDir(), "video.part")
	prefix := 10
	if err := os.WriteFile(path, payload[:prefix], 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.saveDownloadPart(job, video.ID, 1, "video", path, "native-range", format, int64(prefix)); err != nil {
		t.Fatal(err)
	}
	corrupted := append([]byte(nil), payload[:prefix]...)
	corrupted[0] ^= 0xff
	if err := os.WriteFile(path, corrupted, 0600); err != nil {
		t.Fatal(err)
	}
	s.rangeHTTPClient = serverHTTP.Client()
	size, browserUsed, err := s.downloadAdaptiveRanges(context.Background(), job, nil, video, format, path, "video", 1, int64(len(payload)), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if browserUsed || size != int64(len(payload)) || !bytes.Equal(got, payload) {
		t.Fatalf("corrupted partial was resumed: browser=%t size=%d data=%q", browserUsed, size, got)
	}
	if requestedRange != fmt.Sprintf("bytes=0-%d", len(payload)-1) {
		t.Fatalf("corrupted partial was not restarted from zero: range=%q", requestedRange)
	}
}

func TestAdaptiveRangesRejectsLegacyNativePartialWithoutDigest(t *testing.T) {
	payload := []byte("legacy-native-prefix-without-digest")
	var requestedRange string
	serverHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestedRange = r.Header.Get("Range")
		start, end := int64(0), int64(0)
		if _, err := fmt.Sscanf(requestedRange, "bytes=%d-%d", &start, &end); err != nil {
			t.Errorf("invalid Range header %q: %v", requestedRange, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[start : end+1])
	}))
	defer serverHTTP.Close()

	s := newPersistenceTestServer(t)
	job := &jobState{Job: Job{ID: "job-legacy-native", URL: testVideo, Kind: "video", Quality: "best", Status: "queued", CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}}
	if err := s.store.saveJob(job); err != nil {
		t.Fatal(err)
	}
	video := &youtube.Video{ID: "legacy-native-video"}
	format := &youtube.Format{ItagNo: 18, URL: serverHTTP.URL, MimeType: "video/mp4", ContentLength: int64(len(payload))}
	path := filepath.Join(t.TempDir(), "video.part")
	prefix := 9
	if err := os.WriteFile(path, payload[:prefix], 0600); err != nil {
		t.Fatal(err)
	}
	checkpoint := downloadPart{
		Path: path, CompletedBytes: int64(prefix), ExpectedBytes: int64(len(payload)),
		Itag: format.ItagNo, SourceFingerprint: downloadSourceFingerprint(video.ID, format, ""), Method: "native-range",
	}
	if err := s.store.savePart(job.ID, 1, "video", checkpoint); err != nil {
		t.Fatal(err)
	}
	s.rangeHTTPClient = serverHTTP.Client()
	size, browserUsed, err := s.downloadAdaptiveRanges(context.Background(), job, nil, video, format, path, "video", 1, int64(len(payload)), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if browserUsed || size != int64(len(payload)) || !bytes.Equal(got, payload) {
		t.Fatalf("legacy partial without digest was resumed: browser=%t size=%d data=%q", browserUsed, size, got)
	}
	if requestedRange != fmt.Sprintf("bytes=0-%d", len(payload)-1) {
		t.Fatalf("legacy partial was not restarted from zero: range=%q", requestedRange)
	}
}

func TestFinishPersistsTerminalStateAfterEviction(t *testing.T) {
	s := newPersistenceTestServer(t)
	job := &jobState{Job: Job{
		ID: "finish-after-eviction", URL: testVideo, Kind: "video", Quality: "best", Status: "cancelled",
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Items:     []queueItem{{Index: 1, Status: "cancelled"}},
	}, dir: filepath.Join(s.cfg.root, "finish-after-eviction")}
	if err := s.store.saveJob(job); err != nil {
		t.Fatal(err)
	}
	// Simulate a polling read evicting the terminal job while finish's
	// cancellation persistence released s.mu. Eviction is not deletion.
	s.mu.Lock()
	s.evictTerminalJobLocked(job)
	s.mu.Unlock()
	if s.jobs[job.ID] != nil {
		t.Fatal("fixture job was not evicted")
	}
	job.cancelRequested = true
	s.finish(context.Background(), job, nil)
	loaded, err := s.store.loadJob(s.cfg.root, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded == nil || loaded.job.Status != "cancelled" || loaded.done.IsZero() {
		t.Fatalf("finish did not persist terminal state after eviction: %+v", loaded)
	}
	if s.jobs[job.ID] != nil {
		t.Fatal("finish re-added an evicted job to the resident map")
	}
}
