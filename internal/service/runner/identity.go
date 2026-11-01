// Package runner is the device side of a hub: a stable device id, a rotating
// runtime id, a local capability probe, and the control-channel client.
// It never reads Agent or Git credential files.
package runner

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"agentrepo/internal/atomicfile"
)

const deviceFileName = "device.json"

var idPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{8,128}$`)

// Identity is the durable runner record under <data-dir>/runner/device.json.
// RuntimeID is intentionally absent: it is generated on every process start.
type Identity struct {
	DeviceID string `json:"device_id"`
	Token    string `json:"token,omitempty"`
	Name     string `json:"name,omitempty"`
}

// Load reads a previously saved identity. A missing file is os.ErrNotExist.
func Load(dataDir string) (Identity, error) {
	body, err := os.ReadFile(devicePath(dataDir))
	if err != nil {
		return Identity{}, err
	}
	var id Identity
	if err := json.Unmarshal(body, &id); err != nil {
		return Identity{}, fmt.Errorf("设备身份文件已损坏：%w", err)
	}
	if !idPattern.MatchString(id.DeviceID) {
		return Identity{}, errors.New("设备身份文件已损坏")
	}
	return id, nil
}

// HasToken reports whether a device token is already stored. It does not
// create the identity file.
func HasToken(dataDir string) bool {
	id, err := Load(dataDir)
	return err == nil && id.Token != ""
}

// LoadOrCreate returns the stable device id and a runtime id that is new on
// every call. The runtime id is not written to disk.
func LoadOrCreate(dataDir string) (Identity, string, error) {
	runtimeID, err := newRuntimeID()
	if err != nil {
		return Identity{}, "", err
	}
	id, err := Load(dataDir)
	if err == nil {
		return id, runtimeID, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return Identity{}, "", err
	}
	deviceID, err := newDeviceID()
	if err != nil {
		return Identity{}, "", err
	}
	id = Identity{DeviceID: deviceID}
	if err := Save(dataDir, id); err != nil {
		return Identity{}, "", err
	}
	return id, runtimeID, nil
}

// Save writes the identity with mode 0600. The file never contains a runtime id.
func Save(dataDir string, id Identity) error {
	if !idPattern.MatchString(id.DeviceID) {
		return errors.New("设备标识无效")
	}
	dir := filepath.Join(dataDir, "runner")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("无法创建设备目录：%w", err)
	}
	body, err := json.MarshalIndent(id, "", "  ")
	if err != nil {
		return err
	}
	body = append(body, '\n')
	path := devicePath(dataDir)
	if err := atomicfile.Write(path, body); err != nil {
		return fmt.Errorf("无法保存设备身份：%w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("无法收紧设备身份文件权限：%w", err)
	}
	return nil
}

func devicePath(dataDir string) string {
	return filepath.Join(dataDir, "runner", deviceFileName)
}

func newDeviceID() (string, error) {
	return prefixedID("dev_")
}

func newRuntimeID() (string, error) {
	return prefixedID("rt_")
}

func prefixedID(prefix string) (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(buf[:]), nil
}
