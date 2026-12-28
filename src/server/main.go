// main.go loads process configuration, restores the SQLite-backed service,
// starts the HTTP listener, opens the UI, and shuts workers down gracefully.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type config struct {
	addr, root, token     string
	legacyRoot            string
	dataDirOverridden     bool
	runtimeSettingsFromDB bool
	browserPath           string
	browserPathEnv        bool
	mediaAuth             mediaAuthFile
	origins, hosts        map[string]bool
	maxJobs               int
	timeout, retain       time.Duration
	timeoutEnv            bool
	retainEnv             bool
	downloadSlots         int
	downloadSlotsEnv      bool
}

type runtimeOptions struct {
	noBrowser         bool
	help              bool
	version           bool
	migrateLegacyData bool
}

func runtimeUsage() string {
	return "Usage: youtube-downloader [--background|--no-browser|--version|--migrate-legacy-data]\n\n" +
		"  --background  Run the local service without opening the UI automatically.\n" +
		"  --no-browser  Alias for --background; useful for scripts and CI.\n" +
		"  --version     Print embedded version/build metadata and exit.\n" +
		"  --migrate-legacy-data  Copy legacy ./downloads data into the per-user data directory.\n" +
		"  -h, --help    Show this help text.\n"
}

func recognizedRuntimeFlag(arg string) bool {
	switch arg {
	case "--background", "--no-browser", "-h", "--help", "--version", "--migrate-legacy-data":
		return true
	default:
		return false
	}
}

// desktopApplicationArgs filters launcher system arguments (such as macOS
// -psn_* process serial numbers and document paths) while preserving flags so
// unknown --* options still reach parseRuntimeOptions and report an error.
func desktopApplicationArgs(args []string) []string {
	var filtered []string
	for _, arg := range args {
		if strings.HasPrefix(arg, "-psn_") {
			continue
		}
		if strings.HasPrefix(arg, "-") {
			filtered = append(filtered, arg)
			continue
		}
		// Non-flag launcher arguments are document paths or platform URLs.
	}
	return filtered
}

func parseRuntimeOptions(args []string) (runtimeOptions, error) {
	var options runtimeOptions
	for _, arg := range args {
		if !recognizedRuntimeFlag(arg) {
			return runtimeOptions{}, fmt.Errorf("unknown argument %q", arg)
		}
		switch arg {
		case "--background", "--no-browser":
			options.noBrowser = true
		case "-h", "--help":
			options.help = true
		case "--version":
			options.version = true
		case "--migrate-legacy-data":
			options.migrateLegacyData = true
		}
	}
	return options, nil
}

func automaticBrowserEnabled(options runtimeOptions, noBrowserEnv string) bool {
	return !options.noBrowser && noBrowserEnv != "1"
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func parseJobTimeoutSetting(value string) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if value == "" || strings.EqualFold(value, "none") {
		return 0, nil
	}
	duration, err := time.ParseDuration(value)
	if err != nil || (duration != 0 && duration < time.Second) || duration < 0 {
		return 0, errors.New("jobTimeout must be none, 0, or at least 1s")
	}
	return duration, nil
}

func parseRetentionSetting(value string) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if value == "" || strings.EqualFold(value, "never") {
		return 0, nil
	}
	duration, err := time.ParseDuration(value)
	if err != nil || (duration != 0 && duration < 5*time.Minute) || duration < 0 {
		return 0, errors.New("retention must be never, 0, or at least 5m")
	}
	return duration, nil
}

func defaultDataDir() (string, error) {
	if runtime.GOOS == "windows" {
		localAppData := strings.TrimSpace(os.Getenv("LOCALAPPDATA"))
		if localAppData == "" || !filepath.IsAbs(localAppData) {
			return "", errors.New("LOCALAPPDATA must be set to an absolute path")
		}
		return filepath.Join(localAppData, "yt-dl-go"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" || !filepath.IsAbs(home) {
		return "", errors.New("cannot determine the per-user data directory")
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "yt-dl-go"), nil
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" && filepath.IsAbs(xdg) {
		return filepath.Join(xdg, "yt-dl-go"), nil
	}
	return filepath.Join(home, ".local", "share", "yt-dl-go"), nil
}

