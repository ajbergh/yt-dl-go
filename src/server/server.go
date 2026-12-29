// server.go implements request validation, API routing, in-memory job control,
// and coordination with the SQLite store and concurrent download scheduler.
package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxConcurrentDownloadsLimit = 16

const contentSecurityPolicy = "default-src 'self'; " +
	"script-src 'self'; " +
	"style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data: blob: https://i.ytimg.com https://ytimg.com https://*.ytimg.com https://ggpht.com https://*.ggpht.com; " +
	"media-src 'self' blob:; " +
	"frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

type mediaFile struct {
	ID                      string         `json:"id"`
	Name                    string         `json:"name"`
	Size                    int64          `json:"size"`
	Height                  int            `json:"height"`
	MimeType                string         `json:"mimeType"`
	Title                   string         `json:"title,omitempty"`
	Author                  string         `json:"author,omitempty"`
	DurationSeconds         int64          `json:"durationSeconds,omitempty"`
	ThumbnailURL            string         `json:"thumbnailUrl,omitempty"`
	ThumbnailLocalAvailable bool           `json:"thumbnailLocalAvailable,omitempty"`
	ThumbnailMimeType       string         `json:"thumbnailMimeType,omitempty"`
	PublishDate             string         `json:"publishDate,omitempty"`
	Category                string         `json:"category,omitempty"`
	MediaType               string         `json:"mediaType,omitempty"`
	OutputName              string         `json:"outputName,omitempty"`
	OutputPath              string         `json:"-"`
	OutputRelativePath      string         `json:"outputRelativePath,omitempty"`
	ManagedAvailable        bool           `json:"managedAvailable"`
	PublishedAvailable      bool           `json:"publishedAvailable"`
	Subtitle                *subtitleFile  `json:"subtitle,omitempty"`
	SubtitleError           string         `json:"subtitleError,omitempty"`
	Chapters                []mediaChapter `json:"chapters,omitempty"`
	SourceItemIndex         int            `json:"sourceItemIndex,omitempty"`
	ChapterIndex            int            `json:"chapterIndex,omitempty"`
	ChapterTitle            string         `json:"chapterTitle,omitempty"`
	naming                  namingValues
}

type itemFailure struct {
	Index int    `json:"index"`
	Error string `json:"error"`
}

type queueItem struct {
	Index            int      `json:"index"`
	PlaylistIndex    int      `json:"playlistIndex,omitempty"`
	VideoID          string   `json:"videoId,omitempty"`
	Title            string   `json:"title"`
	Author           string   `json:"author,omitempty"`
	DurationSeconds  int64    `json:"durationSeconds,omitempty"`
	ThumbnailURL     string   `json:"thumbnailUrl,omitempty"`
	Status           string   `json:"status"`
	Progress         *float64 `json:"progress"`
	DownloadedBytes  int64    `json:"downloadedBytes"`
	TotalBytes       int64    `json:"totalBytes"`
	SpeedBytesPerSec int64    `json:"speedBytesPerSec"`
	ETASeconds       int64    `json:"etaSeconds"`
	Error            string   `json:"error,omitempty"`
	FileID           string   `json:"fileId,omitempty"`
	FileIDs          []string `json:"fileIds,omitempty"`
	RetryRequested   bool     `json:"retryRequested,omitempty"`
	// WaitingToConvert marks a downloaded source queued for a conversion slot.
	WaitingToConvert bool `json:"waitingToConvert,omitempty"`
}

type Job struct {
	ID                string        `json:"id"`
	URL               string        `json:"url"`
	Kind              string        `json:"kind"`
	Quality           string        `json:"quality"`
	VideoStrategy     string        `json:"videoStrategy,omitempty"`
	Allow360pFallback bool          `json:"allow360pFallback"`
	MediaType         string        `json:"mediaType"`
	AudioBitrate      string        `json:"audioBitrate,omitempty"`
	AudioFormat       string        `json:"audioFormat,omitempty"`
	SplitByChapter    bool          `json:"splitByChapter"`
	SubtitleLanguage  string        `json:"subtitleLanguage,omitempty"`
	SubtitleFormat    string        `json:"subtitleFormat,omitempty"`
	Status            string        `json:"status"`
	Title             string        `json:"title"`
	Progress          *float64      `json:"progress"`
	CurrentItem       string        `json:"currentItem"`
	CompletedCount    int           `json:"completedCount"`
	TotalCount        *int          `json:"totalCount"`
	Files             []mediaFile   `json:"files"`
	Items             []queueItem   `json:"items"`
	Error             string        `json:"error"`
	CreatedAt         string        `json:"createdAt"`
	Note              string        `json:"note"`
	Failures          []itemFailure `json:"failures"`
	DownloadedBytes   int64         `json:"downloadedBytes"`
	TotalBytes        int64         `json:"totalBytes"`
	SpeedBytesPerSec  int64         `json:"speedBytesPerSec"`
	ETASeconds        int64         `json:"etaSeconds"`
	ActiveItemCount   int           `json:"activeItemCount"`
	DownloadLocation  string        `json:"-"`
	NamingPattern     string        `json:"-"`
	SubfolderSorting  string        `json:"-"`
	OutputFileMode    string        `json:"-"`
	OutputFolderMode  string        `json:"-"`
	Category          string        `json:"category,omitempty"`
	StorageMode       string        `json:"-"`
	QueuePosition     int64         `json:"queuePosition,omitempty"`
}

type jobState struct {
	Job
	dir                 string
	fileItems           map[int]mediaFile
	fileGroups          map[int][]mediaFile
	librarySignatures   map[string][32]byte
	cancel              context.CancelFunc
	cancelRequested     bool
	pauseRequested      bool
	done                time.Time
	readers             int
	itemProgress        map[int]*itemProgress
	progressEventAt     time.Time
	processingItems     int
	playlistItemCount   int
	persistenceFailed   bool
	persistenceRevision uint64
	persistedRevision   uint64
	persistencePending  int
	activeRequests      int
	deleting            bool
	jobRemovalPending   bool
	removed             bool
	libraryOnly         bool
	holdsJobSlot        bool
}

type ticket struct {
	jobID, fileID string
	fileIDs       []string
	expires       time.Time
	inline        bool
}

type server struct {
	diskSpaceReader     func(string) (diskSpace, error)
	cfg                 config
	settings            AppSettings
	settingsRevision    uint64
	queueOrderRevision  uint64
	queueOrderPending   int
	queueEpoch          uint64
	queuePositionSerial int64
	mu                  sync.Mutex
	persistenceMu       sync.Mutex
	persistenceFailures uint64
	jobs                map[string]*jobState
	order               []string
	tickets             map[string]ticket
	deletingPaths       map[string]struct{}
	slots               chan struct{}
	scheduleChanged     chan struct{}
	activeDownloads     int
	activeDownloadJobs  int
	activeItems         int
	pendingEnqueues     int
	activeConversions   int
	convertSlots        int
	unthrottleMu        sync.Mutex
	unthrottledCache    map[string]string
	unthrottledResults  map[string]struct{}
	engineMu            sync.Mutex
	ctx                 context.Context
	stop                context.CancelFunc
	cancelService       context.CancelFunc
	wg                  sync.WaitGroup
	engine              nativeClient
	browserFactory      browserProviderFactory
	filesystemOpener    filesystemOpener
	folderSelector      folderSelector
	thumbnailFetcher    func(context.Context, string, string) (string, error)
	captionFetcher      captionFetcher
	rangeHTTPClient     *http.Client
	store               *jobStore
	persistenceWriter   *persistenceWriter
	bandwidth           *bandwidthLimiter
	audioTransport      audioTransportState
	events              *eventBroker
	fileRemoveAll       func(string) error
	fileRemove          func(string) error
	fileReadDir         func(string) ([]os.DirEntry, error)
	fileMkdirAll        func(string, os.FileMode) error
	fileOpenRoot        func(string) (*os.Root, error)
	fileRootLstat       func(*os.Root, string) (os.FileInfo, error)
	fileRootOpen        func(*os.Root, string) (*os.File, error)
	fileRootRemove      func(*os.Root, string) error
	fileLstat           func(string) (os.FileInfo, error)
	fileOpen            func(string) (*os.File, error)
}

func (s *server) openRoot(path string) (*os.Root, error) {
	if s != nil && s.fileOpenRoot != nil {
		return s.fileOpenRoot(path)
	}
	return os.OpenRoot(path)
}

func (s *server) rootLstat(root *os.Root, path string) (os.FileInfo, error) {
	if s != nil && s.fileRootLstat != nil {
		return s.fileRootLstat(root, path)
	}
	return root.Lstat(path)
}

func (s *server) rootOpen(root *os.Root, path string) (*os.File, error) {
	if s != nil && s.fileRootOpen != nil {
		return s.fileRootOpen(root, path)
	}
	return root.Open(path)
}

func (s *server) rootRemove(root *os.Root, path string) error {
	if s != nil && s.fileRootRemove != nil {
		return s.fileRootRemove(root, path)
	}
	return root.Remove(path)
}

func (s *server) lstat(path string) (os.FileInfo, error) {
	if s != nil && s.fileLstat != nil {
		return s.fileLstat(path)
	}
	return os.Lstat(path)
}

func (s *server) openFile(path string) (*os.File, error) {
	if s != nil && s.fileOpen != nil {
		return s.fileOpen(path)
	}
	return os.Open(path)
}

func (s *server) removeAll(path string) error {
	if s != nil && s.fileRemoveAll != nil {
		return s.fileRemoveAll(path)
	}
	return os.RemoveAll(path)
}

