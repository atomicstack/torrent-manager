package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/atomicstack/torrent-manager/internal/api"
	"github.com/atomicstack/torrent-manager/internal/watchlist"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRemoteFetch(t *testing.T) {
	t.Setenv("TEST_COOKIE", "example")
	tracker := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "example", r.Header.Get("Cookie"))
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "https://other.invalid", 302)
			return
		}
		_, _ = w.Write([]byte("torrent"))
	}))
	defer tracker.Close()
	feed := watchlist.Feed{Name: "one", Category: "movies", URL: tracker.URL + "/rss", CookieEnv: "TEST_COOKIE"}
	for _, tc := range []struct{ name, link, want string }{
		{"same origin", tracker.URL + "/file", "torrent"},
		{"redirect", tracker.URL + "/redirect", ""},
		{"other origin", "https://other.invalid/file", ""},
		{"plain http", "http://example.invalid", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done := make(chan string, 1)
			relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Empty(t, r.Header.Get("Cookie"))
				switch r.URL.Path {
				case "/v1/fetch/next":
					assert.Equal(t, "1", r.URL.Query().Get("catalog"))
					var posted struct{ Categories map[string]string }
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&posted))
					assert.Equal(t, "movies", posted.Categories["one"])
					_ = json.NewEncoder(w).Encode(api.FetchRequest{ID: "test", Feed: "one", Link: tc.link})
				case "/v1/fetch/test":
					data, _ := io.ReadAll(r.Body)
					done <- string(data)
					w.WriteHeader(204)
				default:
					t.Errorf("unexpected path")
					w.WriteHeader(400)
				}
			}))
			defer relay.Close()
			s := NewSeedctl(relay.URL, relay.Client())
			require.NoError(t, s.fetchOnce(t.Context(), []watchlist.Feed{feed}, nil, tracker.Client().Transport))
			require.Len(t, done, 1)
			assert.Equal(t, tc.want, <-done)
		})
	}
}

func TestFeedSources(t *testing.T) {
	sources := feedSources([]watchlist.Feed{
		{Name: "tv", URL: "https://user:example@tracker.invalid/rss.php?id=private#secret"},
		{Name: "movies", URL: "https://tracker.invalid/rss/feed?passkey=private"},
		{Name: "other", URL: "https://other.invalid/private/identifier?cookie=private"},
		{Name: "", URL: "https://invalid.invalid/rss"},
	})
	assert.Equal(t, map[string]string{"tv": "https://tracker.invalid/rss.php", "movies": "https://tracker.invalid/rss/feed", "other": "https://other.invalid"}, sources)
}
