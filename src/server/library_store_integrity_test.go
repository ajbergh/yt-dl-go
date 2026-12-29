package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kkdai/youtube/v2"
)

func storeIntegritySaveJob(t *testing.T, store *jobStore, root, id, createdAt string, done time.Time, files ...mediaFile) *jobState {
	t.Helper()
	j := &jobState{Job: Job{
		ID: id, URL: testVideo, Kind: "video", Quality: "best", MediaType: "video", Status: "completed",
		Title: id, CreatedAt: createdAt, Files: files,
	}, dir: filepath.Join(root, id), done: done}
	if err := store.saveJob(j); err != nil {
		t.Fatal(err)
	}
	return j
}

func TestStoreIntegrityDeletePrimaryPersistsUnavailable(t *testing.T) {
	s := testServer(t, fixtureClient(1), nil)
	job := waitTerminal(t, s, createJob(t, s, testVideo).ID)
	waitPersistedTerminalJob(t, s, job.ID)
	file := job.Files[0]
	output := trackedOutputPath(t, s, job.ID, file.ID)
	response := request(s, "DELETE", "/api/jobs/"+job.ID+"/library-files/"+file.ID, "", nil)
	if response.Code != http.StatusNoContent {
		t.Fatalf("delete selected file: %d %s", response.Code, response.Body.String())
	}
	if _, err := os.Lstat(output); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted file still exists: %v", err)
	}
	var published int
	if err := s.store.db.QueryRow(`SELECT published_available FROM job_files WHERE job_id=? AND item_index=1`, job.ID).Scan(&published); err != nil {
		t.Fatal(err)
	}
	if published != 0 {
		t.Fatalf("job_files published_available after deletion = %d, want 0", published)
	}
	loaded, err := s.store.loadJob(s.cfg.root, job.ID)
	if err != nil || loaded == nil || len(loaded.job.Files) != 1 || loaded.job.Files[0].PublishedAvailable {
		t.Fatalf("reloaded history resurrected deleted file availability: loaded=%+v err=%v", loaded, err)
	}
	restarted := restartLibraryServer(t, s)
	loaded, err = restarted.store.loadJob(restarted.cfg.root, job.ID)
	if err != nil || loaded == nil || loaded.job.Files[0].PublishedAvailable {
		t.Fatalf("restarted history resurrected deleted file availability: loaded=%+v err=%v", loaded, err)
	}
	jobs, err := restarted.store.loadLibraryJobs()
	if err != nil || len(jobs) != 0 {
		t.Fatalf("deleted file returned to Library: %+v err=%v", jobs, err)
	}
}

