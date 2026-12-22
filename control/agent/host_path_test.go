package agent

import "testing"

func TestValidDevicePath(t *testing.T) {
	for _, path := range []string{"/dev/sda", "/dev/disk/by-id/wwn-1", "/dev/mapper/fl-data"} {
		if err := validDevicePath(path); err != nil {
			t.Errorf("accepted path %q refused: %v", path, err)
		}
	}
	for _, path := range []string{"", "sda", "/dev/", "/dev/../sda", "/dev/sda/../sdb", "/dev/sda sdb", "/dev/sda;id", "/tmp/sda", "/dev/sda\n"} {
		if err := validDevicePath(path); err == nil {
			t.Errorf("rejected path %q accepted", path)
		}
	}
}
