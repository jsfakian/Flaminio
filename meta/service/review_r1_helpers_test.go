package service

import (
	"path/filepath"
	"runtime"
)

func testdataPath(name string) string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "api", "testdata", name)
}