// loadConfig reads environment overrides, applies local defaults, and validates
// listener, authentication, origin/host, queue, timeout, and retention limits.
func loadConfig() (config, error) {
	root := strings.TrimSpace(os.Getenv("DATA_DIR"))
	dataDirOverridden := root != ""
	if !dataDirOverridden {
		var err error
		root, err = defaultDataDir()
		if err != nil {
			return config{}, err
		}
	}
	legacyRoot, err := filepath.Abs("./downloads")
	if err != nil {
		return config{}, errors.New("cannot resolve legacy DATA_DIR")
	}
	c := config{
		addr: env("ADDR", "127.0.0.1:8080"), root: root, legacyRoot: legacyRoot, dataDirOverridden: dataDirOverridden,
		runtimeSettingsFromDB: true,
		browserPath:           os.Getenv("CHROME_PATH"), browserPathEnv: os.Getenv("CHROME_PATH") != "",
		timeoutEnv: os.Getenv("JOB_TIMEOUT") != "", retainEnv: os.Getenv("RETENTION") != "",
		downloadSlots: 4, downloadSlotsEnv: os.Getenv("DOWNLOAD_SLOTS") != "",
		token: os.Getenv("API_TOKEN"), origins: map[string]bool{}, hosts: map[string]bool{},
	}
	host, port, err := net.SplitHostPort(c.addr)
	if err != nil {
		return c, errors.New("ADDR must be a host:port address")
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 1 || p > 65535 {
		return c, errors.New("ADDR must specify a valid port")
	}
	ip := net.ParseIP(host)
	loopback := host == "localhost" || (ip != nil && ip.IsLoopback())
	if strings.ContainsAny(c.token, " \t\r\n") || (!loopback && len(c.token) < 32) {
		return c, errors.New("non-loopback binding requires API_TOKEN of at least 32 characters; tokens cannot contain whitespace")
	}
	origins := defaultDevOrigins()
	if configured := strings.TrimSpace(os.Getenv("ALLOWED_ORIGINS")); configured != "" {
		origins = strings.Split(configured, ",")
	}
	for _, origin := range origins {
		origin = strings.TrimSpace(origin)
		u, e := url.Parse(origin)
		if e != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || strings.Contains(origin, "*") {
			return c, errors.New("ALLOWED_ORIGINS must contain exact HTTP(S) origins without trailing slashes")
		}
		c.origins[origin] = true
	}
	if loopback {
		// The bundled UI is same-origin with the configured listener. Vite emits
		// crossorigin attributes for hashed assets, so browsers may send an Origin
		// header even when loading those same-origin files. Always allow the
		// listener's loopback authorities at its actual port; network-visible
		// bindings still require explicit ALLOWED_ORIGINS/ALLOWED_HOSTS.
		for _, h := range []string{"localhost", "127.0.0.1", "::1", host} {
			authority := strings.ToLower(net.JoinHostPort(h, port))
			c.hosts[authority] = true
			c.origins["http://"+authority] = true
		}
	}
	for _, h := range strings.Split(os.Getenv("ALLOWED_HOSTS"), ",") {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" {
			continue
		}
		u, e := url.Parse("http://" + h)
		if e != nil || u.Host != h || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(h, "* \t\r\n") {
			return c, errors.New("ALLOWED_HOSTS must contain exact host[:port] authorities")
		}
		c.hosts[h] = true
	}
	if !loopback && len(c.hosts) == 0 {
		return c, errors.New("non-loopback binding also requires explicit ALLOWED_HOSTS")
	}
	c.maxJobs, err = strconv.Atoi(env("MAX_JOBS", "32"))
	if err != nil || c.maxJobs < 1 || c.maxJobs > 1000 {
		return c, errors.New("MAX_JOBS must be between 1 and 1000")
	}
	jobTimeout := strings.TrimSpace(os.Getenv("JOB_TIMEOUT"))
	c.timeout, err = parseJobTimeoutSetting(jobTimeout)
	if err != nil {
		return c, errors.New("JOB_TIMEOUT must be 'none', 0, or at least 1s")
	}
	retention := strings.TrimSpace(env("RETENTION", "never"))
	c.retain, err = parseRetentionSetting(retention)
	if err != nil {
		return c, errors.New("RETENTION must be 'never', zero, or at least 5m")
	}
	c.downloadSlots, err = strconv.Atoi(env("DOWNLOAD_SLOTS", "4"))
	if err != nil || c.downloadSlots < 1 || c.downloadSlots > 16 {
		return c, errors.New("DOWNLOAD_SLOTS must be between 1 and 16")
	}
	return c, nil
}

func randomID(bytes int) string {
	b := make([]byte, bytes)
	if _, err := rand.Read(b); err != nil {
		panic("secure random generator unavailable")
	}
	return hex.EncodeToString(b)
}

