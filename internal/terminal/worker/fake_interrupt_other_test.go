//go:build !windows

package worker

func configureFakeInterrupt() error { return nil }
