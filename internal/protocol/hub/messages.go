package hub

import (
	devices "agentrepo/internal/devices"
	"agentrepo/internal/sessions"
)

// PairRequest is the body a runner sends to redeem a pairing code.
type PairRequest struct {
	Token        string                     `json:"token"`
	DeviceID     string                     `json:"deviceId"`
	RuntimeID    string                     `json:"runtimeId"`
	Name         string                     `json:"name"`
	OS           string                     `json:"os"`
	Arch         string                     `json:"arch"`
	Hostname     string                     `json:"hostname"`
	Capabilities devices.DeviceCapabilities `json:"capabilities"`
}

// RunnerFrame is one control-channel message. hello, heartbeat and
// capabilities share this shape; unused fields stay empty.
type RunnerFrame struct {
	Workspaces   []sessions.RepoWorkspace   `json:"workspaces,omitempty"`
	Sessions     []sessions.Session         `json:"sessions,omitempty"`
	Type         string                     `json:"type"`
	DeviceID     string                     `json:"deviceId,omitempty"`
	RuntimeID    string                     `json:"runtimeId,omitempty"`
	OS           string                     `json:"os,omitempty"`
	Arch         string                     `json:"arch,omitempty"`
	Hostname     string                     `json:"hostname,omitempty"`
	Capabilities devices.DeviceCapabilities `json:"capabilities"`
}
