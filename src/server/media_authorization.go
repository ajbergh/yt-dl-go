package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// mediaAuthFile is local operator configuration. Never add its contents to
// job settings, cached formats, browser sessions or persisted download parts.
type mediaAuthFile string

type mediaGrant struct {
	VideoID   string    `json:"videoId"`
	Client    string    `json:"client"`
	ExpiresAt time.Time `json:"expiresAt"`
	GVSToken  string    `json:"gvsToken"`
}

var errMediaAuthFile = errors.New("YTDL_MEDIA_AUTH_FILE must be an absolute path to a private, valid media authorization file")

const maxMediaAuthFileBytes = 1 << 20

type mediaAuthCacheEntry struct {
	info   os.FileInfo
	grants []mediaGrant
}

type mediaAuthCacheStore struct {
	mu      sync.Mutex
	entries map[string]*mediaAuthCacheEntry
}

var mediaAuthCache = mediaAuthCacheStore{entries: make(map[string]*mediaAuthCacheEntry)}

func cloneMediaGrants(grants []mediaGrant) []mediaGrant {
	if grants == nil {
		return nil
	}
	return append([]mediaGrant(nil), grants...)
}

func mediaAuthCacheEntryMatches(cached, current os.FileInfo) bool {
	if cached == nil || current == nil {
		return false
	}
	return cached.Size() == current.Size() &&
		cached.Mode() == current.Mode() &&
		cached.ModTime().Equal(current.ModTime()) &&
		os.SameFile(cached, current)
}

func (path mediaAuthFile) read() ([]mediaGrant, error) {
	grants, err := path.loadGrants()
	if err != nil {
		// Preserve the historical sentinel identity for callers of read;
		// lookupGrant exposes the detailed cause for callers that can handle it.
		if errors.Is(err, errMediaAuthFile) {
			return nil, errMediaAuthFile
		}
		return nil, err
	}
	return cloneMediaGrants(grants), nil
}

// loadGrants revalidates the cached file metadata on every lookup, but only
// re-reads, re-checks privacy/ACL and decodes the JSON when the file changes.
// Filesystem stat/open/ACL work runs outside the cache mutex so concurrent
// downloads do not serialize behind one global lock.
func (path mediaAuthFile) loadGrants() ([]mediaGrant, error) {
	if path == "" {
		return nil, nil
	}
	name := string(path)
	if !filepath.IsAbs(name) || strings.HasPrefix(filepath.ToSlash(name), "//") {
		return nil, errMediaAuthFile
	}
	info, err := os.Lstat(name)
	if err != nil {
		mediaAuthCache.mu.Lock()
		delete(mediaAuthCache.entries, name)
		mediaAuthCache.mu.Unlock()
		return nil, fmt.Errorf("%w: cannot stat media authorization file: %v", errMediaAuthFile, err)
	}
	mediaAuthCache.mu.Lock()
	entry := mediaAuthCache.entries[name]
	mediaAuthCache.mu.Unlock()
	if entry != nil && mediaAuthCacheEntryMatches(entry.info, info) {
		// Windows security descriptors can change without changing FileInfo
		// metadata, so revalidate the ACL/privacy on every cache hit.
		if err := checkPrivateDataDirACL(name); err != nil {
			mediaAuthCache.mu.Lock()
			delete(mediaAuthCache.entries, name)
			mediaAuthCache.mu.Unlock()
			return nil, fmt.Errorf("%w: media authorization file ACL is not private: %v", errMediaAuthFile, err)
		}
		return entry.grants, nil
	}
	grants, validatedInfo, err := readValidatedMediaAuthFile(name, info)
	if err != nil {
		mediaAuthCache.mu.Lock()
		delete(mediaAuthCache.entries, name)
		mediaAuthCache.mu.Unlock()
		return nil, err
	}
	mediaAuthCache.mu.Lock()
	mediaAuthCache.entries[name] = &mediaAuthCacheEntry{info: validatedInfo, grants: grants}
	mediaAuthCache.mu.Unlock()
	return grants, nil
}

