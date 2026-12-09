package csi

// The durable store is the lifecycle's state on Linux; other builds have no store.
var _ lifecycleState = (*stateStore)(nil)
