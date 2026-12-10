//go:build !linux

package csi

func openStateStore(*qualifiedSession) (*stateStore, error) { return nil, errLinuxPaths }

func openLifecycleState(*qualifiedSession) (lifecycleState, error) { return nil, errLinuxPaths }
