// Package dirpicker opens the host's native directory chooser. It is used by
// local mode only: the server calls it from a background request so a long
// dialog does not hold an HTTP response open.
package dirpicker

import "errors"

// ErrUnsupported reports that this host has no usable directory chooser.
var ErrUnsupported = errors.New("当前系统没有可用的目录选择器")
