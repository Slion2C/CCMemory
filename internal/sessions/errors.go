package sessions

import (
	"errors"
)

// ErrStaleCursor reports that a history byte cursor no longer points inside the
// native transcript, for example because the file was rewritten or shrank. The
// web layer maps it to 409 so the UI can fall back to the newest page.
var ErrStaleCursor = errors.New("历史游标已失效，请重新打开会话")

// ErrMetadataCorrupt reports that an attribute file cannot be parsed. Writes
// stay refused until the user repairs or removes the file; the file itself is
// never reset or overwritten, because that would destroy the only copy.
var ErrMetadataCorrupt = errors.New("管理属性文件已损坏")
