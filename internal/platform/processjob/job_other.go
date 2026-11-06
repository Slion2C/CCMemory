//go:build !windows && !linux

package processjob

import (
	"context"
	"errors"
)

var errUnsupported = errors.New("当前平台未实现可证明的进程树监督，已拒绝受管跨机执行")

type Job struct{}

func (*Job) IdlePair() bool { return false }

func Start(string, []string, []string) (*Job, error) { return nil, errUnsupported }
func (*Job) Active() (uint32, error)                 { return 0, errUnsupported }
func (*Job) Stop(context.Context) error              { return errUnsupported }
func (*Job) Close() error                            { return nil }
