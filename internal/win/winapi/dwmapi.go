package winapi

import (
	"math"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	dwmwaNcRenderingPolicy           = 2
	dwmwaExtendedFrameBounds         = 9
	dwmwaWindowCornerPreference      = 33
	dwmwaBorderColor                 = 34
	dwmwaVisibleFrameBorderThickness = 37
	dwmwaBorderMargins               = 40
	DwmCornerDoNotRound              = 1
)

// FRAME_MARGIN uses four SHORTs, unlike the 32-bit fields in MARGINS.
type frameMargins struct {
	Left   int16
	Right  int16
	Top    int16
	Bottom int16
}

var dwmapi = windows.NewLazySystemDLL("dwmapi.dll")
var dwmSetWindowAttribute = dwmapi.NewProc("DwmSetWindowAttribute")
var dwmGetWindowAttribute = dwmapi.NewProc("DwmGetWindowAttribute")

func borderMargins(bottomCrop, thickness int32) frameMargins {
	if bottomCrop <= 0 {
		return frameMargins{}
	}
	// The margin includes the border (1 px at 120 DPI, 2 px at 144 DPI).
	border := max(1, min(thickness, math.MaxInt16))
	return frameMargins{Left: 1, Right: 1, Top: 1, Bottom: int16(min(bottomCrop, math.MaxInt16-border) + border)}
}

func SetDwmBorderMargins(hWnd windows.HWND, bottomCrop int32) bool {
	var thickness int32
	if bottomCrop > 0 {
		thickness, _ = getDwmInt32(hWnd, dwmwaVisibleFrameBorderThickness)
	}
	margins := borderMargins(bottomCrop, thickness)
	if err := dwmSetWindowAttribute.Find(); err != nil {
		return false
	}
	hresult, _, _ := syscall.SyscallN(
		dwmSetWindowAttribute.Addr(),
		uintptr(hWnd),
		dwmwaBorderMargins,
		uintptr(unsafe.Pointer(&margins)),
		unsafe.Sizeof(margins),
	)
	return int32(hresult) >= 0
}

func setDwmUint32(hWnd windows.HWND, attribute uintptr, value uint32) bool {
	if err := dwmSetWindowAttribute.Find(); err != nil {
		return false
	}
	hresult, _, _ := syscall.SyscallN(
		dwmSetWindowAttribute.Addr(),
		uintptr(hWnd),
		attribute,
		uintptr(unsafe.Pointer(&value)),
		unsafe.Sizeof(value),
	)
	return int32(hresult) >= 0
}

func SetDwmNcRenderingDisabled(hWnd windows.HWND, disabled bool) bool {
	if disabled {
		return setDwmUint32(hWnd, dwmwaNcRenderingPolicy, 1) // DWMNCRP_DISABLED
	}
	return setDwmUint32(hWnd, dwmwaNcRenderingPolicy, 0) // DWMNCRP_USEWINDOWSTYLE
}

func SetDwmBorderColorNone(hWnd windows.HWND, none bool) bool {
	if none {
		return setDwmUint32(hWnd, dwmwaBorderColor, 0xfffffffe) // DWMWA_COLOR_NONE
	}
	return setDwmUint32(hWnd, dwmwaBorderColor, 0xffffffff) // DWMWA_COLOR_DEFAULT
}

func SetDwmCornerPreference(hWnd windows.HWND, doNotRound bool) bool {
	if doNotRound {
		return SetDwmCornerPreferenceValue(hWnd, DwmCornerDoNotRound)
	}
	return SetDwmCornerPreferenceValue(hWnd, 0)
}

func SetDwmCornerPreferenceValue(hWnd windows.HWND, preference int32) bool {
	return setDwmUint32(hWnd, dwmwaWindowCornerPreference, uint32(preference))
}

func GetDwmCornerPreference(hWnd windows.HWND) (int32, bool) {
	return getDwmInt32(hWnd, dwmwaWindowCornerPreference)
}

func GetDwmExtendedFrameBounds(hWnd windows.HWND, rect *Rect) bool {
	if err := dwmGetWindowAttribute.Find(); err != nil {
		return false
	}
	hresult, _, _ := syscall.SyscallN(
		dwmGetWindowAttribute.Addr(),
		uintptr(hWnd),
		dwmwaExtendedFrameBounds,
		uintptr(unsafe.Pointer(rect)),
		unsafe.Sizeof(*rect),
	)
	return int32(hresult) >= 0
}

func getDwmInt32(hWnd windows.HWND, attribute uintptr) (int32, bool) {
	if err := dwmGetWindowAttribute.Find(); err != nil {
		return 0, false
	}
	var value int32
	hresult, _, _ := syscall.SyscallN(
		dwmGetWindowAttribute.Addr(),
		uintptr(hWnd),
		attribute,
		uintptr(unsafe.Pointer(&value)),
		unsafe.Sizeof(value),
	)
	if int32(hresult) < 0 {
		return 0, false
	}
	return value, true
}
