package itemsdb_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/atomicstack/torrent-manager/internal/itemsdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const histHash = "AAAA1111AAAA1111AAAA1111AAAA1111AAAA1111"

func histItem(t *testing.T, db *itemsdb.DB, filter itemsdb.EnqueuedFilter) []itemsdb.Item {
	t.Helper()
	got, _, err := db.List(context.Background(), itemsdb.ListQuery{EnqueuedFilter: filter, Limit: 10})
	require.NoError(t, err)
	return got
}

// a torrent that is downloaded, removed and downloaded again keeps one row
// per round, and the item's enqueued state follows the open round only.
func TestHistory_DownloadRemoveDownload(t *testing.T) {
	ctx := context.Background()
	db := tmpDB(t)
	t0 := time.Unix(1_700_000_000, 0)
	require.NoError(t, db.Upsert(ctx, []itemsdb.Item{{
		FeedName: "f", GUID: "1", Title: "film", InfoHash: histHash, FirstSeenAt: t0, LastSeenAt: t0,
	}}))

	require.NoError(t, db.RecordEnqueue(ctx, itemsdb.Enqueue{
		InfoHash: histHash, SaveDir: "/t/one", Source: itemsdb.SourceAuto, EnqueuedAt: t0,
	}))
	_, err := db.MarkCompleted(ctx, histHash, "film.mkv", t0.Add(time.Hour))
	require.NoError(t, err)
	require.NoError(t, db.MarkRemoved(ctx, histHash, t0.Add(2*time.Hour)))

	// removed: available again, with its history summarised on the item.
	avail := histItem(t, db, itemsdb.FilterUnenqueued)
	require.Len(t, avail, 1)
	assert.False(t, avail[0].Enqueued)
	assert.Equal(t, 1, avail[0].Downloads)
	assert.Equal(t, t0.Add(2*time.Hour).Unix(), avail[0].RemovedAt)
	assert.Empty(t, avail[0].EnqueueSaveDir, "save dir describes the open round only")
	assert.Empty(t, histItem(t, db, itemsdb.FilterEnqueued))

	require.NoError(t, db.RecordEnqueue(ctx, itemsdb.Enqueue{
		InfoHash: histHash, SaveDir: "/t/two", Source: itemsdb.SourceManual, EnqueuedAt: t0.Add(3 * time.Hour),
	}))

	all := histItem(t, db, itemsdb.FilterAll)
	require.Len(t, all, 1)
	assert.True(t, all[0].Enqueued)
	assert.Equal(t, 2, all[0].Downloads)
	assert.Zero(t, all[0].RemovedAt, "an open round means not removed")
	assert.Equal(t, itemsdb.SourceManual, all[0].EnqueueSource)
	assert.Equal(t, "/t/two", all[0].EnqueueSaveDir)
	assert.Empty(t, histItem(t, db, itemsdb.FilterUnenqueued))

	hist, err := db.History(ctx, histHash)
	require.NoError(t, err)
	require.Len(t, hist, 2, "newest round first")
	assert.Equal(t, "/t/two", hist[0].SaveDir)
	assert.True(t, hist[0].RemovedAt.IsZero())
	assert.True(t, hist[0].CompletedAt.IsZero())
	assert.Equal(t, "/t/one", hist[1].SaveDir)
	assert.Equal(t, itemsdb.SourceAuto, hist[1].Source)
	assert.Equal(t, t0.Unix(), hist[1].EnqueuedAt.Unix())
	assert.Equal(t, t0.Add(time.Hour).Unix(), hist[1].CompletedAt.Unix())
	assert.Equal(t, t0.Add(2*time.Hour).Unix(), hist[1].RemovedAt.Unix())
	assert.NotEqual(t, hist[0].ID, hist[1].ID)

	// the new round is tracked for completion on its own.
	pending, err := db.PendingCompletionChecks(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{histHash}, pending)
	c, err := db.MarkCompleted(ctx, histHash, "film.mkv", t0.Add(4*time.Hour))
	require.NoError(t, err)
	assert.Equal(t, "/t/two", c.SaveDir)
	assert.Equal(t, t0.Add(4*time.Hour).Unix(), c.FinishedAt)
}

