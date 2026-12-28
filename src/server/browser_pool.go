package main

import (
	"context"
	"log"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/chromedp/chromedp"
)

const (
	browserPoolIdleTimeout  = 2 * time.Minute
	browserPoolStartTimeout = 60 * time.Second
	defaultMaxBrowserTabs   = 6
)

type browserPoolLauncher func(context.Context) (context.Context, context.CancelFunc, context.CancelFunc, error)
type browserPoolTabFactory func(context.Context) (context.Context, context.CancelFunc)

// browserPool owns one Chrome process. Each acquired provider has an isolated
// tab and capture state; closing a provider never closes the shared process.
type browserPool struct {
	ctx         context.Context
	mu          sync.Mutex
	closed      bool
	active      int
	maxTabs     int
	tabSlots    chan struct{}
	root        context.Context
	rootClose   context.CancelFunc
	allocClose  context.CancelFunc
	launching   chan struct{}
	idleTimer   *time.Timer
	idleTimeout time.Duration
	launch      browserPoolLauncher
	newTab      browserPoolTabFactory
}

func configuredMaxBrowserTabs(explicit int) int {
	if explicit > 0 {
		return explicit
	}
	if value, err := strconv.Atoi(os.Getenv("BROWSER_TABS")); err == nil && value >= 1 && value <= 16 {
		return value
	}
	return defaultMaxBrowserTabs
}

func (p *browserPool) tabSlotChannelLocked() chan struct{} {
	if p.tabSlots == nil {
		p.tabSlots = make(chan struct{}, configuredMaxBrowserTabs(p.maxTabs))
	}
	return p.tabSlots
}

func newChromeBrowserPool(ctx context.Context, executable string) *browserPool {
	return &browserPool{
		ctx: ctx, idleTimeout: browserPoolIdleTimeout,
		launch: func(parent context.Context) (context.Context, context.CancelFunc, context.CancelFunc, error) {
			return launchChromeBrowser(parent, executable)
		},
		newTab: func(parent context.Context) (context.Context, context.CancelFunc) {
			return chromedp.NewContext(parent)
		},
	}
}

func (p *browserPool) Acquire(ctx context.Context) (browserMediaProvider, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	if p.closed || p.ctx.Err() != nil || ctx.Err() != nil {
		p.mu.Unlock()
		return nil, errBrowserUnavailable
	}
	slots := p.tabSlotChannelLocked()
	p.mu.Unlock()
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return nil, errBrowserUnavailable
	case <-p.ctx.Done():
		return nil, errBrowserUnavailable
	}
	slotReleased := false
	releaseSlot := func() {
		if !slotReleased {
			slotReleased = true
			<-slots
		}
	}
	for {
		p.mu.Lock()
		if p.closed || p.ctx.Err() != nil || ctx.Err() != nil {
			p.mu.Unlock()
			releaseSlot()
			return nil, errBrowserUnavailable
		}
		if p.idleTimer != nil {
			p.idleTimer.Stop()
			p.idleTimer = nil
		}
		// A crashed or disconnected browser can leave its root context cached.
		// Never hand new downloads tabs backed by that dead process.
		if p.root != nil && !browserSessionAlive(p.root) {
			cleanup := p.detachRootLocked()
			p.mu.Unlock()
			cleanup()
			continue
		}
		if p.root != nil {
			leaseCtx, leaseCancel := p.newTab(p.root)
			leasedRoot := p.root
			p.active++
			p.mu.Unlock()
			stopCaller := context.AfterFunc(ctx, leaseCancel)
			var releaseOnce sync.Once
			release := func() {
				releaseOnce.Do(func() {
					stopCaller()
					leaseCancel()
					p.release(leasedRoot)
					<-slots
				})
			}
			slotReleased = true
			provider := &chromeBrowserProvider{ctx: leaseCtx, cancel: leaseCancel, release: release, reopen: p.Acquire}
			provider.tabClean.Store(true)
			return provider, nil
		}
		if p.launching != nil {
			wait := p.launching
			p.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				releaseSlot()
				return nil, errBrowserUnavailable
			case <-p.ctx.Done():
				releaseSlot()
				return nil, errBrowserUnavailable
			}
		}
		launching := make(chan struct{})
		p.launching = launching
		launchParent := context.WithoutCancel(p.ctx)
		p.mu.Unlock()

		// The pool owns process shutdown. Job/server cancellation still stops
		// leases, but must not kill the CDP connection before Browser.close.
		root, rootClose, allocClose, err := p.launch(launchParent)

		p.mu.Lock()
		p.launching = nil
		close(launching)
		if err != nil {
			p.mu.Unlock()
			if rootClose != nil {
				rootClose()
			}
			if allocClose != nil {
				allocClose()
			}
			releaseSlot()
			return nil, errBrowserUnavailable
		}
		if p.closed || p.ctx.Err() != nil {
			p.mu.Unlock()
			closeBrowserRoot(root, rootClose, allocClose, 10*time.Second)
			releaseSlot()
			return nil, errBrowserUnavailable
		}
		p.root, p.rootClose, p.allocClose = root, rootClose, allocClose
		p.mu.Unlock()
	}
}

