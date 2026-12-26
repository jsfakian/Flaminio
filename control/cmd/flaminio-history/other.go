//go:build !linux

package main

import "io"

var commands = map[string]func(args []string, stdout io.Writer) error{"seal": seal}
