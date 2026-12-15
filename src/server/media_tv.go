package main

import (
	"context"
	"log"
	"os"
	"time"

	"github.com/kkdai/youtube/v2"
)

var tvProfile = youtubeClientProfile{id: "tvhtml5", origin: "https://www.youtube.com", client: youtube.ClientInfo{
	Name: "TVHTML5", Version: "5.20260707",
	DeviceMake: "Samsung", DeviceModel: "UKS9800", OSName: "Tizen", OSVersion: "2.4.0",
	UserAgent: "Mozilla/5.0 (SMART-TV; Linux; Tizen 2.4.0) AppleWebKit/538.1 (KHTML, like Gecko) Version/2.4.0 TV Safari/538.1",
}}

// Request fresh delivery URLs without changing the extractor that selected
// the tracks. The original metadata and checkpoint identity stay intact.
func resolveTVMedia(ctx context.Context, id string) youtube.FormatList {
	if !videoID.MatchString(id) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	formats, err := withYouTubeProfile(tvProfile, 7*time.Second, func(client *youtube.Client) (youtube.FormatList, error) {
		return client.TVFormats(ctx, id)
	})
	if err != nil {
		if os.Getenv("YTDL_TRACE_PERFORMANCE") != "" {
			log.Printf("native TV metadata unavailable error_type=%T", err)
		}
		return nil
	}
	return formats
}
