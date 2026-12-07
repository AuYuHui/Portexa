// Package storage owns the SQLite schema and the single-writer boundary.
package storage

import (
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	gormsqlite "gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

//go:embed migrations/001_phase1.sql
var initialSchema string

//go:embed migrations/002_server_directory.sql
var directorySchema string

//go:embed migrations/003_daily_reports.sql
var dailySchema string

//go:embed migrations/004_trade_clock.sql
var clockSchema string

//go:embed migrations/005_account_statistics.sql
var statisticsSchema string

//go:embed migrations/006_history_comments.sql
var historyCommentsSchema string

//go:embed migrations/007_collection_settings.sql
var collectionSchema string

//go:embed migrations/008_asset_trends.sql
var assetTrendsSchema string

//go:embed migrations/009_analytics.sql
var analyticsSchema string

//go:embed migrations/010_analytics_clock_evidence.sql
var analyticsClockSchema string

//go:embed migrations/011_market_rest.sql
var marketRestSchema string

//go:embed migrations/012_rest_learning.sql
var restLearningSchema string

//go:embed migrations/016_account_deletion.sql
var accountDeletionSchema string

//go:embed migrations/017_mt5_collection.sql
var mt5CollectionSchema string

//go:embed migrations/018_position_excursions.sql
var positionExcursionsSchema string

//go:embed migrations/019_daily_closed_trade_extremes.sql
var dailyClosedTradeExtremesSchema string

//go:embed migrations/020_collection_endpoints.sql
var collectionEndpointsSchema string

//go:embed migrations/021_history_checked_through.sql
var historyCheckedThroughSchema string

//go:embed migrations/022_performance_indexes.sql
var performanceIndexesSchema string

var ErrNotFound = gorm.ErrRecordNotFound
var ErrConflict = errors.New("state conflict")
var ErrDenied = errors.New("operation denied")
var ErrClosed = errors.New("store closed")

const ApplicationID = 0x50545841
const SchemaVersion = 22

const (
	defaultBusyTimeoutMS = 5000

	DefaultHighWriteTimeout = 5 * time.Second
	DefaultLowWriteTimeout  = 15 * time.Second

	SlowWriteWaitThreshold = 100 * time.Millisecond
	SlowWriteTxThreshold   = 200 * time.Millisecond
)

const (
	ErrClassSQLiteBusy       = "sqlite_busy"
	ErrClassDeadlineExceeded = "deadline_exceeded"
	ErrClassCanceled         = "canceled"
	ErrClassDiskFull         = "disk_full"
	ErrClassIOError          = "io_error"
	ErrClassConstraint       = "constraint"
	ErrClassCorrupt          = "corrupt"
	ErrClassClosed           = "closed"
	ErrClassOther            = "other"
)

type Priority int

const (
	High Priority = iota
	Low
)

func (p Priority) String() string {
	switch p {
	case High:
		return "high"
	case Low:
		return "low"
	default:
		return "unknown"
	}
}

func defaultWriteTimeout(priority Priority) time.Duration {
	if priority == Low {
		return DefaultLowWriteTimeout
	}
	return DefaultHighWriteTimeout
}

// SlowWriteEvent contains sanitized queue and transaction timing metrics for a slow write.
type SlowWriteEvent struct {
	Priority   Priority
	QueueDepth int
	WaitMS     int64
	TxMS       int64
	ErrClass   string
}

type writeRequest struct {
	ctx           context.Context
	priority      Priority
	timeout       time.Duration
	enqueuedAt    time.Time
	queueDepth    int
	fn            func(*gorm.DB) error
	done          chan error
	noTransaction bool
}

type Store struct {
	Read             *gorm.DB
	writer           *gorm.DB
	readSQL          *sql.DB
	writeSQL         *sql.DB
	path             string
	version          string
	high             chan writeRequest
	low              chan writeRequest
	stop             chan struct{}
	closed           atomic.Bool
	wg               sync.WaitGroup
	maintenanceMu    sync.RWMutex
	maintenance      Maintenance
	backupStepPages  int
	backupStepPause  time.Duration
	maintainInterval time.Duration
	observerMu       sync.RWMutex
	slowWriteFn      func(SlowWriteEvent)
}

func NewID() string {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		panic("cryptographic random source unavailable")
	}
	return hex.EncodeToString(id[:])
}

