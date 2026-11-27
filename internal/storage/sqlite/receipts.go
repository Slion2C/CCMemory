package sqlite

import (
	"context"
	"errors"
	"fmt"
	"time"

	"agentrepo/internal/sessions/lineage"
)

// Transient lease-renewal receipts are the only protocol operation whose receipt
// volume grows without bound while a Runner idles: the Runner renews a lease
// every few seconds and each renewal stores a fresh receipt. Re-applying such an
// action is equivalent to replaying its receipt (both only extend the same
// lease or reservation), so only the newest few are kept per principal.
const (
	ephemeralReceiptObserver = "observer.heartbeat"
	ephemeralReceiptInit     = "init.heartbeat"
	maxEphemeralReceipts     = 32
)

// ephemeralReceipt reports whether an operation's receipt may be discarded
// after the bounded window. Every other action keeps an immutable receipt
// forever, because it proves an accepted canonical or lifecycle transition.
func ephemeralReceipt(action string) bool {
	return action == ephemeralReceiptObserver || action == ephemeralReceiptInit
}

const pruneEphemeralReceiptsSQL = `
	DELETE FROM protocol_receipts
	WHERE principal=? AND operation=?
	  AND rowid NOT IN (
		SELECT rowid FROM protocol_receipts
		WHERE principal=? AND operation=?
		ORDER BY rowid DESC LIMIT ?
	  )`

// pruneEphemeralReceiptsLocked bounds one transient action's receipts for one
// principal inside the writing transaction, so the table cannot grow while the
// Hub runs.
func (t *protocolTx) pruneEphemeralReceipts(principal, action string) error {
	_, err := t.tx.ExecContext(t.ctx, pruneEphemeralReceiptsSQL, principal, action, principal, action, maxEphemeralReceipts)
	return err
}

// PruneEphemeralReceipts bounds the transient lease-renewal receipts that older
// builds accumulated without limit. Open runs it once on an upgraded database,
// and Compact runs it again before reclaiming file space.
func (s *Store) PruneEphemeralReceipts(ctx context.Context) error {
	if s.write == nil {
		return errors.New("数据库不可写")
	}
	rows, err := s.write.QueryContext(ctx, `SELECT DISTINCT principal, operation FROM protocol_receipts WHERE operation IN (?, ?)`, ephemeralReceiptObserver, ephemeralReceiptInit)
	if err != nil {
		return fmt.Errorf("无法读取瞬态回执分组：%w", err)
	}
	type group struct{ principal, operation string }
	var groups []group
	for rows.Next() {
		var g group
		if err := rows.Scan(&g.principal, &g.operation); err != nil {
			rows.Close()
			return err
		}
		groups = append(groups, g)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, g := range groups {
		if _, err := s.write.ExecContext(ctx, pruneEphemeralReceiptsSQL, g.principal, g.operation, g.principal, g.operation, maxEphemeralReceipts); err != nil {
			return fmt.Errorf("无法裁剪瞬态回执：%w", err)
		}
	}
	return nil
}

// receiptRetentionWindow bounds the offline retention of high-frequency content
// receipts. Their idempotency answer is rebuildable from the committed lineage
// row, so a stopped Hub's verify --compact may drop the oldest ones instead of
// keeping one JSON row per batch forever. The window is deliberately generous:
// a Runner that lost an ACK retries within seconds, not weeks.
const receiptRetentionWindow = 30 * 24 * time.Hour

const pruneExpiredReceiptsSQL = `
	DELETE FROM protocol_receipts
	WHERE operation=? AND created_at<>'' AND created_at < ?`

// PruneExpiredReceipts drops the high-frequency content receipts that are older
// than the retention window. It runs only from Compact, which the offline
// verify command invokes on a stopped Hub: the receipts are idempotency aids,
// never authority, and the lineage row still holds the committed head.
func (s *Store) PruneExpiredReceipts(ctx context.Context, now time.Time) error {
	if s.write == nil {
		return errors.New("数据库不可写")
	}
	cutoff := now.UTC().Add(-receiptRetentionWindow).Format(time.RFC3339Nano)
	for _, operation := range []string{"history.batch", "live.publish"} {
		if !lineage.SummaryReceiptAction(operation) {
			continue
		}
		if _, err := s.write.ExecContext(ctx, pruneExpiredReceiptsSQL, operation, cutoff); err != nil {
			return fmt.Errorf("无法裁剪历史回执：%w", err)
		}
	}
	return nil
}

// Compact reclaims the file space that pruned rows and deleted objects leave
// behind. It rewrites the whole database, so it only runs with the Hub stopped
// and its data-directory lock held. Readers are closed first: Windows cannot
// truncate a WAL or rewrite the main file while a pooled connection still holds
// the shared-memory sibling open.
func (s *Store) Compact(ctx context.Context) error {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if s.closed || s.write == nil {
		return errors.New("数据库已关闭")
	}
	if err := s.PruneEphemeralReceipts(ctx); err != nil {
		return err
	}
	// verify --compact also drops the high-frequency content receipts past the
	// retention window; a running Hub never calls this path.
	if err := s.PruneExpiredReceipts(ctx, time.Now()); err != nil {
		return err
	}
	reader := s.read
	s.read = nil
	if reader != nil {
		if err := reader.Close(); err != nil {
			return err
		}
	}
	if _, err := s.write.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return errors.Join(fmt.Errorf("无法截断 SQLite WAL：%w", err), s.reopenReaders())
	}
	if _, err := s.write.ExecContext(ctx, "VACUUM"); err != nil {
		return errors.Join(fmt.Errorf("无法压缩 SQLite 数据库：%w", err), s.reopenReaders())
	}
	// In WAL mode VACUUM's rewritten pages land in the WAL first. Checkpointing
	// again moves them into the main file and truncates the log, which is what
	// makes the on-disk database actually shrink.
	if _, err := s.write.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return errors.Join(fmt.Errorf("无法截断 VACUUM 后的 SQLite WAL：%w", err), s.reopenReaders())
	}
	return s.reopenReaders()
}

// reopenReaders restores the read pool Compact closed, so later reads still
// work from the compacted file.
func (s *Store) reopenReaders() error {
	if s.path == "" {
		return nil
	}
	dsn, err := fileDSN(s.path, readerQuery())
	if err != nil {
		return err
	}
	db, err := openPool(dsn, readerConns)
	if err != nil {
		return fmt.Errorf("无法重新打开 SQLite 读连接：%w", err)
	}
	s.read = db
	return nil
}
