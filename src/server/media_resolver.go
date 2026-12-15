package main

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kkdai/youtube/v2"
)

func (e *youtubeExtractor) mediaLookup() *mediaResolver { return e.resolver }

type resolvedMedia struct {
	url   string
	grant *mediaGrant
}

// A resolver belongs to one operation. Parallel tracks share a single lookup,
// including when both reject the same generation and request a renewal.
type mediaResolver struct {
	retryAfter []time.Duration
	mu         sync.Mutex
	current    *mediaResult
	load       func(context.Context, string) youtube.FormatList
}

type mediaResult struct {
	received time.Time
	id       string
	ready    chan struct{}
	formats  youtube.FormatList
	expires  time.Time
}

func (r *mediaResolver) get(ctx context.Context, id string, rejected *mediaResult) *mediaResult {
	r.mu.Lock()
	current := r.current
	if current != nil && current.id == id && current != rejected && (current.expires.IsZero() || time.Now().Before(current.expires)) {
		r.mu.Unlock()
		select {
		case <-current.ready:
			return current
		case <-ctx.Done():
			return nil
		}
	}
	result := &mediaResult{id: id, ready: make(chan struct{})}
	r.current = result
	r.mu.Unlock()
	result.formats = r.load(ctx, id)
	r.mu.Lock()
	result.received = time.Now()
	result.expires = time.Now().Add(2 * time.Minute)
	if ctx.Err() != nil || len(result.formats) == 0 {
		result.expires = time.Now().Add(5 * time.Second)
	}
	close(result.ready)
	r.mu.Unlock()
	return result
}

func (r *mediaResult) match(f *youtube.Format) *resolvedMedia {
	if r == nil || f.LastModified == "" || f.ContentLength <= 0 {
		return nil
	}
	original, err := url.Parse(f.URL)
	if err != nil {
		return nil
	}
	kind, _, ok := formatType(f)
	if !ok || f.IsVoiceBoost {
		return nil
	}
	tags := original.Query().Get("xtags")
	variant := formatVariantKey(f)
	for i := range r.formats {
		candidate := &r.formats[i]
		if candidate.URL == "" || candidate.IsVoiceBoost || formatVariantKey(candidate) != variant {
			continue
		}
		u, err := url.Parse(candidate.URL)
		if err != nil || checkOutboundURL(u) != nil || u.EscapedPath() != "/videoplayback" || !strings.HasSuffix(strings.ToLower(u.Hostname()), ".googlevideo.com") || u.Fragment != "" {
			continue
		}
		q, err := url.ParseQuery(u.RawQuery)
		if err != nil || q.Has("sabr") || q.Has("range") || q.Get("itag") != formatItag(f.ItagNo) ||
			q.Get("clen") != strconv.FormatInt(f.ContentLength, 10) || q.Get("lmt") != f.LastModified ||
			q.Get("mime") != kind || q.Get("xtags") != tags {
			continue
		}
		ambiguous := false
		for _, values := range q {
			if len(values) != 1 {
				ambiguous = true
				break
			}
		}
		if ambiguous {
			continue
		}
		expires, err := strconv.ParseInt(q.Get("expire"), 10, 64)
		if err != nil || expires <= time.Now().Unix() {
			continue
		}
		if q.Get("c") != tvProfile.client.Name {
			continue
		}
		source := &resolvedMedia{}
		if q.Has("pot") {
			token := q.Get("pot")
			if !validGVSToken(token) {
				continue
			}
			source.grant = &mediaGrant{r.id, tvProfile.id, time.Unix(expires, 0), token}
			q.Del("pot")
			u.RawQuery = q.Encode()
		}
		source.url = u.String()
		return source
	}
	return nil
}