// an enqueue arriving while the previous round is still open (the removal
// was not noticed yet) closes that round instead of overwriting it.
func TestHistory_EnqueueClosesOpenRound(t *testing.T) {
	ctx := context.Background()
	db := tmpDB(t)
	t0 := time.Unix(1_700_000_000, 0)
	require.NoError(t, db.RecordEnqueue(ctx, itemsdb.Enqueue{InfoHash: histHash, SaveDir: "/t/one", Source: itemsdb.SourceAuto, EnqueuedAt: t0}))
	require.NoError(t, db.RecordEnqueue(ctx, itemsdb.Enqueue{InfoHash: histHash, SaveDir: "/t/two", Source: itemsdb.SourceManual, EnqueuedAt: t0.Add(time.Hour)}))

	hist, err := db.History(ctx, histHash)
	require.NoError(t, err)
	require.Len(t, hist, 2)
	assert.True(t, hist[0].RemovedAt.IsZero())
	assert.Equal(t, t0.Add(time.Hour).Unix(), hist[1].RemovedAt.Unix())

	active, err := db.ActiveHashes(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{histHash}, active)
}

func TestHistory_HasHistoryAndActiveHashes(t *testing.T) {
	ctx := context.Background()
	db := tmpDB(t)
	has, err := db.HasHistory(ctx, histHash)
	require.NoError(t, err)
	assert.False(t, has)

	recordEnqueue(t, db, histHash, "/t/a")
	recordEnqueue(t, db, "BBBB", "/t/b")
	require.NoError(t, db.MarkRemoved(ctx, histHash, time.Now()))

	has, err = db.HasHistory(ctx, histHash)
	require.NoError(t, err)
	assert.True(t, has, "a closed round still counts as history")
	active, err := db.ActiveHashes(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"BBBB"}, active)

	// removing something with no open round is a no-op, not an error.
	require.NoError(t, db.MarkRemoved(ctx, histHash, time.Now()))
	require.NoError(t, db.MarkRemoved(ctx, "NOPE", time.Now()))
	hist, err := db.History(ctx, histHash)
	require.NoError(t, err)
	assert.Len(t, hist, 1)
}

// a finished download that is removed before tmnotify acked it is still
// announced; one removed before finishing never is.
func TestHistory_RemovalAndAnnouncements(t *testing.T) {
	ctx := context.Background()
	db := tmpDB(t)
	recordEnqueue(t, db, "DONE", "/t/done")
	recordEnqueue(t, db, "HALF", "/t/half")
	_, err := db.MarkCompleted(ctx, "DONE", "done", time.Now())
	require.NoError(t, err)
	require.NoError(t, db.MarkRemoved(ctx, "DONE", time.Now()))
	require.NoError(t, db.MarkRemoved(ctx, "HALF", time.Now()))

	unacked, err := db.UnnotifiedCompletions(ctx)
	require.NoError(t, err)
	require.Len(t, unacked, 1)
	assert.Equal(t, "DONE", unacked[0].InfoHash)
	pending, err := db.PendingCompletionChecks(ctx)
	require.NoError(t, err)
	assert.Empty(t, pending)
}

// a database from before download history (info_hash primary key) is
// rebuilt in place: every row survives as an open round, and the same hash
// can then hold more than one round.
func TestMigration_EnqueuesBecomeRounds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "items.db")
	raw, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = raw.Exec(`
CREATE TABLE enqueues (
  info_hash TEXT PRIMARY KEY, feed_name TEXT, guid TEXT,
  title TEXT, save_dir TEXT, source TEXT NOT NULL, enqueued_at INTEGER NOT NULL,
  completed_at INTEGER, notified_at INTEGER, torrent_name TEXT
);
INSERT INTO enqueues VALUES ('OLD1', 'f', 'g', 'old one', '/t/x', 'manual', 100, 200, 300, 'old.one.mkv');
INSERT INTO enqueues (info_hash, save_dir, source, enqueued_at, notified_at) VALUES ('OLD2', '/t/y', 'auto', 50, 60);`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	ctx := context.Background()
	for range 2 { // second open must leave the rebuilt table alone
		db, err := itemsdb.Open(path)
		require.NoError(t, err)
		hist, err := db.History(ctx, "OLD1")
		require.NoError(t, err)
		require.Len(t, hist, 1)
		assert.Equal(t, "/t/x", hist[0].SaveDir)
		assert.Equal(t, itemsdb.SourceManual, hist[0].Source)
		assert.Equal(t, "old one", hist[0].Title)
		assert.Equal(t, int64(100), hist[0].EnqueuedAt.Unix())
		assert.Equal(t, int64(200), hist[0].CompletedAt.Unix())
		assert.True(t, hist[0].RemovedAt.IsZero())
		active, err := db.ActiveHashes(ctx)
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"OLD1", "OLD2"}, active)
		pending, err := db.PendingCompletionChecks(ctx)
		require.NoError(t, err)
		assert.Empty(t, pending, "notified_at carried over")
		require.NoError(t, db.Close())
	}

	db, err := itemsdb.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, db.MarkRemoved(ctx, "OLD2", time.Unix(70, 0)))
	recordEnqueue(t, db, "OLD2", "/t/z")
	hist, err := db.History(ctx, "OLD2")
	require.NoError(t, err)
	assert.Len(t, hist, 2)
}

