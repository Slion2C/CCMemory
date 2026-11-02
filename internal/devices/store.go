package devices

import (
	"context"
	"errors"
	"time"

	"agentrepo/internal/sessions"
)

var (
	// ErrPairingRejected means the code is unknown, expired, or already used.
	// Callers must not distinguish those cases.
	ErrPairingRejected = errors.New("配对码无效或已使用")
	// ErrDeviceNotFound means the id is not a runner device.
	ErrDeviceNotFound = errors.New("设备不存在")
	// ErrLocalDevice means a runner tried to claim the catalog device row.
	ErrLocalDevice = errors.New("不能覆盖本机设备")
)

// Store contains only persistence operations required by this capability.
type Store interface {
	DeviceRepos(context.Context, string) ([]string, error)
	ReplaceDirectory(context.Context, string, []sessions.Session, []sessions.Root, ...[]sessions.RepoWorkspace) error
	InsertPairingToken(ctx context.Context, id, tokenHash, deviceName string, repos []string, expiresAt time.Time) error
	RedeemPairingToken(ctx context.Context, tokenHash string, device Device, newTokenHash string) error
	DeviceByToken(ctx context.Context, tokenHash string) (Device, bool, error)
	ListRunnerDevices(ctx context.Context) ([]Device, error)
	RevokeDevice(ctx context.Context, id string) error
	TouchDevice(ctx context.Context, id, runtimeID, osName, arch, hostname, capabilities string) (bool, error)
	AppendHistoryBatch(context.Context, string, Presence) (sessions.SyncBoundary, int64, error)
	SyncCursors(context.Context, string) (map[string]sessions.HistoryCursor, error)
}