func browserSessionAlive(ctx context.Context) bool {
	if ctx == nil || ctx.Err() != nil {
		return false
	}
	if session := chromedp.FromContext(ctx); session != nil && session.Browser != nil {
		select {
		case <-session.Browser.LostConnection:
			return false
		default:
		}
	}
	return true
}

func (p *browserPool) release(leasedRoot context.Context) {
	p.mu.Lock()
	defer p.mu.Unlock()
	// A lease from a discarded process must not decrement the new browser's
	// active count or arm an idle timer while its replacement is downloading.
	if leasedRoot != p.root {
		return
	}
	if p.active > 0 {
		p.active--
	}
	if p.closed || p.active != 0 || p.root == nil {
		return
	}
	root := p.root
	p.idleTimer = time.AfterFunc(p.idleTimeout, func() {
		p.mu.Lock()
		if p.closed || p.active != 0 || p.root != root {
			p.mu.Unlock()
			return
		}
		cleanup := p.detachRootLocked()
		p.mu.Unlock()
		cleanup()
	})
}

func (p *browserPool) detachRootLocked() func() {
	root := p.root
	rootClose, allocClose := p.rootClose, p.allocClose
	p.root, p.rootClose, p.allocClose = nil, nil, nil
	p.active = 0
	if p.idleTimer != nil {
		p.idleTimer.Stop()
		p.idleTimer = nil
	}
	return func() {
		closeBrowserRoot(root, rootClose, allocClose, 10*time.Second)
	}
}

func closeBrowserRoot(root context.Context, rootClose, allocClose context.CancelFunc, maximum time.Duration) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if root != nil {
			if session := chromedp.FromContext(root); session != nil && session.Browser != nil && browserSessionAlive(root) {
				ctx, cancel := context.WithTimeout(context.WithoutCancel(root), 3*time.Second)
				// Cancel marks the close as graceful before sending Browser.close,
				// preventing connection-loss handling from killing a closing process.
				_ = chromedp.Cancel(ctx)
				cancel()
			}
		}
		if rootClose != nil {
			rootClose()
		}
		if allocClose != nil {
			allocClose()
		}
	}()
	timer := time.NewTimer(maximum)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		// OS process teardown can stall. It may continue in the background,
		// but must not hold the database or prevent the service restarting.
		log.Printf("browser shutdown exceeded %s; cleanup continues in background", maximum)
	}
}

func (p *browserPool) Close() error {
	p.mu.Lock()
	p.closed = true
	cleanup := p.detachRootLocked()
	p.mu.Unlock()
	cleanup()
	return nil
}
