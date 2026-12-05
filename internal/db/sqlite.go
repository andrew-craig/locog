package db

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"golang.org/x/sync/singleflight"
	"locog/internal/models"
)

//go:embed schema.sql
var schema string

// filterCache caches filter options with a TTL
type filterCache struct {
	mu      sync.RWMutex
	options models.FilterOptions
	expires time.Time
}

const filterCacheTTL = 30 * time.Second

// filterQueryTimeout bounds a filter options refresh. The refresh runs detached
// from the requesting client's context so that a client disconnect (e.g. a proxy
// timeout) doesn't cancel a query other callers are waiting on, and so that a
// completed result still lands in the cache.
const filterQueryTimeout = 2 * time.Minute

type DB struct {
	conn        *sql.DB
	filterCache filterCache
	filterGroup singleflight.Group
}

func New(dbPath string) (*DB, error) {
	// Configure pragmas via DSN so they apply to ALL connections created by
	// the pool, not just the first one. Without this, new pool connections
	// default to busy_timeout=0 and fail immediately on lock contention.
	dsn := dbPath + "?_journal_mode=WAL&_busy_timeout=5000&_synchronous=NORMAL&_cache_size=-64000"

	conn, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open database %q: %w", dbPath, err)
	}

	// Initialize schema
	if err := initSchema(conn); err != nil {
		return nil, fmt.Errorf("failed to initialize schema: %w", err)
	}

	return &DB{conn: conn}, nil
}

func initSchema(conn *sql.DB) error {
	_, err := conn.Exec(schema)
	return err
}

func (db *DB) InsertLog(ctx context.Context, log *models.Log) error {
	var metadataJSON []byte
	if log.Metadata != nil {
		var err error
		metadataJSON, err = json.Marshal(log.Metadata)
		if err != nil {
			return fmt.Errorf("failed to marshal metadata for service=%s: %w", log.Service, err)
		}
	}

	_, err := db.conn.ExecContext(ctx, `
		INSERT INTO logs (timestamp, service, level, message, metadata, host)
		VALUES (?, ?, ?, ?, ?, ?)`,
		log.Timestamp, log.Service, log.Level, log.Message, metadataJSON, log.Host,
	)
	if err != nil {
		return fmt.Errorf("insert failed for service=%s level=%s host=%s: %w", log.Service, log.Level, log.Host, err)
	}
	return nil
}

func (db *DB) InsertBatch(ctx context.Context, logs []models.Log) error {
	tx, err := db.conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin transaction for batch of %d logs: %w", len(logs), err)
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO logs (timestamp, service, level, message, metadata, host)
		VALUES (?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("failed to prepare batch insert statement: %w", err)
	}
	defer stmt.Close()

	for i, logEntry := range logs {
		var metadataJSON []byte
		if logEntry.Metadata != nil {
			var marshalErr error
			metadataJSON, marshalErr = json.Marshal(logEntry.Metadata)
			if marshalErr != nil {
				slog.Warn("skipping metadata due to marshal failure",
					"service", logEntry.Service,
					"host", logEntry.Host,
					"index", i,
					"batch_size", len(logs),
					"error", marshalErr,
				)
				// Continue with nil metadata rather than failing the entire batch
				metadataJSON = nil
			}
		}

		_, err = stmt.ExecContext(ctx, logEntry.Timestamp, logEntry.Service, logEntry.Level,
			logEntry.Message, metadataJSON, logEntry.Host)
		if err != nil {
			return fmt.Errorf("insert failed at index %d/%d (service=%s level=%s host=%s): %w",
				i, len(logs), logEntry.Service, logEntry.Level, logEntry.Host, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit batch of %d logs: %w", len(logs), err)
	}
	return nil
}

func (db *DB) QueryLogs(ctx context.Context, filter models.LogFilter) ([]models.Log, error) {
	query := `SELECT id, timestamp, service, level, message, metadata, host, created_at
              FROM logs WHERE 1=1`
	args := []interface{}{}

	if filter.Service != "" {
		query += " AND service = ?"
		args = append(args, filter.Service)
	}
	if filter.Level != "" {
		query += " AND level = ?"
		args = append(args, filter.Level)
	}
	if filter.Host != "" {
		query += " AND host = ?"
		args = append(args, filter.Host)
	}
	if filter.StartTime != nil {
		query += " AND timestamp >= ?"
		args = append(args, filter.StartTime)
	}
	if filter.EndTime != nil {
		query += " AND timestamp <= ?"
		args = append(args, filter.EndTime)
	}
	if filter.Search != "" {
		query += " AND message LIKE ?"
		args = append(args, "%"+filter.Search+"%")
	}

	query += " ORDER BY timestamp DESC"

	limit := filter.Limit
	if limit <= 0 {
		limit = 1000 // Default limit
	}
	query += " LIMIT ?"
	args = append(args, limit)

	rows, err := db.conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query failed (service=%q level=%q host=%q search=%q limit=%d): %w",
			filter.Service, filter.Level, filter.Host, filter.Search, limit, err)
	}
	defer rows.Close()

	var logs []models.Log
	for rows.Next() {
		var logEntry models.Log
		var metadataJSON []byte

		err := rows.Scan(&logEntry.ID, &logEntry.Timestamp, &logEntry.Service, &logEntry.Level,
			&logEntry.Message, &metadataJSON, &logEntry.Host, &logEntry.CreatedAt)
		if err != nil {
			return nil, fmt.Errorf("failed to scan log row: %w", err)
		}

		if len(metadataJSON) > 0 {
			if unmarshalErr := json.Unmarshal(metadataJSON, &logEntry.Metadata); unmarshalErr != nil {
				slog.Warn("failed to unmarshal log metadata",
					"log_id", logEntry.ID,
					"service", logEntry.Service,
					"error", unmarshalErr,
				)
			}
		}

		logs = append(logs, logEntry)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating log rows: %w", err)
	}

	return logs, nil
}

