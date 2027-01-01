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
	windowProc := syscall.NewCallback(func(hwnd, message, wParam, lParam uintptr) uintptr {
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
				if regionType == 0 || bounds.Bottom < wantBottom-1 || bounds.Bottom > wantBottom {
					t.Errorf("region type=%d bounds=%+v, want bottom between %d and %d", regionType, bounds, wantBottom-1, wantBottom)
				}
			} else if regionType != 0 {
				t.Errorf("non-ad window region changed: type=%d", regionType)
			}

			// Graceful Restore() must unclip main AND restore ad geometry so relaunch re-clips.
			Restore()
			if restored, _, _ := getWindowRgn.Call(uintptr(main), region); restored != 0 {
				t.Errorf("window region was not restored: type=%d", restored)
			}
			if test.blocked {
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

	// 4. Matching dimensions + button down MUST snap to flush bottom.
	setSnapTarget(hwnd, visH, winW, winH, dpi)
	SnapLiveBottom(hwnd)
	winapi.GetWindowRect(hwnd, &r)
	wantTop := workArea.Bottom - (visH - 1)
	if r.Top != wantTop {
		t.Fatalf("SnapLiveBottom did not snap while dragging: got Top=%d, want %d", r.Top, wantTop)
	}

	// 5. Zero allocs on hit (already flush) and miss.
	if allocs := testing.AllocsPerRun(500, func() { SnapLiveBottom(hwnd) }); allocs != 0 {
		t.Errorf("SnapLiveBottom (hit) allocated %v times/op, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(500, func() { SnapLiveBottom(windows.HWND(0x7fff0099)) }); allocs != 0 {
		t.Errorf("SnapLiveBottom (miss) allocated %v times/op, want 0", allocs)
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
