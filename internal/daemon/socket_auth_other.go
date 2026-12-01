//go:build !darwin && !linux

package daemon

import "errors"

func socketPeerUID(int) (uint32, error) {
	return 0, errors.New("socket peer credentials are unavailable")
}