func readValidatedMediaAuthFile(name string, info os.FileInfo) ([]mediaGrant, os.FileInfo, error) {
	if info == nil || !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%w: media authorization file must be a regular file", errMediaAuthFile)
	}
	if info.Size() > maxMediaAuthFileBytes {
		return nil, nil, fmt.Errorf("%w: media authorization file is too large", errMediaAuthFile)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return nil, nil, fmt.Errorf("%w: media authorization file permissions are not private", errMediaAuthFile)
	}
	if err := checkPrivateDataDirACL(name); err != nil {
		return nil, nil, fmt.Errorf("%w: media authorization file ACL is not private: %v", errMediaAuthFile, err)
	}
	f, err := os.Open(name)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: cannot open media authorization file: %v", errMediaAuthFile, err)
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, nil, fmt.Errorf("%w: cannot stat open media authorization file: %v", errMediaAuthFile, err)
	}
	if !os.SameFile(info, opened) {
		return nil, nil, fmt.Errorf("%w: media authorization file changed while opening", errMediaAuthFile)
	}
	if !opened.Mode().IsRegular() || opened.Size() > maxMediaAuthFileBytes ||
		(runtime.GOOS != "windows" && opened.Mode().Perm()&0077 != 0) {
		return nil, nil, fmt.Errorf("%w: media authorization file changed to an invalid file while opening", errMediaAuthFile)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxMediaAuthFileBytes+1))
	if err != nil {
		return nil, nil, fmt.Errorf("%w: cannot read media authorization file: %v", errMediaAuthFile, err)
	}
	if len(data) > maxMediaAuthFileBytes {
		return nil, nil, fmt.Errorf("%w: media authorization file is too large", errMediaAuthFile)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var grants []mediaGrant
	if dec.Decode(&grants) != nil || grants == nil || dec.Decode(new(any)) != io.EOF {
		return nil, nil, fmt.Errorf("%w: media authorization file has invalid JSON", errMediaAuthFile)
	}
	seen := make(map[[2]string]bool)
	for _, grant := range grants {
		key := [2]string{grant.VideoID, grant.Client}
		known := false
		for _, profile := range supportedYouTubeProfiles {
			if profile.id == grant.Client {
				known = true
				break
			}
		}
		if !known || !videoID.MatchString(grant.VideoID) || seen[key] || grant.ExpiresAt.IsZero() ||
			!validGVSToken(grant.GVSToken) {
			return nil, nil, fmt.Errorf("%w: media authorization file contains an invalid grant", errMediaAuthFile)
		}
		seen[key] = true
	}
	return grants, opened, nil
}

func validGVSToken(token string) bool {
	if token == "" || len(token) > 16384 || strings.ContainsAny(token, "\r\n") {
		return false
	}
	if _, err := base64.RawURLEncoding.DecodeString(token); err == nil {
		return true
	}
	_, err := base64.URLEncoding.DecodeString(token)
	return err == nil
}

// lookupGrant returns the matching grant and any configuration/read error so
// callers that can surface failures do not mistake them for a missing grant.
func (path mediaAuthFile) lookupGrant(id, client string) (*mediaGrant, error) {
	grants, err := path.loadGrants()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	for i := range grants {
		g := grants[i]
		if g.VideoID == id && g.Client == client && now.Before(g.ExpiresAt) {
			return &g, nil
		}
	}
	return nil, nil
}

func (path mediaAuthFile) lookup(id, client string) *mediaGrant {
	grant, err := path.lookupGrant(id, client)
	if err != nil {
		if os.Getenv("YTDL_TRACE_PERFORMANCE") != "" {
			log.Printf("media authorization unavailable: %v", err)
		}
		return nil
	}
	return grant
}

// Bind a private transport to this track only. Concurrent downloads share
// the underlying guarded connection pool, never the grant or mutable URLs.
func (path mediaAuthFile) client(base *http.Client, id string, profile youtubeClientProfile, itag int) *http.Client {
	return path.lookup(id, profile.id).client(base, profile, itag)
}

func (grant *mediaGrant) client(base *http.Client, profile youtubeClientProfile, itag int) *http.Client {
	if grant == nil || itag <= 0 || base.Transport == nil {
		return base
	}
	client := *base
	client.Transport = mediaGrantTransport{base.Transport, grant, profile.client.Name, formatItag(itag)}
	return &client
}

type mediaGrantTransport struct {
	base             http.RoundTripper
	grant            *mediaGrant
	clientName, itag string
}

func (tr mediaGrantTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	u := req.URL
	host := strings.ToLower(u.Hostname())
	if req.Method != http.MethodGet || req.Response != nil || checkOutboundURL(u) != nil ||
		(req.Host != "" && req.Host != u.Host) || u.EscapedPath() != "/videoplayback" ||
		(host != "googlevideo.com" && !strings.HasSuffix(host, ".googlevideo.com")) ||
		!time.Now().Before(tr.grant.ExpiresAt) {
		return tr.base.RoundTrip(req)
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || q.Has("pot") || q.Has("sabr") || len(q["c"]) != 1 || q.Get("c") != tr.clientName ||
		len(q["itag"]) != 1 || q.Get("itag") != tr.itag {
		return tr.base.RoundTrip(req)
	}
	// Only the wire request carries authorization. The caller's request,
	// including its URL used for redirect Referer and error reporting, stays clean.
	wire := req.Clone(req.Context())
	wire.URL.RawQuery += "&pot=" + url.QueryEscape(tr.grant.GVSToken)
	resp, err := tr.base.RoundTrip(wire)
	if err != nil {
		if req.Context().Err() != nil {
			return nil, req.Context().Err()
		}
		return nil, errRead
	}
	resp.Request = req
	if resp.StatusCode >= 300 && resp.StatusCode < 400 && resp.Header.Get("Location") != "" {
		// A redirect may echo the signed request URL. Do not let it
		// propagate a grant or a token-bearing error to another request.
		location, err := resp.Location()
		if err != nil || location.Query().Has("pot") || strings.Contains(location.String(), strings.TrimRight(tr.grant.GVSToken, "=")) {
			resp.Body.Close()
			return nil, errOutbound
		}
	}
	return resp, nil
}