func TestStoreIntegrityExportSnapshotAndCorruption(t *testing.T) {
	s := newPersistenceTestServer(t)
	valid := storeIntegritySaveJob(t, s.store, s.cfg.root, "export-valid-job", "2026-09-24T12:00:00Z", time.Now(), mediaFile{
		ID: "export-valid-file", Name: "valid.mp4", Size: 7, MimeType: "video/mp4", Title: "Valid",
		OutputPath: filepath.Join(s.cfg.root, "export-valid-job", "valid.mp4"), OutputRelativePath: "Channel/valid.mp4",
		ManagedAvailable: true, PublishedAvailable: true, SourceItemIndex: 1,
	})
	_ = valid
	storeIntegritySaveJob(t, s.store, s.cfg.root, "export-corrupt-job", "2026-09-24T13:00:00Z", time.Now(), mediaFile{
		ID: "export-corrupt-file", Name: "corrupt.mp4", Size: 7, MimeType: "video/mp4",
		OutputPath: filepath.Join(s.cfg.root, "export-corrupt-job", "corrupt.mp4"), OutputRelativePath: "Channel/corrupt.mp4",
		ManagedAvailable: true, PublishedAvailable: true, SourceItemIndex: 1,
	})
	for _, index := range []string{"library_items_category", "library_items_channel", "library_items_effective_category", "library_items_effective_channel"} {
		if _, err := s.store.db.Exec(`DROP INDEX ` + index); err != nil {
			t.Fatal(err)
		}
	}
	const malformedItem = `{"private":"unexportable-library-json"`
	if _, err := s.store.db.Exec(`UPDATE library_items SET file_json=? WHERE file_id=?`, malformedItem, "export-corrupt-file"); err != nil {
		t.Fatal(err)
	}
	const malformedSettings = `["private-category-json"`
	if _, err := s.store.db.Exec(`UPDATE app_settings SET user_categories=? WHERE id=1`, malformedSettings); err != nil {
		t.Fatal(err)
	}

	tx, err := s.store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	type exportResult struct {
		path    string
		cleanup func()
		err     error
	}
	done := make(chan exportResult, 1)
	go func() {
		path, cleanup, err := s.createLibraryExport()
		done <- exportResult{path: path, cleanup: cleanup, err: err}
	}()
	var result exportResult
	select {
	case result = <-done:
	case <-time.After(5 * time.Second):
		_ = tx.Rollback()
		t.Fatal("Library export blocked on the store's sole SQLite connection")
	}
	_ = tx.Rollback()
	if result.err != nil {
		t.Fatalf("export with corrupt metadata: %v", result.err)
	}
	defer result.cleanup()
	archive, err := os.ReadFile(result.path)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatal(err)
	}
	var document libraryExportDocument
	for _, entry := range reader.File {
		if entry.Name != "library.json" {
			continue
		}
		file, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		err = json.NewDecoder(file).Decode(&document)
		_ = file.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(document.Records) != 1 || document.Records[0].File.ID != "export-valid-file" {
		t.Fatalf("export records = %+v", document.Records)
	}
	// Read-only export must not repair or mutate the live database.
	var storedItem, storedSettings string
	if err := s.store.db.QueryRow(`SELECT file_json FROM library_items WHERE file_id=?`, "export-corrupt-file").Scan(&storedItem); err != nil || storedItem != malformedItem {
		t.Fatalf("export mutated corrupt library item: %q err=%v", storedItem, err)
	}
	if err := s.store.db.QueryRow(`SELECT user_categories FROM app_settings WHERE id=1`).Scan(&storedSettings); err != nil || storedSettings != malformedSettings {
		t.Fatalf("export mutated corrupt settings: %q err=%v", storedSettings, err)
	}
	diagnostics, err := s.store.loadCorruptionDiagnostics()
	if err != nil || diagnostics.Count != 0 {
		t.Fatalf("export wrote quarantine rows: %+v err=%v", diagnostics, err)
	}
}