// newServer opens private storage and SQLite, loads preferences/history, and
// queues interrupted jobs for recovery before returning the HTTP handler state.
func newServer(c config) (*server, error) {
	c.mediaAuth = mediaAuthFile(os.Getenv("YTDL_MEDIA_AUTH_FILE"))
	if _, err := c.mediaAuth.read(); err != nil {
		return nil, err
	}
	root, err := filepath.Abs(c.root)
	if err != nil {
		return nil, errors.New("invalid DATA_DIR")
	}
	if err = os.MkdirAll(root, 0700); err != nil {
		return nil, errors.New("cannot create private DATA_DIR")
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return nil, errors.New("DATA_DIR must be a real private directory with mode 0700")
	}
	if err := checkPrivateDataDirACL(root); err != nil {
		return nil, fmt.Errorf("DATA_DIR must be private to the current Windows user: %w", err)
	}
	c.root = root
	cleanupStaleMP3Previews(root, 0)
	store, err := openJobStore(root)
	if err != nil {
		return nil, err
	}
	settings, err := store.loadAppSettings()
	if err != nil {
		_ = store.close()
		return nil, errors.New("cannot load application preferences")
	}
	if c.runtimeSettingsFromDB {
		if !c.timeoutEnv {
			c.timeout, err = parseJobTimeoutSetting(settings.JobTimeout)
			if err != nil {
				_ = store.close()
				return nil, fmt.Errorf("invalid saved job timeout: %w", err)
			}
		}
		if !c.retainEnv {
			c.retain, err = parseRetentionSetting(settings.Retention)
			if err != nil {
				_ = store.close()
				return nil, fmt.Errorf("invalid saved retention: %w", err)
			}
		}
		if !c.browserPathEnv {
			c.browserPath = settings.ChromePath
		}
		if !c.downloadSlotsEnv {
			c.downloadSlots = settings.DownloadSlots
		}
	} else {
		if c.downloadSlots < 1 {
			c.downloadSlots = settings.DownloadSlots
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	browserPool := newChromeBrowserPool(ctx, c.browserPath)
	s := &server{
		cfg: c, settings: settings, jobs: map[string]*jobState{}, tickets: map[string]ticket{},
		slots: make(chan struct{}, c.downloadSlots), scheduleChanged: make(chan struct{}),
		ctx: ctx, stop: cancel, cancelService: cancel,
		store:           store,
		bandwidth:       newBandwidthLimiter(settings.BandwidthLimitBytesPerSec),
		events:          newEventBroker(),
		engine:          newNativePlaceholderClient(),
		rangeHTTPClient: nativeRangeHTTPClient(0),
		browserFactory:  browserPool.Acquire,
	}
	// Browser E2E fixtures are compiled only with the e2e build tag. The normal
	// production executable links a no-op implementation and therefore cannot
	// switch away from the native YouTube client through environment variables.
	configureE2EFixture(s)
	s.stop = func() {
		cancel()
		s.wg.Wait()
		if s.rangeHTTPClient != nil {
			s.rangeHTTPClient.CloseIdleConnections()
		}
		closeSharedProfileTransports()
		_ = browserPool.Close()
		if s.persistenceWriter != nil {
			s.persistenceWriter.close()
		}
		_ = store.close()
		cleanupStaleMP3Previews(s.cfg.root, 0)
	}
	if err := s.reconcileLibrary(); err != nil {
		s.stop()
		return nil, fmt.Errorf("reconcile library: %w", err)
	}
	if err := store.backfillLibrarySources(); err != nil {
		s.stop()
		return nil, fmt.Errorf("backfill library: %w", err)
	}
	loaded, err := store.loadActiveJobs(root)
	if err != nil {
		_ = store.close()
		return nil, errors.New("cannot load active downloads")
	}
	// The scheduler scans queued jobs when it starts; no per-job wake token
	// or fixed-size channel is needed for resumed jobs.
	for _, saved := range loaded {
		j := &jobState{Job: saved.job, dir: saved.dir, done: saved.done, fileItems: fileIndexes(saved.items), fileGroups: fileGroupIndexes(saved.items), cancelRequested: saved.cancelled}
		s.jobs[j.ID] = j
		s.order = append(s.order, j.ID)
	}
	s.persistenceWriter = newPersistenceWriter(store)
	return s, nil
}

func fatalStartup(err error) {
	log.Print(err)
	showStartupError(err.Error())
	os.Exit(1)
}

type requestTracker struct {
	mu      sync.Mutex
	active  int
	closing bool
	idle    chan struct{}
}

func newRequestTracker() *requestTracker { return &requestTracker{} }

func (t *requestTracker) begin() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closing {
		return false
	}
	t.active++
	return true
}

func (t *requestTracker) end() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active > 0 {
		t.active--
	}
	if t.closing && t.active == 0 && t.idle != nil {
		close(t.idle)
		t.idle = nil
	}
}

