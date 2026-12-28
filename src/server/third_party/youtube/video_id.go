package youtube

import (
	"net/url"
	"regexp"
	"strings"
)

var youtubeVideoIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)

func validateVideoID(id string) (string, error) {
	if len(id) < 11 {
		return "", ErrVideoIDMinLength
	}
	if len(id) != 11 || !youtubeVideoIDPattern.MatchString(id) {
		return "", ErrInvalidCharactersInVideoID
	}
	return id, nil
}

func isYouTubeVideoHost(host string) bool {
	switch host {
	case "youtube.com", "www.youtube.com", "m.youtube.com", "music.youtube.com", "youtube-nocookie.com", "www.youtube-nocookie.com", "youtu.be":
		return true
	default:
		return false
	}
}

func looksLikeBareYouTubeURL(value string) bool {
	lower := strings.ToLower(value)
	for _, prefix := range []string{
		"youtube.com/", "www.youtube.com/", "m.youtube.com/", "music.youtube.com/",
		"youtube-nocookie.com/", "www.youtube-nocookie.com/", "youtu.be/",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// ExtractVideoID extracts the videoID from a YouTube video URL or a bare ID.
// Playlist and unrecognized URLs return an error instead of being misparsed.
func ExtractVideoID(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", ErrVideoIDMinLength
	}
	if youtubeVideoIDPattern.MatchString(value) {
		return value, nil
	}

	// A bare token that is not a URL must still satisfy the exact ID rules.
	if !strings.ContainsAny(value, "/:?&=%#") {
		return validateVideoID(value)
	}

	candidate := value
	if strings.HasPrefix(candidate, "//") {
		candidate = "https:" + candidate
	} else if !strings.Contains(candidate, "://") && looksLikeBareYouTubeURL(candidate) {
		candidate = "https://" + candidate
	}
	u, err := url.Parse(candidate)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil {
		return "", ErrInvalidCharactersInVideoID
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", ErrInvalidCharactersInVideoID
	}
	if u.RawPath != "" {
		return "", ErrInvalidCharactersInVideoID
	}
	host := strings.ToLower(u.Hostname())
	if !isYouTubeVideoHost(host) {
		return "", ErrInvalidCharactersInVideoID
	}
	if port := u.Port(); port != "" && port != "80" && port != "443" {
		return "", ErrInvalidCharactersInVideoID
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", ErrInvalidCharactersInVideoID
	}

	path := strings.TrimRight(u.Path, "/")
	if path == "" {
		path = "/"
	}
	list := query.Get("list")
	if host == "youtu.be" {
		if path == "/playlist" {
			return "", ErrInvalidPlaylist
		}
		parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
		if len(parts) != 1 || parts[0] == "" {
			if list != "" {
				return "", ErrInvalidPlaylist
			}
			return "", ErrInvalidCharactersInVideoID
		}
		return validateVideoID(parts[0])
	}

	if path == "/playlist" {
		return "", ErrInvalidPlaylist
	}
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	var id string
	switch {
	case path == "/watch":
		if len(query["v"]) > 1 {
			return "", ErrInvalidCharactersInVideoID
		}
		id = query.Get("v")
		if id == "" {
			if list != "" {
				return "", ErrInvalidPlaylist
			}
			return "", ErrInvalidCharactersInVideoID
		}
	case len(parts) == 2 && parts[0] == "embed" && parts[1] == "videoseries":
		return "", ErrInvalidPlaylist
	case len(parts) == 2 && (parts[0] == "embed" || parts[0] == "shorts" || parts[0] == "live" || parts[0] == "v"):
		id = parts[1]
	default:
		return "", ErrInvalidCharactersInVideoID
	}
	return validateVideoID(id)
}
