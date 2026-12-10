package csi

// HostMounter runs the node's pinned-path, device, mount-inspection and native mount
// primitives (79-U5a-*, 79-U5c-*); hostLifecycleOps wraps it for the lifecycle.
type HostMounter struct {
	devices   deviceFS
	sysfsRoot string
	native    *nativeOps // nil: host native mount/tool operations
}