func Open(path string) (*Store, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(filepath.Dir(abs), 0700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(abs, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = file.Close(); err != nil {
		return nil, err
	}
	if err = os.Chmod(abs, 0600); err != nil {
		return nil, err
	}
	wsql, err := openSQL(abs, false)
	if err != nil {
		return nil, err
	}
	s := &Store{
		writeSQL:         wsql,
		path:             abs,
		high:             make(chan writeRequest, 128),
		low:              make(chan writeRequest, 128),
		stop:             make(chan struct{}),
		backupStepPages:  DefaultBackupStepPages,
		backupStepPause:  DefaultBackupStepPause,
		maintainInterval: defaultMaintenanceInterval,
	}
	success := false
	defer func() {
		if !success {
			wsql.Close()
			if s.readSQL != nil {
				s.readSQL.Close()
			}
		}
	}()
	if err = wsql.QueryRow("SELECT sqlite_version()").Scan(&s.version); err != nil {
		return nil, err
	}
	if !SupportedVersion(s.version) {
		return nil, errors.New("SQLite 3.51.3 or newer is required")
	}
	var mode string
	if err = wsql.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); err != nil || mode != "wal" {
		return nil, errors.New("could not enable SQLite WAL")
	}
	if err = migrate(wsql); err != nil {
		return nil, err
	}
	s.writer, err = wrapGORM(wsql)
	if err != nil {
		return nil, err
	}
	s.readSQL, err = openSQL(abs, true)
	if err != nil {
		return nil, err
	}
	s.Read, err = wrapGORM(s.readSQL)
	if err != nil {
		return nil, err
	}
	s.wg.Add(1)
	go s.writeLoop()
	success = true
	return s, nil
}

func openSQL(path string, readOnly bool) (*sql.DB, error) {
	u := url.URL{Scheme: "file", Path: path}
	q := url.Values{}
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", defaultBusyTimeoutMS))
	q.Add("_pragma", "cache_size(-32768)")
	q.Add("_pragma", "temp_store(MEMORY)")
	q.Add("_pragma", "mmap_size(268435456)")
	if readOnly {
		q.Set("mode", "ro")
	} else {
		q.Add("_pragma", "synchronous(FULL)")
		q.Add("_pragma", "wal_autocheckpoint(1000)")
	}
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if readOnly {
		db.SetMaxOpenConns(4)
		db.SetMaxIdleConns(4)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err = db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func wrapGORM(db *sql.DB) (*gorm.DB, error) {
	return gorm.Open(gormsqlite.New(gormsqlite.Config{Conn: db}), &gorm.Config{
		SkipDefaultTransaction: true,
		PrepareStmt:            true,
		Logger:                 logger.Default.LogMode(logger.Silent),
	})
}

func SupportedVersion(version string) bool {
	var major, minor, patch int
	if _, err := fmt.Sscanf(version, "%d.%d.%d", &major, &minor, &patch); err != nil {
		return false
	}
	return major > 3 || (major == 3 && (minor > 51 || (minor == 51 && patch >= 3)))
}

func migrate(db *sql.DB) (result error) {
	var application, version int
	if err := db.QueryRow("PRAGMA application_id").Scan(&application); err != nil {
		return err
	}
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version == SchemaVersion && application == ApplicationID {
		return nil
	}
	if (version == 0 && application != 0) || (version > 0 && application != ApplicationID) || version < 0 || version > SchemaVersion {
		return errors.New("unsupported database schema")
	}
	if version == 0 {
		var count int
		if err := db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'").Scan(&count); err != nil || count != 0 {
			return errors.New("refusing to initialize a nonempty database")
		}
	}
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// SQLite checks foreign keys explicitly after rebuilding the parent tables.
	if _, err = conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF; PRAGMA legacy_alter_table=ON"); err != nil {
		return err
	}
	defer func() {
		_, restoreErr := conn.ExecContext(ctx, "PRAGMA legacy_alter_table=OFF; PRAGMA foreign_keys=ON")
		result = errors.Join(result, restoreErr)
	}()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if version == 0 {
		if _, err = tx.Exec(initialSchema); err != nil {
			return err
		}
	}
	if version < 2 {
		if _, err = tx.Exec(directorySchema); err != nil {
			return err
		}
	}
	if version < 3 {
		if _, err = tx.Exec(dailySchema); err != nil {
			return err
		}
	}
	if version < 4 {
		if _, err = tx.Exec(clockSchema); err != nil {
			return err
		}
	}
	if version < 5 {
		if _, err = tx.Exec(statisticsSchema); err != nil {
			return err
		}
	}
	if version < 6 {
		if _, err = tx.Exec(historyCommentsSchema); err != nil {
			return err
		}
	}
	if version < 7 {
		if _, err = tx.Exec(collectionSchema); err != nil {
			return err
		}
	}
	if version < 8 {
		if _, err = tx.Exec(assetTrendsSchema); err != nil {
			return err
		}
	}
	if version < 9 {
		if _, err = tx.Exec(analyticsSchema); err != nil {
			return err
		}
	}
	if version < 10 {
		if _, err = tx.Exec(analyticsClockSchema); err != nil {
			return err
		}
	}
	if version < 11 {
		if _, err = tx.Exec(marketRestSchema); err != nil {
			return err
		}
	}
	if version < 12 {
		if _, err = tx.Exec(restLearningSchema); err != nil {
			return err
		}
	}
	if version < 13 {
		if err = rebuildTables(tx, mt5Schema, "accounts", "servers"); err != nil {
			return err
		}
	}
	if version < 14 {
		if _, err = tx.Exec(mt5HistorySchema); err != nil {
			return err
		}
	}
	if version < 15 {
		if _, err = tx.Exec(mt5NativeOnlySchema); err != nil {
			return err
		}
	}
	if version < 16 {
		if err = rebuildTables(tx, accountDeletionSchema, "accounts"); err != nil {
			return err
		}
		if _, err = tx.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS accounts_active_login
			ON accounts(server_id, login) WHERE removed_at_ms IS NULL`); err != nil {
			return err
		}
	}
	if version < 17 {
		if _, err = tx.Exec(mt5CollectionSchema); err != nil {
			return err
		}
	}
	if version < 18 {
		if _, err = tx.Exec(positionExcursionsSchema); err != nil {
			return err
		}
	}
	if version < 19 {
		if _, err = tx.Exec(dailyClosedTradeExtremesSchema); err != nil {
			return err
		}
	}
	if version < 20 {
		if _, err = tx.Exec(collectionEndpointsSchema); err != nil {
			return err
		}
	}
	if version < 21 {
		if _, err = tx.Exec(historyCheckedThroughSchema); err != nil {
			return err
		}
	}
	if version < 22 {
		if _, err = tx.Exec(performanceIndexesSchema); err != nil {
			return err
		}
	}
	if err = checkForeignKeys(tx); err != nil {
		return err
	}
	if _, err = tx.Exec(fmt.Sprintf("PRAGMA application_id=%d", ApplicationID)); err != nil {
		return err
	}
	if _, err = tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", SchemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Version() string { return s.version }

func (s *Store) Close() error {
	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	close(s.stop)
	s.wg.Wait()
	readErr := s.readSQL.Close()
	_, checkpointErr := s.writeSQL.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	return errors.Join(readErr, checkpointErr, s.writeSQL.Close())
}

func (s *Store) SetSlowWriteObserver(fn func(SlowWriteEvent)) {
	s.observerMu.Lock()
	s.slowWriteFn = fn
	s.observerMu.Unlock()
}

func (s *Store) QueueDepth() int {
	return len(s.high) + len(s.low)
}

func (s *Store) Write(ctx context.Context, priority Priority, fn func(*gorm.DB) error) error {
	return s.write(ctx, priority, 0, fn, false)
}

func (s *Store) WriteWithTimeout(ctx context.Context, priority Priority, timeout time.Duration, fn func(*gorm.DB) error) error {
	return s.write(ctx, priority, timeout, fn, false)
}

func (s *Store) write(ctx context.Context, priority Priority, timeout time.Duration, fn func(*gorm.DB) error, noTransaction bool) error {
	if s.closed.Load() {
		return ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if timeout <= 0 {
		timeout = defaultWriteTimeout(priority)
	}
	req := writeRequest{
		ctx:           ctx,
		priority:      priority,
		timeout:       timeout,
		enqueuedAt:    time.Now(),
		queueDepth:    len(s.high) + len(s.low) + 1,
		fn:            fn,
		done:          make(chan error, 1),
		noTransaction: noTransaction,
	}
	queue := s.high
	if priority == Low {
		queue = s.low
	}
	select {
	case queue <- req:
	case <-ctx.Done():
		return ctx.Err()
	case <-s.stop:
		return ErrClosed
	}
	select {
	case err := <-req.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-s.stop:
		return ErrClosed
	}
}

func (s *Store) writeLoop() {
	defer s.wg.Done()
	for {
		var req writeRequest
		select {
		case <-s.stop:
			return
		case req = <-s.high:
		default:
			select {
			case <-s.stop:
				return
			case req = <-s.high:
			case req = <-s.low:
			}
		}
		started := time.Now()
		waitMS := started.Sub(req.enqueuedAt).Milliseconds()
		depth := max(req.queueDepth, len(s.high)+len(s.low)+1)
		timeout := req.timeout
		if timeout <= 0 {
			timeout = defaultWriteTimeout(req.priority)
		}
		ctx, cancel := context.WithTimeout(req.ctx, timeout)
		err := ctx.Err()
		if err == nil {
			if req.noTransaction {
				err = req.fn(s.writer.WithContext(ctx))
			} else {
				err = s.writer.WithContext(ctx).Transaction(req.fn)
			}
		}
		cancel()
		txMS := time.Since(started).Milliseconds()
		if waitMS > SlowWriteWaitThreshold.Milliseconds() || txMS > SlowWriteTxThreshold.Milliseconds() {
			s.observerMu.RLock()
			observer := s.slowWriteFn
			s.observerMu.RUnlock()
			if observer != nil {
				observer(SlowWriteEvent{
					Priority:   req.priority,
					QueueDepth: depth,
					WaitMS:     waitMS,
					TxMS:       txMS,
					ErrClass:   ClassifyError(err),
				})
			}
		}
		req.done <- err
	}
}

// ClassifyError maps storage and SQLite errors to a closed, sanitized category.
func ClassifyError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, ErrClosed) || errors.Is(err, sql.ErrConnDone) {
		return ErrClassClosed
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ErrClassDeadlineExceeded
	}
	if errors.Is(err, context.Canceled) {
		return ErrClassCanceled
	}
	if errors.Is(err, errBackupIntegrity) || errors.Is(err, errBackupForeignKey) || errors.Is(err, errBackupSchema) {
		return ErrClassCorrupt
	}
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) {
		switch sqliteErr.Code() & 0xff {
		case sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED:
			return ErrClassSQLiteBusy
		case sqlite3.SQLITE_FULL:
			return ErrClassDiskFull
		case sqlite3.SQLITE_IOERR, sqlite3.SQLITE_CANTOPEN, sqlite3.SQLITE_READONLY, sqlite3.SQLITE_PROTOCOL:
			return ErrClassIOError
		case sqlite3.SQLITE_CONSTRAINT:
			return ErrClassConstraint
		case sqlite3.SQLITE_CORRUPT, sqlite3.SQLITE_NOTADB:
			return ErrClassCorrupt
		}
	}
	if errors.Is(err, syscall.ENOSPC) {
		return ErrClassDiskFull
	}
	if errors.Is(err, syscall.EIO) || errors.Is(err, syscall.EROFS) || errors.Is(err, syscall.EACCES) || errors.Is(err, os.ErrPermission) {
		return ErrClassIOError
	}
	if errors.Is(err, gorm.ErrDuplicatedKey) || errors.Is(err, gorm.ErrForeignKeyViolated) || errors.Is(err, gorm.ErrCheckConstraintViolated) {
		return ErrClassConstraint
	}
	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "database is locked"),
		strings.Contains(lower, "database table is locked"),
		strings.Contains(lower, "sqlite_busy"),
		strings.Contains(lower, "sqlite_locked"):
		return ErrClassSQLiteBusy
	case strings.Contains(lower, "deadline exceeded"):
		return ErrClassDeadlineExceeded
	case strings.Contains(lower, "context canceled"):
		return ErrClassCanceled
	case strings.Contains(lower, "database or disk is full"),
		strings.Contains(lower, "disk full"),
		strings.Contains(lower, "no space left on device"),
		strings.Contains(lower, "sqlite_full"):
		return ErrClassDiskFull
	case strings.Contains(lower, "disk i/o error"),
		strings.Contains(lower, "sqlite_ioerr"),
		strings.Contains(lower, "input/output error"),
		strings.Contains(lower, "permission denied"),
		strings.Contains(lower, "read-only file system"):
		return ErrClassIOError
	case strings.Contains(lower, "constraint failed"),
		strings.Contains(lower, "sqlite_constraint"):
		return ErrClassConstraint
	case strings.Contains(lower, "database disk image is malformed"),
		strings.Contains(lower, "file is not a database"),
		strings.Contains(lower, "sqlite_corrupt"),
		strings.Contains(lower, "sqlite_notadb"),
		strings.Contains(lower, "integrity check failed"),
		strings.Contains(lower, "foreign key check failed"):
		return ErrClassCorrupt
	case strings.Contains(lower, "database is closed"),
		strings.Contains(lower, "store closed"):
		return ErrClassClosed
	default:
		return ErrClassOther
	}
}

// IsTransientError reports whether err is a temporary lock or timeout failure
// that callers may retry with backoff instead of treating as a fatal storage failure.
func IsTransientError(err error) bool {
	switch ClassifyError(err) {
	case ErrClassSQLiteBusy, ErrClassDeadlineExceeded:
		return true
	default:
		return false
	}
}
