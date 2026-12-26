//go:build !linux

package csi

import "context"

// The native mount, held-descriptor tool and unmount primitives require Linux.

func (HostMounter) probeHeldDevice(context.Context, *qualifiedSession, *devicePin, DeviceIdentity) (probeClass, error) {
	return probeUnknown, errLinuxPaths
}
func (HostMounter) formatHeldExt4(context.Context, *qualifiedSession, *devicePin, DeviceIdentity) error {
	return errLinuxPaths
}
func (HostMounter) growHeldExt4(context.Context, *qualifiedSession, *devicePin, DeviceIdentity) error {
	return errLinuxPaths
}
func (HostMounter) mountStage(context.Context, *qualifiedSession, *pinnedPath, *devicePin, DeviceIdentity, ownerCapability, bool) (mountEvidence, error) {
	return mountEvidence{}, errLinuxPaths
}
func (HostMounter) bindFilesystemPublication(*qualifiedSession, *pinnedPath, *pinnedPath, mountEvidence, *devicePin, DeviceIdentity, ownerCapability, bool) (mountEvidence, error) {
	return mountEvidence{}, errLinuxPaths
}
func (HostMounter) bindBlockPublication(*qualifiedSession, *pinnedPath, *devicePin, DeviceIdentity, *devicePin, DeviceIdentity, ownerCapability, bool) (mountEvidence, error) {
	return mountEvidence{}, errLinuxPaths
}
func (HostMounter) unmountOwned(*qualifiedSession, *pinnedPath, string, volumePathKind, mountEvidence) error {
	return errLinuxPaths
}
