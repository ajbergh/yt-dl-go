package youtube

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"github.com/dop251/goja"
)

var tvPlayerPath = regexp.MustCompile(`/s/player/[A-Za-z0-9_-]+/tv-player-ias\.vflset/tv-player-ias\.js`)
var tvTimestamp = regexp.MustCompile(`signatureTimestamp:\s*(\d{4,8})`)

// TVFormats requests a fresh, public TV playback session. It deliberately
// avoids the process-wide visitor cache and any embedded-player fallback.
func (c *Client) TVFormats(ctx context.Context, id string) (FormatList, error) {
	if c.client == nil || c.client.Name != "TVHTML5" {
		return nil, ErrNoFormat
	}
	resp, err := c.httpGet(ctx, "https://www.youtube.com/tv")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	page, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	var visitor string
	for _, chunk := range bytes.Split(page, []byte("ytcfg.set("))[1:] {
		var config struct {
			Context inntertubeContext `json:"INNERTUBE_CONTEXT"`
		}
		if json.NewDecoder(bytes.NewReader(chunk)).Decode(&config) == nil && config.Context.Client.VisitorData != "" {
			visitor = config.Context.Client.VisitorData
			break
		}
	}
	if visitor == "" {
		return nil, ErrNoFormat
	}
	path := tvPlayerPath.Find(page)
	if path == nil {
		return nil, ErrSignatureTimestampNotFound
	}
	playerURL := "https://www.youtube.com" + string(path)
	js, err := c.httpGet(ctx, playerURL)
	if err != nil {
		return nil, err
	}
	defer js.Body.Close()
	if js.Request == nil || js.Request.URL.String() != playerURL {
		return nil, errTVPlayer
	}
	const maxScript = 4 << 20
	src, err := io.ReadAll(io.LimitReader(js.Body, maxScript+1))
	if err != nil {
		return nil, err
	}
	if len(src) > maxScript {
		return nil, errTVPlayer
	}
	match := tvTimestamp.FindSubmatch(src)
	if len(match) != 2 {
		return nil, ErrSignatureTimestampNotFound
	}
	timestamp, err := strconv.Atoi(string(match[1]))
	if err != nil {
		return nil, err
	}
	c.visitorId.value = visitor
	c.visitorId.updated = time.Now()
	data := innertubeRequest{
		VideoID: id, Context: prepareInnertubeContext(*c.client),
		PlaybackContext: &playbackContext{ContentPlaybackContext: contentPlaybackContext{
			SignatureTimestamp: timestamp, HTML5Preference: "HTML5_PREF_WANTS",
		}},
	}
	res, err := c.httpPost(ctx, "https://www.youtube.com/youtubei/v1/player?prettyPrint=false", data)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	var player playerResponseData
	if err := json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&player); err != nil {
		return nil, err
	}
	v := Video{ID: id}
	if err := v.isVideoFromPageDownloadable(player); err != nil {
		return nil, err
	}
	if player.VideoDetails.VideoID != id {
		return nil, ErrNoFormat
	}
	formats := append(player.StreamingData.Formats, player.StreamingData.AdaptiveFormats...)
	var program *goja.Program
	decoded := map[string]string{}
	for i := range formats {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		f := &formats[i]
		u, err := url.Parse(f.URL)
		if err != nil {
			continue
		}
		q, err := url.ParseQuery(u.RawQuery)
		if err != nil || len(q["n"]) > 1 || q.Get("c") != "TVHTML5" {
			f.URL = ""
			continue
		}
		n := q.Get("n")
		if n == "" {
			continue
		}
		if decoded[n] == "" {
			if len(decoded) >= 8 || len(n) > 512 {
				return nil, errTVPlayer
			}
			if program == nil {
				program, err = cachedTVPlayer(src)
				if err != nil {
					return nil, errTVPlayer
				}
			}
			decoded[n], err = runTVPlayer(ctx, program, n)
			if err != nil {
				return nil, err
			}
		}
		q.Set("n", decoded[n])
		u.RawQuery = q.Encode()
		f.URL = u.String()
	}
	return formats, nil
}
