package opencode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
)

const (
	maxListPages = 50
	listBasePath = "/api/session?parentID=null&archived=false&order=desc&limit=100"
)

// SessionTime captures OpenCode's millisecond-epoch session timestamps.
type SessionTime struct {
	Created float64                    `json:"created"`
	Updated float64                    `json:"updated"`
	Raw     map[string]json.RawMessage `json:"-"`
}

// UnmarshalJSON decodes known time fields while keeping unknown properties intact.
func (t *SessionTime) UnmarshalJSON(data []byte) error {
	type alias struct {
		Created float64 `json:"created"`
		Updated float64 `json:"updated"`
	}
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	delete(raw, "created")
	delete(raw, "updated")
	t.Created = a.Created
	t.Updated = a.Updated
	if len(raw) > 0 {
		t.Raw = raw
	}
	return nil
}

// LocationRef identifies the workspace directory recorded on a session.
type LocationRef struct {
	Directory string `json:"directory"`
}

// SessionInfo models the typed subset of OpenCode's Session.Info schema while
// preserving the original raw object and any unknown top-level fields.
type SessionInfo struct {
	ID       string                     `json:"id"`
	ParentID string                     `json:"parentID,omitempty"`
	Title    string                     `json:"title,omitempty"`
	Time     SessionTime                `json:"time"`
	Location LocationRef                `json:"location"`
	Extra    map[string]json.RawMessage `json:"-"`
	Raw      json.RawMessage            `json:"-"`
}

// UnmarshalJSON decodes known Session.Info fields and keeps unknown fields as raw JSON.
func (s *SessionInfo) UnmarshalJSON(data []byte) error {
	type alias struct {
		ID       string      `json:"id"`
		ParentID string      `json:"parentID,omitempty"`
		Title    string      `json:"title,omitempty"`
		Time     SessionTime `json:"time"`
		Location LocationRef `json:"location"`
	}
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	for _, key := range []string{"id", "parentID", "title", "time", "location"} {
		delete(raw, key)
	}
	s.ID = a.ID
	s.ParentID = a.ParentID
	s.Title = a.Title
	s.Time = a.Time
	s.Location = a.Location
	s.Raw = append([]byte(nil), data...)
	if len(raw) > 0 {
		s.Extra = raw
	}
	return nil
}

// CursorInfo carries pagination cursors returned by /api/session.
type CursorInfo struct {
	Next     *string                    `json:"next,omitempty"`
	Previous *string                    `json:"previous,omitempty"`
	Extra    map[string]json.RawMessage `json:"-"`
}

// UnmarshalJSON decodes cursor fields while keeping any unknown properties.
func (c *CursorInfo) UnmarshalJSON(data []byte) error {
	type alias struct {
		Next     *string `json:"next,omitempty"`
		Previous *string `json:"previous,omitempty"`
	}
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	delete(raw, "next")
	delete(raw, "previous")
	c.Next = a.Next
	c.Previous = a.Previous
	if len(raw) > 0 {
		c.Extra = raw
	}
	return nil
}

// SessionsResponse models GET /api/session paginated output.
type SessionsResponse struct {
	Data   []SessionInfo              `json:"data"`
	Cursor *CursorInfo                `json:"cursor,omitempty"`
	Extra  map[string]json.RawMessage `json:"-"`
}

// UnmarshalJSON decodes SessionsResponse and preserves unknown envelope fields.
func (r *SessionsResponse) UnmarshalJSON(data []byte) error {
	type alias struct {
		Data   []SessionInfo `json:"data"`
		Cursor *CursorInfo   `json:"cursor,omitempty"`
	}
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	delete(raw, "data")
	delete(raw, "cursor")
	r.Data = a.Data
	r.Cursor = a.Cursor
	if len(raw) > 0 {
		r.Extra = raw
	}
	return nil
}

// ExportData models the payload inside GET /api/experimental/session/<id>/export.
type ExportData struct {
	Info     SessionInfo                `json:"info"`
	Messages []json.RawMessage          `json:"messages"`
	Extra    map[string]json.RawMessage `json:"-"`
}

// UnmarshalJSON decodes ExportData and keeps unknown properties as raw JSON.
func (d *ExportData) UnmarshalJSON(data []byte) error {
	type alias struct {
		Info     SessionInfo       `json:"info"`
		Messages []json.RawMessage `json:"messages"`
	}
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	delete(raw, "info")
	delete(raw, "messages")
	d.Info = a.Info
	d.Messages = a.Messages
	if len(raw) > 0 {
		d.Extra = raw
	}
	return nil
}

type exportEnvelope struct {
	Data json.RawMessage `json:"data"`
}

// ExportSession fetches and decodes one session's export payload through the
// read-only CLI API runner.
func ExportSession(ctx context.Context, runner Runner, home, id string) (ExportData, error) {
	return exportSession(ctx, runner, home, id)
}

func exportSession(ctx context.Context, runner Runner, home, id string) (ExportData, error) {
	data, _, err := exportSessionRaw(ctx, runner, home, id)
	return data, err
}

func exportSessionRaw(ctx context.Context, runner Runner, home, id string) (ExportData, []byte, error) {
	if !ValidSessionID(id) {
		return ExportData{}, nil, fmt.Errorf("无效的 OpenCode 会话 ID：%q", id)
	}
	path := "/api/experimental/session/" + url.PathEscape(id) + "/export"
	raw, err := runner.API(ctx, home, "GET", path)
	if err != nil {
		return ExportData{}, nil, err
	}
	var env exportEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return ExportData{}, nil, fmt.Errorf("解析 OpenCode 会话 %s 导出响应失败：%w", id, err)
	}
	trimmed := bytes.TrimSpace(env.Data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ExportData{}, nil, fmt.Errorf("OpenCode 会话 %s 导出响应缺少 data 对象", id)
	}
	var data ExportData
	if err := json.Unmarshal(trimmed, &data); err != nil {
		return ExportData{}, nil, fmt.Errorf("解析 OpenCode 会话 %s 导出数据失败：%w", id, err)
	}
	if data.Info.ID == "" {
		return ExportData{}, nil, fmt.Errorf("OpenCode 会话 %s 导出响应缺少 info.id", id)
	}
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, trimmed); err != nil {
		return ExportData{}, nil, fmt.Errorf("压缩 OpenCode 会话 %s 导出数据失败：%w", id, err)
	}
	return data, compacted.Bytes(), nil
}

func listSessions(ctx context.Context, runner Runner, home string) ([]SessionInfo, error) {
	var all []SessionInfo
	cursor := ""
	for page := 0; page < maxListPages; page++ {
		path := listBasePath
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		raw, err := runner.API(ctx, home, "GET", path)
		if err != nil {
			return nil, err
		}
		var resp SessionsResponse
		if err := json.Unmarshal(raw, &resp); err != nil {
			return nil, fmt.Errorf("解析 OpenCode 会话列表响应失败：%w", err)
		}
		all = append(all, resp.Data...)
		if resp.Cursor == nil || resp.Cursor.Next == nil || *resp.Cursor.Next == "" || *resp.Cursor.Next == cursor {
			break
		}
		cursor = *resp.Cursor.Next
	}
	return all, nil
}