func (s *server) removeFile(path string) error {
	if s != nil && s.fileRemove != nil {
		return s.fileRemove(path)
	}
	return os.Remove(path)
}

func (s *server) readDir(path string) ([]os.DirEntry, error) {
	if s != nil && s.fileReadDir != nil {
		return s.fileReadDir(path)
	}
	return os.ReadDir(path)
}

func (s *server) mkdirAll(path string, mode os.FileMode) error {
	if s != nil && s.fileMkdirAll != nil {
		return s.fileMkdirAll(path, mode)
	}
	return os.MkdirAll(path, mode)
}

func runtimeSettingSources(settings AppSettings, cfg config) map[string]string {
	source := func(envOverride bool, envName string, active bool) string {
		if envOverride {
			return "Environment variable " + envName
		}
		if !active {
			return "SQLite (restart required)"
		}
		return "SQLite (active)"
	}
	timeout, _ := parseJobTimeoutSetting(settings.JobTimeout)
	retention, _ := parseRetentionSetting(settings.Retention)
	return map[string]string{
		"retention":     source(cfg.retainEnv, "RETENTION", cfg.retainEnv || retention == cfg.retain),
		"jobTimeout":    source(cfg.timeoutEnv, "JOB_TIMEOUT", cfg.timeoutEnv || timeout == cfg.timeout),
		"chromePath":    source(cfg.browserPathEnv, "CHROME_PATH", cfg.browserPathEnv || settings.ChromePath == cfg.browserPath),
		"downloadSlots": source(cfg.downloadSlotsEnv, "DOWNLOAD_SLOTS", cfg.downloadSlotsEnv || settings.DownloadSlots == cfg.downloadSlots),
	}
}

func runtimeSettingEffectiveValues(cfg config) map[string]any {
	jobTimeout := "none"
	if cfg.timeout > 0 {
		jobTimeout = cfg.timeout.String()
	}
	retention := "never"
	if cfg.retain > 0 {
		retention = cfg.retain.String()
	}
	return map[string]any{
		"retention": retention, "jobTimeout": jobTimeout,
		"chromePath": cfg.browserPath, "downloadSlots": cfg.downloadSlots,
	}
}

func terminal(status string) bool {
	return status == "completed" || status == "partial" || status == "failed" || status == "cancelled"
}

// activeJobCountLocked counts jobs that still occupy the download backlog,
// including enqueues reserving capacity while their directories are created.
// Finished Library records do not consume MAX_JOBS capacity.
func (s *server) activeJobCountLocked() int {
	count := s.pendingEnqueues
	for _, job := range s.jobs {
		switch job.Status {
		case "queued", "downloading", "processing", "paused":
			count++
		}
	}
	return count
}

func (s *server) notifySchedulerLocked() {
	if s.scheduleChanged != nil {
		close(s.scheduleChanged)
	}
	s.scheduleChanged = make(chan struct{})
}

func snapshot(j *jobState) Job {
	copy := j.Job
	copy.Files = cloneMediaFiles(j.Files)
	copy.Failures = append([]itemFailure{}, j.Failures...)
	copy.Items = cloneQueueItems(j.Items)
	if copy.Items == nil {
		copy.Items = []queueItem{}
	}
	return copy
}

// queueSnapshotLocked includes retryable history after its working state has
// been evicted. Polling and SSE reconnects must not erase failed downloads.
// Successful history stays in the paginated Library rather than being retained
// in the scheduler's resident job map.
func (s *server) loadRetryableQueueJobs() ([]*storedJob, error) {
	if s.store == nil {
		return nil, nil
	}
	return s.store.loadJobsFiltered(s.cfg.root, "", "retryable")
}

// queueSnapshotLocked merges retryable history loaded outside the global lock
// with resident job snapshots. Callers must hold s.mu.
func (s *server) queueSnapshotLocked(stored []*storedJob, epoch uint64) ([]Job, bool) {
	if s.queueEpoch != epoch {
		return nil, false
	}
	jobs := []Job{}
	for _, saved := range stored {
		if s.jobs[saved.job.ID] == nil {
			jobs = append(jobs, saved.job)
		}
	}
	for _, id := range s.order {
		if job := s.jobs[id]; job != nil && !job.libraryOnly {
			jobs = append(jobs, snapshot(job))
		}
	}
	sort.SliceStable(jobs, func(i, j int) bool {
		leftCreated, rightCreated := normalizeLibraryTimestamp(jobs[i].CreatedAt), normalizeLibraryTimestamp(jobs[j].CreatedAt)
		if leftCreated == rightCreated {
			return jobs[i].ID > jobs[j].ID
		}
		return leftCreated > rightCreated
	})
	return jobs, true
}

// queueSnapshot loads retryable history without holding the scheduler lock,
// then captures resident jobs under the lock so SQLite never stalls workers.
// If a deletion occurs between the load and the re-lock, the epoch changes and
// the snapshot is rebuilt so deleted history is never returned transiently.
func (s *server) queueSnapshot() ([]Job, error) {
	for {
		s.mu.Lock()
		epoch := s.queueEpoch
		s.mu.Unlock()
		stored, err := s.loadRetryableQueueJobs()
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		jobs, ok := s.queueSnapshotLocked(stored, epoch)
		s.mu.Unlock()
		if ok {
			return jobs, nil
		}
	}
}

func (s *server) invalidateJobTicketsLocked(jobID string) {
	for id, ticket := range s.tickets {
		if ticket.jobID == jobID {
			delete(s.tickets, id)
		}
	}
}

func (s *server) forgetJobLocked(j *jobState) {
	j.removed = true
	s.queueEpoch++
	delete(s.jobs, j.ID)
	for index, id := range s.order {
		if id == j.ID {
			s.order = append(s.order[:index], s.order[index+1:]...)
			break
		}
	}
	s.invalidateJobTicketsLocked(j.ID)
	if s.store != nil {
		s.store.releaseJobCaches(j.ID)
	}
	s.publishDeletedEventLocked(j.ID)
}

func (s *server) forgetJobHistoryLocked(j *jobState) {
	if j == nil {
		return
	}
	j.removed = true
	s.queueEpoch++
	delete(s.jobs, j.ID)
	for index, id := range s.order {
		if id == j.ID {
			s.order = append(s.order[:index], s.order[index+1:]...)
			break
		}
	}
	if s.store != nil {
		s.store.releaseJobCaches(j.ID)
	}
	s.publishDeletedEventLocked(j.ID)
}

func (s *server) hydrateTerminalJobLocked(jobID string) (*jobState, bool, error) {
	if job := s.jobs[jobID]; job != nil {
		return job, false, nil
	}
	if s.store == nil {
		return nil, false, nil
	}
	loaded, err := s.store.loadJob(s.cfg.root, jobID)
	if err != nil || loaded == nil || !terminal(loaded.job.Status) {
		return nil, false, err
	}
	job := &jobState{Job: loaded.job, dir: loaded.dir, done: loaded.done, fileItems: fileIndexes(loaded.items), fileGroups: fileGroupIndexes(loaded.items), cancelRequested: loaded.cancelled}
	s.jobs[job.ID] = job
	s.order = append(s.order, job.ID)
	return job, true, nil
}

// hydrateTerminalJob loads a terminal job's durable record without holding
// s.mu, then installs it only if no concurrent deletion or hydration replaced
// it. Callers must not hold s.mu.
func (s *server) hydrateTerminalJob(jobID string) (*jobState, bool, error) {
	return s.hydrateJobUnlocked(jobID, false)
}

func (s *server) hydrateLibraryJob(jobID string) (*jobState, bool, error) {
	return s.hydrateJobUnlocked(jobID, true)
}

func (s *server) hydrateJobUnlocked(jobID string, library bool) (*jobState, bool, error) {
	for {
		s.mu.Lock()
		if job := s.jobs[jobID]; job != nil {
			s.mu.Unlock()
			return job, false, nil
		}
		if s.store == nil {
			s.mu.Unlock()
			return nil, false, nil
		}
		epoch := s.queueEpoch
		s.mu.Unlock()

		var loaded *storedJob
		var err error
		if library {
			loaded, err = s.store.loadLibraryJob(s.cfg.root, jobID)
		} else {
			loaded, err = s.store.loadJob(s.cfg.root, jobID)
		}
		if err != nil || loaded == nil {
			return nil, false, err
		}
		if !library && !terminal(loaded.job.Status) {
			return nil, false, nil
		}
		job := &jobState{
			Job: loaded.job, dir: loaded.dir, done: loaded.done,
			fileItems: fileIndexes(loaded.items), fileGroups: fileGroupIndexes(loaded.items),
			cancelRequested: loaded.cancelled, libraryOnly: library,
		}
		s.mu.Lock()
		if existing := s.jobs[jobID]; existing != nil {
			s.mu.Unlock()
			return existing, false, nil
		}
		if s.queueEpoch != epoch {
			s.mu.Unlock()
			continue
		}
		s.jobs[job.ID] = job
		s.order = append(s.order, job.ID)
		s.mu.Unlock()
		return job, true, nil
	}
}

