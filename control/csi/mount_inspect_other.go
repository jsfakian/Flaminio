//go:build !linux

package csi

func (HostMounter) MountTable(*pathBootstrap) (MountTable, error) { return MountTable{}, errLinuxPaths }
func (HostMounter) Inspect(*pathBootstrap, string) (MountInspection, error) {
	return MountInspection{}, errLinuxPaths
}
func (HostMounter) SnapshotDeviceUses(*qualifiedSession, *devicePin, DeviceIdentity) (DeviceUseSnapshot, error) {
	return DeviceUseSnapshot{}, errLinuxPaths
}
