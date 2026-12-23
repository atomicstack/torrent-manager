package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/atomicstack/torrent-manager/internal/api"
	"github.com/atomicstack/torrent-manager/internal/feed"
	"github.com/atomicstack/torrent-manager/internal/savedir"
	"github.com/atomicstack/torrent-manager/internal/watchlist"
)

// Poll over the existing outbound service connection. No public tmweb port
// or copy of tracker credentials on the seed host is needed.
func (s *Seedctl) serveFetches(ctx context.Context, feeds []watchlist.Feed, shows []feed.ShowRule) {
	for ctx.Err() == nil {
		if s.fetchOnce(ctx, feeds, shows, http.DefaultTransport) != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
			}
		}
	}
}

func (s *Seedctl) fetchOnce(ctx context.Context, feeds []watchlist.Feed, shows []feed.ShowRule, transport http.RoundTripper) error {
	poll, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	catalog := api.FeedCatalog{Sources: feedSources(feeds), Categories: make(map[string]string), Shows: make(map[string]string)}
	for _, f := range feeds {
		catalog.Categories[f.Name] = f.Category
	}
	for _, show := range shows {
		if show.Category != "tv" {
			continue
		}
		name := show.Directory
		if name == "" {
			name = savedir.NormaliseShow(show.Name)
		}
		catalog.Shows[show.Name] = name
	}
	sources, err := json.Marshal(catalog)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(poll, http.MethodPost, s.base+"/v1/fetch/next?catalog=1", bytes.NewReader(sources))
	if err != nil {
		return err
	}
	resp, err := s.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 204 {
		return nil
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("fetch poll status %d", resp.StatusCode)
	}
	var job api.FetchRequest
	if err := json.NewDecoder(resp.Body).Decode(&job); err != nil {
		return err
	}
	if job.ID == "" || strings.ContainsAny(job.ID, "./?#%") {
		return fmt.Errorf("invalid fetch id")
	}
	// An empty reply reports a failed fetch without disclosing any URL or cookie.
	body := fetchRemoteFile(ctx, job, feeds, transport)
	send, stop := context.WithTimeout(ctx, 8*time.Second)
	defer stop()
	req, err = http.NewRequestWithContext(send, http.MethodPost, s.base+"/v1/fetch/"+job.ID, bytes.NewReader(body))
	if err != nil {
		return err
	}
	result, err := s.hc.Do(req)
	if err != nil {
		return err
	}
	defer result.Body.Close()
	if result.StatusCode != 204 {
		return fmt.Errorf("fetch response status %d", result.StatusCode)
	}
	return nil
}

// Send the feed cookie only to the configured HTTPS origin. Never follow
// redirects or use the mTLS transport for tracker requests.
func fetchRemoteFile(ctx context.Context, job api.FetchRequest, feeds []watchlist.Feed, transport http.RoundTripper) []byte {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, job.Link, nil)
	if err != nil || req.URL.Scheme != "https" || req.URL.User != nil {
		return nil
	}
	for _, feed := range feeds {
		if feed.Name != job.Feed {
			continue
		}
		origin, err := url.Parse(feed.URL)
		if err != nil || origin.Scheme != "https" || !strings.EqualFold(origin.Host, req.URL.Host) {
			return nil
		}
		if feed.CookieEnv != "" {
			cookie := os.Getenv(feed.CookieEnv)
			if cookie == "" {
				return nil
			}
			req.Header.Set("Cookie", cookie)
		}
		client := http.Client{Transport: transport, Timeout: 22 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := client.Do(req)
		if err != nil {
			return nil
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return nil
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, (8<<20)+1))
		if err != nil || len(data) > 8<<20 {
			return nil
		}
		return data
	}
	return nil
}

// Keep tracker credentials out of the phone's selector. Many RSS feeds
// encode passkeys in paths as well as queries, so keep only known paths.
func feedSources(feeds []watchlist.Feed) map[string]string {
	sources := make(map[string]string)
	for _, feed := range feeds {
		u, err := url.Parse(feed.URL)
		if err != nil || feed.Name == "" || u.Scheme != "https" || u.Host == "" {
			continue
		}
		label := "https://" + strings.ToLower(u.Host)
		switch u.Path {
		case "/rss", "/rss.php", "/rss/feed", "/feed", "/feed.php":
			label += u.Path
		}
		sources[feed.Name] = label
	}
	return sources
}
