package sqlite

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

const (
	busyTimeoutMS = 5000
	readerConns   = 4
)

// Store is a SQLite file opened as a single-writer pool plus a multi-reader
// pool. Close must run before the directory is removed: Windows cannot delete
// a file, or its WAL/SHM siblings, while a handle is still open.
type Store struct {
	path     string
	deviceID string

	write *sql.DB
	read  *sql.DB

	// recoveryEnabled is the explicit recovery-verification policy. It defaults to false, so a
	// store built by Open does not read trusted evidence until the composition root enables it.
	// ProtocolTransaction samples it once, so one transaction sees one policy.
	recoveryEnabled atomic.Bool

	closeMu sync.Mutex
	closed  bool
}

// SetRecoveryVerificationEnabled turns resolution of accepted recovery evidence on or off. It is
// disabled by default. Enabling it never grants authority by itself: every read still recomputes
// against current accepted evidence, keys, profiles, runtimes and copies. Disabling it makes every
// resolved read fall back to the empty proof set, which authorizes nothing.
func (s *Store) SetRecoveryVerificationEnabled(enabled bool) {
	s.recoveryEnabled.Store(enabled)
}

// Open creates the database file if needed, applies embedded migrations, and
// ensures the single local device row. path is the database file, not the
// parent directory.
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("缺少 SQLite 路径")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("无法创建 SQLite 目录：%w", err)
	}

	writeDSN, err := fileDSN(path, writerQuery())
	if err != nil {
		return nil, err
	}
	writeDB, err := openPool(writeDSN, 1)
	if err != nil {
		return nil, fmt.Errorf("无法打开 SQLite 写连接：%w", err)
	}
	// The file exists once the first connection succeeds. Best-effort: Windows
	// may ignore the mode, and a failure here must not abort startup.
	_ = os.Chmod(path, 0o600)

	s := &Store{path: path, write: writeDB}
	ctx := context.Background()
	if err := s.migrate(ctx); err != nil {
		_ = s.Close()
		return nil, err
	}
	if err := s.ensureLocalDevice(ctx); err != nil {
		_ = s.Close()
		return nil, err
	}
	// An upgraded database may carry every lease-renewal receipt its Runners ever
	// sent. Bound them before serving, so the Hub stops growing on idle installs.
	if err := s.PruneEphemeralReceipts(ctx); err != nil {
		_ = s.Close()
		return nil, err
	}

	readDSN, err := fileDSN(path, readerQuery())
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	readDB, err := openPool(readDSN, readerConns)
	if err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("无法打开 SQLite 读连接：%w", err)
	}
	s.read = readDB
	return s, nil
}

// OpenReadOnly opens an existing database for inspection without migrations,
// device seeding, cleanup, or WAL checkpointing. The file must already be at
// this build's schema and cleanly closed (a stopped hub), which is what the
// offline content verification expects.
func OpenReadOnly(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("缺少 SQLite 路径")
	}
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	readDSN, err := fileDSN(path, readerQuery())
	if err != nil {
		return nil, err
	}
	readDB, err := openPool(readDSN, readerConns)
	if err != nil {
		return nil, fmt.Errorf("无法以只读方式打开 SQLite：%w", err)
	}
	return &Store{path: path, read: readDB}, nil
}

// Path returns the database file path.
func (s *Store) Path() string { return s.path }

// DeviceID is the stable id of the local device row created on first open.
func (s *Store) DeviceID() string { return s.deviceID }

// Close checkpoints the WAL and releases both pools. It is safe to call twice.
// Callers on Windows must Close before removing the parent directory.
func (s *Store) Close() error {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true

	var err error
	// Readers first, so the writer can truncate the WAL without a shared lock
	// still holding the shm file open.
	if s.read != nil {
		err = s.read.Close()
		s.read = nil
	}
	if s.write != nil {
		_, _ = s.write.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
		if closeErr := s.write.Close(); err == nil {
			err = closeErr
		}
		s.write = nil
	}
	return err
}

func openPool(dsn string, maxOpen int) (*sql.DB, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxOpen)
	db.SetConnMaxLifetime(0)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func writerQuery() url.Values {
	q := url.Values{}
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", busyTimeoutMS))
	q.Add("_pragma", "foreign_keys(ON)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Set("_txlock", "immediate")
	return q
}

func readerQuery() url.Values {
	q := url.Values{}
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", busyTimeoutMS))
	q.Add("_pragma", "foreign_keys(ON)")
	q.Add("_pragma", "query_only(ON)")
	// SQLite honours mode=ro on the URI and ignores the read-write flag the
	// driver passes to sqlite3_open_v2. query_only is the backstop.
	q.Set("mode", "ro")
	return q
}

// fileDSN builds a file: URI so Windows drive letters and spaces survive.
// Query parameters the driver does not understand are ignored by SQLite itself.
func fileDSN(path string, query url.Values) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	p := filepath.ToSlash(filepath.Clean(abs))
	if !strings.HasPrefix(p, "/") {
		// Windows: C:/data/hub.db -> /C:/data/hub.db, which url.URL renders as
		// file:///C:/data/hub.db.
		p = "/" + p
	}
	u := url.URL{Scheme: "file", Path: p, RawQuery: query.Encode()}
	return u.String(), nil
}

func (s *Store) ensureLocalDevice(ctx context.Context) error {
	var id string
	err := s.write.QueryRowContext(ctx, `SELECT id FROM devices WHERE role = 'local' ORDER BY created_at LIMIT 1`).Scan(&id)
	if err == nil {
		s.deviceID = id
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("无法读取本机设备记录：%w", err)
	}
	id, err = randomID()
	if err != nil {
		return err
	}
	name, err := os.Hostname()
	if err != nil || name == "" {
		name = "local"
	}
	_, err = s.write.ExecContext(ctx, `
		INSERT INTO devices (id, name, role, created_at) VALUES (?, ?, 'local', ?)
	`, id, name, now())
	if err != nil {
		return fmt.Errorf("无法写入本机设备记录：%w", err)
	}
	s.deviceID = id
	return nil
}

func randomID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