func (t *requestTracker) stop() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closing = true
	if t.active == 0 && t.idle != nil {
		close(t.idle)
		t.idle = nil
	}
}

func (t *requestTracker) activeCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active
}

func (t *requestTracker) wait(ctx context.Context) error {
	t.mu.Lock()
	if t.active == 0 {
		t.mu.Unlock()
		return nil
	}
	if t.idle == nil {
		t.idle = make(chan struct{})
	}
	idle := t.idle
	t.mu.Unlock()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// shutdownHTTPServer stops accepting requests, cancels the service/worker
// context so request-scoped handlers can exit, and drains active handlers
// before the caller closes storage. The graceful phase and the post-force
// drain phase are both bounded.
func shutdownHTTPServer(h *http.Server, tracker *requestTracker, cancelService func(), timeout, drainTimeout time.Duration) error {
	if tracker != nil {
		tracker.stop()
	}
	if cancelService != nil {
		cancelService()
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	shutdownErr := h.Shutdown(ctx)
	cancel()
	var errs []error
	if shutdownErr != nil {
		errs = append(errs, fmt.Errorf("graceful shutdown: %w", shutdownErr))
		if err := h.Close(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs = append(errs, fmt.Errorf("force close: %w", err))
		}
	}
	if tracker != nil {
		if drainTimeout <= 0 {
			drainTimeout = timeout
		}
		drainCtx, drainCancel := context.WithTimeout(context.Background(), drainTimeout)
		drainErr := tracker.wait(drainCtx)
		drainCancel()
		if drainErr != nil {
			active := tracker.activeCount()
			log.Printf("HTTP shutdown abandoned %d active handler(s) after %s: %v", active, drainTimeout, drainErr)
			errs = append(errs, fmt.Errorf("wait for active handlers: %w", drainErr))
		}
	}
	return errors.Join(errs...)
}

// main owns listener lifetime and shutdown. The UI is opened only after the
// configured listener is bound; `ADDR` determines the browser URL.
func runBrowserApplication() {
	runBrowserApplicationArgs(os.Args[1:])
}

func runBrowserApplicationArgs(args []string) {
	options, err := parseRuntimeOptions(args)
	if err != nil {
		log.Printf("%v\n%s", err, runtimeUsage())
		showStartupError(err.Error() + "\n\n" + runtimeUsage())
		os.Exit(2)
	}
	if options.help {
		fmt.Print(runtimeUsage())
		return
	}
	if options.version {
		build := currentBuildInfo()
		fmt.Printf("youtube-downloader %s (commit %s, built %s)\n", build.Version, build.Commit, build.Date)
		return
	}

	c, err := loadConfig()
	if err != nil {
		fatalStartup(err)
	}
	if options.migrateLegacyData {
		if err := migrateLegacyData(c.legacyRoot, c.root); err != nil {
			fatalStartup(err)
		}
		log.Printf("Legacy data copied to %s; the original directory was left in place.", c.root)
		return
	}
	if !c.dataDirOverridden && legacyDataAvailable(c.legacyRoot, c.root) {
		log.Printf("Legacy download data was found at %s. Close any running downloader and run --migrate-legacy-data to copy it into %s; the original data will be kept.", c.legacyRoot, c.root)
	}
	s, err := newServer(c)
	if err != nil {
		fatalStartup(err)
	}
	listener, err := net.Listen("tcp", c.addr)
	if err != nil {
		s.stop()
		fatalStartup(err)
	}
	tracker := newRequestTracker()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !tracker.begin() {
			http.Error(w, "Downloader service is stopping", http.StatusServiceUnavailable)
			return
		}
		defer tracker.end()
		s.ServeHTTP(w, r)
	})
	h := &http.Server{Addr: c.addr, Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 16384}
	h.RegisterOnShutdown(s.events.close)
	s.start()
	stopping, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- h.Serve(listener) }()
	uiURL := browserURL(c.addr)
	log.Printf("Downloader API listening on %s", c.addr)
	if automaticBrowserEnabled(options, os.Getenv("NO_BROWSER")) {
		if err := openBrowser(uiURL); err != nil {
			log.Printf("Could not open web UI automatically: %v", err)
		}
	} else {
		log.Printf("Background/no-browser mode active; open %s to use the UI", uiURL)
	}
	select {
	case <-stopping.Done():
	case serveErr := <-result:
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			log.Printf("HTTP listener stopped: %v", serveErr)
		} else {
			log.Print("HTTP listener stopped")
		}
	}
	if err := shutdownHTTPServer(h, tracker, s.cancelService, 10*time.Second, 5*time.Second); err != nil {
		log.Printf("HTTP shutdown: %v", err)
	}
	s.stop()
	s.wg.Wait()
}
