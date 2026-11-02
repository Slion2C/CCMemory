// Package model holds the domain types shared by the repository, service and
// handler layers. It must not import any other internal package.
package model

import "time"

// Session is one native Agent conversation, described by the shared web API
// contract.
type Session struct {
	DeviceID   string    `json:"deviceId,omitempty"`
	DeviceName string    `json:"deviceName,omitempty"`
	RepoKey    string    `json:"repoKey,omitempty"`
	RepoName   string    `json:"repoName,omitempty"`
	LocalOnly  bool      `json:"localOnly"`
	Key        string    `json:"key"`
	ID         string    `json:"id"`
	Agent      string    `json:"agent"`
	Title      string    `json:"title"`
	CWD        string    `json:"cwd"`
	Project    string    `json:"project"`
	Updated    time.Time `json:"updated"`
	Size       int64     `json:"size"`
	Favorite   bool      `json:"favorite"`
	Hidden     bool      `json:"hidden"`
	// SyncKey is the un-namespaced storage key used by Hub history rows.
	// It is deliberately omitted from the browser contract.
	SyncKey string `json:"-"`

	// File and Home are internal handles for later history/terminal tickets and
	// are deliberately not serialized.
	File string `json:"-"`
	Home string `json:"-"`
}

// Root is one native Agent home directory to scan.
type Root struct {
	Agent string
	Home  string
}
