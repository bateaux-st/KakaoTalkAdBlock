//go:build windows && amd64

package beta

import (
	"kakaotalkadblock/internal/win/winapi"
	"runtime"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

type windowClassEx struct {
	Size        uint32
	Style       uint32
	WindowProc  uintptr
	ClassExtra  int32
	WindowExtra int32
	Instance    uintptr
	Icon        uintptr
	Cursor      uintptr
	Background  uintptr
	Menu        *uint16
	ClassName   *uint16
	SmallIcon   uintptr
}

func resetBetaState() {
	mainWindowHandleMap = make(map[windows.HWND]struct{})
	ownedWindowHandleMap = make(map[windows.HWND]windows.HWND)
	windowClipMap = make(map[windows.HWND]windowClip)
	snapMu.Lock()
	snapTargetMap = make(map[windows.HWND]snapTarget)
	liveAdOwners = make(map[windows.HWND]windows.HWND)
	clear(moveSizeWindows)
	snapMu.Unlock()
}

func TestRemoveAdsWindowLayouts(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	previousDpi := winapi.EnableThreadPerMonitorV2DpiAwareness()
	defer winapi.RestoreThreadDpiAwareness(previousDpi)
	user32 := windows.NewLazySystemDLL("user32.dll")
	registerClass := user32.NewProc("RegisterClassExW")
	unregisterClass := user32.NewProc("UnregisterClassW")
	createWindow := user32.NewProc("CreateWindowExW")
	destroyWindow := user32.NewProc("DestroyWindow")
	defWindowProc := user32.NewProc("DefWindowProcW")
	instance, _, _ := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetModuleHandleW").Call(0)
	var positionChanges int
	windowProc := syscall.NewCallback(func(hwnd, message, wParam, lParam uintptr) uintptr {
		if message == 0x0046 { // WM_WINDOWPOSCHANGING from SetWindowRgn or SWP_FRAMECHANGED
			positionChanges++
		}
		result, _, _ := defWindowProc.Call(hwnd, message, wParam, lParam)
		return result
	})
	for _, name := range []string{"Qt6AdBlockTestQWindowIcon", chromeWidgetContainer, chromeWidgetWindow, "Chrome_RenderWidgetHostHWND"} {
		className, _ := syscall.UTF16PtrFromString(name)
		class := windowClassEx{Size: uint32(unsafe.Sizeof(windowClassEx{})), WindowProc: windowProc, Instance: instance, ClassName: className}
		atom, _, err := registerClass.Call(uintptr(unsafe.Pointer(&class)))
		if atom == 0 {
			t.Fatalf("RegisterClassExW %s: %v", name, err)
		}
		defer unregisterClass.Call(uintptr(unsafe.Pointer(className)), instance)
	}
	create := func(class, title string, style uintptr, parent windows.HWND, x, y, width, height int32) windows.HWND {
		classPtr, _ := syscall.UTF16PtrFromString(class)
		titlePtr, _ := syscall.UTF16PtrFromString(title)
		handle, _, err := createWindow.Call(0x08000080, uintptr(unsafe.Pointer(classPtr)), uintptr(unsafe.Pointer(titlePtr)), style, uintptr(x), uintptr(y), uintptr(width), uintptr(height), uintptr(parent), 0, instance, 0)
		if handle == 0 {
			t.Fatalf("CreateWindowExW %s: %v", class, err)
		}
		return windows.HWND(handle)
	}
	for _, test := range []struct {
		name    string
		owned   bool
		nested  bool
		title   string
		blocked bool
	}{
		{"child-moment", false, false, momentAdWindowTitle, true},
		{"owned-moment", true, false, momentAdWindowTitle, true},
		{"child-adfit", false, false, "AdFit NAS Advertisement", true},
		{"owned-adfit", true, false, "AdFit NAS Advertisement", true},
		{"owned-adfit-nested", true, true, "AdFit NAS Advertisement", true},
		{"owned-video", true, false, "Video player", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			previousDpi := winapi.EnableThreadPerMonitorV2DpiAwareness()
			defer winapi.RestoreThreadDpiAwareness(previousDpi)
			resetBetaState()
			defer resetBetaState()
			main := create("Qt6AdBlockTestQWindowIcon", "Main", 0x90000000, 0, -30000, -30000, 400, 600)
			defer destroyWindow.Call(uintptr(main))
			var ad windows.HWND
			if test.owned {
				ad = create("Qt6AdBlockTestQWindowIcon", qt6AdContainerTitle, 0x90000000, main, -30000, -29500, 400, 100)
				defer destroyWindow.Call(uintptr(ad))
			} else {
				ad = create("Qt6AdBlockTestQWindowIcon", qt6AdContainerTitle, 0x50000000, main, 0, 500, 400, 100)
			}
			container := ad
			if test.nested {
				container = create("Qt6AdBlockTestQWindowIcon", qt6AdContainerTitle, 0x50000000, ad, 4, 4, 392, 92)
			}
			host := create(chromeWidgetContainer, "", 0x50000000, container, 0, 0, 392, 92)
			renderer := create(chromeWidgetWindow, test.title, 0x50000000, host, 0, 0, 400, 100)
			create("Chrome_RenderWidgetHostHWND", chromeLegacyTitle, 0x50000000, renderer, 0, 0, 400, 100)
			TrackWindow(main, winapi.GetClassName(main), winapi.GetParent(main))
			if test.owned {
				TrackWindow(ad, winapi.GetClassName(ad), winapi.GetParent(ad))
			}
			supported := winapi.SetDwmBorderMargins(main, 0)
			RemoveAds()
			if blocked := !winapi.IsWindowVisible(ad); blocked != test.blocked {
				t.Errorf("ad hidden=%t, want %t", blocked, test.blocked)
			}
			if _, clipped := windowClipMap[main]; clipped != test.blocked {
				t.Errorf("main clipped=%t, want %t", clipped, test.blocked)
			}
			region := winapi.CreateRoundRectRgn(0, 0, 0, 0, 0, 0)
			defer winapi.DeleteObject(region)
			getWindowRgn := user32.NewProc("GetWindowRgn")
			regionType, _, _ := getWindowRgn.Call(uintptr(main), region)
			if test.blocked {
				var bounds winapi.Rect
				_, _, _ = windows.NewLazySystemDLL("gdi32.dll").NewProc("GetRgnBox").Call(region, uintptr(unsafe.Pointer(&bounds)))
				dpi := winapi.GetDpiForWindow(main)
				if dpi == 0 {
					dpi = 96
				}
				wantBottom := int32(500) - scaleDpiValue(clipExtraPadding, referenceDPI, dpi)
				if supported {
					checkFrameCrop(t, main, 600-wantBottom)
				}
				if regionType == 0 || bounds.Bottom < wantBottom-1 || bounds.Bottom > wantBottom {
					t.Errorf("region type=%d bounds=%+v, want bottom between %d and %d", regionType, bounds, wantBottom-1, wantBottom)
				}
			} else if regionType != 0 {
				t.Errorf("non-ad window region changed: type=%d", regionType)
			}

			if test.blocked {
				RemoveAds()
				RemoveAds() // drain the initial frame refreshes
				for _, width := range []int32{420, 400} {
					if !winapi.SetWindowPos(main, 0, 0, 0, width, 600, winapi.SwpNomove|winapi.SwpNozorder|winapi.SwpNoactivate) {
						t.Fatal("failed to resize main")
					}
					before := positionChanges
					HandleLiveLocationChange(main)
					if positionChanges == before {
						t.Fatal("live resize did not apply the region")
					}
					after := positionChanges
					RemoveAds()
					if positionChanges != after {
						t.Error("RemoveAds repeated a live region or frame update")
					}
				}
			}

			// Qt may show or reposition the same host between discovery passes.
			for _, handle := range []func(windows.HWND){HandleLiveAdShow, HandleLiveLocationChange} {
				winapi.ShowWindow(ad, winapi.SwShowNA)
				if !winapi.SetWindowPos(ad, 0, 0, 0, 400, 100, winapi.SwpNomove|winapi.SwpNozorder|winapi.SwpNoactivate) || !winapi.IsWindowVisible(ad) {
					t.Fatal("failed to reshow host")
				}
				handle(ad)
				var rect winapi.Rect
				if !winapi.GetWindowRect(ad, &rect) || winapi.IsWindowVisible(ad) == test.blocked ||
					((rect.Left == rect.Right && rect.Top == rect.Bottom) != test.blocked) {
					t.Fatalf("unexpected live host visibility or size: blocked=%t rect=%+v", test.blocked, rect)
				}
			}

			// Graceful Restore() must unclip main AND restore ad geometry so relaunch re-clips.
			Restore()
			HandleLiveAdShow(ad)
			HandleLiveLocationChange(main)
			if len(liveAdOwners) != 0 {
				t.Fatal("Restore left a live ad association")
			}
			if restored, _, _ := getWindowRgn.Call(uintptr(main), region); restored != 0 {
				t.Errorf("window region was not restored: type=%d", restored)
			}
			if test.blocked {
				if supported {
					checkFrameCrop(t, main, 0)
				}
				if !winapi.IsWindowVisible(ad) {
					t.Error("ad window was not made visible on Restore")
				}
				// Simulate relaunch after graceful exit.
				resetBetaState()
				TrackWindow(main, winapi.GetClassName(main), winapi.GetParent(main))
				if test.owned {
					TrackWindow(ad, winapi.GetClassName(ad), winapi.GetParent(ad))
				}
				RemoveAds()
				if winapi.IsWindowVisible(ad) {
					t.Error("relaunch after graceful exit did not re-hide ad")
				}
				if _, clipped := windowClipMap[main]; !clipped {
					t.Error("relaunch after graceful exit did not re-clip main window")
				}

				// Simulate relaunch after abrupt exit (no Restore), resize while running,
				// then graceful Restore, then another relaunch.
				resetBetaState()
				TrackWindow(main, winapi.GetClassName(main), winapi.GetParent(main))
				if test.owned {
					TrackWindow(ad, winapi.GetClassName(ad), winapi.GetParent(ad))
				}
				RemoveAds()
				if _, clipped := windowClipMap[main]; !clipped {
					t.Error("relaunch after abrupt exit did not re-adopt clipped main window")
				}
				snapMu.RLock()
				_, hasSnap := snapTargetMap[main]
				snapMu.RUnlock()
				if !hasSnap {
					t.Error("relaunch after abrupt exit did not restore snap target")
				}
				// Resize main window after abrupt relaunch and verify clip updates.
				winapi.SetWindowPos(main, 0, 0, 0, 500, 700, winapi.SwpNomove|winapi.SwpNozorder|winapi.SwpNoactivate)
				RemoveAds()
				var resizedBox winapi.Rect
				if winapi.GetWindowRgnBox(main, &resizedBox) < 2 || resizedBox.Right < 498 {
					t.Errorf("resized after abrupt relaunch: rgnBox=%+v, want width ~500", resizedBox)
				}
				// Graceful Restore followed by another relaunch must still re-clip cleanly.
				Restore()
				resetBetaState()
				TrackWindow(main, winapi.GetClassName(main), winapi.GetParent(main))
				if test.owned {
					TrackWindow(ad, winapi.GetClassName(ad), winapi.GetParent(ad))
				}
				RemoveAds()
				if winapi.IsWindowVisible(ad) {
					t.Error("relaunch after abrupt->resize->graceful did not re-hide ad")
				}
				if _, clipped := windowClipMap[main]; !clipped {
					t.Error("relaunch after abrupt->resize->graceful did not re-clip main window")
				}
				Restore()
			}
		})
	}
}