// cachedFilterOptions returns the cached filter options if they are still fresh.
func (db *DB) cachedFilterOptions() (models.FilterOptions, bool) {
	db.filterCache.mu.RLock()
	defer db.filterCache.mu.RUnlock()
	if time.Now().Before(db.filterCache.expires) {
		return db.filterCache.options, true
	}
	return models.FilterOptions{}, false
}

// GetFilterOptions returns the distinct services, levels and hosts. Results are
// cached for filterCacheTTL; on a cache miss, concurrent callers share a single
// database refresh via singleflight instead of each running their own queries.
func (db *DB) GetFilterOptions(ctx context.Context) (models.FilterOptions, error) {
	if options, ok := db.cachedFilterOptions(); ok {
		slog.Debug("filter options served from cache")
		return options, nil
	}

	ch := db.filterGroup.DoChan("filter-options", func() (any, error) {
		// Another refresh may have filled the cache while this caller waited.
		if options, ok := db.cachedFilterOptions(); ok {
			return options, nil
		}
		refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), filterQueryTimeout)
		defer cancel()
		return db.loadFilterOptions(refreshCtx)
	})

	select {
	case res := <-ch:
		if res.Err != nil {
			return models.FilterOptions{}, res.Err
		}
		return res.Val.(models.FilterOptions), nil
	case <-ctx.Done():
		// The caller gave up, but the shared refresh keeps running and will
		// populate the cache for the next request.
		return models.FilterOptions{}, ctx.Err()
	}
}

// loadFilterOptions queries the database for filter options and updates the cache.
func (db *DB) loadFilterOptions(ctx context.Context) (models.FilterOptions, error) {
	totalStart := time.Now()
	var options models.FilterOptions

	// Get distinct services
	queryStart := time.Now()
	services, err := db.getDistinctValues(ctx, "service")
	if err != nil {
		slog.Error("filter query failed", "column", "service", "duration_ms", time.Since(queryStart).Milliseconds(), "error", err)
		return options, err
	}
	slog.Info("filter query completed", "column", "service", "count", len(services), "duration_ms", time.Since(queryStart).Milliseconds())
	options.Services = services

	// Get distinct levels
	queryStart = time.Now()
	levels, err := db.getDistinctValues(ctx, "level")
	if err != nil {
		slog.Error("filter query failed", "column", "level", "duration_ms", time.Since(queryStart).Milliseconds(), "error", err)
		return options, err
	}
	slog.Info("filter query completed", "column", "level", "count", len(levels), "duration_ms", time.Since(queryStart).Milliseconds())
	options.Levels = levels

	// Get distinct hosts
	queryStart = time.Now()
	hosts, err := db.getDistinctValues(ctx, "host")
	if err != nil {
		slog.Error("filter query failed", "column", "host", "duration_ms", time.Since(queryStart).Milliseconds(), "error", err)
		return options, err
	}
	slog.Info("filter query completed", "column", "host", "count", len(hosts), "duration_ms", time.Since(queryStart).Milliseconds())
	options.Hosts = hosts

	slog.Info("filter options fetched from database", "total_duration_ms", time.Since(totalStart).Milliseconds(),
		"services", len(services), "levels", len(levels), "hosts", len(hosts))

	// Update cache
	db.filterCache.mu.Lock()
	db.filterCache.options = options
	db.filterCache.expires = time.Now().Add(filterCacheTTL)
	db.filterCache.mu.Unlock()

	return options, nil
}

// allowedFilterColumns defines the only column names that can be used in getDistinctValues
// to prevent SQL injection if the function is ever called with user input.
var allowedFilterColumns = map[string]bool{
	"service": true,
	"level":   true,
	"host":    true,
}

