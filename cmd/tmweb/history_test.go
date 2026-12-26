package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/atomicstack/torrent-manager/internal/api"
	"github.com/atomicstack/torrent-manager/internal/savedir"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const histTestHash = "0EA489D285C26E4D3F164237DA21A664397C5C6C"

// historyStub is a seedctl that knows one movie item and its rounds.
func historyStub(t *testing.T, item api.ItemRecord, rounds []api.EnqueueRecord) http.Handler {
	t.Helper()
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/items":
			_ = json.NewEncoder(w).Encode(api.ItemsListResponse{Items: []api.ItemRecord{item}, Total: 1})
		case "/v1/enqueues":
			if r.URL.Query().Get("hash") != histTestHash {
				http.Error(w, "wrong hash", http.StatusBadRequest)
				return
			}
			if rounds == nil {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(api.EnqueueHistoryResponse{Rounds: rounds})
		case "/v1/dirs":
			_ = json.NewEncoder(w).Encode(api.DirsListResponse{})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(stub.Close)
	r, err := newRenderer()
	require.NoError(t, err)
	return newMux(NewSeedctl(stub.URL, stub.Client()),
		[]string{"HPJ (Movies)"}, nil,
		map[string]string{"HPJ (Movies)": "movies"},
		nil, savedir.Roots{TV: "/t/tv", Movies: "/t/movies"}, nil, r)
}

func histGet(t *testing.T, h http.Handler, path string) string {
	t.Helper()
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	return rr.Body.String()
}

var (
	histEnqueued = time.Date(2024, 7, 14, 20, 22, 44, 0, time.UTC).Unix()
	histRemoved  = time.Date(2026, 12, 26, 21, 0, 0, 0, time.UTC).Unix()
)

func removedItem() api.ItemRecord {
	return api.ItemRecord{
		FeedName: "HPJ (Movies)", GUID: "g1", Title: "Some.Film.2001.2160p", InfoHash: histTestHash,
		FirstSeenAt: histEnqueued, LastSeenAt: histEnqueued,
		Downloads: 1, RemovedAt: histRemoved,
	}
}

// the bug that started this: a torrent that was downloaded once and later
// deleted from rtorrent must be re-addable, and the dialog must say why it
// looks familiar.
func TestEnqueueConfirm_RemovedItemCanBeReEnqueued(t *testing.T) {
	h := historyStub(t, removedItem(), []api.EnqueueRecord{{
		ID: 7, InfoHash: histTestHash, SaveDir: "/t/movies/Some.Film", Source: "auto",
		EnqueuedAt: histEnqueued, RemovedAt: histRemoved,
	}})
	body := histGet(t, h, "/api/enqueue-confirm?feed=HPJ+%28Movies%29&guid=g1")

	assert.NotContains(t, body, "disabled", "the confirm button must be usable")
	assert.Contains(t, body, ">re-enqueue</button>")
	assert.Contains(t, body, "downloaded before")
	assert.Contains(t, body, "2024-07-14")
	assert.Contains(t, body, "removed 2026-12-26")
	assert.Contains(t, body, "auto")
	assert.Contains(t, body, `value="movies/Some.Film"`, "the previous location is proposed")
}

func TestEnqueueConfirm_EnqueuedItemSaysSo(t *testing.T) {
	it := removedItem()
	it.Enqueued, it.EnqueueSource, it.EnqueueSaveDir = true, "manual", "/t/movies/Second"
	it.Downloads, it.RemovedAt = 2, 0
	h := historyStub(t, it, []api.EnqueueRecord{
		{ID: 9, InfoHash: histTestHash, SaveDir: "/t/movies/Second", Source: "manual", EnqueuedAt: histRemoved + 60},
		{ID: 7, InfoHash: histTestHash, SaveDir: "/t/movies/Some.Film", Source: "auto", EnqueuedAt: histEnqueued, RemovedAt: histRemoved},
	})
	body := histGet(t, h, "/api/enqueue-confirm?feed=HPJ+%28Movies%29&guid=g1")

	assert.Contains(t, body, "disabled")
	assert.Contains(t, body, "already in rtorrent", "the reason is visible, not only a tooltip")
	assert.Contains(t, body, "in rtorrent now")
	assert.Contains(t, body, "removed 2026-12-26")
	assert.Contains(t, body, `value="movies/Second"`)
}

// history is decoration: when seedctl can't serve it the dialog still opens
// and still lets the item be re-enqueued.
func TestEnqueueConfirm_HistoryFailureStillRenders(t *testing.T) {
	h := historyStub(t, removedItem(), nil)
	body := histGet(t, h, "/api/enqueue-confirm?feed=HPJ+%28Movies%29&guid=g1")
	assert.Contains(t, body, ">re-enqueue</button>")
	assert.NotContains(t, body, "disabled")
}

func TestEnqueueConfirm_NeverDownloadedHasNoHistory(t *testing.T) {
	it := removedItem()
	it.Downloads, it.RemovedAt = 0, 0
	h := historyStub(t, it, []api.EnqueueRecord{})
	body := histGet(t, h, "/api/enqueue-confirm?feed=HPJ+%28Movies%29&guid=g1")
	assert.Contains(t, body, ">confirm</button>")
	assert.NotContains(t, body, "downloaded before")
	assert.NotContains(t, body, "history")
}

func TestRows_RemovedBadge(t *testing.T) {
	h := historyStub(t, removedItem(), nil)
	body := histGet(t, h, "/api/search?q=&enqueued_filter=all")
	assert.Contains(t, body, "badge-removed")
	assert.Contains(t, body, "2026-12-26")
	assert.NotContains(t, body, "badge-enqueued")
}
