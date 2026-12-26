// Package itemsdb is the seedctl-side persistence layer for RSS-discovered
// torrents and enqueue history. It owns the sqlite file at
// /home/seedbox/etc/seedctl/items.db in production. Schema migrations are
// idempotent — Open is safe to call on every process start.
//
// The database is goroutine-safe via database/sql's connection pool.
// A small number of triggers keep items_fts (an FTS5 virtual table indexing
// title only) in sync with items so callers can do full-text search without
// maintaining the index themselves.
package itemsdb

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/atomicstack/torrent-manager/internal/api"
)

// Item is one RSS-discovered torrent record.
type Item struct {
	ID            int64
	FeedName      string
	GUID          string
	Title         string
	Link          string // the .torrent download url (enclosure-if-present, else feed's <link>)
	InfoHash      string // empty when unknown
	MatchedRule   string // empty when no rule matched
	PublishedAt   int64 // feed publication time in unix seconds, zero if absent
	FirstSeenAt   time.Time
	LastSeenAt    time.Time
	Enqueued       bool   // populated by List; true if there's a matching row in enqueues
	EnqueueSource  Source // SourceAuto | SourceManual | '' when Enqueued = false
	EnqueueSaveDir string // populated by List; the save_dir recorded at enqueue time. empty when Enqueued = false.
	// Downloads counts every round recorded for this info_hash, open or
	// closed. RemovedAt is the latest removal (unix seconds) when the item
	// has history but no open round, else 0.
	Downloads int
	RemovedAt int64

	// Meta fields are 0 when no .torrent has been fetched + parsed for this
	// item yet. Populated by SetMeta from tmgr (auto-enqueue) or tmweb
	// (manual enqueue / ✨ classify). TotalBytes > 0 is the "have meta"
	// signal; FileCount/DirCount can both be 0 on a single-file torrent.
	TotalBytes int64
	FileCount  int
	DirCount   int
}

// Source identifies which code path recorded an enqueue. The empty value is
// not valid for RecordEnqueue but is returned by List for items that have no
// enqueues row.
type Source string

const (
	SourceAuto   Source = "auto"
	SourceManual Source = "manual"
)

// ParseSource maps a wire value (the X-Enqueue-Source header) to a Source.
// Anything unrecognised — including the empty string sent by a tmgr built
// before the header existed — falls back to SourceAuto, so the column never
// holds a value outside the known set.
func ParseSource(s string) Source {
	switch Source(strings.ToLower(strings.TrimSpace(s))) {
	case SourceManual:
		return SourceManual
	default:
		return SourceAuto
	}
}

// Enqueue is one row of the enqueues history table: one download round of
// one info_hash. A round is open (the torrent is in rtorrent) while
// RemovedAt is zero; at most one round per hash is open at a time.
// ID, CompletedAt, RemovedAt and NotifiedAt are read-only: RecordEnqueue
// ignores them.
type Enqueue struct {
	ID          int64
	CompletedAt time.Time // zero until the download finished
	RemovedAt   time.Time // zero while rtorrent still has the torrent
	NotifiedAt  time.Time // zero until announced (or retired unannounced)
	InfoHash   string
	FeedName   string
	GUID       string
	Title      string
	SaveDir    string
	Source     Source
	EnqueuedAt time.Time
}

// EnqueuedFilter narrows List results by enqueue state. The default (zero
// value) hides anything with a matching row in `enqueues`, preserving the
// pre-tristate behaviour for callers that don't care.
type EnqueuedFilter string

const (
	// FilterUnenqueued returns items NOT present in `enqueues`. This is the
	// zero-value default — callers that omit the field get "show what hasn't
	// been queued yet" semantics.
	FilterUnenqueued EnqueuedFilter = ""
	// FilterAll returns every item regardless of enqueue state. Used by
	// Export, by tmweb's lookupItem (which must resolve already-enqueued
	// items by guid), and by the "all" choice in the tmweb ui.
	FilterAll EnqueuedFilter = "all"
	// FilterEnqueued returns ONLY items present in `enqueues`. Used by the
	// "enqueued" choice in the tmweb ui.
	FilterEnqueued EnqueuedFilter = "enqueued"
)

