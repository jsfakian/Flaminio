package service

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
)

func testdataFile(name string) ([]byte, error) {
	_, file, _, _ := runtime.Caller(0)
	return os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "api", "testdata", name))
}

func decodeHex(s string) ([]byte, error) {
	return hex.DecodeString(s)
}