// a torrent that is back in rtorrent without having come through seedctl
// (re-added by hand) gets a new round; one that was never downloaded, or
// that already has an open round, is left alone.
func TestHistory_ReopenIfClosed(t *testing.T) {
	ctx := context.Background()
	db := tmpDB(t)
	at := time.Unix(1_760_000_000, 0)

	opened, err := db.ReopenIfClosed(ctx, itemsdb.Enqueue{InfoHash: "NEVER", SaveDir: "/t/n", Source: itemsdb.SourceManual, EnqueuedAt: at})
	require.NoError(t, err)
	assert.False(t, opened, "no history: not ours to track")

	recordEnqueue(t, db, histHash, "/t/one")
	opened, err = db.ReopenIfClosed(ctx, itemsdb.Enqueue{InfoHash: histHash, SaveDir: "/t/x", Source: itemsdb.SourceManual, EnqueuedAt: at})
	require.NoError(t, err)
	assert.False(t, opened, "already open")

	require.NoError(t, db.MarkRemoved(ctx, histHash, at))
	opened, err = db.ReopenIfClosed(ctx, itemsdb.Enqueue{InfoHash: histHash, SaveDir: "/t/two", Source: itemsdb.SourceManual, EnqueuedAt: at.Add(time.Hour)})
	require.NoError(t, err)
	assert.True(t, opened)

	hist, err := db.History(ctx, histHash)
	require.NoError(t, err)
	require.Len(t, hist, 2)
	assert.Equal(t, "/t/two", hist[0].SaveDir)
	assert.True(t, hist[0].RemovedAt.IsZero())
	pending, err := db.PendingCompletionChecks(ctx)
	require.NoError(t, err)
	assert.Empty(t, pending, "a round seedctl did not start is not announced")
}

// closing is by round, so a removal observed for an old round can never
// close the round that replaced it in the meantime.
func TestHistory_CloseRoundIsPerRound(t *testing.T) {
	ctx := context.Background()
	db := tmpDB(t)
	recordEnqueue(t, db, histHash, "/t/one")
	rounds, err := db.OpenRounds(ctx)
	require.NoError(t, err)
	require.Len(t, rounds, 1)
	stale := rounds[0]
	assert.Equal(t, histHash, stale.InfoHash)

	recordEnqueue(t, db, histHash, "/t/two") // closes stale, opens a new round
	require.NoError(t, db.CloseRound(ctx, stale.ID, time.Now()))

	hist, err := db.History(ctx, histHash)
	require.NoError(t, err)
	require.Len(t, hist, 2)
	assert.True(t, hist[0].RemovedAt.IsZero(), "the new round stays open")
}

// acking a later round must not rewrite when an earlier one was announced.
func TestHistory_AckLeavesEarlierRoundsAlone(t *testing.T) {
	ctx := context.Background()
	db := tmpDB(t)
	t1, t2 := time.Unix(1_000, 0), time.Unix(2_000, 0)
	recordEnqueue(t, db, histHash, "/t/one")
	_, err := db.MarkCompleted(ctx, histHash, "x", t1)
	require.NoError(t, err)
	require.NoError(t, db.AckCompletions(ctx, []string{histHash}, t1))
	require.NoError(t, db.MarkRemoved(ctx, histHash, t1))
	recordEnqueue(t, db, histHash, "/t/two")
	_, err = db.MarkCompleted(ctx, histHash, "x", t2)
	require.NoError(t, err)
	require.NoError(t, db.AckCompletions(ctx, []string{histHash}, t2))

	hist, err := db.History(ctx, histHash)
	require.NoError(t, err)
	require.Len(t, hist, 2)
	assert.Equal(t, t1.Unix(), hist[1].NotifiedAt.Unix())
	assert.Equal(t, t2.Unix(), hist[0].NotifiedAt.Unix())
}
