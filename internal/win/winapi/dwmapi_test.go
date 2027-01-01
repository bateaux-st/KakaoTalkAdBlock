//go:build windows

package winapi

import (
	"math"
	"runtime"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestBorderMargins(t *testing.T) {
	if size := unsafe.Sizeof(frameMargins{}); size != 8 {
		t.Fatalf("FRAME_MARGIN size = %d, want 8", size)
	}
	for _, tc := range []struct {
		crop int32
		want frameMargins
	}{
		{-1, frameMargins{}},
		{0, frameMargins{}},
		{125, frameMargins{1, 1, 1, 126}},
		{math.MaxInt16 - 1, frameMargins{1, 1, 1, math.MaxInt16}},
		{math.MaxInt16, frameMargins{1, 1, 1, math.MaxInt16}},
		{math.MaxInt32, frameMargins{1, 1, 1, math.MaxInt16}},
	} {
		if got := borderMargins(tc.crop, 1); got != tc.want {
			t.Errorf("borderMargins(%d) = %+v, want %+v", tc.crop, got, tc.want)
		}
	}
	if got := borderMargins(125, 2); got.Bottom != 127 {
		t.Errorf("two-pixel border: got bottom=%d, want 127", got.Bottom)
	}
}

func TestDwmFrameAttributes(t *testing.T) {
	if windows.RtlGetVersion().BuildNumber < 22000 {
		t.Skip("DWM corner and border attributes require Windows 11")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	class, _ := syscall.UTF16PtrFromString("STATIC")
	pos := int32(-30000)
	h, _, err := user32.NewProc("CreateWindowExW").Call(0x08000080, uintptr(unsafe.Pointer(class)), 0,
		0x96cf0000, uintptr(pos), uintptr(pos), 536, 847, 0, 0, 0, 0)
	if h == 0 {
		t.Fatalf("CreateWindowExW: %v", err)
	}
	defer user32.NewProc("DestroyWindow").Call(h)
	hwnd := windows.HWND(h)
	if !SetDwmCornerPreferenceValue(hwnd, 2) {
		t.Fatal("failed to set DWMWCP_ROUND")
	}
	if got, ok := GetDwmCornerPreference(hwnd); !ok || got != 2 {
		t.Fatalf("initial corner preference = %d, %t", got, ok)
	}
	for _, disabled := range []bool{true, false} {
		if !SetDwmNcRenderingDisabled(hwnd, disabled) || !SetDwmBorderColorNone(hwnd, disabled) || !SetDwmCornerPreference(hwnd, disabled) {
			t.Fatalf("setting DWM frame attributes with disabled=%t failed", disabled)
		}
		// The NC policy is write-only. Query the resulting NC rendering state.
		const dwmwaNcRenderingEnabled = 1
		var enabled int32
		hr, _, _ := dwmGetWindowAttribute.Call(h, dwmwaNcRenderingEnabled, uintptr(unsafe.Pointer(&enabled)), unsafe.Sizeof(enabled))
		if uint32(hr) != 0 || (enabled != 0) == disabled {
			t.Errorf("disabled=%t: enabled=%d HRESULT=0x%08x", disabled, enabled, uint32(hr))
		}
		want := int32(0)
		if disabled {
			want = 1
		}
		if got, ok := GetDwmCornerPreference(hwnd); !ok || got != want {
			t.Errorf("corner preference = %d, %t, want %d", got, ok, want)
		}
	}
	if allocs := testing.AllocsPerRun(100, func() { GetDwmCornerPreference(hwnd) }); allocs != 0 {
		t.Errorf("GetDwmCornerPreference allocated %v times/op", allocs)
	}
}

func TestSetDwmBorderMargins(t *testing.T) {
	build := windows.RtlGetVersion().BuildNumber
	if build < 26100 {
		t.Skip("DWMWA_BORDER_MARGINS requires Windows 11 build 26100 or later")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer RestoreThreadDpiAwareness(EnableThreadPerMonitorV2DpiAwareness())

	class, _ := syscall.UTF16PtrFromString("STATIC")
	pos := int32(-30000)
	h, _, err := user32.NewProc("CreateWindowExW").Call(0x08000080, uintptr(unsafe.Pointer(class)), 0,
		0x90000000, uintptr(pos), uintptr(pos), 400, 600, 0, 0, 0, 0)
	if h == 0 {
		t.Fatalf("CreateWindowExW: %v", err)
	}
	defer user32.NewProc("DestroyWindow").Call(h)
	hwnd := windows.HWND(h)

	// Probe with the actual native layout independently of the wrapper.
	native := [4]int16{1, 1, 1, 101}
	hr, _, _ := dwmSetWindowAttribute.Call(h, 40, uintptr(unsafe.Pointer(&native)), unsafe.Sizeof(native))
	t.Logf("build=%d dpi=%d FRAME_MARGIN=%d HRESULT=0x%08x", build, GetDpiForWindow(hwnd), unsafe.Sizeof(native), uint32(hr))
	if uint32(hr) == 0x80070057 && build == 26100 {
		t.Skip("early build 26100 releases lack the border margins update")
	}
	if uint32(hr) != 0 {
		t.Fatalf("DwmSetWindowAttribute: HRESULT=0x%08x", uint32(hr))
	}
	var rect Rect
	if !GetWindowRect(hwnd, &rect) {
		t.Fatal("GetWindowRect failed")
	}
	const dwmwaExtendedFrameBounds = 9
	get := dwmapi.NewProc("DwmGetWindowAttribute")
	for _, crop := range []int32{125, 0} {
		if !SetDwmBorderMargins(hwnd, crop) || !RefreshWindowFrame(hwnd) {
			t.Fatalf("applying crop %d failed", crop)
		}
		var frame Rect
		hr, _, _ := get.Call(h, dwmwaExtendedFrameBounds, uintptr(unsafe.Pointer(&frame)), unsafe.Sizeof(frame))
		if uint32(hr) != 0 || frame.Bottom != rect.Bottom-crop {
			t.Errorf("crop=%d HRESULT=0x%08x frame=%+v, want bottom=%d", crop, uint32(hr), frame, rect.Bottom-crop)
		}
	}
}
