//go:build !linux

package csi

func openStateStore(*qualifiedSession) (*stateStore, error) { return nil, errLinuxPaths }
