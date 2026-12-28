package youtube

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	sjson "github.com/bitly/go-simplejson"
)

var (
	playlistIDRegex    = regexp.MustCompile("^[A-Za-z0-9_-]{2,200}$")
	playlistInURLRegex = regexp.MustCompile("[&?]list=([A-Za-z0-9_-]{2,200})(&.*)?$")
)

type Playlist struct {
	ID          string
	Title       string
	Description string
	Author      string
	Videos      []*PlaylistEntry
}

type PlaylistEntry struct {
	ID         string
	Title      string
	Author     string
	Duration   time.Duration
	Thumbnails Thumbnails
}

func extractPlaylistID(url string) (string, error) {
	if playlistIDRegex.Match([]byte(url)) {
		return url, nil
	}

	matches := playlistInURLRegex.FindStringSubmatch(url)

	if matches != nil {
		return matches[1], nil
	}

	return "", ErrInvalidPlaylist
}

// structs for playlist extraction

// Title: metadata.playlistMetadataRenderer.title | sidebar.playlistSidebarRenderer.items[0].playlistSidebarPrimaryInfoRenderer.title.runs[0].text
// Description: metadata.playlistMetadataRenderer.description
// Author: sidebar.playlistSidebarRenderer.items[1].playlistSidebarSecondaryInfoRenderer.videoOwner.videoOwnerRenderer.title.runs[0].text

// Videos: contents.twoColumnBrowseResultsRenderer.tabs[0].tabRenderer.content.sectionListRenderer.contents[0].itemSectionRenderer.contents[0].playlistVideoListRenderer.contents
// ID: .videoId
// Title: title.runs[0].text
// Author: .shortBylineText.runs[0].text
// Duration: .lengthSeconds
// Thumbnails .thumbnails

// TODO?: Author thumbnails: sidebar.playlistSidebarRenderer.items[0].playlistSidebarPrimaryInfoRenderer.thumbnailRenderer.playlistVideoThumbnailRenderer.thumbnail.thumbnails
func (p *Playlist) parsePlaylistInfo(ctx context.Context, client *Client, body []byte) (err error) {
	var j *sjson.Json
	j, err = sjson.NewJson(body)
	if err != nil {
		return err
	}

	defer func() {
		stack := debug.Stack()
		if r := recover(); r != nil {
			err = fmt.Errorf("JSON parsing error: %v\n%s", r, stack)
		}
	}()

	renderer := j.GetPath("alerts").GetIndex(0).GetPath("alertRenderer")
	if renderer != nil && renderer.GetPath("type").MustString() == "ERROR" {
		message := renderer.GetPath("text", "runs").GetIndex(0).GetPath("text").MustString()

		return ErrPlaylistStatus{Reason: message}
	}

	// Metadata can be located in multiple places depending on client type.
	// playlistMetadataRenderer is the documented metadata shape; header and
	// playlistHeaderRenderer are legacy/client-specific fallbacks.
	var metadata, header *sjson.Json
	if node, ok := j.CheckGet("metadata"); ok {
		metadata = node
	}
	if node, ok := j.CheckGet("header"); ok {
		header = node
	}
	if metadata == nil && header == nil {
		return fmt.Errorf("no playlist header / metadata found")
	}

	var renderers []*sjson.Json
	addRenderer := func(node *sjson.Json, key string) {
		if node == nil {
			return
		}
		if renderer, ok := node.CheckGet(key); ok && isValidJSON(renderer) {
			renderers = append(renderers, renderer)
		}
	}
	addRenderer(metadata, "playlistMetadataRenderer")
	addRenderer(metadata, "playlistHeaderRenderer")
	addRenderer(header, "playlistHeaderRenderer")
	addRenderer(header, "playlistMetadataRenderer")
	if len(renderers) == 0 {
		if metadata != nil {
			renderers = append(renderers, metadata)
		}
		if header != nil {
			renderers = append(renderers, header)
		}
	}

	var title, description, owner string
	for _, renderer := range renderers {
		if title == "" {
			title = sjsonGetText(renderer, "title")
		}
		if description == "" {
			description = sjsonGetText(renderer, "description", "descriptionText")
		}
		if owner == "" {
			owner = sjsonGetText(renderer, "owner", "ownerText")
		}
	}

	p.Title = title
	p.Description = description
	p.Author = j.GetPath("sidebar", "playlistSidebarRenderer", "items").GetIndex(1).
		GetPath("playlistSidebarSecondaryInfoRenderer", "videoOwner", "videoOwnerRenderer", "title", "runs").
		GetIndex(0).Get("text").MustString()

	if len(p.Author) == 0 {
		p.Author = owner
	}

	contents, ok := j.CheckGet("contents")
	if !ok {
		return fmt.Errorf("contents not found in json body")
	}

	// contents can have different keys with same child structure
	firstPart := getFirstKeyJSON(contents).GetPath("tabs").GetIndex(0).
		GetPath("tabRenderer", "content", "sectionListRenderer", "contents").GetIndex(0)

	// This extra nested item is only set with the web client
	if n := firstPart.GetPath("itemSectionRenderer", "contents").GetIndex(0); isValidJSON(n) {
		firstPart = n
	}

	vJSON, err := firstPart.GetPath("playlistVideoListRenderer", "contents").MarshalJSON()
	if err != nil {
		return err
	}

	if len(vJSON) <= 4 {
		return fmt.Errorf("no video data found in JSON")
	}

	entries, continuation, err := extractPlaylistEntries(vJSON)
	if err != nil {
		return err
	}

	if len(continuation) == 0 {
		continuation = getContinuation(firstPart.Get("playlistVideoListRenderer"))
	}

	if len(entries) == 0 {
		return fmt.Errorf("no videos found in playlist")
	}

	p.Videos = entries

	seenContinuations := make(map[string]struct{})
	for continuation != "" {
		if _, seen := seenContinuations[continuation]; seen {
			break
		}
		seenContinuations[continuation] = struct{}{}
		data := prepareInnertubePlaylistData(continuation, true, *client.client)

		body, err := client.httpPostBodyBytes(ctx, "https://www.youtube.com/youtubei/v1/browse?key="+client.client.Key, data)
		if err != nil {
			return err
		}

		j, err := sjson.NewJson(body)
		if err != nil {
			return err
		}

		next := j.GetPath("onResponseReceivedActions").GetIndex(0).
			GetPath("appendContinuationItemsAction", "continuationItems")

		if !isValidJSON(next) {
			next = j.GetPath("continuationContents", "playlistVideoListContinuation", "contents")
		}

		vJSON, err := next.MarshalJSON()
		if err != nil {
			return err
		}

		entries, token, err := extractPlaylistEntries(vJSON)
		if err != nil {
			return err
		}

		if len(token) > 0 {
			continuation = token
		} else {
			continuation = getContinuation(j.GetPath("continuationContents", "playlistVideoListContinuation"))
		}

		p.Videos = append(p.Videos, entries...)
	}

	return err
}

