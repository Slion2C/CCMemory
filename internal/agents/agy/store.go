package agy

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"agentrepo/internal/platform/safefs"
	_ "modernc.org/sqlite"
)

const (
	summariesDBFile  = "conversation_summaries.db"
	conversationsDir = "conversations"
	brainDir         = "brain"
	transcriptSubdir = ".system_generated/logs"
	transcriptFile   = "transcript.jsonl"
	appDataDirCLI    = "antigravity-cli"
)

type summaryEntry struct {
	ID       string
	CWD      string
	Title    string
	Preview  string
	ParentID string
	Updated  string
}

func readOnlyDSN(cleanPath string) string {
	p := filepath.ToSlash(filepath.Clean(cleanPath))
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	q := url.Values{}
	q.Set("mode", "ro")
	q.Add("_pragma", "busy_timeout(2000)")
	q.Add("_pragma", "query_only(ON)")
	u := url.URL{
		Scheme:   "file",
		Path:     p,
		RawQuery: q.Encode(),
	}
	return u.String()
}

func openReadOnlySQLite(path string) (*sql.DB, error) {
	clean, err := safefs.PlainAbsolutePath(path, true)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", readOnlyDSN(clean))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// readSummaryIndex reads antigravity-cli conversation metadata from
// conversation_summaries.db. Missing DB is not an error (empty map).
func readSummaryIndex(home string) (map[string]summaryEntry, error) {
	path := filepath.Join(home, summariesDBFile)
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return map[string]summaryEntry{}, nil
	}
	db, err := openReadOnlySQLite(path)
	if err != nil {
		return nil, fmt.Errorf("打开 agy 摘要索引失败：%w", err)
	}
	defer db.Close()

	rows, err := db.Query(`
		SELECT conversation_id, title, preview, workspace_uris, parent_conversation_id, last_modified_time
		FROM conversation_summaries
		WHERE app_data_dir = ?`, appDataDirCLI)
	if err != nil {
		return nil, fmt.Errorf("查询 agy 摘要索引失败：%w", err)
	}
	defer rows.Close()

	out := map[string]summaryEntry{}
	for rows.Next() {
		var id, title, preview, urisJSON, parentID, updated string
		if err := rows.Scan(&id, &title, &preview, &urisJSON, &parentID, &updated); err != nil {
			return nil, fmt.Errorf("读取 agy 摘要行失败：%w", err)
		}
		out[id] = summaryEntry{
			ID:       id,
			CWD:      firstWorkspaceCWD(urisJSON),
			Title:    strings.TrimSpace(title),
			Preview:  strings.TrimSpace(preview),
			ParentID: strings.TrimSpace(parentID),
			Updated:  strings.TrimSpace(updated),
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历 agy 摘要索引失败：%w", err)
	}
	return out, nil
}

func firstWorkspaceCWD(urisJSON string) string {
	urisJSON = strings.TrimSpace(urisJSON)
	if urisJSON == "" {
		return ""
	}
	var uris []string
	if json.Unmarshal([]byte(urisJSON), &uris) != nil {
		return ""
	}
	for _, u := range uris {
		if p := fileURIToPath(u); p != "" {
			return p
		}
	}
	return ""
}

// readConversationMetadata reads the primary workspace URI and trajectory
// identity from conversations/<id>.db without modifying the source DB.
func readConversationMetadata(dbPath string) (workspaceURI string, cascadeID string, err error) {
	db, err := openReadOnlySQLite(dbPath)
	if err != nil {
		return "", "", err
	}
	defer db.Close()

	if err := db.QueryRow(`SELECT cascade_id FROM trajectory_meta LIMIT 1`).Scan(&cascadeID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", "", err
	}
	var blob []byte
	err = db.QueryRow(`SELECT data FROM trajectory_metadata_blob WHERE id = 'main'`).Scan(&blob)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", cascadeID, err
	}
	if len(blob) > 0 {
		workspaceURI, err = extractWorkspaceURIFromTrajectoryMetadata(blob)
		if err != nil {
			return "", cascadeID, err
		}
	}
	return workspaceURI, cascadeID, nil
}

// snapshotConversationDB writes a self-contained, WAL-checkpointed copy of
// srcDBPath into dstDBPath without ever writing to the source directory.
func snapshotConversationDB(srcDBPath, dstDBPath string) error {
	cleanSrc, err := safefs.PlainAbsolutePath(srcDBPath, true)
	if err != nil {
		return err
	}
	cleanDst, err := safefs.PlainAbsolutePath(dstDBPath, false)
	if err != nil {
		return err
	}
	_ = os.Remove(cleanDst)

	walInfo, walErr := os.Lstat(cleanSrc + "-wal")
	hasWAL := walErr == nil && walInfo.Mode().IsRegular() && walInfo.Size() > 0
	if !hasWAL {
		data, err := os.ReadFile(cleanSrc)
		if err != nil {
			return fmt.Errorf("读取 agy 会话数据库失败：%w", err)
		}
		if err := os.WriteFile(cleanDst, data, 0o600); err != nil {
			return fmt.Errorf("写入 agy 会话数据库快照失败：%w", err)
		}
		return nil
	}

	// Copy db + -wal (+ -shm if present) into a private temp dir and VACUUM INTO
	// cleanDst so the source database is never opened read-write.
	tmpDir, err := os.MkdirTemp("", "agy-wal-snap-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	tmpDB := filepath.Join(tmpDir, "conv.db")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		src := cleanSrc + suffix
		st, statErr := os.Lstat(src)
		if statErr != nil || st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
			continue
		}
		data, readErr := os.ReadFile(src)
		if readErr != nil {
			return fmt.Errorf("读取 agy 会话数据库%s失败：%w", suffix, readErr)
		}
		if writeErr := os.WriteFile(tmpDB+suffix, data, 0o600); writeErr != nil {
			return writeErr
		}
	}

	db, err := sql.Open("sqlite", filepath.ToSlash(tmpDB))
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	if _, err := db.Exec(`VACUUM INTO ?`, cleanDst); err != nil {
		return fmt.Errorf("导出 agy 会话数据库快照失败：%w", err)
	}
	return nil
}

// verifyConversationIntegrity checks that dbPath is a valid SQLite database
// containing the expected cascade_id in trajectory_meta.
func verifyConversationIntegrity(dbPath, wantID string) error {
	db, err := openReadOnlySQLite(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	var res string
	if err := db.QueryRow(`PRAGMA quick_check(1)`).Scan(&res); err != nil || res != "ok" {
		return fmt.Errorf("agy 会话数据库完整性校验失败：%v (%s)", err, res)
	}
	var cascadeID string
	if err := db.QueryRow(`SELECT cascade_id FROM trajectory_meta LIMIT 1`).Scan(&cascadeID); err != nil {
		return fmt.Errorf("agy 会话数据库缺少 trajectory_meta：%w", err)
	}
	if wantID != "" && cascadeID != wantID {
		return fmt.Errorf("agy 会话数据库 cascade_id=%q 与预期 %q 不一致", cascadeID, wantID)
	}
	return nil
}

func nativeTranscriptPath(home, id string) string {
	return filepath.Join(home, brainDir, id, filepath.FromSlash(transcriptSubdir), transcriptFile)
}

func nativeConversationDBPath(home, id string) string {
	return filepath.Join(home, conversationsDir, id+".db")
}