// SortField names a column the ui can sort on. The empty zero value
// preserves the historical default (rss feed order: first_seen_at DESC,
// id ASC; on fts5 hits, bm25 first, with the same tiebreaker).
type SortField string

const (
	SortDefault    SortField = ""
	SortTitle      SortField = "title"
	SortFeed       SortField = "feed_name"
	SortPublished  SortField = "published_at"
	SortFirstSeen  SortField = "first_seen_at"
	SortLastSeen   SortField = "last_seen_at"
	SortTotalBytes SortField = "total_bytes"
	SortEnqueued   SortField = "enqueued"
)

// SortDir is asc or desc. Empty falls through to the per-field default
// (descending for time/size columns, ascending for text).
type SortDir string

const (
	SortAsc  SortDir = "asc"
	SortDesc SortDir = "desc"
)

// ListQuery parameters for List.
type ListQuery struct {
	Feeds          []string // grouped source filter
	ID             int64  // exact item for an interactive enqueue
	Q              string // fts5 query string; empty = list by recency
	Feed           string // exact feed_name match; empty = all feeds
	GUID           string // exact guid match; empty = any. indexed via UNIQUE(feed_name, guid)
	InfoHash       string // exact info_hash match; empty = any. indexed via items_hash
	EnqueuedFilter EnqueuedFilter
	SortField      SortField
	SortDir        SortDir
	Limit          int // 0 = 100 default
	Offset         int
}

// DB wraps a *sql.DB with a typed surface. Safe for concurrent use.
type DB struct {
	db *sql.DB
}

