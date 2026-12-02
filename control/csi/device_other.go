//go:build !linux

package csi

import "errors"

// Device lifecycle effects require Linux's block-device and diskseq interfaces.
type hostDeviceFS struct{}

var errLinuxDevice = errors.New("block device verification requires Linux")

func (hostDeviceFS) lstat(string) (deviceStat, error) { return deviceStat{}, errLinuxDevice }
func (hostDeviceFS) stat(string) (deviceStat, error)  { return deviceStat{}, errLinuxDevice }
func (hostDeviceFS) readFile(string) ([]byte, error)  { return nil, errLinuxDevice }
func (hostDeviceFS) open(string) (openDevice, error)  { return nil, errLinuxDevice }
