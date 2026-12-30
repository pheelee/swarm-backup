//go:build !linux

package repository

import "errors"

func applyRootXattrs(string, map[string][]byte) error {
	return errors.New("restoring root extended attributes requires Linux")
}