// Open opens (or creates + migrates) the items database at path.
func Open(path string) (*DB, error) {
	// WAL + busy timeout so writers don't immediately fail under read contention.
	dsn := path + "?_journal=WAL&_busy_timeout=5000&_foreign_keys=on"
	sdb, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	if err := sdb.Ping(); err != nil {
		_ = sdb.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}
	// serialise writers through a single connection so concurrent Upsert callers
	// can't race on the wal write lock and hit SQLITE_BUSY in spite of the busy
	// timeout. write throughput here is in the low hundreds of rows per tick.
	sdb.SetMaxOpenConns(1)
	if _, err := sdb.Exec(schemaSQL); err != nil {
		_ = sdb.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	if err := runMigrations(sdb); err != nil {
		_ = sdb.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return &DB{db: sdb}, nil
}

// runMigrations evolves the schema in-place when an older on-disk shape is
// detected. Each migration is idempotent and gated on a column existence
// probe so multiple opens of the same file are safe.
func runMigrations(sdb *sql.DB) error {
	// Drop the deprecated `enclosure` column if a pre-rename db still has it.
	// Empirically every feed sets <link> == <enclosure> so the column was
	// duplicate data; storing both wasted ~6mb/day on the wire across the
	// snapshot upserts. Requires sqlite >= 3.35.
	var has int
	if err := sdb.QueryRow(
		`SELECT COUNT(*) FROM pragma_table_info('items') WHERE name = 'enclosure'`,
	).Scan(&has); err != nil {
		return fmt.Errorf("probe enclosure column: %w", err)
	}
	if has > 0 {
		if _, err := sdb.Exec(`ALTER TABLE items DROP COLUMN enclosure`); err != nil {
			return fmt.Errorf("drop enclosure column: %w", err)
		}
	}
	// Add the optional item columns to pre-existing databases. The schemaSQL above
	// covers fresh installs; this loop catches dbs created before meta
	// caching landed.
	for _, col := range []struct{ name, sqlType string }{
		{"published_at", "INTEGER"},
		{"total_bytes", "INTEGER"},
		{"file_count", "INTEGER"},
		{"dir_count", "INTEGER"},
	} {
		var n int
		if err := sdb.QueryRow(
			`SELECT COUNT(*) FROM pragma_table_info('items') WHERE name = ?`, col.name,
		).Scan(&n); err != nil {
			return fmt.Errorf("probe %s column: %w", col.name, err)
		}
		if n == 0 {
			if _, err := sdb.Exec(fmt.Sprintf(`ALTER TABLE items ADD COLUMN %s %s`, col.name, col.sqlType)); err != nil {
				return fmt.Errorf("add %s column: %w", col.name, err)
			}
		}
	}
	if err := migrateEnqueueRounds(sdb); err != nil {
		return err
	}
	if _, err := sdb.Exec(enqueuesSQL); err != nil {
		return fmt.Errorf("apply enqueues schema: %w", err)
	}
	return nil
}

// enqueuesSQL is the per-round shape of the enqueues table. It is applied
// after migrateEnqueueRounds, because its indexes need the removed_at column
// that a pre-history table lacks.
const enqueuesSQL = `
CREATE TABLE IF NOT EXISTS enqueues (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  info_hash    TEXT NOT NULL,
  feed_name    TEXT, guid TEXT,
  title        TEXT, save_dir TEXT,
  source       TEXT NOT NULL,
  enqueued_at  INTEGER NOT NULL,
  completed_at INTEGER,
  notified_at  INTEGER,
  torrent_name TEXT,
  removed_at   INTEGER
);
CREATE UNIQUE INDEX IF NOT EXISTS enqueues_open ON enqueues(info_hash) WHERE removed_at IS NULL;
CREATE INDEX IF NOT EXISTS enqueues_hash ON enqueues(info_hash, enqueued_at);
`

// migrateEnqueueRounds rebuilds a pre-history enqueues table (info_hash as
// primary key, one row per torrent forever) into the per-round shape. Every
// existing row becomes an open round; the removal detector closes the ones
// rtorrent no longer has. Gated on removed_at's absence, so it runs once.
func migrateEnqueueRounds(sdb *sql.DB) error {
	var exists, hasRemoved, hasNotified int
	if err := sdb.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'enqueues'`,
	).Scan(&exists); err != nil {
		return fmt.Errorf("probe enqueues table: %w", err)
	}
	if exists == 0 {
		return nil
	}
	if err := sdb.QueryRow(`
SELECT COALESCE(SUM(name = 'removed_at'), 0), COALESCE(SUM(name = 'notified_at'), 0)
FROM pragma_table_info('enqueues')`).Scan(&hasRemoved, &hasNotified); err != nil {
		return fmt.Errorf("probe enqueues columns: %w", err)
	}
	if hasRemoved > 0 {
		return nil
	}
	// a table older than completion tracking has none of its columns; mark
	// those rows notified, as that migration always did, so nothing from
	// the back catalogue is announced.
	completion := `completed_at, notified_at, torrent_name`
	if hasNotified == 0 {
		completion = `NULL, CAST(strftime('%s', 'now') AS INTEGER), NULL`
	}
	tx, err := sdb.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range []string{
		`ALTER TABLE enqueues RENAME TO enqueues_v1`,
		enqueuesSQL,
		`INSERT INTO enqueues (info_hash, feed_name, guid, title, save_dir, source, enqueued_at, completed_at, notified_at, torrent_name)
SELECT info_hash, feed_name, guid, title, save_dir, source, enqueued_at, ` + completion + `
FROM enqueues_v1 ORDER BY enqueued_at, info_hash`,
		`DROP TABLE enqueues_v1`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("migrate enqueues to rounds: %w", err)
		}
	}
	return tx.Commit()
}

// Close releases the underlying connection pool.
func (d *DB) Close() error { return d.db.Close() }

const schemaSQL = `
CREATE TABLE IF NOT EXISTS items (
  id             INTEGER PRIMARY KEY AUTOINCREMENT,
  feed_name      TEXT NOT NULL,
  guid           TEXT NOT NULL,
  title          TEXT NOT NULL,
  link           TEXT,
  info_hash      TEXT,
  matched_rule   TEXT,
  published_at   INTEGER,
  first_seen_at  INTEGER NOT NULL,
  last_seen_at   INTEGER NOT NULL,
  total_bytes    INTEGER,
  file_count     INTEGER,
  dir_count      INTEGER,
  UNIQUE(feed_name, guid)
);
CREATE INDEX IF NOT EXISTS items_hash     ON items(info_hash);
CREATE INDEX IF NOT EXISTS items_lastseen  ON items(last_seen_at DESC);
CREATE INDEX IF NOT EXISTS items_firstseen ON items(first_seen_at DESC, id);
CREATE INDEX IF NOT EXISTS items_feed     ON items(feed_name);

CREATE VIRTUAL TABLE IF NOT EXISTS items_fts USING fts5(
  title,
  content='items',
  content_rowid='id',
  tokenize='porter unicode61'
);

CREATE TRIGGER IF NOT EXISTS items_ai AFTER INSERT ON items BEGIN
  INSERT INTO items_fts(rowid, title) VALUES (new.id, new.title);
END;
CREATE TRIGGER IF NOT EXISTS items_ad AFTER DELETE ON items BEGIN
  INSERT INTO items_fts(items_fts, rowid, title) VALUES('delete', old.id, old.title);
END;
CREATE TRIGGER IF NOT EXISTS items_au AFTER UPDATE OF title ON items BEGIN
  INSERT INTO items_fts(items_fts, rowid, title) VALUES('delete', old.id, old.title);
  INSERT INTO items_fts(rowid, title) VALUES (new.id, new.title);
END;

`

// Upsert inserts items, or updates last_seen_at + mutable fields on conflict.
// All rows go through one transaction so fts5 triggers stay consistent.
func (d *DB) Upsert(ctx context.Context, items []Item) error {
	if len(items) == 0 {
		return nil
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `
INSERT INTO items (feed_name, guid, title, link, info_hash, matched_rule, first_seen_at, last_seen_at, published_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, 0))
ON CONFLICT(feed_name, guid) DO UPDATE SET
  title        = excluded.title,
  link         = excluded.link,
  info_hash    = COALESCE(excluded.info_hash, items.info_hash),
  matched_rule = COALESCE(excluded.matched_rule, items.matched_rule),
  published_at = COALESCE(excluded.published_at, items.published_at),
  last_seen_at = excluded.last_seen_at
`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	// hash-merge probe: an item can reach the index via two paths that
	// disagree on guid — the rss poll uses the feed's <guid> (a url), while
	// the manual-import flow uses info_hash as the guid. Item identity is
	// UNIQUE(feed_name, guid), so those two never collide and the same
	// torrent shows up twice. Before inserting, look for an existing row in
	// the same feed with the same info_hash under a *different* guid and
	// update it in place instead — same info_hash means the same torrent.
	findByHash, err := tx.PrepareContext(ctx,
		`SELECT guid FROM items WHERE feed_name = ? AND info_hash = ? LIMIT 1`)
	if err != nil {
		return err
	}
	defer findByHash.Close()
	mergeByHash, err := tx.PrepareContext(ctx, `
UPDATE items SET
  title        = ?,
  link         = ?,
  matched_rule = COALESCE(?, matched_rule),
  published_at = COALESCE(NULLIF(?, 0), published_at),
  last_seen_at = ?
WHERE feed_name = ? AND guid = ?
`)
	if err != nil {
		return err
	}
	defer mergeByHash.Close()
	for _, it := range items {
		// reject zero timestamps so an accidentally-uninitialised caller can't
		// silently park epoch-0 in first_seen_at (which then never recovers,
		// since the ON CONFLICT path deliberately leaves first_seen_at alone).
		if it.FirstSeenAt.IsZero() || it.LastSeenAt.IsZero() {
			return fmt.Errorf("upsert (%s, %s): FirstSeenAt and LastSeenAt are required", it.FeedName, it.GUID)
		}
		// When the incoming row carries an info_hash, prefer merging onto an
		// existing row that already has that hash under a different guid.
		// Keeps the earlier row's guid + first_seen_at; advances last_seen_at
		// and fills matched_rule. Skips the insert so no duplicate is created.
		if it.InfoHash != "" {
			var existingGUID string
			switch err := findByHash.QueryRowContext(ctx, it.FeedName, it.InfoHash).Scan(&existingGUID); {
			case err == nil && existingGUID != it.GUID:
				if _, err := mergeByHash.ExecContext(ctx,
					it.Title, it.Link, nullableString(it.MatchedRule),
					it.PublishedAt, it.LastSeenAt.Unix(), it.FeedName, existingGUID,
				); err != nil {
					return fmt.Errorf("upsert merge (%s, %s): %w", it.FeedName, it.InfoHash, err)
				}
				continue
			case err != nil && err != sql.ErrNoRows:
				return fmt.Errorf("upsert probe (%s, %s): %w", it.FeedName, it.InfoHash, err)
			}
		}
		if _, err := stmt.ExecContext(ctx,
			it.FeedName, it.GUID, it.Title, it.Link,
			nullableString(it.InfoHash), nullableString(it.MatchedRule),
			it.FirstSeenAt.Unix(), it.LastSeenAt.Unix(), it.PublishedAt,
		); err != nil {
			return fmt.Errorf("upsert (%s, %s): %w", it.FeedName, it.GUID, err)
		}
	}
	return tx.Commit()
}

// List returns items matching the query, plus the total count of rows
// the filter matched (independent of Limit/Offset) so callers can
// paginate. Limit defaults to 100.
//
// Ordering: when q.SortField is set, that column drives the sort with
// q.SortDir (per-field default applied when empty). Otherwise the
// default is bm25 (if fts5) → first_seen_at DESC → id ASC, matching
// the rss feed's natural order.
func (d *DB) List(ctx context.Context, q ListQuery) ([]Item, int, error) {
	if q.Limit <= 0 {
		q.Limit = 100
	}
	var (
		where []string
		args  []any
		join  string
	)
	if q.ID > 0 {
		where = append(where, "i.id = ?")
		args = append(args, q.ID)
	}
	if q.Q != "" {
		join = "JOIN items_fts f ON f.rowid = i.id"
		where = append(where, "items_fts MATCH ?")
		args = append(args, fts5Query(q.Q))
	}
	if len(q.Feeds) > 0 {
		placeholders := strings.Repeat("?,", len(q.Feeds)-1) + "?"
		where = append(where, "i.feed_name IN ("+placeholders+")")
		for _, feed := range q.Feeds {
			args = append(args, feed)
		}
	}
	if q.Feed != "" {
		where = append(where, "i.feed_name = ?")
		args = append(args, q.Feed)
	}
	if q.GUID != "" {
		where = append(where, "i.guid = ?")
		args = append(args, q.GUID)
	}
	if q.InfoHash != "" {
		where = append(where, "i.info_hash = ?")
		args = append(args, q.InfoHash)
	}
	switch q.EnqueuedFilter {
	case FilterUnenqueued:
		// Default (zero value): hide rows with an open round in `enqueues`
		// (a torrent that was removed again is available). A null
		// info_hash can't match an enqueues row, so it's kept.
		where = append(where, "(i.info_hash IS NULL OR NOT EXISTS (SELECT 1 FROM enqueues e WHERE e.info_hash = i.info_hash AND e.removed_at IS NULL))")
	case FilterEnqueued:
		// Only rows with an open round in `enqueues`. A null info_hash can never
		// be enqueued, so it's naturally excluded.
		where = append(where, "(i.info_hash IS NOT NULL AND EXISTS (SELECT 1 FROM enqueues e WHERE e.info_hash = i.info_hash AND e.removed_at IS NULL))")
	case FilterAll:
		// No filter — return both enqueued and not-yet-enqueued rows.
	}
	whereSQL := ""
	if len(where) > 0 {
		whereSQL = "WHERE " + strings.Join(where, " AND ")
	}

	// Total count for pagination.
	countQuery := fmt.Sprintf("SELECT COUNT(*) FROM items i %s %s", join, whereSQL)
	var total int
	if err := d.db.QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count query: %w", err)
	}

	order := orderClause(q)
	query := fmt.Sprintf(`
SELECT i.id, i.feed_name, i.guid, i.title,
       COALESCE(i.link, ''),
       COALESCE(i.info_hash, ''), COALESCE(i.matched_rule, ''),
       i.first_seen_at, i.last_seen_at, COALESCE(i.published_at, 0),
       COALESCE(i.total_bytes, 0), COALESCE(i.file_count, 0), COALESCE(i.dir_count, 0),
       CASE WHEN i.info_hash IS NOT NULL AND EXISTS (SELECT 1 FROM enqueues e WHERE e.info_hash = i.info_hash AND e.removed_at IS NULL) THEN 1 ELSE 0 END AS enqueued,
       COALESCE((SELECT source FROM enqueues e WHERE e.info_hash = i.info_hash AND e.removed_at IS NULL), '') AS enq_source,
       COALESCE((SELECT save_dir FROM enqueues e WHERE e.info_hash = i.info_hash AND e.removed_at IS NULL), '') AS enq_save_dir,
       (SELECT COUNT(*) FROM enqueues e WHERE e.info_hash = i.info_hash) AS downloads,
       COALESCE((SELECT MAX(e.removed_at) FROM enqueues e WHERE e.info_hash = i.info_hash), 0) AS removed_at
FROM items i %s %s ORDER BY %s LIMIT ? OFFSET ?
`, join, whereSQL, order)
	args = append(args, q.Limit, q.Offset)
	rows, err := d.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("list query: %w", err)
	}
	defer rows.Close()
	var out []Item
	for rows.Next() {
		var it Item
		var first, last int64
		var enqueued int
		if err := rows.Scan(&it.ID, &it.FeedName, &it.GUID, &it.Title,
			&it.Link,
			&it.InfoHash, &it.MatchedRule,
			&first, &last, &it.PublishedAt,
			&it.TotalBytes, &it.FileCount, &it.DirCount,
			&enqueued, &it.EnqueueSource, &it.EnqueueSaveDir,
			&it.Downloads, &it.RemovedAt); err != nil {
			return nil, 0, err
		}
		if enqueued == 1 {
			it.RemovedAt = 0 // an open round means it is not removed
		}
		it.FirstSeenAt = time.Unix(first, 0)
		it.LastSeenAt = time.Unix(last, 0)
		it.Enqueued = enqueued == 1
		out = append(out, it)
	}
	return out, total, rows.Err()
}

// orderClause builds the ORDER BY clause for List. When q.SortField is
// unset, fall back to the historical default (bm25 first on fts5 hits,
// then first_seen_at DESC, id ASC for rss-order ties).
func orderClause(q ListQuery) string {
	// Only recognized sort fields may be used as SQL column names.
	switch q.SortField {
	case SortTitle, SortFeed, SortFirstSeen, SortLastSeen, SortPublished, SortTotalBytes, SortEnqueued:
	default:
		if q.Q != "" {
			return "bm25(items_fts), i.first_seen_at DESC, i.id ASC"
		}
		return "i.first_seen_at DESC, i.id ASC"
	}
	// Per-column default direction: time/size sorts read better as DESC
	// (newest/biggest first); text sorts read better as ASC.
	defaultDesc := map[SortField]bool{
		SortPublished:  true,
		SortFirstSeen:  true,
		SortLastSeen:   true,
		SortTotalBytes: true,
		SortEnqueued:   true,
	}
	dir := strings.ToUpper(string(q.SortDir))
	if dir != "ASC" && dir != "DESC" {
		if defaultDesc[q.SortField] {
			dir = "DESC"
		} else {
			dir = "ASC"
		}
	}
	// SortEnqueued is computed in the SELECT — refer to the CASE column
	// via the same expression in ORDER BY (sqlite can't reference aliases
	// from the same SELECT level in older versions, so re-emit it).
	col := "i." + string(q.SortField)
	if q.SortField == SortPublished {
		// Old rows and undated feeds only have the time of discovery.
		col = "COALESCE(i.published_at, i.first_seen_at)"
	}
	if q.SortField == SortEnqueued {
		col = "(CASE WHEN i.info_hash IS NOT NULL AND EXISTS (SELECT 1 FROM enqueues e WHERE e.info_hash = i.info_hash AND e.removed_at IS NULL) THEN 1 ELSE 0 END)"
	}
	// Stable tiebreaker on id so identical sort keys keep a deterministic order.
	return col + " " + dir + ", i.id ASC"
}

// SetMeta records the parsed-torrent meta for one (feed, guid). Called
// after tmgr or tmweb fetches + parses a .torrent so the next List call
// returns the meta inline (and tmweb can ship it to the browser at page
// load). No-op when the row doesn't exist yet — callers rely on the
// RSS-side Upsert to land the row first.
//
// req.InfoHash is optional: when non-empty, fills in items.info_hash if
// the row is still missing it (e.g. TrackerB feeds don't carry the hash in
// the rss guid). Never overwrites a non-empty hash already on the row.
//
// FOOTGUN: req.TotalBytes / FileCount / DirCount are written
// unconditionally. Pass the actual parsed values — passing zeros (e.g.
// to backfill only the info_hash on an existing row) will clobber any
// meta already there. If you only want to update one field, read the
// row first and re-send the rest. (We deliberately don't gate on a
// sentinel here — the only legitimate caller is the post-parse path in
// tmgr/tmweb which always has all four.)
func (d *DB) SetMeta(ctx context.Context, req api.ItemMetaRequest) error {
	_, err := d.db.ExecContext(ctx, `
UPDATE items SET
  total_bytes = ?,
  file_count  = ?,
  dir_count   = ?,
  info_hash   = COALESCE(NULLIF(info_hash, ''), NULLIF(?, ''))
WHERE feed_name = ? AND guid = ?
`, req.TotalBytes, req.FileCount, req.DirCount, req.InfoHash, req.FeedName, req.GUID)
	return err
}

// Export dumps every row (used for tmgr bootstrap when its local mirror is empty).
func (d *DB) Export(ctx context.Context) ([]Item, error) {
	items, _, err := d.List(ctx, ListQuery{EnqueuedFilter: FilterAll, Limit: 1 << 30})
	return items, err
}

// RecordEnqueue starts a new download round for e.InfoHash. A round that
// is still open for the same hash (its removal was not noticed yet) is
// closed at e.EnqueuedAt first, so earlier rounds are never overwritten.
func (d *DB) RecordEnqueue(ctx context.Context, e Enqueue) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, closeRoundSQL, e.EnqueuedAt.Unix(), e.EnqueuedAt.Unix(), e.InfoHash); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO enqueues (info_hash, feed_name, guid, title, save_dir, source, enqueued_at)
VALUES (?, ?, ?, ?, ?, ?, ?)`,
		e.InfoHash, e.FeedName, e.GUID, e.Title, e.SaveDir, e.Source, e.EnqueuedAt.Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// closeRoundSQL closes the open round of one hash. A round that never
// finished is also marked notified, so it is never announced; a finished
// one keeps its place in the completion stream until it is acked.
const closeRoundSQL = `
UPDATE enqueues
SET removed_at  = ?,
    notified_at = CASE WHEN completed_at IS NULL THEN COALESCE(notified_at, ?) ELSE notified_at END
WHERE info_hash = ? AND removed_at IS NULL`

// MarkRemoved closes the open round of a hash rtorrent no longer has. It is
// a no-op when the hash has no open round.
func (d *DB) MarkRemoved(ctx context.Context, hash string, at time.Time) error {
	_, err := d.db.ExecContext(ctx, closeRoundSQL, at.Unix(), at.Unix(), hash)
	return err
}

// CloseRound closes one round by id. Unlike MarkRemoved it can never close
// a newer round of the same hash, so it is what a caller uses when it
// observed a specific round going missing a while ago.
func (d *DB) CloseRound(ctx context.Context, id int64, at time.Time) error {
	_, err := d.db.ExecContext(ctx, `
UPDATE enqueues
SET removed_at  = ?,
    notified_at = CASE WHEN completed_at IS NULL THEN COALESCE(notified_at, ?) ELSE notified_at END
WHERE id = ? AND removed_at IS NULL`, at.Unix(), at.Unix(), id)
	return err
}

// ReopenIfClosed starts a new round for a hash that has history but no open
// round: the torrent is in rtorrent again without having been enqueued
// through seedctl (re-added by hand), or its round was closed in error. The
// round is born notified, so it is never announced: seedctl did not start
// it and cannot tell whether it just finished. It reports whether a round
// was opened; a hash with no history is not tracked.
func (d *DB) ReopenIfClosed(ctx context.Context, e Enqueue) (bool, error) {
	res, err := d.db.ExecContext(ctx, `
INSERT INTO enqueues (info_hash, feed_name, guid, title, save_dir, source, enqueued_at, notified_at)
SELECT ?, ?, ?, ?, ?, ?, ?, ?
WHERE EXISTS (SELECT 1 FROM enqueues WHERE info_hash = ?)
  AND NOT EXISTS (SELECT 1 FROM enqueues WHERE info_hash = ? AND removed_at IS NULL)`,
		e.InfoHash, e.FeedName, e.GUID, e.Title, e.SaveDir, e.Source, e.EnqueuedAt.Unix(), e.EnqueuedAt.Unix(),
		e.InfoHash, e.InfoHash)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// OpenRound identifies one open round.
type OpenRound struct {
	ID       int64
	InfoHash string
}

// OpenRounds returns every open round.
func (d *DB) OpenRounds(ctx context.Context) ([]OpenRound, error) {
	rows, err := d.db.QueryContext(ctx,
		`SELECT id, info_hash FROM enqueues WHERE removed_at IS NULL ORDER BY info_hash`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OpenRound
	for rows.Next() {
		var r OpenRound
		if err := rows.Scan(&r.ID, &r.InfoHash); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ClosedHashes returns the hashes that have history but no open round.
func (d *DB) ClosedHashes(ctx context.Context) (map[string]struct{}, error) {
	rows, err := d.db.QueryContext(ctx, `
SELECT DISTINCT info_hash FROM enqueues e
WHERE NOT EXISTS (SELECT 1 FROM enqueues o WHERE o.info_hash = e.info_hash AND o.removed_at IS NULL)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]struct{}{}
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		out[h] = struct{}{}
	}
	return out, rows.Err()
}

// ActiveHashes returns the info hashes that have an open round.
func (d *DB) ActiveHashes(ctx context.Context) ([]string, error) {
	rows, err := d.db.QueryContext(ctx,
		`SELECT info_hash FROM enqueues WHERE removed_at IS NULL ORDER BY info_hash`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// HasHistory reports whether hash has any round at all, open or closed.
func (d *DB) HasHistory(ctx context.Context, hash string) (bool, error) {
	var n int
	err := d.db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM enqueues WHERE info_hash = ?)`, hash).Scan(&n)
	return n == 1, err
}

// History returns every round recorded for hash: the open round first (it
// is the current one whatever its timestamps say), then newest first.
func (d *DB) History(ctx context.Context, hash string) ([]Enqueue, error) {
	rows, err := d.db.QueryContext(ctx, `
SELECT id, info_hash, COALESCE(feed_name, ''), COALESCE(guid, ''), COALESCE(title, ''),
       COALESCE(save_dir, ''), source, enqueued_at,
       COALESCE(completed_at, 0), COALESCE(removed_at, 0), COALESCE(notified_at, 0)
FROM enqueues WHERE info_hash = ?
ORDER BY (removed_at IS NULL) DESC, enqueued_at DESC, id DESC`, hash)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Enqueue
	for rows.Next() {
		var e Enqueue
		var enqueued, completed, removed, notified int64
		if err := rows.Scan(&e.ID, &e.InfoHash, &e.FeedName, &e.GUID, &e.Title,
			&e.SaveDir, &e.Source, &enqueued, &completed, &removed, &notified); err != nil {
			return nil, err
		}
		if notified != 0 {
			e.NotifiedAt = time.Unix(notified, 0)
		}
		e.EnqueuedAt = time.Unix(enqueued, 0)
		if completed != 0 {
			e.CompletedAt = time.Unix(completed, 0)
		}
		if removed != 0 {
			e.RemovedAt = time.Unix(removed, 0)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func nullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// fts5Query turns a user-typed search string into an FTS5 MATCH expression.
// Splits on anything FTS5's unicode61 tokenizer treats as a word boundary
// (whitespace, hyphen, dot, etc.) and wraps each surviving token with a
// trailing prefix wildcard, so typing `web-dl` or `guy mo` both work. This
// deliberately does not expose FTS5's operator syntax — the consumer is a
// mobile search box, not a query DSL.
func fts5Query(s string) string {
	parts := strings.FieldsFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		out = append(out, p+"*")
	}
	return strings.Join(out, " ")
}
