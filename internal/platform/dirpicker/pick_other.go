//go:build !windows && !darwin && !linux

package dirpicker

import "context"

// Pick reports that this host has no directory chooser.
func Pick(context.Context) (string, error) {
	return "", ErrUnsupported
}
