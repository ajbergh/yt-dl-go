package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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

func (path mediaAuthFile) read() ([]mediaGrant, error) {
	if path == "" {
		return nil, nil
	}
	const maxBytes = 1 << 20
	name := string(path)
	if !filepath.IsAbs(name) || strings.HasPrefix(filepath.ToSlash(name), "//") {
		return nil, errMediaAuthFile
	}
	info, err := os.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxBytes ||
		(runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) || checkPrivateDataDirACL(name) != nil {
		return nil, errMediaAuthFile
	}
	f, err := os.Open(name)
	if err != nil {
		return nil, errMediaAuthFile
	}
	defer f.Close()
	if opened, err := f.Stat(); err != nil || !os.SameFile(info, opened) {
		return nil, errMediaAuthFile
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || len(data) > maxBytes {
		return nil, errMediaAuthFile
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var grants []mediaGrant
	if dec.Decode(&grants) != nil || grants == nil || dec.Decode(new(any)) != io.EOF {
		return nil, errMediaAuthFile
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
			return nil, errMediaAuthFile
		}
		seen[key] = true
	}
	return grants, nil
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

func (path mediaAuthFile) lookup(id, client string) *mediaGrant {
	grants, err := path.read()
	if err != nil {
		if os.Getenv("YTDL_TRACE_PERFORMANCE") != "" {
			log.Print(errMediaAuthFile)
		}
		return nil
	}
	for i := range grants {
		g := &grants[i]
		if g.VideoID == id && g.Client == client && time.Now().Before(g.ExpiresAt) {
			return g
		}
	}
	return nil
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
