package youtube

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

type playerConfig []byte

var basejsPattern = regexp.MustCompile(`(/s/player/[A-Za-z0-9_-]+/[A-Za-z0-9._/-]*/base\.js)`)

var sharedPlayerPath = struct {
	mu        sync.Mutex
	path      string
	expiredAt time.Time
	fetching  chan struct{}
}{}

func (c *Client) getPlayerConfig(ctx context.Context, videoID string) (playerConfig, error) {
	for {
		now := time.Now()
		sharedPlayerPath.mu.Lock()
		cachedPath := sharedPlayerPath.path
		cachedValid := cachedPath != "" && sharedPlayerPath.expiredAt.After(now)
		if cachedValid {
			sharedPlayerPath.mu.Unlock()
			if config := c.playerCache.Get(cachedPath); config != nil {
				return config, nil
			}
			sharedPlayerPath.mu.Lock()
		}
		if sharedPlayerPath.fetching != nil {
			wait := sharedPlayerPath.fetching
			sharedPlayerPath.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		fetching := make(chan struct{})
		sharedPlayerPath.fetching = fetching
		sharedPlayerPath.mu.Unlock()

		config, playerPath, err := c.fetchPlayerConfigUncached(ctx, videoID)

		sharedPlayerPath.mu.Lock()
		if err == nil && playerPath != "" {
			sharedPlayerPath.path = playerPath
			sharedPlayerPath.expiredAt = time.Now().Add(defaultCacheExpiration)
		}
		sharedPlayerPath.fetching = nil
		close(fetching)
		sharedPlayerPath.mu.Unlock()
		return config, err
	}
}

func (c *Client) fetchPlayerConfigUncached(ctx context.Context, videoID string) (playerConfig, string, error) {
	embedURL := fmt.Sprintf("https://youtube.com/embed/%s?hl=en", videoID)
	embedBody, err := c.httpGetBodyBytes(ctx, embedURL)
	if err != nil {
		return nil, "", err
	}

	// example: /s/player/f676c671/player_ias.vflset/en_US/base.js
	playerPath := string(basejsPattern.Find(embedBody))
	if playerPath == "" {
		return nil, "", errors.New("unable to find basejs URL in playerConfig")
	}

	// for debugging
	var artifactName string
	if artifactsFolder != "" {
		parts := strings.SplitN(playerPath, "/", 5)
		artifactName = "player-" + parts[3] + ".js"
		linkName := filepath.Join(artifactsFolder, "video-"+videoID+".js")
		if err := os.Symlink(artifactName, linkName); err != nil {
			log.Printf("unable to create symlink %s: %v", linkName, err)
		}
	}

	config := c.playerCache.Get(playerPath)
	if config != nil {
		return config, playerPath, nil
	}

	config, err = c.httpGetBodyBytes(ctx, "https://youtube.com"+playerPath)
	if err != nil {
		return nil, "", err
	}

	// for debugging
	if artifactName != "" {
		writeArtifact(artifactName, config)
	}

	c.playerCache.Set(playerPath, config)
	return config, playerPath, nil
}
