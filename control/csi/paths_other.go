//go:build !linux

package csi

import (
	"errors"
	"os"
)

var errLinuxPaths = errors.New("pinned CSI path and mount inspection requires Linux")

func acquirePathBootstrap(string, string) (*pathBootstrap, error) { return nil, errLinuxPaths }
func (*qualifiedSession) pinVolumePath(string, string, volumePathKind, bool) (*pinnedPath, error) {
	return nil, errLinuxPaths
}
func duplicateFile(*os.File) (*os.File, error)      { return nil, errLinuxPaths }
func readKubeletInventory(string) ([]byte, error)   { return nil, errLinuxPaths }
func (*pathBootstrap) checkProfileResources() error { return errLinuxPaths }
func (*pathBootstrap) checkSocketDir(string) error  { return errLinuxPaths }
