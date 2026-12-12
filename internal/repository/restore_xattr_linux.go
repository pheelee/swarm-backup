//go:build linux

package repository

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/sys/unix"
)

func rootXattrNames(root string) ([]string, error) {
	size, err := unix.Llistxattr(root, nil)
	if errors.Is(err, unix.ENOTSUP) && size == 0 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if size == 0 {
		return nil, nil
	}
	data := make([]byte, size)
	n, err := unix.Llistxattr(root, data)
	if err != nil {
		return nil, err
	}
	return strings.Split(strings.TrimSuffix(string(data[:n]), "\x00"), "\x00"), nil
}

func applyRootXattrs(root string, expected map[string][]byte) error {
	names, err := rootXattrNames(root)
	if err != nil {
		return fmt.Errorf("list root extended attributes: %w", err)
	}
	for _, name := range names {
		if _, ok := expected[name]; !ok {
			if err := unix.Lremovexattr(root, name); err != nil {
				return fmt.Errorf("remove root extended attribute %q: %w", name, err)
			}
		}
	}
	for name, value := range expected {
		if err := unix.Lsetxattr(root, name, value, 0); err != nil {
			return fmt.Errorf("set root extended attribute %q: %w", name, err)
		}
	}
	names, err = rootXattrNames(root)
	if err != nil {
		return fmt.Errorf("verify root extended attributes: %w", err)
	}
	if len(names) != len(expected) {
		return errors.New("restored root extended attribute count differs from snapshot")
	}
	for _, name := range names {
		value, ok := expected[name]
		if !ok {
			return fmt.Errorf("unexpected root extended attribute %q", name)
		}
		size, err := unix.Lgetxattr(root, name, nil)
		if err != nil {
			return fmt.Errorf("read root extended attribute %q: %w", name, err)
		}
		data := make([]byte, size)
		n, err := unix.Lgetxattr(root, name, data)
		if err != nil || !bytes.Equal(data[:n], value) {
			return fmt.Errorf("verify root extended attribute %q: value differs or cannot be read: %v", name, err)
		}
	}
	return nil
}
