//go:build !integration

package repository

func relabelAfterVolumeRemoved(_, _ string) error {
	return nil
}