// DWMWA_BORDER_MARGINS is write-only. Check the resulting physical frame.
func checkFrameCrop(t *testing.T, hwnd windows.HWND, crop int32) {
	t.Helper()
	const dwmwaExtendedFrameBounds = 9
	var frame, rect winapi.Rect
	get := windows.NewLazySystemDLL("dwmapi.dll").NewProc("DwmGetWindowAttribute")
	hr, _, _ := get.Call(uintptr(hwnd), dwmwaExtendedFrameBounds, uintptr(unsafe.Pointer(&frame)), unsafe.Sizeof(frame))
	if uint32(hr) != 0 || !winapi.GetWindowRect(hwnd, &rect) || rect.Bottom-frame.Bottom != crop {
		t.Errorf("DWM frame=%+v rect=%+v HRESULT=0x%08x, want crop %d", frame, rect, uint32(hr), crop)
	}
}

func TestCrossProcessFrameFallback(t *testing.T) {
	if windows.RtlGetVersion().BuildNumber < 22000 {
		t.Skip("DWM corner and border attributes require Windows 11")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer winapi.RestoreThreadDpiAwareness(winapi.EnableThreadPerMonitorV2DpiAwareness())
	resetBetaState()
	defer resetBetaState()
	user32 := windows.NewLazySystemDLL("user32.dll")
	class, _ := syscall.UTF16PtrFromString("STATIC")
	pos := int32(-30000)
	const originalStyle = 0x96cf0000
	h, _, err := user32.NewProc("CreateWindowExW").Call(0x100, uintptr(unsafe.Pointer(class)), 0,
		originalStyle&^0x10000000, uintptr(pos), uintptr(pos), 536, 847, 0, 0, 0, 0)
	if h == 0 {
		t.Fatalf("CreateWindowExW: %v", err)
	}
	defer user32.NewProc("DestroyWindow").Call(h)
	main := windows.HWND(h)
	winapi.ShowWindow(main, 4) // SW_SHOWNOACTIVATE
	if !winapi.SetDwmCornerPreferenceValue(main, 2) {
		t.Fatal("failed to set initial DWMWCP_ROUND")
	}
	region := winapi.CreateRoundRectRgn(0, 0, 536, 708, 14, 14)
	if region == 0 || !winapi.SetWindowRgn(main, region, true) {
		winapi.DeleteObject(region)
		t.Fatal("failed to seed clip")
	}
	TrackWindow(main, "Qt6FrameTestQWindowIcon", 0)

	// Simulate cross-process denial on a local window. DWMWA_BORDER_COLOR
	// cannot be read back, so record its value while calling the real setter.
	oldMargins, oldColor := setDwmBorderMargins, setDwmBorderColorNone
	defer func() { setDwmBorderMargins, setDwmBorderColorNone = oldMargins, oldColor }()
	marginCalls, colorCalls := 0, 0
	borderNone := false
	setDwmBorderMargins = func(windows.HWND, int32) bool {
		marginCalls++
		return false
	}
	setDwmBorderColorNone = func(hwnd windows.HWND, none bool) bool {
		colorCalls++
		borderNone = none
		if !oldColor(hwnd, none) {
			t.Error("setting DWM border color failed")
			return false
		}
		return true
	}
	get := windows.NewLazySystemDLL("dwmapi.dll").NewProc("DwmGetWindowAttribute")
	check := func(fallback bool, wantCalls int) {
		t.Helper()
		var enabled int32
		hr, _, _ := get.Call(h, 1, uintptr(unsafe.Pointer(&enabled)), unsafe.Sizeof(enabled))
		if uint32(hr) != 0 || (enabled != 0) == fallback {
			t.Errorf("fallback=%t NC enabled=%d HRESULT=0x%08x", fallback, enabled, uint32(hr))
		}
		wantStyle, wantCorner := uintptr(winapi.DwmFrameWindowStyles), int32(2)
		if fallback {
			wantStyle, wantCorner = 0, 1
		}
		if style := winapi.GetWindowStyle(main); style&winapi.DwmFrameWindowStyles != wantStyle {
			t.Errorf("style=%x, want frame bits %x", style, wantStyle)
		}
		if corner, ok := winapi.GetDwmCornerPreference(main); !ok || corner != wantCorner {
			t.Errorf("corner=%d, %t, want %d", corner, ok, wantCorner)
		}
		if borderNone != fallback || colorCalls != wantCalls || marginCalls != 1 {
			t.Errorf("borderNone=%t colorCalls=%d marginCalls=%d, want %t/%d/1", borderNone, colorCalls, marginCalls, fallback, wantCalls)
		}
	}

	RemoveAds()
	check(true, 1)
	RemoveAds()
	RemoveAds()
	check(true, 1)
	if !winapi.SetDwmCornerPreferenceValue(main, 2) {
		t.Fatal("failed to simulate Qt resetting DWMWCP_ROUND")
	}
	if RemoveAds() {
		t.Error("repairing only the corner should not schedule frame refreshes")
	}
	check(true, 2)
	if !winapi.SetWindowPos(main, 0, 0, 0, 560, 940, winapi.SwpNomove|winapi.SwpNozorder|winapi.SwpNoactivate) {
		t.Fatal("failed to resize main")
	}
	if RemoveAds() {
		t.Error("plain fallback resize scheduled extra frame refreshes")
	}
	check(true, 3)
	var box winapi.Rect
	if winapi.GetWindowRgnBox(main, &box) < 2 || box.Bottom != 940-139-1 {
		t.Fatalf("resized fallback region=%+v", box)
	}
	const wsMaximize = 0x01000000
	if !winapi.SetWindowStyle(main, winapi.GetWindowStyle(main)|wsMaximize) {
		t.Fatal("failed to set WS_MAXIMIZE")
	}
	HandleLiveLocationChange(main)
	if winapi.GetWindowRgnBox(main, &box) != 2 || !snapTargetMap[main].zoomed || windowClipMap[main].appliedZoomed {
		t.Fatal("live maximize should update the region but leave frame work to RemoveAds")
	}
	RemoveAds()
	// A custom region can suppress NC rendering even under USEWINDOWSTYLE.
	// Remove it to observe whether the maximized window's policy was reset.
	if winapi.GetWindowRgnBox(main, &box) != 2 || !winapi.SetWindowRgn(main, 0, true) {
		t.Fatal("expected a rectangular maximized clip")
	}
	check(false, 4)
	if !winapi.SetWindowStyle(main, winapi.GetWindowStyle(main)&^wsMaximize) {
		t.Fatal("failed to reset WS_MAXIMIZE")
	}
	HandleLiveLocationChange(main)
	if winapi.GetWindowRgnBox(main, &box) != 3 || snapTargetMap[main].zoomed || !windowClipMap[main].appliedZoomed {
		t.Fatal("live unmaximize should restore the rounded region before RemoveAds")
	}
	RemoveAds()
	check(true, 5)
	if !winapi.SetWindowRgn(main, 0, true) || !winapi.SetDwmCornerPreferenceValue(main, 2) {
		t.Fatal("failed to simulate losing the clip with a Qt frame reset")
	}
	RemoveAds()
	check(true, 6)
	if winapi.GetWindowRgnBox(main, &box) < 2 || box.Bottom != 940-139-1 {
		t.Fatalf("failed to repair missing region: %+v", box)
	}
	Restore()
	check(false, 7)
	if winapi.GetWindowRgnBox(main, &box) != 0 {
		t.Fatalf("Restore left region=%+v", box)
	}
}

func TestLiveResize(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer winapi.RestoreThreadDpiAwareness(winapi.EnableThreadPerMonitorV2DpiAwareness())
	resetBetaState()
	defer resetBetaState()
	user32 := windows.NewLazySystemDLL("user32.dll")
	class, _ := syscall.UTF16PtrFromString("STATIC")
	pos := int32(-30000)
	h, _, err := user32.NewProc("CreateWindowExW").Call(0x08000080, uintptr(unsafe.Pointer(class)), 0,
		0x90000000, uintptr(pos), uintptr(pos), 518, 810, 0, 0, 0, 0)
	if h == 0 {
		t.Fatalf("CreateWindowExW: %v", err)
	}
	defer user32.NewProc("DestroyWindow").Call(h)
	main := windows.HWND(h)
	const crop = 130
	const flags = winapi.SwpNomove | winapi.SwpNozorder | winapi.SwpNoactivate
	region := winapi.CreateRoundRectRgn(0, 0, 518, 810-crop, 14, 14)
	if region == 0 || !winapi.SetWindowRgn(main, region, true) {
		winapi.DeleteObject(region)
		t.Fatal("failed to seed clip")
	}

	oldMargins := setDwmBorderMargins
	defer func() { setDwmBorderMargins = oldMargins }()
	setDwmBorderMargins = func(windows.HWND, int32) bool { return false }
	TrackWindow(main, "Qt6LiveResizeQWindowIcon", 0)
	RemoveAds()
	defer Restore()
	dpi := windowDPI(main)
	check := func(width, height int32) {
		t.Helper()
		var box winapi.Rect
		if winapi.GetWindowRgnBox(main, &box) < 2 || box.Right != width-1 || box.Bottom != height-crop-1 {
			t.Fatalf("%dx%d: stale live region %+v", width, height, box)
		}
		if target := snapTargetMap[main]; target.clipGeometry != (clipGeometry{height - crop, width, height, dpi, false}) {
			t.Fatalf("%dx%d: stale live target %+v", width, height, target)
		}
	}
	if !SetMoveSize(main, true) {
		t.Fatal("did not track the start of a live resize")
	}
	for _, size := range [][2]int32{{518, 1120}, {518, 540}, {720, 540}, {360, 540}} {
		w, h := size[0], size[1]
		if !winapi.SetWindowPos(main, 0, 0, 0, w, h, flags) {
			t.Fatal("failed to resize main")
		}
		HandleLiveLocationChange(main)
		check(w, h)
	}
	// A pending pass for another window must not touch this window mid-drag.
	RemoveAds()
	if clip := windowClipMap[main]; clip.appliedWidth != 518 || clip.appliedHeight != 810 {
		t.Fatalf("full pass ran during resize: %+v", clip)
	}
	oldButton := isPrimaryMouseButtonDown
	defer func() { isPrimaryMouseButtonDown = oldButton }()
	isPrimaryMouseButtonDown = func() bool { return true }
	if RecoverMoveSize() || !InMoveSize(main) {
		t.Fatal("poll ended an active drag")
	}
	isPrimaryMouseButtonDown = func() bool { return false }
	if !RecoverMoveSize() || InMoveSize(main) || RecoverMoveSize() {
		t.Fatal("missed MOVESIZEEND was not recovered exactly once")
	}
	if RemoveAds() {
		t.Error("live resize caused another refresh")
	}
	check(360, 540)
	if clip := windowClipMap[main]; clip.appliedWidth != 360 || clip.appliedHeight != 540 || clip.appliedCropHeight != crop {
		t.Fatalf("RemoveAds did not catch up with live geometry: %+v", clip)
	}

	// STATIC avoids allocations from Go window procedures during SetWindowRgn.
	width := int32(360)
	if allocs := testing.AllocsPerRun(100, func() {
		width ^= 1
		winapi.SetWindowPos(main, 0, 0, 0, width, 540, flags)
		HandleLiveLocationChange(main)
	}); allocs != 0 {
		t.Errorf("live resize allocated %v times/op, want 0", allocs)
	}
	check(width, 540)
	// Use a native child here as well, so a Go test window procedure cannot
	// introduce allocations into the synchronous show/hide sequence.
	child, _, err := user32.NewProc("CreateWindowExW").Call(0, uintptr(unsafe.Pointer(class)), 0,
		0x50000000, 0, 440, uintptr(width), 100, h, 0, 0, 0)
	if child == 0 {
		t.Fatalf("CreateWindowExW ad: %v", err)
	}
	ad := windows.HWND(child)
	clipWindowForAd(main, ad)
	SetMoveSize(main, true)
	const swpShowWindow = 0x0040
	if allocs := testing.AllocsPerRun(100, func() {
		winapi.SetWindowPos(ad, 0, 0, 0, width, 100, flags|swpShowWindow)
		HandleLiveAdShow(ad)
	}); allocs != 0 {
		t.Errorf("live ad hide allocated %v times/op, want 0", allocs)
	}
	if winapi.IsWindowVisible(ad) {
		t.Fatal("ad remained visible during live resize")
	}
	Restore()
	if InMoveSize(main) {
		t.Fatal("Restore left an active move/size state")
	}
}

func TestRetainedClipResize(t *testing.T) {
	for _, adopted := range []bool{true, false} {
		name := "hidden-then-destroyed-host"
		if adopted {
			name = "adopted-without-host"
		}
		t.Run(name, func(t *testing.T) {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			defer winapi.RestoreThreadDpiAwareness(winapi.EnableThreadPerMonitorV2DpiAwareness())
			resetBetaState()
			defer resetBetaState()
			user32 := windows.NewLazySystemDLL("user32.dll")
			destroy := user32.NewProc("DestroyWindow")
			create := func(owner windows.HWND, top, height int32) windows.HWND {
				class, _ := syscall.UTF16PtrFromString("STATIC")
				left := int32(-30000)
				h, _, err := user32.NewProc("CreateWindowExW").Call(0x08000080, uintptr(unsafe.Pointer(class)), 0,
					0x90000000, uintptr(left), uintptr(top), 518, uintptr(height), uintptr(owner), 0, 0, 0)
				if h == 0 {
					t.Fatalf("CreateWindowExW: %v", err)
				}
				return windows.HWND(h)
			}
			main := create(0, -30000, 810)
			defer destroy.Call(uintptr(main))
			TrackWindow(main, "Qt6AdBlockTestQWindowIcon", 0)
			dpi := winapi.GetDpiForWindow(main)
			crop := int32(125) + scaleDpiValue(clipExtraPadding, referenceDPI, dpi)
			supported := winapi.SetDwmBorderMargins(main, 0)
			var ad windows.HWND
			if adopted {
				seed := func(width, height int32) {
					region := winapi.CreateRoundRectRgn(0, 0, width, height, 14, 14)
					if region == 0 || !winapi.SetWindowRgn(main, region, true) {
						winapi.DeleteObject(region)
						t.Fatal("failed to seed region")
					}
				}
				// Stale widths and excessive crops are unsafe initial measurements.
				seed(720, 810-crop)
				RemoveAds()
				if _, ok := windowClipMap[main]; ok {
					t.Fatal("adopted oversized region")
				}
				seed(518, 810-crop)
				staleHeight := 810 - crop + scaleDpiValue(maxAdoptedCropDIP, snapReferenceDPI, dpi) + 1
				if _, ok := plausibleExistingClip(main, 518, staleHeight); ok {
					t.Fatal("adopted excessive crop")
				}
			} else {
				ad = create(main, -29315, 125)
				clipWindowForAd(main, ad)
				// A hidden host with nonzero stale geometry must not be remeasured.
				if !winapi.SetWindowPos(ad, 0, 0, 0, 518, 125, winapi.SwpNomove|winapi.SwpNozorder|winapi.SwpNoactivate) {
					t.Fatal("failed to resize hidden ad")
				}
			}

			for i, size := range [][2]int32{{518, 810}, {518, 960}, {518, 1120}, {518, 520}, {720, 520}, {360, 520}} {
				if i == 2 && ad != 0 {
					destroy.Call(uintptr(ad))
					ad = 0
				}
				w, h := size[0], size[1]
				if !winapi.SetWindowPos(main, 0, 0, 0, w, h, winapi.SwpNomove|winapi.SwpNozorder|winapi.SwpNoactivate) {
					t.Fatal("failed to resize main")
				}
				RemoveAds()
				var box winapi.Rect
				if winapi.GetWindowRgnBox(main, &box) < 2 || box.Right != w-1 || box.Bottom != h-crop-1 {
					t.Fatalf("%dx%d region=%+v, want right=%d bottom=%d", w, h, box, w-1, h-crop-1)
				}
				if clip := windowClipMap[main]; clip.appliedCropHeight != crop || clip.adWindow != ad || clip.dpi != dpi {
					t.Fatalf("unexpected retained clip %+v", clip)
				}
				if target := snapTargetMap[main]; target.clipGeometry != (clipGeometry{h - crop, w, h, dpi, false}) {
					t.Fatalf("stale snap target=%+v at %dx%d", target, w, h)
				}
				if supported {
					checkFrameCrop(t, main, crop)
				}
			}
			// Change only WS_MAXIMIZE so dimensions alone cannot trigger a refresh.
			const wsMaximize = 0x01000000
			style := winapi.GetWindowStyle(main)
			if !winapi.SetWindowStyle(main, style|wsMaximize) || !winapi.IsZoomed(main) {
				t.Fatal("failed to set WS_MAXIMIZE")
			}
			RemoveAds()
			var zoomBox winapi.Rect
			if winapi.GetWindowRgnBox(main, &zoomBox) != 2 || zoomBox.Bottom != 520-crop-1 {
				t.Errorf("maximized region=%+v, want rectangular crop %d", zoomBox, crop)
			}
			if supported {
				checkFrameCrop(t, main, 0)
			}
			if !winapi.SetWindowStyle(main, style) || winapi.IsZoomed(main) {
				t.Fatal("failed to reset WS_MAXIMIZE")
			}
			RemoveAds()
			if supported {
				checkFrameCrop(t, main, crop)
			}
			Restore()
			var box winapi.Rect
			if winapi.GetWindowRgnBox(main, &box) != 0 || len(windowClipMap) != 0 || len(snapTargetMap) != 0 {
				t.Fatalf("Restore left region=%+v clips=%v targets=%v", box, windowClipMap, snapTargetMap)
			}
			if supported {
				checkFrameCrop(t, main, 0)
			}
		})
	}
}

func TestCropHeightAcrossDPI(t *testing.T) {
	clip := cropSource{adHeight: 125, bottomInset: 2, dpi: 120}
	for _, tc := range []struct {
		dpi  uint32
		want int32
	}{{120, 132}, {96, 106}, {144, 158}, {120, 132}} {
		if got := clip.cropHeightAt(tc.dpi); got != tc.want {
			t.Errorf("cropHeightAt(%d) = %d, want %d", tc.dpi, got, tc.want)
		}
	}
}

func TestSnapLiveBottomGuards(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	previousDpi := winapi.EnableThreadPerMonitorV2DpiAwareness()
	defer winapi.RestoreThreadDpiAwareness(previousDpi)

	user32 := windows.NewLazySystemDLL("user32.dll")
	registerClass := user32.NewProc("RegisterClassExW")
	unregisterClass := user32.NewProc("UnregisterClassW")
	createWindow := user32.NewProc("CreateWindowExW")
	destroyWindow := user32.NewProc("DestroyWindow")
	defWindowProc := user32.NewProc("DefWindowProcW")
	instance, _, _ := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetModuleHandleW").Call(0)
	windowProc := syscall.NewCallback(func(hwnd, message, wParam, lParam uintptr) uintptr {
		result, _, _ := defWindowProc.Call(hwnd, message, wParam, lParam)
		return result
	})
	className, _ := syscall.UTF16PtrFromString("Qt6SnapGuardTestQWindowIcon")
	class := windowClassEx{Size: uint32(unsafe.Sizeof(windowClassEx{})), WindowProc: windowProc, Instance: instance, ClassName: className}
	atom, _, err := registerClass.Call(uintptr(unsafe.Pointer(&class)))
	if atom == 0 {
		t.Fatalf("RegisterClassExW: %v", err)
	}
	defer unregisterClass.Call(uintptr(unsafe.Pointer(className)), instance)

	title, _ := syscall.UTF16PtrFromString("SnapGuard")
	// Position near the primary work area bottom so snap would trigger if unguarded.
	desktop := windows.HWND(0)
	workArea, ok := winapi.GetMonitorWorkArea(desktop)
	if !ok {
		t.Skip("GetMonitorWorkArea unavailable")
	}
	const winW int32 = 300
	const winH int32 = 400
	const visH int32 = 301
	startTop := workArea.Bottom - (visH - 1) - 10
	handle, _, err := createWindow.Call(0x08000080, uintptr(unsafe.Pointer(className)), uintptr(unsafe.Pointer(title)), 0x90000000, uintptr(workArea.Left+20), uintptr(startTop), uintptr(winW), uintptr(winH), 0, 0, instance, 0)
	if handle == 0 {
		t.Fatalf("CreateWindowExW: %v", err)
	}
	hwnd := windows.HWND(handle)
	defer destroyWindow.Call(uintptr(hwnd))

	resetBetaState()
	defer resetBetaState()
	origBtn := isPrimaryMouseButtonDown
	defer func() { isPrimaryMouseButtonDown = origBtn }()

	dpi := winapi.GetDpiForWindow(hwnd)
	if dpi == 0 {
		dpi = 96
	}
	setSnapTarget := func(hwnd windows.HWND, visible, w, h int32, dpi uint32) {
		snapMu.Lock()
		snapTargetMap[hwnd] = snapTarget{
			clipGeometry:          clipGeometry{visible, w, h, dpi, false},
			source:                cropSource{adHeight: winH - visH - scaleDpiValue(clipExtraPadding, referenceDPI, dpi), dpi: dpi},
			dwmMarginsUnavailable: true,
		}
		snapMu.Unlock()
	}
	setSnapTarget(hwnd, visH, winW, winH, dpi)

	// 1. Button up must NOT snap.
	isPrimaryMouseButtonDown = func() bool { return false }
	SnapLiveBottom(hwnd)
	var r winapi.Rect
	winapi.GetWindowRect(hwnd, &r)
	if r.Top != startTop {
		t.Fatalf("SnapLiveBottom moved window with button up: got Top=%d, want %d", r.Top, startTop)
	}

	// 2. Changed window height (vertical resize) must NOT snap even with button down.
	isPrimaryMouseButtonDown = func() bool { return true }
	setSnapTarget(hwnd, visH, winW, winH+10, dpi)
	SnapLiveBottom(hwnd)
	winapi.GetWindowRect(hwnd, &r)
	if r.Top != startTop {
		t.Fatalf("SnapLiveBottom moved window during vertical resize: got Top=%d, want %d", r.Top, startTop)
	}

	// 3. Changed window width (horizontal resize) must NOT snap even with button down.
	setSnapTarget(hwnd, visH, winW+10, winH, dpi)
	SnapLiveBottom(hwnd)
	winapi.GetWindowRect(hwnd, &r)
	if r.Top != startTop {
		t.Fatalf("SnapLiveBottom moved window during horizontal resize: got Top=%d, want %d", r.Top, startTop)
	}
	HandleLiveLocationChange(hwnd)
	winapi.GetWindowRect(hwnd, &r)
	if r.Top != startTop {
		t.Fatalf("live resize snapped the window: got Top=%d, want %d", r.Top, startTop)
	}

	// 4. Matching dimensions + button down MUST snap to flush bottom.
	setSnapTarget(hwnd, visH, winW, winH, dpi)
	SnapLiveBottom(hwnd)
	winapi.GetWindowRect(hwnd, &r)
	wantTop := workArea.Bottom - (visH - 1)
	if r.Top != wantTop {
		t.Fatalf("SnapLiveBottom did not snap while dragging: got Top=%d, want %d", r.Top, wantTop)
	}
	if !winapi.SetWindowPos(hwnd, 0, r.Left, startTop, 0, 0, winapi.SwpNosize|winapi.SwpNozorder|winapi.SwpNoactivate) {
		t.Fatal("failed to simulate drag")
	}
	HandleLiveLocationChange(hwnd)
	if !winapi.GetWindowRect(hwnd, &r) || r.Top != wantTop {
		t.Fatalf("pure live drag did not snap: got Top=%d, want %d", r.Top, wantTop)
	}

	// 5. Zero allocs on hit (already flush) and miss.
	if allocs := testing.AllocsPerRun(500, func() { SnapLiveBottom(hwnd) }); allocs != 0 {
		t.Errorf("SnapLiveBottom (hit) allocated %v times/op, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(500, func() { SnapLiveBottom(windows.HWND(0x7fff0099)) }); allocs != 0 {
		t.Errorf("SnapLiveBottom (miss) allocated %v times/op, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(500, func() { HandleLiveLocationChange(hwnd) }); allocs != 0 {
		t.Errorf("live move allocated %v times/op, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(500, func() {
		HandleLiveLocationChange(0x7fff0099)
		HandleLiveAdShow(0x7fff0099)
	}); allocs != 0 {
		t.Errorf("live misses allocated %v times/op, want 0", allocs)
	}
}

func TestPurgeDeadOwnedWindowsWithoutMain(t *testing.T) {
	resetBetaState()
	defer resetBetaState()

	ownedWindowHandleMap[windows.HWND(0x7fff0011)] = windows.HWND(0x7fff0012)
	RemoveAds()
	if len(ownedWindowHandleMap) != 0 {
		t.Errorf("ownedWindowHandleMap has %d dead entries, want 0", len(ownedWindowHandleMap))
	}
}

func TestComputeBottomSnapTop(t *testing.T) {
	workArea := winapi.Rect{Left: 0, Top: 0, Right: 3840, Bottom: 2100}
	const (
		visibleHeight   = 831 // CreateRoundRectRgn exclusive bottom = 830
		threshold       = 30
		overshoot       = 80
		unclippedMargin = 15
	)
	cases := []struct {
		name     string
		top      int32
		wantTop  int32
		wantSnap bool
	}{
		{"above within threshold", 1250, 1270, true},
		{"1px above flush", 1269, 1270, true},
		{"already flush", 1270, 0, false},
		{"below within overshoot (behind taskbar)", 1330, 1270, true},
		{"at threshold edge", 1240, 1270, true},
		{"outside threshold above", 1239, 0, false},
		{"outside overshoot below", 1351, 0, false},
		{"caught by unclipped bottom magnet", 1139, 1270, true},
		{"caught by unclipped bottom magnet with border", 1148, 1270, true},
		{"above unclipped bottom magnet", 1100, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mainRect := winapi.Rect{Left: 0, Top: tc.top, Right: 518, Bottom: tc.top + 961}
			gotTop, gotSnap := computeBottomSnapTop(mainRect, workArea, visibleHeight, threshold, overshoot, unclippedMargin)
			if gotSnap != tc.wantSnap || gotTop != tc.wantTop {
				t.Errorf("computeBottomSnapTop() = (%d, %t), want (%d, %t)", gotTop, gotSnap, tc.wantTop, tc.wantSnap)
			}
		})
	}

	t.Run("secondary monitor with negative origin", func(t *testing.T) {
		negWork := winapi.Rect{Left: -1920, Top: -1080, Right: 0, Bottom: -40}
		mainRect := winapi.Rect{Left: -1920, Top: -890, Right: -1402, Bottom: 71}
		wantTop := int32(-40 - (visibleHeight - 1)) // -870
		gotTop, gotSnap := computeBottomSnapTop(mainRect, negWork, visibleHeight, threshold, overshoot, unclippedMargin)
		if !gotSnap || gotTop != wantTop {
			t.Errorf("negative origin: got (%d, %t), want (%d, true)", gotTop, gotSnap, wantTop)
		}
	})

	t.Run("taller than work area does not push titlebar off top", func(t *testing.T) {
		shortWork := winapi.Rect{Left: 0, Top: 0, Right: 1920, Bottom: 700}
		mainRect := winapi.Rect{Left: 0, Top: -120, Right: 518, Bottom: 841}
		if gotTop, gotSnap := computeBottomSnapTop(mainRect, shortWork, visibleHeight, threshold, overshoot, unclippedMargin); gotSnap {
			t.Errorf("computeBottomSnapTop() = (%d, true), want (0, false)", gotTop)
		}
	})
}

func TestComputeInitialBottomDockTop(t *testing.T) {
	workArea := winapi.Rect{Left: 0, Top: 0, Right: 3840, Bottom: 2100}
	const (
		visibleHeight = 831
		margin        = 13
	)
	docked := winapi.Rect{Left: 0, Top: 1148, Right: 518, Bottom: 2109}
	if gotTop, gotSnap := computeInitialBottomDockTop(docked, workArea, visibleHeight, margin); !gotSnap || gotTop != 1270 {
		t.Errorf("docked: got (%d, %t), want (1270, true)", gotTop, gotSnap)
	}
	floating := winapi.Rect{Left: 0, Top: 900, Right: 518, Bottom: 1861}
	if gotTop, gotSnap := computeInitialBottomDockTop(floating, workArea, visibleHeight, margin); gotSnap {
		t.Errorf("floating: got (%d, true), want (0, false)", gotTop)
	}
}

func TestComputeLiveBottomSnapTop(t *testing.T) {
	workArea := winapi.Rect{Left: 0, Top: 0, Right: 3840, Bottom: 2100}
	const (
		visibleHeight = 831
		threshold     = 20
	)
	cases := []struct {
		name     string
		top      int32
		wantTop  int32
		wantSnap bool
	}{
		{"enter from above", 1250, 1270, true},
		{"inside above", 1260, 1270, true},
		{"already flush", 1270, 0, false},
		{"inside below", 1285, 1270, true},
		{"break free above", 1249, 0, false},
		{"break free below", 1291, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mainRect := winapi.Rect{Left: 0, Top: tc.top, Right: 518, Bottom: tc.top + 961}
			gotTop, gotSnap := computeLiveBottomSnapTop(mainRect, workArea, visibleHeight, threshold)
			if gotSnap != tc.wantSnap || gotTop != tc.wantTop {
				t.Errorf("computeLiveBottomSnapTop() = (%d, %t), want (%d, %t)", gotTop, gotSnap, tc.wantTop, tc.wantSnap)
			}
		})
	}
}

func TestPlausibleExistingClipPrefersTighterDwmFrame(t *testing.T) {
	if windows.RtlGetVersion().BuildNumber < 26100 {
		t.Skip("DWMWA_BORDER_MARGINS requires Windows 11 build 26100+")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer winapi.RestoreThreadDpiAwareness(winapi.EnableThreadPerMonitorV2DpiAwareness())

	user32 := windows.NewLazySystemDLL("user32.dll")
	cls, _ := syscall.UTF16PtrFromString("STATIC")
	pos := int32(-30000)
	h, _, err := user32.NewProc("CreateWindowExW").Call(0x08000080, uintptr(unsafe.Pointer(cls)), 0,
		0x90000000, uintptr(pos), uintptr(pos), 500, 800, 0, 0, 0, 0)
	if h == 0 {
		t.Fatalf("CreateWindowExW: %v", err)
	}
	defer user32.NewProc("DestroyWindow").Call(h)
	hwnd := windows.HWND(h)

	const crop int32 = 130
	const grab int32 = 8
	if !winapi.SetDwmBorderMargins(hwnd, crop) {
		t.Skip("SetDwmBorderMargins not supported on this build")
	}
	winapi.RefreshWindowFrame(hwnd)

	// Simulate a taller click-through rect region (+grab below DWM border).
	rgn := winapi.CreateRoundRectRgn(0, 0, 500, 800-crop+grab, 0, 0)
	if rgn == 0 || !winapi.SetWindowRgn(hwnd, rgn, true) {
		winapi.DeleteObject(rgn)
		t.Fatal("SetWindowRgn failed")
	}
	gotVisible, ok := plausibleExistingClip(hwnd, 500, 800)
	if !ok {
		t.Fatal("plausibleExistingClip returned false, want true")
	}
	if want := int32(800 - crop); gotVisible != want {
		t.Errorf("plausibleExistingClip() = %d, want %d (must not drift by +%d grab)", gotVisible, want, grab)
	}
}