func extractPlaylistEntries(data []byte) ([]*PlaylistEntry, string, error) {
	var vids []*videosJSONExtractor

	if err := json.Unmarshal(data, &vids); err != nil {
		return nil, "", err
	}

	entries := make([]*PlaylistEntry, 0, len(vids))

	var continuation string
	for _, v := range vids {
		if v.Renderer == nil {
			if v.Continuation.Endpoint.Command.Token != "" {
				continuation = v.Continuation.Endpoint.Command.Token
			}

			continue
		}

		entries = append(entries, v.PlaylistEntry())
	}

	return entries, continuation, nil
}

type videosJSONExtractor struct {
	Renderer *struct {
		ID        string   `json:"videoId"`
		Title     withRuns `json:"title"`
		Author    withRuns `json:"shortBylineText"`
		Duration  string   `json:"lengthSeconds"`
		Thumbnail struct {
			Thumbnails []Thumbnail `json:"thumbnails"`
		} `json:"thumbnail"`
	} `json:"playlistVideoRenderer"`
	Continuation struct {
		Endpoint struct {
			Command struct {
				Token string `json:"token"`
			} `json:"continuationCommand"`
		} `json:"continuationEndpoint"`
	} `json:"continuationItemRenderer"`
}

func (vje videosJSONExtractor) PlaylistEntry() *PlaylistEntry {
	ds, _ := strconv.Atoi(vje.Renderer.Duration)
	if ds < 0 {
		ds = 0
	}
	return &PlaylistEntry{
		ID:         vje.Renderer.ID,
		Title:      vje.Renderer.Title.String(),
		Author:     vje.Renderer.Author.String(),
		Duration:   time.Second * time.Duration(ds),
		Thumbnails: vje.Renderer.Thumbnail.Thumbnails,
	}
}

type withRuns struct {
	Runs []struct {
		Text string `json:"text"`
	} `json:"runs"`
	SimpleText string `json:"simpleText"`
}

func (wr withRuns) String() string {
	if len(wr.Runs) > 0 {
		var b strings.Builder
		for _, run := range wr.Runs {
			b.WriteString(run.Text)
		}
		return b.String()
	}
	return wr.SimpleText
}