func TestStoreIntegrityReconcileSkipsUnchanged(t *testing.T) {
	s := testServer(t, fixtureClient(1), nil)
	job := waitTerminal(t, s, createJob(t, s, testVideo).ID)
	waitPersistedTerminalJob(t, s, job.ID)
	for _, statement := range []string{
		`CREATE TABLE reconcile_audit(kind TEXT NOT NULL)`,
		`CREATE TRIGGER reconcile_library_item_update AFTER UPDATE ON library_items BEGIN INSERT INTO reconcile_audit VALUES('library_items_update'); END`,
		`CREATE TRIGGER reconcile_job_update AFTER UPDATE ON jobs BEGIN INSERT INTO reconcile_audit VALUES('jobs_update'); END`,
		`CREATE TRIGGER reconcile_source_insert AFTER INSERT ON library_sources BEGIN INSERT INTO reconcile_audit VALUES('source_insert'); END`,
		`CREATE TRIGGER reconcile_source_update AFTER UPDATE ON library_sources BEGIN INSERT INTO reconcile_audit VALUES('source_update'); END`,
		`CREATE TRIGGER reconcile_source_delete AFTER DELETE ON library_sources BEGIN INSERT INTO reconcile_audit VALUES('source_delete'); END`,
	} {
		if _, err := s.store.db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	auditCount := func(store *jobStore) int {
		var count int
		if err := store.db.QueryRow(`SELECT COUNT(*) FROM reconcile_audit`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	restarted := restartLibraryServer(t, s)
	if count := auditCount(restarted.store); count != 0 {
		t.Fatalf("reconciliation rewrote %d unchanged Library/job rows", count)
	}
	if err := os.Remove(trackedOutputPath(t, restarted, job.ID, job.Files[0].ID)); err != nil {
		t.Fatal(err)
	}
	if err := restarted.reconcileLibrary(); err != nil {
		t.Fatal(err)
	}
	if count := auditCount(restarted.store); count == 0 {
		t.Fatal("reconciliation did not persist a missing-file availability change")
	}
	jobs, err := restarted.store.loadLibraryJobs()
	if err != nil || len(jobs) != 1 || jobs[0].Files[0].PublishedAvailable {
		t.Fatalf("reconciled missing file state = %+v err=%v", jobs, err)
	}
}

func TestStoreIntegrityBatchJobLoad(t *testing.T) {
	s := newPersistenceTestServer(t)
	root := s.cfg.root
	base := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	for index, id := range []string{"batch-job-a", "batch-job-b"} {
		files := []mediaFile{
			{ID: id + "-one", Name: "one.mp4", Size: 10, MimeType: "video/mp4", SourceItemIndex: 1},
			{ID: id + "-two", Name: "two.mp4", Size: 20, MimeType: "video/mp4", SourceItemIndex: 2},
		}
		j := &jobState{Job: Job{
			ID: id, URL: testVideo, Kind: "playlist", Quality: "best", MediaType: "video", Status: "partial",
			Title: id, CreatedAt: base.Add(time.Duration(index) * time.Minute).Format(time.RFC3339Nano),
			Files: files, Failures: []itemFailure{{Index: 3, Error: "failed " + id}},
		}, dir: filepath.Join(root, id), done: base}
		if err := s.store.saveJob(j); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.store.db.Exec(`UPDATE job_files SET chapters_json='{"private":' WHERE job_id='batch-job-a' AND item_index=1`); err != nil {
		t.Fatal(err)
	}
	loaded, err := s.store.loadJobs(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 2 {
		t.Fatalf("loaded jobs = %d, want 2", len(loaded))
	}
	for _, saved := range loaded {
		if len(saved.job.Files) != 2 || len(saved.job.Failures) != 1 || saved.job.Failures[0].Error != "failed "+saved.job.ID {
			t.Fatalf("batched job %s files/failures = %+v %+v", saved.job.ID, saved.job.Files, saved.job.Failures)
		}
		if saved.job.ID == "batch-job-a" && saved.job.Files[0].ID != "batch-job-a-one" || saved.job.ID == "batch-job-b" && saved.job.Files[0].ID != "batch-job-b-one" {
			t.Fatalf("batched file order for %s = %+v", saved.job.ID, saved.job.Files)
		}
	}
	diagnostics, err := s.store.loadCorruptionDiagnostics()
	if err != nil || diagnostics.Count != 1 {
		t.Fatalf("batch quarantine diagnostics = %+v err=%v", diagnostics, err)
	}
	one, err := s.store.loadJob(root, "batch-job-b")
	if err != nil || one == nil || len(one.job.Files) != 2 || len(one.job.Failures) != 1 {
		t.Fatalf("single batched load = %+v err=%v", one, err)
	}
}

func storeIntegrityCaptionJob(t *testing.T, s *server) Job {
	t.Helper()
	s.captionFetcher = func(context.Context, youtube.CaptionTrack, string) ([]byte, error) {
		return []byte("WEBVTT\n\n00:00.000 --> 00:01.000\nCaption\n"), nil
	}
	response := request(s, "POST", "/api/jobs", `{"url":"`+testVideo+`","quality":"best","rightsConfirmed":true,"subtitleLanguage":"en","subtitleFormat":"vtt"}`, nil)
	if response.Code != http.StatusAccepted {
		t.Fatalf("create caption job: %d %s", response.Code, response.Body.String())
	}
	var created Job
	if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	job := waitTerminal(t, s, created.ID)
	waitPersistedTerminalJob(t, s, job.ID)
	return job
}

func TestStoreIntegritySubtitleRevalidationDelete(t *testing.T) {
	t.Run("missing caption marks unavailable and never blocks media deletion", func(t *testing.T) {
		s := testServer(t, fixtureClient(1), nil)
		job := storeIntegrityCaptionJob(t, s)
		loaded, err := s.store.loadJob(s.cfg.root, job.ID)
		if err != nil || loaded == nil || loaded.job.Files[0].Subtitle == nil {
			t.Fatalf("caption fixture: loaded=%+v err=%v", loaded, err)
		}
		captionPath := loaded.job.Files[0].Subtitle.OutputPath
		mediaPath := loaded.job.Files[0].OutputPath
		if err := os.Remove(captionPath); err != nil {
			t.Fatal(err)
		}
		page, err := s.store.loadLibraryPage(10, libraryCursor{})
		if err != nil || len(page.Jobs) != 1 || page.Jobs[0].Files[0].Subtitle == nil || page.Jobs[0].Files[0].Subtitle.PublishedAvailable {
			t.Fatalf("page revalidation retained missing caption availability: %+v err=%v", page.Jobs, err)
		}
		response := request(s, "DELETE", "/api/jobs/"+job.ID+"/library-files/"+job.Files[0].ID, "", nil)
		if response.Code != http.StatusNoContent {
			t.Fatalf("missing caption blocked media deletion: %d %s", response.Code, response.Body.String())
		}
		if _, err := os.Stat(mediaPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("media was not deleted: %v", err)
		}
		history, err := s.store.loadJob(s.cfg.root, job.ID)
		if err != nil || history == nil || history.job.Files[0].PublishedAvailable {
			t.Fatalf("deleted media history still available: %+v err=%v", history, err)
		}
		if history.job.Files[0].Subtitle != nil && history.job.Files[0].Subtitle.PublishedAvailable {
			t.Fatalf("missing caption was recorded as available: %+v", history.job.Files[0].Subtitle)
		}
	})

	t.Run("changed caption marks unavailable and is left untouched", func(t *testing.T) {
		s := testServer(t, fixtureClient(1), nil)
		job := storeIntegrityCaptionJob(t, s)
		loaded, err := s.store.loadJob(s.cfg.root, job.ID)
		if err != nil || loaded == nil || loaded.job.Files[0].Subtitle == nil {
			t.Fatalf("caption fixture: %+v %v", loaded, err)
		}
		captionPath := loaded.job.Files[0].Subtitle.OutputPath
		mediaPath := loaded.job.Files[0].OutputPath
		changed := []byte("WEBVTT\n\n00:00.000 --> 00:01.000\nChanged caption\n")
		if err := os.WriteFile(captionPath, changed, 0600); err != nil {
			t.Fatal(err)
		}
		response := request(s, "DELETE", "/api/jobs/"+job.ID+"/library-files/"+job.Files[0].ID, "", nil)
		if response.Code != http.StatusNoContent {
			t.Fatalf("changed caption blocked media deletion: %d %s", response.Code, response.Body.String())
		}
		if _, err := os.Stat(mediaPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("media was not deleted: %v", err)
		}
		if data, err := os.ReadFile(captionPath); err != nil || !bytes.Equal(data, changed) {
			t.Fatalf("changed caption was removed or modified: data=%q err=%v", data, err)
		}
		history, err := s.store.loadJob(s.cfg.root, job.ID)
		if err != nil || history == nil || history.job.Files[0].Subtitle == nil || history.job.Files[0].Subtitle.PublishedAvailable {
			t.Fatalf("changed caption was not marked unavailable: %+v err=%v", history, err)
		}
	})

	t.Run("unsafe caption symlink still blocks deletion", func(t *testing.T) {
		s := testServer(t, fixtureClient(1), nil)
		job := storeIntegrityCaptionJob(t, s)
		loaded, err := s.store.loadJob(s.cfg.root, job.ID)
		if err != nil || loaded == nil || loaded.job.Files[0].Subtitle == nil {
			t.Fatalf("caption fixture: %+v %v", loaded, err)
		}
		captionPath := loaded.job.Files[0].Subtitle.OutputPath
		mediaPath := loaded.job.Files[0].OutputPath
		if err := os.Remove(captionPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(mediaPath, captionPath); err != nil {
			t.Skipf("symlink creation is not available on this platform: %v", err)
		}
		response := request(s, "DELETE", "/api/jobs/"+job.ID+"/library-files/"+job.Files[0].ID, "", nil)
		if response.Code != http.StatusConflict {
			t.Fatalf("symlinked caption must be rejected: %d %s", response.Code, response.Body.String())
		}
		if _, err := os.Stat(mediaPath); err != nil {
			t.Fatalf("symlinked caption rejection removed media: %v", err)
		}
		if info, err := os.Lstat(captionPath); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlinked caption was altered: %v %v", info, err)
		}
	})
}

func TestStoreIntegrityReconcileChangedCaption(t *testing.T) {
	s := testServer(t, fixtureClient(1), nil)
	job := storeIntegrityCaptionJob(t, s)
	loaded, err := s.store.loadJob(s.cfg.root, job.ID)
	if err != nil || loaded == nil || loaded.job.Files[0].Subtitle == nil {
		t.Fatalf("caption fixture: %+v %v", loaded, err)
	}
	if err := os.WriteFile(loaded.job.Files[0].Subtitle.OutputPath, []byte("changed caption bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	restarted := restartLibraryServer(t, s)
	jobs, err := restarted.store.loadLibraryJobs()
	if err != nil || len(jobs) != 1 || len(jobs[0].Files) != 1 {
		t.Fatalf("reconciled library = %+v err=%v", jobs, err)
	}
	file := jobs[0].Files[0]
	if !file.PublishedAvailable || file.Subtitle == nil || file.Subtitle.PublishedAvailable {
		t.Fatalf("changed caption reconciliation state = %+v subtitle=%+v", file, file.Subtitle)
	}
}

func TestStoreIntegrityTimestampOrderingCursorsRecent(t *testing.T) {
	s := newPersistenceTestServer(t)
	root := s.cfg.root
	base := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	for _, spec := range []struct {
		id, createdAt, fileID string
	}{
		{id: "time-a", createdAt: "2026-09-24T12:00:00.1Z", fileID: "time-a-file"},
		{id: "time-b", createdAt: "2026-09-24T14:00:00.2+02:00", fileID: "time-b-file"},
		{id: "time-c", createdAt: "2026-09-24T07:00:00.3-05:00", fileID: "time-c-file"},
		{id: "time-old-offset", createdAt: "2026-09-24T00:30:00+02:00", fileID: "time-old-offset-file"}, // Sep 23 UTC
		{id: "time-new-offset", createdAt: "2026-09-24T02:00:00+02:00", fileID: "time-new-offset-file"}, // Sep 24 00:00 UTC
	} {
		storeIntegritySaveJob(t, s.store, root, spec.id, spec.createdAt, base, mediaFile{
			ID: spec.fileID, Name: spec.fileID + ".mp4", Size: 10, MimeType: "video/mp4",
			MediaType: "video", SourceItemIndex: 1,
		})
	}
	page, err := s.store.loadLibraryPage(10, libraryCursor{})
	if err != nil {
		t.Fatal(err)
	}
	firstFive := []string{}
	for _, job := range page.Jobs {
		if len(firstFive) < 3 {
			firstFive = append(firstFive, job.ID)
		}
		if job.CreatedAt != normalizeLibraryTimestamp(job.CreatedAt) {
			t.Fatalf("source timestamp not normalized: %q", job.CreatedAt)
		}
	}
	// Descending chronological order puts .3, .2, .1 first.
	if len(firstFive) != 3 || firstFive[0] != "time-c" || firstFive[1] != "time-b" || firstFive[2] != "time-a" {
		t.Fatalf("mixed-offset source order = %v", firstFive)
	}
	cursor := libraryCursor{}
	seen := []string{}
	for {
		nextPage, err := s.store.loadLibraryPage(1, cursor)
		if err != nil {
			t.Fatal(err)
		}
		if len(nextPage.Jobs) != 1 {
			t.Fatalf("cursor page jobs = %+v", nextPage.Jobs)
		}
		seen = append(seen, nextPage.Jobs[0].ID)
		if nextPage.NextCursor == "" {
			break
		}
		cursor, err = decodeLibraryCursor(nextPage.NextCursor)
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(seen) != 5 || seen[0] != "time-c" || seen[1] != "time-b" || seen[2] != "time-a" {
		t.Fatalf("cursor traversal order = %v", seen)
	}
	filePage, err := s.store.loadLibraryFilePage(10, libraryFileCursor{}, libraryFileQuery{Sort: "recent"})
	if err != nil {
		t.Fatal(err)
	}
	if len(filePage.Jobs) != 5 || filePage.Jobs[0].Files[0].ID != "time-c-file" || filePage.Jobs[1].Files[0].ID != "time-b-file" || filePage.Jobs[2].Files[0].ID != "time-a-file" {
		t.Fatalf("mixed-offset file order = %+v", filePage.Jobs)
	}
	recent, err := s.store.loadLibraryFilePage(10, libraryFileCursor{}, libraryFileQuery{Sort: "recent", RecentOnly: true, RecentCutoff: "2026-09-24"})
	if err != nil {
		t.Fatal(err)
	}
	recentIDs := map[string]bool{}
	for _, job := range recent.Jobs {
		recentIDs[job.Files[0].ID] = true
	}
	if recentIDs["time-old-offset-file"] || !recentIDs["time-new-offset-file"] {
		t.Fatalf("recent mixed-offset filter = %v", recentIDs)
	}
}

func TestStoreIntegrityMigrationV34Timestamps(t *testing.T) {
	root := t.TempDir()
	store, err := openJobStore(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range []struct{ id, createdAt string }{
		{"legacy-a", "2026-09-24T12:00:00.1Z"},
		{"legacy-b", "2026-09-24T14:00:00.2+02:00"},
	} {
		storeIntegritySaveJob(t, store, root, spec.id, spec.createdAt, time.Now(), mediaFile{
			ID: spec.id + "-file", Name: spec.id + ".mp4", Size: 1, MimeType: "video/mp4", SourceItemIndex: 1,
		})
	}
	if _, err := store.db.Exec(`UPDATE jobs SET created_at='2026-09-24T14:00:00.2+02:00' WHERE id='legacy-b'`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE library_sources SET created_at='2026-09-24T14:00:00.2+02:00' WHERE source_job_id='legacy-b'`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`DELETE FROM schema_migrations WHERE version=34`); err != nil {
		t.Fatal(err)
	}
	if err := store.close(); err != nil {
		t.Fatal(err)
	}
	store, err = openJobStore(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()
	want := "2026-09-24T12:00:00.200000000Z"
	for _, query := range []string{
		`SELECT created_at FROM jobs WHERE id='legacy-b'`,
		`SELECT created_at FROM library_sources WHERE source_job_id='legacy-b'`,
	} {
		var got string
		if err := store.db.QueryRow(query).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("migrated timestamp = %q, want %q", got, want)
		}
	}
	page, err := store.loadLibraryPage(10, libraryCursor{})
	if err != nil || len(page.Jobs) != 2 || page.Jobs[0].ID != "legacy-b" {
		t.Fatalf("migrated source ordering = %+v err=%v", page.Jobs, err)
	}
}

func TestStoreIntegrityImportStatus(t *testing.T) {
	manifest, records := sampleLibraryImport()
	invalid := append([]libraryExportRecord(nil), records...)
	invalid[0].Status = "bogus"
	invalid[1].Status = "bogus"
	if _, _, err := parseLibraryImportArchive(makeLibraryImportArchive(t, manifest, invalid)); err == nil {
		t.Fatal("invalid Library status was accepted")
	}
	empty := append([]libraryExportRecord(nil), records...)
	empty[0].Status = ""
	empty[1].Status = ""
	if _, _, err := parseLibraryImportArchive(makeLibraryImportArchive(t, manifest, empty)); err == nil {
		t.Fatal("empty Library status was accepted")
	}
	s := newPersistenceTestServer(t)
	partial := append([]libraryExportRecord(nil), records...)
	for i := range partial {
		partial[i].Status = "partial"
		partial[i].CreatedAt = "2026-08-01T12:00:00.5+02:00"
	}
	if count, err := s.store.importLibraryRecords(manifest, partial); err != nil || count != 2 {
		t.Fatalf("import partial source = %d err=%v", count, err)
	}
	jobs, err := s.store.loadLibraryJobs()
	if err != nil || len(jobs) != 1 || jobs[0].Status != "partial" {
		t.Fatalf("imported status was not preserved: %+v err=%v", jobs, err)
	}
	if jobs[0].CreatedAt != "2026-08-01T10:00:00.500000000Z" {
		t.Fatalf("imported createdAt = %q", jobs[0].CreatedAt)
	}
	active := append([]libraryExportRecord(nil), records...)
	for i := range active {
		active[i].JobID = "active-import-job"
		active[i].File.ID = "active-import-file-" + active[i].File.ID
		active[i].Status = "downloading"
	}
	if count, err := s.store.importLibraryRecords(manifest, active); err != nil || count != 2 {
		t.Fatalf("import active source = %d err=%v", count, err)
	}
	jobs, err = s.store.loadLibraryJobs()
	if err != nil || len(jobs) != 2 {
		t.Fatalf("imported active metadata = %+v err=%v", jobs, err)
	}
	for _, job := range jobs {
		if job.ID == importedSourceID("active-import-job") && job.Status != "completed" {
			t.Fatalf("active imported status = %q, want completed metadata state", job.Status)
		}
	}
}

func TestStoreIntegrityRelativeWorkDir(t *testing.T) {
	s := newPersistenceTestServer(t)
	manifest, records := sampleLibraryImport()
	if count, err := s.store.importLibraryRecords(manifest, records); err != nil || count != 2 {
		t.Fatalf("import fixture = %d err=%v", count, err)
	}
	sourceID := importedSourceID("original-job")
	if _, err := s.store.db.Exec(`UPDATE library_sources SET download_location='relative/library' WHERE source_job_id=?`, sourceID); err != nil {
		t.Fatal(err)
	}
	loaded, err := s.store.loadLibraryJob(s.cfg.root, sourceID)
	if err != nil || loaded == nil {
		t.Fatalf("hydrate relative metadata: loaded=%+v err=%v", loaded, err)
	}
	wantDir := filepath.Join(s.cfg.root, sourceID)
	if !filepath.IsAbs(loaded.dir) || filepath.Clean(loaded.dir) != wantDir {
		t.Fatalf("relative library location produced workDir %q, want %q", loaded.dir, wantDir)
	}
	// A local managed flag with a relative location must still refuse hydration.
	if _, err := s.store.db.Exec(`UPDATE library_items SET file_json=json_set(file_json,'$.managedAvailable',json('true')) WHERE file_id=?`, importedFileID("original-job", "original-file-1")); err != nil {
		t.Fatal(err)
	}
	if loaded, err := s.store.loadLibraryJob(s.cfg.root, sourceID); err != nil || loaded != nil {
		t.Fatalf("unsafe relative managed file hydrated: loaded=%+v err=%v", loaded, err)
	}
}

func TestStoreIntegrityAudioReuseFallback(t *testing.T) {
	s := newPersistenceTestServer(t)
	libraryDir := filepath.Join(s.cfg.root, "audio-library")
	if err := os.MkdirAll(filepath.Join(libraryDir, "Channel"), 0700); err != nil {
		t.Fatal(err)
	}
	const trackID = "dQw4w9WgXcQ"
	name := "000001-" + trackID + ".mp3"
	data := []byte("audio bytes")
	validPath := filepath.Join(libraryDir, "Channel", name)
	if err := os.WriteFile(validPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC()
	makeAudioJob := func(id, relative, outputPath string, published bool, done time.Time) {
		file := mediaFile{
			ID: id + "-file", Name: name, Size: int64(len(data)), MimeType: "audio/mpeg", MediaType: "audio",
			OutputName: name, OutputPath: outputPath, OutputRelativePath: relative,
			PublishedAvailable: published, SourceItemIndex: 1,
		}
		j := &jobState{Job: Job{
			ID: id, URL: testVideo, Kind: "video", Quality: "best", MediaType: "audio",
			AudioFormat: "mp3", AudioBitrate: "192k", Status: "completed",
			CreatedAt: base.Add(-time.Hour).Format(time.RFC3339Nano), DownloadLocation: libraryDir,
			Files: []mediaFile{file},
		}, dir: filepath.Join(s.cfg.root, id), done: done}
		if err := s.store.saveJob(j); err != nil {
			t.Fatal(err)
		}
	}
	makeAudioJob("audio-older", filepath.ToSlash(filepath.Join("Channel", name)), validPath, true, base.Add(-2*time.Hour))
	makeAudioJob("audio-missing-newer", filepath.ToSlash(filepath.Join("Missing", name)), filepath.Join(libraryDir, "Missing", name), true, base.Add(-time.Hour))
	makeAudioJob("audio-unpublished-newest", filepath.ToSlash(filepath.Join("Hidden", name)), filepath.Join(libraryDir, "Hidden", name), false, base)
	job := &jobState{Job: Job{ID: "audio-lookup", DownloadLocation: libraryDir, AudioFormat: "mp3", AudioBitrate: "192k"}}
	found, ok := s.store.findPublishedAudio(job, trackID)
	if !ok || found.ID != "audio-older-file" || found.OutputPath != validPath {
		t.Fatalf("published audio lookup = %+v ok=%t", found, ok)
	}
}

func TestStoreIntegrityM4AReuseAcceptsPublishedWebM(t *testing.T) {
	s := newPersistenceTestServer(t)
	libraryDir := filepath.Join(s.cfg.root, "m4a-library")
	if err := os.MkdirAll(filepath.Join(libraryDir, "Channel"), 0700); err != nil {
		t.Fatal(err)
	}
	const trackID = "dQw4w9WgXcQ"
	name := "000001-" + trackID + ".webm"
	data := []byte("opus webm audio bytes")
	validPath := filepath.Join(libraryDir, "Channel", name)
	if err := os.WriteFile(validPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	job := &jobState{Job: Job{
		ID: "m4a-webm-source", URL: testVideo, Kind: "video", Quality: "best", MediaType: "audio",
		AudioFormat: "m4a", AudioBitrate: "", Status: "completed",
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano), DownloadLocation: libraryDir,
		Files: []mediaFile{{
			ID: "m4a-webm-source-file", Name: name, Size: int64(len(data)), MimeType: "audio/webm", MediaType: "audio",
			OutputName: name, OutputPath: validPath, OutputRelativePath: "Channel/" + name,
			PublishedAvailable: true, SourceItemIndex: 1,
		}},
	}, dir: filepath.Join(s.cfg.root, "m4a-webm-source"), done: time.Now()}
	if err := s.store.saveJob(job); err != nil {
		t.Fatal(err)
	}
	lookup := &jobState{Job: Job{ID: "m4a-webm-lookup", DownloadLocation: libraryDir, AudioFormat: "m4a", AudioBitrate: ""}}
	found, ok := s.store.findPublishedAudio(lookup, trackID)
	if !ok || found.ID != "m4a-webm-source-file" || found.Name != name || found.OutputPath != validPath {
		t.Fatalf("m4a Opus WebM reuse lookup = %+v ok=%t", found, ok)
	}
}

func TestStoreIntegrityCombinedMetadata(t *testing.T) {
	s := newPersistenceTestServer(t)
	created := "2026-09-24T12:00:00Z"
	job := storeIntegritySaveJob(t, s.store, s.cfg.root, "metadata-combined-job", created, time.Now(),
		mediaFile{
			ID: "metadata-video", Name: "video.mp4", Size: 100, MimeType: "video/mp4", Title: "Video",
			Author: "Channel A", Category: "Videos", MediaType: "video", OutputName: "video.mp4",
			OutputPath: filepath.Join(s.cfg.root, "Channel", "video.mp4"), OutputRelativePath: "Channel/video.mp4",
			ManagedAvailable: true, PublishedAvailable: true, SourceItemIndex: 1,
			Subtitle: &subtitleFile{LanguageCode: "en", Format: "vtt", Name: "video.en.vtt", Size: 20,
				OutputPath: filepath.Join(s.cfg.root, "Channel", "video.en.vtt"), OutputRelativePath: "Channel/video.en.vtt",
				ManagedAvailable: true, PublishedAvailable: true},
		},
		mediaFile{
			ID: "metadata-audio", Name: "audio.mp3", Size: 50, MimeType: "audio/mpeg", Title: "Audio",
			Author: "Channel B", Category: "Audio", MediaType: "audio", OutputName: "audio.mp3",
			OutputPath: filepath.Join(s.cfg.root, "Channel", "audio.mp3"), OutputRelativePath: "Channel/audio.mp3",
			ManagedAvailable: true, PublishedAvailable: false, SourceItemIndex: 2,
		},
	)
	_ = job
	if _, _, err := s.store.saveLibraryOrganization(libraryOrganization{
		Revision: 0, Favorites: []string{"metadata-combined-job:metadata-video"},
		Collections: []libraryCollection{},
	}); err != nil {
		t.Fatal(err)
	}
	page, err := s.store.loadLibraryFilePage(10, libraryFileCursor{}, libraryFileQuery{Sort: "recent"})
	if err != nil {
		t.Fatal(err)
	}
	if page.Stats != (libraryStats{Files: 2, LogicalBytes: 170, ManagedBytes: 170, PublishedBytes: 120}) {
		t.Fatalf("combined stats = %+v", page.Stats)
	}
	if page.MediaCounts != (libraryMediaCounts{Video: 1, Audio: 1, Favorites: 1}) {
		t.Fatalf("combined media counts = %+v", page.MediaCounts)
	}
	if facetCount(page.Categories, "Videos") != 1 || facetCount(page.Categories, "Audio") != 1 || facetCount(page.Channels, "Channel A") != 1 || facetCount(page.Channels, "Channel B") != 1 {
		t.Fatalf("combined facets = categories=%+v channels=%+v", page.Categories, page.Channels)
	}
}

func TestLibraryLogicalBytesIncludesSubtitleWhenMediaSizeMissing(t *testing.T) {
	s := newPersistenceTestServer(t)
	created := "2026-09-24T12:00:00Z"
	storeIntegritySaveJob(t, s.store, s.cfg.root, "subtitle-logical-job", created, time.Now(),
		mediaFile{
			ID: "subtitle-logical-file", Name: "video.mp4", Size: 100, MimeType: "video/mp4", Title: "Video",
			Author: "Channel A", Category: "Videos", MediaType: "video", OutputName: "video.mp4",
			OutputPath: filepath.Join(s.cfg.root, "Channel", "video.mp4"), OutputRelativePath: "Channel/video.mp4",
			SourceItemIndex: 1,
			Subtitle: &subtitleFile{LanguageCode: "en", Format: "vtt", Name: "video.en.vtt", Size: 20,
				OutputPath: filepath.Join(s.cfg.root, "Channel", "video.en.vtt"), OutputRelativePath: "Channel/video.en.vtt"},
		},
	)
	if _, err := s.store.db.Exec(`UPDATE library_items SET file_json=json_remove(file_json,'$.size') WHERE file_id=?`, "subtitle-logical-file"); err != nil {
		t.Fatal(err)
	}
	page, err := s.store.loadLibraryFilePage(10, libraryFileCursor{}, libraryFileQuery{Sort: "recent"})
	if err != nil {
		t.Fatal(err)
	}
	if page.Stats.LogicalBytes != 20 {
		t.Fatalf("logical bytes with missing media size = %d, want subtitle size 20: %+v", page.Stats.LogicalBytes, page.Stats)
	}
}
