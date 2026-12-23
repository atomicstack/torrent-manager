package main

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/atomicstack/torrent-manager/internal/api"
	"github.com/stretchr/testify/require"
)

type liveStub struct {
	*stubClient
	changed atomic.Bool
	reads   atomic.Int32
}

func (s *liveStub) Transfers() ([]api.Transfer, error) {
	s.reads.Add(1)
	if s.changed.Load() {
		return []api.Transfer{{Hash: "A", Complete: true}, {Hash: "B"}, {Hash: "NEW"}}, nil
	}
	return []api.Transfer{{Hash: "A"}, {Hash: "B"}, {Hash: "OLD"}}, nil
}

func (s *liveStub) SetRunning(string, bool) error { s.changed.Store(true); return nil }

func TestTransferStream(t *testing.T) {
	c := &liveStub{}
	srv := httptest.NewServer(withGzip(newHandler(c, nil, nil, map[string]string{"tv": "/tv"})))
	defer srv.Close()
	defer srv.CloseClientConnections()
	client := &http.Client{Timeout: 2 * time.Second}
	type update struct {
		Transfers []api.Transfer
		Roots     []string
		Removed   []string
	}
	subscribe := func() func() update {
		res, err := client.Get(srv.URL + "/v1/transfers/stream")
		require.NoError(t, err)
		require.Equal(t, 200, res.StatusCode)
		require.Equal(t, "text/event-stream", res.Header.Get("Content-Type"))
		require.False(t, res.Uncompressed)
		reader := bufio.NewReader(res.Body)
		return func() update {
			line, err := reader.ReadString('\n')
			require.NoError(t, err)
			var msg update
			require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &msg))
			blank, err := reader.ReadString('\n')
			require.NoError(t, err)
			require.Equal(t, "\n", blank)
			return msg
		}
	}
	first, second := subscribe(), subscribe()
	for _, next := range []func() update{first, second} {
		msg := next()
		require.Len(t, msg.Transfers, 3)
		require.Equal(t, []string{"tv"}, msg.Roots)
	}
	before := c.reads.Load()
	res, err := client.Post(srv.URL+"/v1/torrents/"+strings.Repeat("a", 40)+"/start", "", nil)
	require.NoError(t, err)
	res.Body.Close()
	require.Equal(t, 204, res.StatusCode)
	for _, next := range []func() update{first, second} {
		msg := next()
		require.Nil(t, msg.Roots)
		require.ElementsMatch(t, []api.Transfer{{Hash: "A", Complete: true}, {Hash: "NEW"}}, msg.Transfers)
		require.Equal(t, []string{"OLD"}, msg.Removed)
	}
	require.Equal(t, before+1, c.reads.Load())
}