func (db *DB) getDistinctValues(ctx context.Context, column string) ([]string, error) {
	// Validate column name against allowlist to prevent SQL injection
	if !allowedFilterColumns[column] {
		return nil, fmt.Errorf("invalid column name: %s", column)
	}

	// SELECT DISTINCT would scan every entry in the column's index, which is
	// O(rows) and far too slow on a large table. Instead, walk the index with a
	// recursive CTE ("loose index scan"): each step seeks straight to the next
	// larger value, so the cost is O(distinct values * log rows). MIN() skips
	// NULLs, and values come out in ascending order. LIMIT 100 keeps dropdowns
	// usable and also stops the recursion early.
	query := fmt.Sprintf(`
		WITH RECURSIVE distinct_values(v) AS (
			SELECT MIN(%[1]s) FROM logs
			UNION ALL
			SELECT (SELECT MIN(%[1]s) FROM logs WHERE %[1]s > distinct_values.v)
			FROM distinct_values
			WHERE distinct_values.v IS NOT NULL
		)
		SELECT v FROM distinct_values WHERE v IS NOT NULL LIMIT 100`, column)
	rows, err := db.conn.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("failed to query distinct %s values: %w", column, err)
	}
	defer rows.Close()

	var values []string
	for rows.Next() {
		var val string
		if err := rows.Scan(&val); err != nil {
			return nil, fmt.Errorf("failed to scan distinct %s value: %w", column, err)
		}
		values = append(values, val)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating distinct %s rows: %w", column, err)
	}

	return values, nil
}

// deleteBatchSize is the number of rows removed per DELETE during retention
// cleanup. Each batch is its own short transaction, so the write lock is only
// held briefly and ingest can interleave between batches.
const deleteBatchSize = 5000

// deleteBatchPause is how long cleanup sleeps between batches. SQLite's lock is
// not fair: without a pause, the cleanup loop would re-acquire the write lock
// immediately and starve ingest requests waiting in their busy handler.
const deleteBatchPause = 10 * time.Millisecond

// DeleteOldLogs deletes logs with a timestamp older than olderThan. Rows are
// removed in batches of deleteBatchSize, each committed separately, so:
//   - the write lock is never held for long, and ingest keeps working;
//   - progress is kept if ctx expires part way through (the count of rows
//     deleted so far is returned alongside the error);
//   - the WAL stays small, since each commit can be checkpointed.
//
// After deleting, the WAL is checkpointed and truncated (see CheckpointWAL).
// Freed pages are reused by later inserts, so the database file stops growing
// once retention keeps up, but it does not shrink.
func (db *DB) DeleteOldLogs(ctx context.Context, olderThan time.Duration) (int64, error) {
	return db.deleteOldLogs(ctx, olderThan, deleteBatchSize, deleteBatchPause)
}

func (db *DB) deleteOldLogs(ctx context.Context, olderThan time.Duration, batchSize int, pause time.Duration) (int64, error) {
	cutoff := time.Now().Add(-olderThan)

	stmt, err := db.conn.PrepareContext(ctx, `
		DELETE FROM logs WHERE id IN (
			SELECT id FROM logs WHERE timestamp < ? LIMIT ?
		)`)
	if err != nil {
		return 0, fmt.Errorf("failed to prepare cleanup statement: %w", err)
	}
	defer stmt.Close()

	var total int64
	for batch := 1; ; batch++ {
		result, err := stmt.ExecContext(ctx, cutoff, batchSize)
		if err != nil {
			return total, fmt.Errorf("failed to delete logs older than %s (batch %d, %d rows deleted so far): %w",
				cutoff.Format(time.RFC3339), batch, total, err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return total, fmt.Errorf("failed to get deleted row count (batch %d): %w", batch, err)
		}
		total += affected

		if affected < int64(batchSize) {
			break
		}

		select {
		case <-ctx.Done():
			return total, fmt.Errorf("cleanup stopped after %d rows (batch %d): %w", total, batch, ctx.Err())
		case <-time.After(pause):
		}
	}

	if total > 0 {
		if err := db.CheckpointWAL(ctx); err != nil {
			// The rows are already deleted; a failed checkpoint only means the
			// WAL file stays large until the next one. Report but don't fail.
			slog.Warn("wal checkpoint after cleanup failed", "error", err)
		}
	}

	return total, nil
}

// CheckpointWAL copies the WAL back into the main database file and truncates
// the WAL to zero bytes. SQLite's automatic checkpoints are PASSIVE and never
// shrink the WAL file, so after a large delete it would otherwise keep its
// high-water size on disk.
func (db *DB) CheckpointWAL(ctx context.Context) error {
	var busy, logFrames, checkpointed int
	err := db.conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &checkpointed)
	if err != nil {
		return fmt.Errorf("wal checkpoint failed: %w", err)
	}
	if busy != 0 {
		// A reader or writer kept the checkpoint from completing; the next
		// cleanup will try again.
		slog.Warn("wal checkpoint could not complete", "log_frames", logFrames, "checkpointed_frames", checkpointed)
		return nil
	}
	slog.Info("wal checkpoint completed")
	return nil
}

func (db *DB) Close() error {
	return db.conn.Close()
}