// deletingPathKey normalizes published paths for case-insensitive exclusion of
// files that are currently being unlinked.
func deletingPathKey(path string) string {
	if path == "" {
		return ""
	}
	return strings.ToLower(strings.ReplaceAll(filepath.Clean(path), `\`, "/"))
}

func (s *server) markDeletingPathsLocked(paths ...string) {
	if s.deletingPaths == nil {
		s.deletingPaths = make(map[string]struct{})
	}
	for _, path := range paths {
		if key := deletingPathKey(path); key != "" {
			s.deletingPaths[key] = struct{}{}
		}
	}
}

func (s *server) clearDeletingPathsLocked(paths ...string) {
	for _, path := range paths {
		delete(s.deletingPaths, deletingPathKey(path))
	}
}

func (s *server) pathPendingDeletionLocked(path string) bool {
	key := deletingPathKey(path)
	if key == "" || len(s.deletingPaths) == 0 {
		return false
	}
	_, pending := s.deletingPaths[key]
	return pending
}

// evictTerminalJobLocked drops a finished job's working state without sending
// job-deleted: the durable Library record and history still exist.
// abortJobRemovalLocked coordinates a failed delete with a concurrent finish()
// that observed jobRemovalPending and skipped its final persistence.
func (s *server) abortJobRemovalLocked(job *jobState) {
	if job == nil || job.removed {
		return
	}
	job.deleting = false
	job.jobRemovalPending = false
	s.refreshAllQueueItemsLocked(job)
	if err := s.persistJobLocked(job); err != nil {
		log.Printf("job removal failure recovery job=%s: %v", job.ID, err)
	}
	s.evictTerminalJobLocked(job)
}

func (s *server) evictTerminalJobLocked(job *jobState) {
	if job == nil || !terminal(job.Status) || job.persistenceFailed || job.persistencePending > 0 || job.activeRequests > 0 || job.readers > 0 || job.deleting || s.jobs[job.ID] != job {
		return
	}
	delete(s.jobs, job.ID)
	for index, id := range s.order {
		if id == job.ID {
			s.order = append(s.order[:index], s.order[index+1:]...)
			break
		}
	}
	if s.store != nil {
		s.store.releaseJobCaches(job.ID)
	}
}

const persistenceDegradedThreshold uint64 = 3

func (s *server) recordPersistenceFailure(operation, jobID string, err error) {
	if err == nil {
		return
	}
	s.persistenceMu.Lock()
	s.persistenceFailures++
	consecutive := s.persistenceFailures
	s.persistenceMu.Unlock()
	log.Printf("persistence failure operation=%s job=%s consecutive=%d: %v", operation, jobID, consecutive, err)
}

func (s *server) recordPersistenceSuccess() {
	s.persistenceMu.Lock()
	s.persistenceFailures = 0
	s.persistenceMu.Unlock()
}

func (s *server) persistenceDegraded() (bool, uint64) {
	s.persistenceMu.Lock()
	defer s.persistenceMu.Unlock()
	return s.persistenceFailures >= persistenceDegradedThreshold, s.persistenceFailures
}

func (s *server) persistJobLocked(j *jobState) error {
	if j.libraryOnly {
		if s.store == nil {
			return nil
		}
		return s.persistJobSnapshotLocked(j, "save Library file state")
	}
	if s.store != nil {
		revision := j.persistenceRevision + 1
		if err := s.persistJobSnapshotLocked(j, "save job"); err != nil {
			if j.persistenceRevision == revision {
				j.persistenceFailed = true
				// Terminal jobs must not be rewritten as failed downloads when a
				// later metadata or removal recovery write fails; the desired
				// state remains whatever produced the terminal status.
				if !terminal(j.Status) {
					j.Status = "failed"
					if len(j.Files) > 0 {
						j.Status = "partial"
					}
					j.Error = "Could not save job state; download stopped"
					j.done = time.Now()
					if j.cancel != nil {
						j.cancel()
					}
					s.refreshAllQueueItemsLocked(j)
					s.publishJobEventLocked("job-status", j)
				}
			}
			return err
		}
	}
	s.publishJobEventLocked("job-status", j)
	return nil
}

func (s *server) persistJobSnapshotLocked(j *jobState, operation string) error {
	j.persistenceRevision++
	j.persistencePending++
	revision := j.persistenceRevision
	snapshot := cloneJobStateForPersistence(j)
	err := s.persistOperationLocked(operation, j.ID, func(store *jobStore) error {
		if snapshot.libraryOnly {
			return store.saveLibraryJob(snapshot)
		}
		return store.saveJob(snapshot)
	})
	j.persistencePending--
	if err != nil {
		s.recordPersistenceFailure(operation, j.ID, err)
		return err
	}
	if revision > j.persistedRevision {
		j.persistedRevision = revision
		j.librarySignatures = snapshot.librarySignatures
	}
	s.recordPersistenceSuccess()
	return nil
}

// persistOperationLocked queues an immutable database operation in mutation
// order, releases the global job mutex while SQLite runs, then reacquires it
// before returning so callers retain their existing lock contract.
func (s *server) persistOperationLocked(operation, jobID string, save func(*jobStore) error) error {
	if s.persistenceWriter == nil {
		s.mu.Unlock()
		err := save(s.store)
		s.mu.Lock()
		return err
	}
	done := s.persistenceWriter.enqueue(save)
	s.mu.Unlock()
	err := <-done
	s.mu.Lock()
	return err
}

func reply(w http.ResponseWriter, code int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(value)
}

func fail(w http.ResponseWriter, code int, message string) {
	reply(w, code, map[string]string{"error": message})
}

// decode accepts exactly one JSON object (maximum 4096 bytes), rejects unknown
// fields, and writes the appropriate JSON error before returning false.
func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	return decodeWithLimit(w, r, dst, 4096, "4096 bytes")
}

func decodeWithLimit(w http.ResponseWriter, r *http.Request, dst any, limit int64, label string) bool {
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/json" {
		fail(w, 415, "Content-Type must be application/json")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	body, err := io.ReadAll(r.Body)
	body = bytes.TrimSpace(body)
	if err != nil || len(body) == 0 || body[0] != '{' {
		fail(w, 400, "A JSON object of at most "+label+" is required")
		return false
	}
	d := json.NewDecoder(bytes.NewReader(body))
	d.DisallowUnknownFields()
	if err = d.Decode(dst); err != nil {
		fail(w, 400, "Invalid JSON body, unknown field, or body exceeds "+label)
		return false
	}
	if d.Decode(new(any)) != io.EOF {
		fail(w, 400, "Exactly one JSON object is required")
		return false
	}
	return true
}

var videoID = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)
var playlistID = regexp.MustCompile(`^[A-Za-z0-9_-]{2,200}$`)

// canonicalURL accepts supported HTTPS YouTube video/playlist URL forms and
// returns a canonical watch or playlist URL plus its kind; other hosts/paths
// and malformed or invalid IDs are rejected.
func canonicalURL(raw string) (string, string, error) {
	bad := errors.New("use an HTTPS YouTube video, shorts, live, show, or playlist URL with valid IDs")
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || u.Scheme != "https" || u.User != nil || u.Opaque != "" || u.RawPath != "" {
		return "", "", bad
	}
	host := strings.ToLower(u.Host)
	if host != "youtube.com" && host != "www.youtube.com" && host != "m.youtube.com" && host != "music.youtube.com" && host != "youtu.be" {
		return "", "", bad
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(q["v"]) > 1 || len(q["list"]) > 1 {
		return "", "", bad
	}
	list, id := q.Get("list"), ""
	trimmedPath := strings.TrimRight(u.Path, "/")
	if trimmedPath == "" {
		trimmedPath = "/"
	}
	parts := strings.Split(strings.TrimPrefix(trimmedPath, "/"), "/")
	show := host != "youtu.be" && len(parts) == 2 && parts[0] == "show"
	switch {
	case host == "youtu.be" && len(parts) == 1 && parts[0] != "":
		id = parts[0]
	case host != "youtu.be" && trimmedPath == "/watch":
		id = q.Get("v")
	case host != "youtu.be" && len(parts) == 2 && (parts[0] == "shorts" || parts[0] == "live" || parts[0] == "embed" || parts[0] == "v"):
		id = parts[1]
	case show:
		if !strings.HasPrefix(parts[1], "VL") {
			return "", "", bad
		}
		if len(q["list"]) > 0 {
			return "", "", bad
		}
		list = strings.TrimPrefix(parts[1], "VL")
	case host != "youtu.be" && trimmedPath == "/playlist" && list != "":
	default:
		return "", "", bad
	}
	if (id == "" && trimmedPath != "/playlist" && !show) || (show && !playlistID.MatchString(list)) || (id != "" && !videoID.MatchString(id)) || (len(q["list"]) > 0 && !playlistID.MatchString(list)) {
		return "", "", bad
	}
	if list != "" {
		return "https://www.youtube.com/playlist?list=" + list, "playlist", nil
	}
	return "https://www.youtube.com/watch?v=" + id, "video", nil
}

// ServeHTTP enforces host/origin policy, serves health and static UI routes,
// applies bearer auth to protected API routes, and dispatches job/settings and
// ticket-download requests. GET health and ticket downloads are token-exempt;
// the random ticket itself authorizes a download.
func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api/events" {
		controller := http.NewResponseController(w)
		writeTimeout := 30 * time.Second
		readTimeout := 15 * time.Second
		if r.URL.Path == "/api/library/export" || r.URL.Path == "/api/library/import" {
			writeTimeout = 5 * time.Minute
			readTimeout = 5 * time.Minute
		}
		_ = controller.SetWriteDeadline(time.Now().Add(writeTimeout))
		// Server ReadTimeout stays disabled so a large import body is not cut
		// off after the short JSON-route budget; apply per-route read deadlines.
		_ = controller.SetReadDeadline(time.Now().Add(readTimeout))
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", contentSecurityPolicy)
	w.Header().Set("Vary", "Origin")
	if !s.cfg.hosts[strings.ToLower(r.Host)] {
		fail(w, 403, "Host is not approved")
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		if !s.cfg.origins[origin] {
			fail(w, 403, "Origin is not approved")
			return
		}
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Range")
	}
	if r.Method == http.MethodOptions {
		w.WriteHeader(204)
		return
	}
	if r.URL.Path == "/api/health" && r.Method == http.MethodGet {
		info := currentBuildInfo()
		degraded, consecutiveFailures := s.persistenceDegraded()
		extractorHealth := youtubeExtractorHealth()
		missing := make([]string, 0, 2)
		if s.engine == nil {
			missing = append(missing, "native-engine")
		}
		if !extractorHealth.Ready {
			missing = append(missing, "youtube-extractor-profiles")
		}
		reply(w, 200, map[string]any{
			"ready": len(missing) == 0, "missing": missing, "engine": "native-go",
			"extractor": extractorHealth,
			"version":   info.Version, "commit": info.Commit, "buildDate": info.Date,
			"degraded": degraded, "persistence": map[string]any{"degraded": degraded, "consecutiveFailures": consecutiveFailures},
			"capabilities": map[string]bool{"combinedStreamsOnly": false, "adaptiveStreamsSupported": true, "externalBinariesRequired": false,
				"mp3AudioSupported": true, "pureGoAudioConversion": true, "captionsSupported": true},
		})
		return
	}
	if r.URL.Path == "/api/inspect" && r.Method == http.MethodPost {
		if s.cfg.token != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.cfg.token)) != 1 {
			fail(w, 401, "Bearer authorization required")
			return
		}
		s.inspect(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/downloads/") {
		s.download(w, r)
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/api/") && s.serveStatic(w, r) {
		return
	}
	if s.cfg.token != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.cfg.token)) != 1 {
		fail(w, 401, "Bearer authorization required")
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/jobs/") && r.URL.Path != "/api/jobs/bulk" {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/jobs/"), "/")
		if len(parts) > 0 && parts[0] != "" {
			// Hydrate persisted history and load retained Library rows without
			// holding s.mu so SQLite and filesystem validation cannot stall
			// workers or other API handlers.
			job, hydrated, err := s.hydrateTerminalJob(parts[0])
			if err == nil && job == nil && libraryJobRoute(parts, r.Method) {
				job, hydrated, err = s.hydrateLibraryJob(parts[0])
			}
			evictHydrated := func() {
				if !hydrated || job == nil {
					return
				}
				s.mu.Lock()
				if s.jobs[job.ID] == job {
					s.evictTerminalJobLocked(job)
				}
				s.mu.Unlock()
			}
			pinned := false
			if err == nil && job != nil && libraryJobRoute(parts, r.Method) {
				s.mu.Lock()
				if s.jobs[job.ID] == job && !job.removed && !job.deleting && terminal(job.Status) {
					job.activeRequests++
					pinned = true
				}
				s.mu.Unlock()
				if pinned {
					err = s.mergeRetainedLibraryFiles(job)
					s.mu.Lock()
					job.activeRequests--
					pinned = false
					s.mu.Unlock()
				}
			}
			s.mu.Lock()
			if err == nil && job != nil && (s.jobs[job.ID] != job || job.removed) {
				err = errors.New("job changed while loading")
			}
			var deleting bool
			if err == nil && job != nil {
				deleting = job.deleting
				if !deleting {
					job.activeRequests++
				}
			}
			s.mu.Unlock()
			if err != nil {
				evictHydrated()
				fail(w, http.StatusInternalServerError, "Could not load the saved job")
				return
			}
			if job == nil {
				fail(w, http.StatusNotFound, "Job not found")
				return
			}
			if deleting {
				evictHydrated()
				fail(w, http.StatusConflict, "This job is being removed or updated")
				return
			}
			// Keep the job resident across the unlocked dispatch boundary. A
			// worker can finish here and otherwise evict it before the handler's
			// lookup, yielding a spurious 404 for a successfully completed job.
			defer func() {
				s.mu.Lock()
				job.activeRequests--
				s.evictTerminalJobLocked(job)
				s.mu.Unlock()
			}()
		}
	}
	if r.URL.Path == "/api/update" {
		if r.Method != http.MethodGet {
			fail(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		status, err := checkLatestRelease(r.Context(), releaseHTTPClient(), latestReleaseAPI, currentBuildInfo())
		if err != nil {
			fail(w, http.StatusBadGateway, "Could not check the latest release")
			return
		}
		reply(w, http.StatusOK, status)
		return
	}
	if r.URL.Path == "/api/diagnostics" {
		if r.Method != http.MethodGet {
			fail(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		diagnostics, err := s.store.loadCorruptionDiagnostics()
		if err != nil {
			fail(w, http.StatusInternalServerError, "Could not load diagnostics")
			return
		}
		reply(w, http.StatusOK, diagnostics)
		return
	}
	if r.URL.Path == "/api/library/organization" {
		s.handleLibraryOrganization(w, r)
		return
	}
	if r.URL.Path == "/api/library/export" {
		if r.Method != http.MethodGet {
			fail(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		s.handleLibraryExport(w, r)
		return
	}
	if r.URL.Path == "/api/library/import" {
		if r.Method != http.MethodPost {
			fail(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		s.handleLibraryImport(w, r)
		return
	}
	if r.URL.Path == "/api/storage" {
		s.handleStorage(w, r)
		return
	}
	if r.URL.Path == "/api/settings" {
		s.handleSettings(w, r)
		return
	}
	if r.URL.Path == "/api/events" {
		s.serveEvents(w, r)
		return
	}
	if r.URL.Path == "/api/library/files" {
		s.handleLibraryFiles(w, r)
		return
	}
	if r.URL.Path == "/api/library" {
		if r.Method != http.MethodGet {
			fail(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		query := r.URL.Query()
		if query.Has("limit") || query.Has("cursor") || query.Has("q") || query.Has("type") || query.Has("category") || query.Has("channel") {
			s.handleLibraryPage(w, r)
			return
		}
		jobs, err := s.store.loadLibraryJobs()
		if err != nil {
			fail(w, http.StatusInternalServerError, "Could not load the Library")
			return
		}
		reply(w, http.StatusOK, map[string]any{"jobs": jobs})
		return
	}
	if r.URL.Path == "/api/folders/select" {
		if r.Method != http.MethodPost {
			fail(w, 405, "Method not allowed")
			return
		}
		s.handleFolderSelection(w, r)
		return
	}
	if r.URL.Path == "/api/queue/order" {
		if r.Method != http.MethodPut {
			fail(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		s.handleQueueOrder(w, r)
		return
	}
	if r.URL.Path == "/api/jobs" {
		switch r.Method {
		case http.MethodPost:
			s.create(w, r)
		case http.MethodGet:
			jobs, err := s.queueSnapshot()
			if err != nil {
				fail(w, http.StatusInternalServerError, "Could not load download queue")
				return
			}
			reply(w, 200, map[string]any{"jobs": jobs})
		default:
			fail(w, 405, "Method not allowed")
		}
		return
	}
	if r.URL.Path == "/api/jobs/bulk" {
		if r.Method != http.MethodPost {
			fail(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		s.handleBulkJobs(w, r)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/jobs/"), "/")
	validLibraryItemRoute := len(parts) == 3 && (parts[1] == "library-items" || parts[1] == "library-files") && r.Method == http.MethodDelete
	if !strings.HasPrefix(r.URL.Path, "/api/jobs/") || (len(parts) > 2 && !validLibraryItemRoute) || parts[0] == "" {
		fail(w, 404, "Endpoint not found")
		return
	}
	if len(parts) == 2 && parts[1] == "retry" && r.Method == http.MethodPost {
		s.retry(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "retry-item" && r.Method == http.MethodPost {
		s.handleRetryItem(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "retry-failed" && r.Method == http.MethodPost {
		s.handleRetryFailed(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "configuration" && r.Method == http.MethodPut {
		s.handleJobConfiguration(w, r, parts[0])
		return
	}
	if len(parts) == 3 && parts[1] == "library-items" && r.Method == http.MethodDelete {
		s.handleLibraryItemDelete(w, parts[0], parts[2])
		return
	}
	if len(parts) == 3 && parts[1] == "library-files" && r.Method == http.MethodDelete {
		s.handleSingleLibraryFileDelete(w, parts[0], parts[2])
		return
	}
	if len(parts) == 2 && parts[1] == "history" && r.Method == http.MethodDelete {
		s.mu.Lock()
		defer s.mu.Unlock()
		j := s.jobs[parts[0]]
		if j == nil {
			fail(w, http.StatusNotFound, "Job not found")
			return
		}
		if !terminal(j.Status) {
			fail(w, http.StatusConflict, "Only stopped job history can be removed")
			return
		}
		if j.readers > 0 {
			fail(w, http.StatusConflict, "This job has an active file transfer")
			return
		}
		if j.deleting {
			fail(w, http.StatusConflict, "This job is being removed or updated")
			return
		}
		j.deleting = true
		j.jobRemovalPending = true
		if err := s.persistOperationLocked("delete job history", j.ID, func(store *jobStore) error {
			return store.deleteJobHistory(j.ID)
		}); err != nil {
			s.recordPersistenceFailure("delete job history", j.ID, err)
			s.abortJobRemovalLocked(j)
			fail(w, http.StatusInternalServerError, "Could not remove job history")
			return
		}
		s.recordPersistenceSuccess()
		s.forgetJobHistoryLocked(j)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if len(parts) == 2 && parts[1] == "next" && r.Method == http.MethodPost {
		s.handleDownloadNext(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "items" && r.Method == http.MethodPut {
		s.handleItemOrder(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "filesystem" && r.Method == http.MethodPost {
		s.handleFilesystem(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "thumbnail" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		s.serveThumbnail(w, r, parts[0])
		return
	}
	var requested struct {
		FileID  json.RawMessage `json:"fileId"`
		FileIDs []string        `json:"fileIds"`
		Inline  bool            `json:"inline"`
	}
	if len(parts) == 2 && parts[1] == "ticket" && r.Method == http.MethodPost && !decode(w, r, &requested) {
		return
	}
	fileID := ""
	if len(requested.FileID) > 0 && (json.Unmarshal(requested.FileID, &fileID) != nil || fileID == "") {
		fail(w, 400, "fileId must be a nonempty string when provided")
		return
	}
	if len(requested.FileIDs) > 10000 {
		fail(w, 400, "fileIds may contain at most 10000 entries")
		return
	}
	seenFileIDs := make(map[string]struct{}, len(requested.FileIDs))
	for _, requestedID := range requested.FileIDs {
		if requestedID == "" {
			fail(w, 400, "fileIds must contain nonempty strings")
			return
		}
		if _, exists := seenFileIDs[requestedID]; exists {
			fail(w, 400, "fileIds must be unique")
			return
		}
		seenFileIDs[requestedID] = struct{}{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[parts[0]]
	if j == nil {
		fail(w, 404, "Job not found")
		return
	}
	if j.deleting && (len(parts) != 1 || r.Method != http.MethodGet) {
		fail(w, http.StatusConflict, "This job is being removed")
		return
	}
	switch {
	case len(parts) == 1 && r.Method == http.MethodGet:
		reply(w, 200, snapshot(j))
	case len(parts) == 1 && r.Method == http.MethodDelete:
		if !terminal(j.Status) {
			fail(w, 409, "Only stopped jobs can be removed")
			return
		}
		if j.readers > 0 {
			fail(w, 409, "This job has an active file transfer")
			return
		}
		// Removing a job drops history and working files. The library media
		// in the user's download folder is preserved.
		j.deleting = true
		j.jobRemovalPending = true
		if err := s.removeManagedCopiesLocked(j); err != nil {
			s.abortJobRemovalLocked(j)
			fail(w, 500, "Could not remove the job's working files")
			return
		}
		if err := s.persistOperationLocked("delete job", j.ID, func(store *jobStore) error {
			return store.deleteJob(j.ID)
		}); err != nil {
			s.recordPersistenceFailure("delete job", j.ID, err)
			s.abortJobRemovalLocked(j)
			fail(w, 500, "Could not remove the job from history")
			return
		}
		s.recordPersistenceSuccess()
		s.forgetJobLocked(j)
		w.WriteHeader(http.StatusNoContent)
	case len(parts) == 2 && parts[1] == "all" && r.Method == http.MethodDelete:
		if !terminal(j.Status) {
			fail(w, 409, "Only stopped jobs can be deleted")
			return
		}
		if j.readers > 0 {
			fail(w, 409, "This job has an active file transfer")
			return
		}
		// Preflight every path before unlinking anything. Reused audio can be
		// owned by multiple jobs, including one still publishing its state.
		// Ownership SQL runs without s.mu held.
		preflightPaths := []string{}
		for _, file := range j.Files {
			if file.PublishedAvailable && file.OutputPath != "" {
				preflightPaths = append(preflightPaths, file.OutputPath)
			}
			if file.Subtitle != nil && file.Subtitle.PublishedAvailable && file.Subtitle.OutputPath != "" {
				preflightPaths = append(preflightPaths, file.Subtitle.OutputPath)
			}
		}
		owners := s.libraryPathSnapshotLocked()
		j.deleting = true
		j.jobRemovalPending = true
		s.mu.Unlock()
		sharedPath := false
		var ownershipErr error
		for _, path := range preflightPaths {
			if pathOwnedByOther(owners, j.ID, "", path) {
				sharedPath = true
				break
			}
			shared, dbErr := s.store.libraryPathSharedDB(j.ID, "", path)
			if dbErr != nil {
				ownershipErr = dbErr
				break
			}
			if shared {
				sharedPath = true
				break
			}
		}
		s.mu.Lock()
		if s.jobs[j.ID] != j || j.removed {
			j.deleting, j.jobRemovalPending = false, false
			fail(w, 500, "Could not verify library file ownership")
			return
		}
		if ownershipErr != nil {
			j.deleting, j.jobRemovalPending = false, false
			fail(w, 500, "Could not verify library file ownership")
			return
		}
		if sharedPath {
			j.deleting, j.jobRemovalPending = false, false
			fail(w, 409, "Another Library item refers to the same output path. Forget the other Library entry before deleting this download.")
			return
		}
		plans, err := planOutputCopyRemoval(j)
		if err != nil {
			j.deleting, j.jobRemovalPending = false, false
			fail(w, 500, "Could not delete the library files")
			return
		}
		deletingPaths := make([]string, 0, len(plans)*2)
		for _, plan := range plans {
			if plan.removeMedia {
				deletingPaths = append(deletingPaths, plan.mediaPath)
			}
			if plan.removeSubtitle {
				deletingPaths = append(deletingPaths, plan.subtitlePath)
			}
		}
		s.markDeletingPathsLocked(deletingPaths...)
		s.mu.Unlock()
		applied, removeErr := s.performOutputCopyRemoval(plans)
		s.mu.Lock()
		s.clearDeletingPathsLocked(deletingPaths...)
		if s.jobs[j.ID] != j || j.removed {
			// Unreachable while removal flags are held, but keep any partial
			// removals and clear exclusivity flags defensively.
			applyOutputCopyRemovalsLocked(j, applied)
			j.deleting, j.jobRemovalPending = false, false
			log.Printf("delete job all job=%s: job changed during output removal (removed=%d)", j.ID, len(applied))
			fail(w, 500, "Could not delete the library files")
			return
		}
		applyOutputCopyRemovalsLocked(j, applied)
		if removeErr != nil {
			s.abortJobRemovalLocked(j)
			fail(w, 500, "Could not delete the library files")
			return
		}
		if err := s.removeManagedCopiesLocked(j); err != nil {
			s.abortJobRemovalLocked(j)
			fail(w, 500, "Library files were deleted, but working files could not be removed")
			return
		}
		if err := s.persistOperationLocked("delete job", j.ID, func(store *jobStore) error {
			return store.deleteJob(j.ID)
		}); err != nil {
			s.recordPersistenceFailure("delete job", j.ID, err)
			s.abortJobRemovalLocked(j)
			fail(w, 500, "Media copies were removed, but job history could not be deleted")
			return
		}
		s.recordPersistenceSuccess()
		s.forgetJobLocked(j)
		w.WriteHeader(http.StatusNoContent)
	case len(parts) == 2 && (parts[1] == "pause" || parts[1] == "resume" || parts[1] == "cancel") && r.Method == http.MethodPost:
		if message := validateBulkJobAction(j, parts[1]); message != "" {
			fail(w, http.StatusConflict, message)
			return
		}
		if err := s.applyBulkJobActionLocked(j, parts[1]); err != nil {
			fail(w, http.StatusInternalServerError, err.Error())
			return
		}
		reply(w, http.StatusOK, snapshot(j))
		s.evictTerminalJobLocked(j)
	case len(parts) == 2 && parts[1] == "ticket" && r.Method == http.MethodPost:
		s.issueTicket(w, j, fileID, requested.FileIDs, requested.Inline)
	default:
		fail(w, 405, "Method not allowed")
	}
}

func libraryJobRoute(parts []string, method string) bool {
	if len(parts) == 3 {
		return (parts[1] == "library-items" || parts[1] == "library-files") && method == http.MethodDelete
	}
	if len(parts) == 1 {
		return method == http.MethodDelete
	}
	if len(parts) != 2 {
		return false
	}
	switch parts[1] {
	case "managed", "published", "all":
		return method == http.MethodDelete
	case "history":
		return method == http.MethodDelete
	case "filesystem":
		return method == http.MethodPost
	case "thumbnail":
		return method == http.MethodGet || method == http.MethodHead
	case "ticket":
		return method == http.MethodPost
	default:
		return false
	}
}

func (s *server) handleLibraryItemDelete(w http.ResponseWriter, jobID, fileID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[jobID]
	if j == nil {
		fail(w, http.StatusNotFound, "Library item not found")
		return
	}
	if !terminal(j.Status) {
		fail(w, http.StatusConflict, "Only finalized Library items can be removed")
		return
	}
	if j.deleting || j.readers > 0 {
		fail(w, http.StatusConflict, "This file has an active transfer or removal")
		return
	}
	fileIndex := -1
	for index := range j.Files {
		if j.Files[index].ID == fileID {
			fileIndex = index
			break
		}
	}
	if fileIndex < 0 {
		fail(w, http.StatusNotFound, "Library item not found")
		return
	}
	j.deleting = true
	file := j.Files[fileIndex]
	managedPlan := planManagedCopyRemoval(j, file)
	s.mu.Unlock()
	exists, existsErr := s.store.hasLibraryItem(jobID, fileID)
	var managedOutcome managedCopyRemovalOutcome
	var removeErr error
	if existsErr == nil && exists {
		managedOutcome, removeErr = s.performManagedCopyRemoval(managedPlan)
	}
	s.mu.Lock()
	if existsErr != nil {
		j.deleting = false
		fail(w, http.StatusInternalServerError, "Could not verify the Library item")
		return
	}
	if !exists {
		j.deleting = false
		fail(w, http.StatusNotFound, "Library item not found")
		return
	}
	liveJob := s.jobs[j.ID]
	if liveJob != j {
		// The job was replaced or removed while I/O ran. Never mutate a stale
		// job's file flags or the replacement job's state.
		j.deleting = false
		log.Printf("Library item removal job=%s file=%s: job replaced during filesystem removal", jobID, fileID)
		fail(w, http.StatusInternalServerError, "Could not remove the Library item")
		return
	}
	if j.removed {
		j.deleting = false
		log.Printf("Library item removal job=%s file=%s: job removed during filesystem removal", jobID, fileID)
		fail(w, http.StatusInternalServerError, "Could not remove the Library item")
		return
	}
	if fileIndex >= len(j.Files) || j.Files[fileIndex].ID != fileID {
		// Same job pointer, but its file identity/index changed. Apply only
		// partial outcomes to an existing matching file without re-adding it,
		// then persist that state defensively.
		if applyManagedCopyRemovalLocked(j, fileID, managedOutcome) {
			for i := range j.Files {
				if j.Files[i].ID == fileID {
					syncStoredFile(j, j.Files[i])
					break
				}
			}
			s.invalidateJobTicketsLocked(j.ID)
			if saveErr := s.persistJobLocked(j); saveErr != nil {
				log.Printf("Library item removal identity mismatch recovery failure job=%s: %v", j.ID, saveErr)
			}
		}
		j.deleting = false
		log.Printf("Library item removal job=%s file=%s: file changed during filesystem removal", jobID, fileID)
		fail(w, http.StatusInternalServerError, "Could not remove the Library item")
		return
	}
	applyManagedCopyRemovalLocked(j, fileID, managedOutcome)
	if removeErr != nil {
		syncStoredFile(j, j.Files[fileIndex])
		s.invalidateJobTicketsLocked(j.ID)
		if saveErr := s.persistJobLocked(j); saveErr != nil {
			log.Printf("Library item removal recovery failure job=%s: %v", j.ID, saveErr)
		}
		j.deleting = false
		fail(w, http.StatusConflict, "Could not safely remove the working files")
		return
	}
	syncStoredFile(j, j.Files[fileIndex])
	s.invalidateJobTicketsLocked(j.ID)
	snapshot := cloneJobStateForPersistence(j)
	if err := s.persistOperationLocked("remove Library item", j.ID, func(store *jobStore) error {
		return store.deleteLibraryItem(snapshot, fileID)
	}); err != nil {
		s.recordPersistenceFailure("remove Library item", j.ID, err)
		if saveErr := s.persistJobLocked(j); saveErr != nil {
			log.Printf("Library item removal recovery failure job=%s: %v", j.ID, saveErr)
		}
		j.deleting = false
		fail(w, http.StatusInternalServerError, "Could not remove the Library item")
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

// handleSettings reads preferences or validates and persists output settings.
func (s *server) handleSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.mu.Lock()
		settings := mergeAppSettings(defaultAppSettings(), s.settings)
		sources := runtimeSettingSources(settings, s.cfg)
		effective := runtimeSettingEffectiveValues(s.cfg)
		s.mu.Unlock()
		reply(w, 200, map[string]any{"settings": settings, "sources": sources, "effective": effective})
	case http.MethodPut:
		var patch struct {
			DefaultQuality            *string   `json:"defaultQuality"`
			DefaultVideoStrategy      *string   `json:"defaultVideoStrategy"`
			Allow360pFallback         *bool     `json:"allow360pFallback"`
			MaxConcurrentDownloads    *int      `json:"maxConcurrentDownloads"`
			BandwidthLimitBytesPerSec *int64    `json:"bandwidthLimitBytesPerSec"`
			NotificationsEnabled      *bool     `json:"notificationsEnabled"`
			DownloadLocation          *string   `json:"downloadLocation"`
			NamingPattern             *string   `json:"namingPattern"`
			SubfolderSorting          *string   `json:"subfolderSorting"`
			OutputFileMode            *string   `json:"outputFileMode"`
			OutputFolderMode          *string   `json:"outputFolderMode"`
			DefaultCategory           *string   `json:"defaultCategory"`
			UserCategories            *[]string `json:"userCategories"`
			Retention                 *string   `json:"retention"`
			JobTimeout                *string   `json:"jobTimeout"`
			ChromePath                *string   `json:"chromePath"`
			DownloadSlots             *int      `json:"downloadSlots"`
		}
		if !decode(w, r, &patch) {
			return
		}
		s.mu.Lock()
		settings := mergeAppSettings(defaultAppSettings(), s.settings)
		if patch.DefaultQuality != nil {
			settings.DefaultQuality = *patch.DefaultQuality
		}
		if patch.DefaultVideoStrategy != nil {
			settings.DefaultVideoStrategy = strings.ToLower(strings.TrimSpace(*patch.DefaultVideoStrategy))
		}
		if patch.Allow360pFallback != nil {
			settings.Allow360pFallback = *patch.Allow360pFallback
		}
		if patch.MaxConcurrentDownloads != nil {
			settings.MaxConcurrentDownloads = *patch.MaxConcurrentDownloads
		}
		if patch.BandwidthLimitBytesPerSec != nil {
			settings.BandwidthLimitBytesPerSec = *patch.BandwidthLimitBytesPerSec
		}
		if patch.NotificationsEnabled != nil {
			settings.NotificationsEnabled = *patch.NotificationsEnabled
		}
		if patch.DownloadLocation != nil {
			settings.DownloadLocation = *patch.DownloadLocation
		}
		if patch.NamingPattern != nil {
			settings.NamingPattern = *patch.NamingPattern
		}
		if patch.SubfolderSorting != nil {
			settings.SubfolderSorting = *patch.SubfolderSorting
		}
		if patch.OutputFileMode != nil {
			settings.OutputFileMode = strings.TrimSpace(*patch.OutputFileMode)
		}
		if patch.OutputFolderMode != nil {
			settings.OutputFolderMode = strings.TrimSpace(*patch.OutputFolderMode)
		}
		if patch.DefaultCategory != nil {
			settings.DefaultCategory = *patch.DefaultCategory
		}
		if patch.UserCategories != nil {
			settings.UserCategories = *patch.UserCategories
		}
		if patch.Retention != nil {
			settings.Retention = strings.TrimSpace(*patch.Retention)
		}
		if patch.JobTimeout != nil {
			settings.JobTimeout = strings.TrimSpace(*patch.JobTimeout)
		}
		if patch.ChromePath != nil {
			if s.cfg.token == "" && *patch.ChromePath != settings.ChromePath {
				s.mu.Unlock()
				fail(w, http.StatusForbidden, "Changing the browser executable requires authenticated access; configure CHROME_PATH at startup")
				return
			}
			settings.ChromePath = *patch.ChromePath
		}
		if patch.DownloadSlots != nil {
			settings.DownloadSlots = *patch.DownloadSlots
		}
		settings.DownloadLocation = filepath.Clean(strings.TrimSpace(settings.DownloadLocation))
		if settings.DefaultQuality != "best" && settings.DefaultQuality != "4320" && settings.DefaultQuality != "2160" && settings.DefaultQuality != "1440" && settings.DefaultQuality != "1080" && settings.DefaultQuality != "720" && settings.DefaultQuality != "480" {
			s.mu.Unlock()
			fail(w, 400, "defaultQuality must be best, 4320, 2160, 1440, 1080, 720, or 480")
			return
		}
		if settings.MaxConcurrentDownloads < 1 || settings.MaxConcurrentDownloads > maxConcurrentDownloadsLimit {
			s.mu.Unlock()
			fail(w, 400, fmt.Sprintf("maxConcurrentDownloads must be between 1 and %d", maxConcurrentDownloadsLimit))
			return
		}
		if err := validateAppSettings(settings); err != nil {
			s.mu.Unlock()
			fail(w, 400, err.Error())
			return
		}
		if duration, _ := parseJobTimeoutSetting(settings.JobTimeout); duration == 0 {
			settings.JobTimeout = "none"
		} else {
			settings.JobTimeout = duration.String()
		}
		if duration, _ := parseRetentionSetting(settings.Retention); duration == 0 {
			settings.Retention = "never"
		} else {
			settings.Retention = duration.String()
		}
		previousSettings := s.settings
		s.settings = settings
		s.settingsRevision++
		revision := s.settingsRevision
		if s.bandwidth != nil {
			s.bandwidth.SetLimit(settings.BandwidthLimitBytesPerSec)
		}
		if err := s.persistOperationLocked("save application settings", "", func(store *jobStore) error {
			return store.saveAppSettings(settings)
		}); err != nil {
			s.recordPersistenceFailure("save application settings", "", err)
			if s.settingsRevision == revision {
				s.settings = previousSettings
				if s.bandwidth != nil {
					s.bandwidth.SetLimit(previousSettings.BandwidthLimitBytesPerSec)
				}
			}
			s.mu.Unlock()
			fail(w, 500, "Could not save preferences")
			return
		}
		s.recordPersistenceSuccess()
		s.publishSettingsEventLocked(settings)
		sources := runtimeSettingSources(settings, s.cfg)
		effective := runtimeSettingEffectiveValues(s.cfg)
		s.notifySchedulerLocked()
		s.mu.Unlock()
		reply(w, 200, map[string]any{"settings": settings, "sources": sources, "effective": effective})
	default:
		fail(w, 405, "Method not allowed")
	}
}

func (s *server) discardPausedPartsInDir(dir string) error {
	entries, err := s.readDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".part") || strings.Contains(entry.Name(), ".source.") {
			if err := s.removeFile(filepath.Join(dir, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// Called only while the job has no running worker. Finalized media is retained.
// The job's deleting flag blocks concurrent mutations while directory I/O runs
// without the global server lock.
func (s *server) discardResumableOutputLocked(j *jobState) error {
	if j == nil || s.jobs[j.ID] != j || j.removed {
		return errors.New("job changed while removing unfinished output")
	}
	dir := j.dir
	s.mu.Unlock()
	err := s.discardPausedPartsInDir(dir)
	s.mu.Lock()
	if s.jobs[j.ID] != j || j.removed {
		return errors.New("job changed while removing unfinished output")
	}
	if err != nil {
		return fmt.Errorf("could not remove unfinished output: %w", err)
	}
	if err := s.persistOperationLocked("delete resumable download state", j.ID, func(store *jobStore) error {
		return store.deletePartsForJob(j.ID)
	}); err != nil {
		s.recordPersistenceFailure("delete resumable download state", j.ID, err)
		return fmt.Errorf("could not clear resumable download state: %w", err)
	}
	s.recordPersistenceSuccess()
	return nil
}

// removeManagedCopiesLocked removes the private work directory without holding
// s.mu. Callers must set the job's removal flags before calling so concurrent
// resume, delete, or start operations cannot race the filesystem work.
func (s *server) removeManagedCopiesLocked(j *jobState) error {
	if j == nil || j.removed || s.jobs[j.ID] != j {
		return errors.New("job changed while removing working files")
	}
	dir := j.dir
	s.mu.Unlock()
	err := s.removeAll(dir)
	s.mu.Lock()
	if j.removed || s.jobs[j.ID] != j {
		return errors.New("job changed while removing working files")
	}
	if err != nil {
		return err
	}
	markManagedCopiesRemoved(j)
	return nil
}

type outputCopyRemoval struct {
	fileIndex       int
	fileID          string
	mediaPath       string
	subtitlePath    string
	removeMedia     bool
	removeSubtitle  bool
	mediaRemoved    bool
	subtitleRemoved bool
}

// planOutputCopyRemoval validates every path before any file is unlinked.
func planOutputCopyRemoval(j *jobState) ([]outputCopyRemoval, error) {
	plans := make([]outputCopyRemoval, 0, len(j.Files))
	for index, file := range j.Files {
		if file.PublishedAvailable {
			if err := validateOutputCopy(j, file); err != nil {
				return nil, err
			}
		}
		if file.Subtitle != nil && file.Subtitle.PublishedAvailable {
			if err := validateSubtitleOutputCopy(j, *file.Subtitle); err != nil {
				return nil, err
			}
		}
		plan := outputCopyRemoval{fileIndex: index, fileID: file.ID}
		if file.Subtitle != nil && file.Subtitle.PublishedAvailable {
			plan.removeSubtitle, plan.subtitlePath = true, file.Subtitle.OutputPath
		}
		if file.PublishedAvailable {
			plan.removeMedia, plan.mediaPath = true, file.OutputPath
		}
		if plan.removeSubtitle || plan.removeMedia {
			plans = append(plans, plan)
		}
	}
	return plans, nil
}

func (s *server) performOutputCopyRemoval(plans []outputCopyRemoval) ([]outputCopyRemoval, error) {
	applied := make([]outputCopyRemoval, 0, len(plans))
	for _, plan := range plans {
		if plan.removeSubtitle {
			if err := s.removeFile(plan.subtitlePath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return applied, err
			}
			plan.subtitleRemoved = true
		}
		if plan.removeMedia {
			if err := s.removeFile(plan.mediaPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				applied = append(applied, plan)
				return applied, err
			}
			plan.mediaRemoved = true
		}
		applied = append(applied, plan)
	}
	return applied, nil
}

func applyOutputCopyRemovalsLocked(j *jobState, applied []outputCopyRemoval) {
	for _, removal := range applied {
		if removal.fileIndex < 0 || removal.fileIndex >= len(j.Files) || j.Files[removal.fileIndex].ID != removal.fileID {
			continue
		}
		file := &j.Files[removal.fileIndex]
		if removal.subtitleRemoved && file.Subtitle != nil {
			file.Subtitle.PublishedAvailable = false
		}
		if removal.mediaRemoved {
			file.PublishedAvailable = false
		}
		syncStoredFile(j, *file)
	}
}

func (s *server) create(w http.ResponseWriter, r *http.Request) {
	var request struct {
		URL              string          `json:"url"`
		Quality          string          `json:"quality"`
		VideoStrategy    string          `json:"videoStrategy"`
		MediaType        string          `json:"mediaType"`
		AudioBitrate     string          `json:"audioBitrate"`
		AudioFormat      string          `json:"audioFormat"`
		SplitByChapter   bool            `json:"splitByChapter"`
		SubtitleLanguage string          `json:"subtitleLanguage"`
		SubtitleFormat   string          `json:"subtitleFormat"`
		Category         string          `json:"category"`
		RightsConfirmed  bool            `json:"rightsConfirmed"`
		Items            []inspectedItem `json:"items"`
		StartPaused      bool            `json:"startPaused"`
	}
	if !decodeWithLimit(w, r, &request, 8<<20, "8 MiB") {
		return
	}
	u, kind, err := canonicalURL(request.URL)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	if !request.RightsConfirmed {
		fail(w, 400, "Confirm that you own the content or have permission to download it")
		return
	}
	if len(request.Items) > 10000 {
		fail(w, 400, "A playlist may contain at most 10000 selected entries")
		return
	}
	if kind != "playlist" && len(request.Items) > 0 {
		fail(w, 400, "items may be supplied only for playlist jobs")
		return
	}
	if kind == "playlist" && len(request.Items) > 0 {
		seenIndexes := make(map[int]struct{}, len(request.Items))
		for _, item := range request.Items {
			if item.Index < 1 || item.Index > 10000 || !videoID.MatchString(item.ID) {
				fail(w, 400, "playlist items must include a valid original index and video ID")
				return
			}
			if _, exists := seenIndexes[item.Index]; exists {
				fail(w, 400, "playlist item indexes must be unique")
				return
			}
			seenIndexes[item.Index] = struct{}{}
		}
	}
	if request.Quality != "best" && request.Quality != "4320" && request.Quality != "2160" && request.Quality != "1440" && request.Quality != "1080" && request.Quality != "720" && request.Quality != "480" {
		fail(w, 400, "Quality must be best, 4320, 2160, 1440, 1080, 720, or 480")
		return
	}
	if request.MediaType == "" {
		request.MediaType = "video"
	}
	if request.MediaType != "video" && request.MediaType != "audio" {
		fail(w, 400, "mediaType must be video or audio")
		return
	}
	request.VideoStrategy = strings.ToLower(strings.TrimSpace(request.VideoStrategy))
	if request.MediaType == "video" {
		if request.VideoStrategy != "" && !validVideoStrategy(request.VideoStrategy) {
			fail(w, 400, "videoStrategy must be best, compatibility, vp9, or av1")
			return
		}
	} else if request.VideoStrategy != "" {
		fail(w, 400, "videoStrategy is valid only when mediaType is video")
		return
	}
	if request.MediaType == "audio" {
		if request.AudioFormat == "" {
			request.AudioFormat = "mp3"
		}
		if request.AudioFormat != "mp3" && request.AudioFormat != "m4a" {
			fail(w, 400, "audioFormat must be mp3 or m4a")
			return
		}
		if request.AudioFormat == "mp3" {
			if request.AudioBitrate == "" {
				request.AudioBitrate = "192k"
			}
			if request.AudioBitrate != "128k" && request.AudioBitrate != "192k" && request.AudioBitrate != "256k" && request.AudioBitrate != "320k" {
				fail(w, 400, "audioBitrate must be 128k, 192k, 256k, or 320k")
				return
			}
		} else {
			request.AudioBitrate = ""
		}
	} else {
		if request.AudioFormat != "" {
			fail(w, 400, "audioFormat is valid only when mediaType is audio")
			return
		}
		request.AudioBitrate = ""
	}
	request.SubtitleLanguage = strings.TrimSpace(request.SubtitleLanguage)
	request.SubtitleFormat = strings.ToLower(strings.TrimSpace(request.SubtitleFormat))
	if request.SubtitleLanguage != "" && request.SubtitleFormat == "" {
		request.SubtitleFormat = "vtt"
	}
	if err := validateSubtitleRequest(request.SubtitleLanguage, request.SubtitleFormat); err != nil {
		fail(w, 400, err.Error())
		return
	}
	if request.SplitByChapter && (request.MediaType != "audio" || request.AudioFormat != "mp3") {
		fail(w, 400, "splitByChapter currently requires MP3 audio output")
		return
	}
	s.enqueueJob(w, u, kind, request.Quality, request.VideoStrategy, request.MediaType, request.AudioFormat, request.AudioBitrate, request.SubtitleLanguage, request.SubtitleFormat, request.Category, request.SplitByChapter, request.StartPaused, request.Items)
}

// enqueueJob allocates private per-job storage, persists a queued job, and
// returns 202 only after the job has entered the bounded worker backlog.
func (s *server) enqueueJob(w http.ResponseWriter, u, kind, quality, requestedVideoStrategy, mediaType, audioFormat, audioBitrate, subtitleLanguage, subtitleFormat, requestedCategory string, splitByChapter, startPaused bool, inspectedItems ...[]inspectedItem) {
	s.enqueueJobWithFallback(w, u, kind, quality, requestedVideoStrategy, mediaType, audioFormat, audioBitrate, subtitleLanguage, subtitleFormat, requestedCategory, splitByChapter, nil, startPaused, inspectedItems...)
}

func (s *server) enqueueJobWithFallback(w http.ResponseWriter, u, kind, quality, requestedVideoStrategy, mediaType, audioFormat, audioBitrate, subtitleLanguage, subtitleFormat, requestedCategory string, splitByChapter bool, requestedAllow360pFallback *bool, startPaused bool, inspectedItems ...[]inspectedItem) {
	if s.engine == nil {
		fail(w, 503, "Native download engine is not initialized")
		return
	}
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		fail(w, 503, "Downloader service is stopping")
		return
	}
	if s.activeJobCountLocked() >= s.cfg.maxJobs {
		s.mu.Unlock()
		fail(w, 429, "Active job capacity reached; wait for a job to finish or cancel one")
		return
	}
	items := []queueItem{}
	if kind == "video" {
		items = append(items, queueItem{Index: 1, VideoID: strings.TrimPrefix(u, "https://www.youtube.com/watch?v="), Title: "YouTube video", Status: "queued"})
	} else if kind == "playlist" && len(inspectedItems) > 0 {
		for index, inspected := range inspectedItems[0] {
			title := inspected.Title
			if title == "" {
				title = "Playlist item " + strconv.Itoa(inspected.Index)
			}
			items = append(items, queueItem{
				Index: index + 1, PlaylistIndex: inspected.Index, VideoID: inspected.ID,
				Title: title, Author: inspected.Author,
				DurationSeconds: max(int64(0), inspected.DurationSeconds),
				ThumbnailURL:    safeInspectedThumbnailURL(inspected.ThumbnailURL), Status: "queued",
			})
		}
	}
	outputSettings := mergeAppSettings(defaultAppSettings(), s.settings)
	videoStrategy := ""
	if mediaType == "video" {
		videoStrategy = strings.ToLower(strings.TrimSpace(requestedVideoStrategy))
		if videoStrategy == "" {
			videoStrategy = outputSettings.DefaultVideoStrategy
		}
		if !validVideoStrategy(videoStrategy) {
			s.mu.Unlock()
			fail(w, 400, "videoStrategy must be best, compatibility, vp9, or av1")
			return
		}
	}
	category, err := resolveJobCategory(outputSettings, requestedCategory)
	if err != nil {
		s.mu.Unlock()
		fail(w, 400, err.Error())
		return
	}
	allow360pFallback := outputSettings.Allow360pFallback
	if requestedAllow360pFallback != nil {
		allow360pFallback = *requestedAllow360pFallback
	}
	j := &jobState{Job: Job{
		ID: randomID(16), URL: u, Kind: kind, Quality: quality, VideoStrategy: videoStrategy, Allow360pFallback: mediaType == "video" && allow360pFallback, MediaType: mediaType, AudioFormat: audioFormat, AudioBitrate: audioBitrate,
		SubtitleLanguage: subtitleLanguage, SubtitleFormat: subtitleFormat,
		Status: map[bool]string{true: "paused", false: "queued"}[startPaused], Title: "YouTube " + kind, Files: []mediaFile{}, Items: items, Failures: []itemFailure{},
		CreatedAt: time.Now().UTC().Format(libraryTimestampLayout), DownloadLocation: outputSettings.DownloadLocation,
		NamingPattern: outputSettings.NamingPattern, SubfolderSorting: outputSettings.SubfolderSorting,
		OutputFileMode: outputSettings.OutputFileMode, OutputFolderMode: outputSettings.OutputFolderMode,
		Category: category, StorageMode: "published-only",
		QueuePosition:  s.nextQueuePositionLocked(),
		SplitByChapter: splitByChapter,
	}, fileItems: map[int]mediaFile{}, fileGroups: map[int][]mediaFile{}}
	if kind == "playlist" {
		j.Note = playlistNote
		if len(j.Items) > 0 {
			total := len(j.Items)
			j.TotalCount = &total
		}
	}
	j.dir = libraryWorkDir(j.Job)
	folderMode, modeErr := parseOutputMode(j.OutputFolderMode)
	if modeErr != nil {
		s.mu.Unlock()
		fail(w, 500, "Invalid download folder permissions")
		return
	}
	// Reserve backlog capacity while directory creation and persistence run
	// without the global lock. The job is not visible to the scheduler until
	// both directories exist and its initial state is persisted.
	s.pendingEnqueues++
	s.mu.Unlock()
	mkdirErr := s.mkdirAll(j.DownloadLocation, folderMode)
	mkdirStage := 1
	if mkdirErr == nil {
		mkdirStage = 2
		mkdirErr = s.mkdirAll(j.dir, 0700)
	}
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.pendingEnqueues--
		dir := j.dir
		s.mu.Unlock()
		_ = s.removeAll(dir)
		fail(w, 503, "Downloader service is stopping")
		return
	}
	if mkdirErr != nil {
		s.pendingEnqueues--
		s.mu.Unlock()
		if mkdirStage == 1 {
			fail(w, 500, "Cannot create library folder")
		} else {
			fail(w, 500, "Cannot create download working folder")
		}
		return
	}
	if kind == "video" {
		total := 1
		j.TotalCount = &total
	}
	s.refreshAllQueueItemsLocked(j)
	if err := s.persistJobSnapshotLocked(j, "create job"); err != nil {
		s.pendingEnqueues--
		dir := j.dir
		s.mu.Unlock()
		_ = s.removeAll(dir)
		fail(w, 500, "Cannot persist download job")
		return
	}
	s.jobs[j.ID], s.order = j, append(s.order, j.ID)
	s.pendingEnqueues--
	s.publishJobEventLocked("job-created", j)
	if !startPaused {
		s.notifySchedulerLocked()
	}
	result := snapshot(j)
	s.mu.Unlock()
	reply(w, 202, result)
}

// issueTicket creates a short-lived random capability for a stopped job's ZIP
// or one finalized file, including files from active jobs. The returned ticket URL grants
// access to the corresponding download route.
func (s *server) issueTicket(w http.ResponseWriter, j *jobState, fileID string, fileIDs []string, inline bool) {
	if len(j.Files) == 0 || (!terminal(j.Status) && fileID == "") {
		fail(w, 409, "Select a finalized file, or wait until the job has stopped to download an archive")
		return
	}
	if inline && fileID == "" {
		fail(w, 400, "inline preview tickets require one fileId")
		return
	}
	if fileID != "" && len(fileIDs) > 0 {
		fail(w, 400, "provide fileId or fileIds, not both")
		return
	}
	if fileID != "" {
		found, available := false, false
		for _, f := range j.Files {
			if f.ID == fileID {
				found = true
				available = f.PublishedAvailable
				break
			}
		}
		if !found {
			fail(w, 404, "File not found")
			return
		}
		if !available {
			fail(w, 409, "The library file is no longer available")
			return
		}
	} else if len(fileIDs) > 0 {
		for _, requestedID := range fileIDs {
			found := false
			for _, file := range j.Files {
				if file.ID == requestedID {
					if !file.PublishedAvailable {
						fail(w, 409, "The library file is no longer available")
						return
					}
					found = true
					break
				}
			}
			if !found {
				fail(w, 404, "Finalized output not found")
				return
			}
		}
	} else {
		for _, f := range j.Files {
			if !f.PublishedAvailable {
				fail(w, 409, "One or more library files are no longer available for archive download")
				return
			}
		}
	}
	for id, t := range s.tickets {
		if !time.Now().Before(t.expires) {
			delete(s.tickets, id)
		}
	}
	if len(s.tickets) >= 1024 {
		fail(w, 429, "Too many active download tickets")
		return
	}
	id := randomID(32)
	expiresIn := 5 * time.Minute
	if inline {
		expiresIn = 30 * time.Minute
	}
	s.tickets[id] = ticket{jobID: j.ID, fileID: fileID, fileIDs: append([]string(nil), fileIDs...), expires: time.Now().Add(expiresIn), inline: inline}
	reply(w, 200, map[string]string{"path": "/api/downloads/" + id})
}

// Library metadata can outlive an interrupted history file group. Include it in
// explicit Vault operations without marking that missing item downloaded again.
// The durable read and filesystem revalidation run without s.mu; only merging
// the validated rows into the resident job holds the lock.
func (s *server) mergeRetainedLibraryFiles(job *jobState) error {
	if job == nil || s.store == nil {
		return nil
	}
	jobs, err := s.store.loadLibraryJobsForIDs([]string{job.ID})
	if err != nil {
		return err
	}
	revalidateLibraryAvailability(jobs)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.jobs[job.ID] != job || job.removed {
		return errors.New("job changed while loading Library files")
	}
	s.mergeRetainedLibraryFilesDataLocked(job, jobs)
	return nil
}

func (s *server) mergeRetainedLibraryFilesDataLocked(job *jobState, jobs []Job) {
	known := make(map[string]bool, len(job.Files))
	for _, file := range job.Files {
		known[file.ID] = true
	}
	for _, source := range jobs {
		for _, file := range source.Files {
			if known[file.ID] {
				for i := range job.Files {
					if job.Files[i].ID == file.ID {
						job.Files[i].PublishedAvailable = file.PublishedAvailable
						syncStoredFile(job, job.Files[i])
						break
					}
				}
				continue
			}
			if job.fileItems == nil {
				job.fileItems = map[int]mediaFile{}
			}
			if job.fileGroups == nil {
				job.fileGroups = map[int][]mediaFile{}
			}
			index := max(1, file.SourceItemIndex)
			group := append(itemFiles(job, index), file)
			job.fileGroups[index] = group
			job.fileItems[index] = group[0]
			job.Files = append(job.Files, file)
			known[file.ID] = true
		}
	}
}
