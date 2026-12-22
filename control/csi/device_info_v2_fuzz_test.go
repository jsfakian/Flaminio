package csi

import "testing"

func FuzzParseDeviceInfoV2(f *testing.F) {
	f.Add("v", "none")
	f.Add("v", "v starting 01234567-89ab-cdef-0123-456789abcdef 7 1 0 aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee")
	f.Add("v", "v running 01234567-89ab-cdef-0123-456789abcdef 7 1 3 - /dev/ublkb1 240:1 11")
	f.Add("v", "bound op 4 v running 01234567-89ab-cdef-0123-456789abcdef 7 1 0 aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee /dev/ublkb1 240:1 11")
	f.Fuzz(func(t *testing.T, volume, answer string) {
		_, _ = parseDeviceInfoV2(volume, answer)
		_, _ = parseOperationStatus(volume, "1b4e28ba-2fa1-4d2b-883f-0016d3cca427", answer)
	})
}
