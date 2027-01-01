package beta

import (
	"kakaotalkadblock/internal/win/winapi"
	"runtime"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/windows"
)

const (
	executable            = "kakaotalkui.exe"
	qt6WindowClassPrefix  = "Qt6"
	qtWindowClassSuffix   = "QWindowIcon"
	chromeWidgetWindow    = "Chrome_WidgetWin_1"
	chromeWidgetContainer = "Chrome_WidgetWin_0"
	momentAdWindowTitle   = "MOMENT 광고"
	adFitAdWindowTitle    = "AdFit NAS Advertisement"
	chromeLegacyTitle     = "Chrome Legacy Window"
	qt6AdContainerTitle   = "KakaoTalkUI"
	clipExtraPadding      = 6
	cornerDiameter        = 16
	referenceDPI          = 144
)

const (
	liveBottomSnapThreshold = 16
	bottomSnapThreshold     = 24
	bottomOvershootMargin   = 64
	initialBottomDockMargin = 12
	snapReferenceDPI        = 96
)

type snapTarget struct {
	visibleHeight int32
	windowWidth   int32
	windowHeight  int32
	dpi           uint32
}

type windowClip struct {
	adHeight            int32
	bottomInset         int32
	dpi                 uint32
	adWindow            windows.HWND
	originalStyle       uintptr
	styleChanged        bool
	dwmMarginsSupported int8
	appliedWidth        int32
	appliedHeight       int32
	appliedCropHeight   int32
	appliedDpi          uint32
	refreshTicks        uint8
	lastLeft            int32
	lastTop             int32
	hasPosition         bool
	movePending         bool
}

var isPrimaryMouseButtonDown = winapi.IsPrimaryMouseButtonDown

var mutex = &sync.Mutex{}
var snapMu = &sync.RWMutex{}
var snapTargetMap = make(map[windows.HWND]snapTarget)
var mainWindowHandleMap = make(map[windows.HWND]struct{})
var ownedWindowHandleMap = make(map[windows.HWND]windows.HWND)
var windowClipMap = make(map[windows.HWND]windowClip)

var adCandidateScratch []windows.HWND
var childWindowCollector []windows.HWND
var childWindowCollectorCallback = syscall.NewCallback(func(handle windows.HWND, _ uintptr) uintptr {
	childWindowCollector = append(childWindowCollector, handle)
	return 1
})
var nestedChildCollector []windows.HWND
var nestedChildCollectorCallback = syscall.NewCallback(func(handle windows.HWND, _ uintptr) uintptr {
	nestedChildCollector = append(nestedChildCollector, handle)
	return 1
})

func IsExecutable(name string) bool {
	return strings.EqualFold(name, executable)
}

func IsQt6WindowClass(className string) bool {
	return strings.HasPrefix(className, qt6WindowClassPrefix) && strings.HasSuffix(className, qtWindowClassSuffix)
}

func TrackWindow(handle windows.HWND, className string, parentHandle windows.HWND) {
	if !IsQt6WindowClass(className) {
		return
	}
	mutex.Lock()
	if parentHandle == 0 {
		delete(ownedWindowHandleMap, handle)
		mainWindowHandleMap[handle] = struct{}{}
	} else {
		delete(mainWindowHandleMap, handle)
		delete(windowClipMap, handle)
		clearSnapTarget(handle)
		ownedWindowHandleMap[handle] = parentHandle
	}
	mutex.Unlock()
}

func RemoveAds() (refreshPending bool) {
	mutex.Lock()
	defer mutex.Unlock()
	purgeDeadOwnedWindows()
	if len(mainWindowHandleMap) == 0 {
		return false
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	previousDpiContext := winapi.EnableThreadPerMonitorV2DpiAwareness()
	defer winapi.RestoreThreadDpiAwareness(previousDpiContext)

	for mainWindow := range mainWindowHandleMap {
		if !winapi.IsWindow(mainWindow) {
			delete(mainWindowHandleMap, mainWindow)
			delete(windowClipMap, mainWindow)
			clearSnapTarget(mainWindow)
			continue
		}
		if !winapi.IsWindowVisible(mainWindow) {
			continue
		}
		hideAds(mainWindow)
		if clip := windowClipMap[mainWindow]; clip.refreshTicks > 0 || clip.movePending {
			refreshPending = true
		}
	}
	return refreshPending
}

func purgeDeadOwnedWindows() {
	for handle := range ownedWindowHandleMap {
		if !winapi.IsWindow(handle) {
			delete(ownedWindowHandleMap, handle)
		}
	}
}

func Restore() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	previousDpiContext := winapi.EnableThreadPerMonitorV2DpiAwareness()
	defer winapi.RestoreThreadDpiAwareness(previousDpiContext)

	mutex.Lock()
	defer mutex.Unlock()
	for mainWindow := range windowClipMap {
		clearWindowClip(mainWindow)
	}
}

func hideAds(mainWindow windows.HWND) {
	if clip, known := windowClipMap[mainWindow]; known {
		if clip.adWindow != 0 && winapi.IsWindow(clip.adWindow) && belongsToMainWindow(mainWindow, clip.adWindow) {
			clipWindowForAd(mainWindow, clip.adWindow)
			return
		}
	}

	foundAd := false
	for _, handle := range getAdCandidateWindows(mainWindow) {
		if winapi.GetClassName(handle) != chromeWidgetWindow || !isAdWindowTitle(winapi.GetWindowText(handle)) {
			continue
		}
		if !containsChromeLegacyWindow(handle) {
			continue
		}

		chromeHost := winapi.GetParent(handle)
		if winapi.GetClassName(chromeHost) != chromeWidgetContainer {
			continue
		}
		adWindow := winapi.GetParent(chromeHost)
		if !IsQt6WindowClass(winapi.GetClassName(adWindow)) || winapi.GetWindowText(adWindow) != qt6AdContainerTitle {
			continue
		}
		// An owned popup can wrap the Qt child that hosts the WebView.
		for parent := winapi.GetParent(adWindow); parent != 0 && parent != mainWindow; parent = winapi.GetParent(adWindow) {
			if !IsQt6WindowClass(winapi.GetClassName(parent)) || winapi.GetWindowText(parent) != qt6AdContainerTitle {
				break
			}
			adWindow = parent
		}

		clipWindowForAd(mainWindow, adWindow)
		foundAd = true
	}

	if !foundAd {
		snapExistingClippedWindow(mainWindow)
	}
}

func isAdWindowTitle(title string) bool {
	return title == momentAdWindowTitle || title == adFitAdWindowTitle
}

func belongsToMainWindow(mainWindow, handle windows.HWND) bool {
	for parent := winapi.GetParent(handle); parent != 0; parent = winapi.GetParent(parent) {
		if parent == mainWindow {
			return true
		}
	}
	return false
}

// getAdCandidateWindows returns child and visible owned windows of mainWindow
// (plus hidden owned windows while mainWindow carries a plausible leftover clip).
// The returned slice is backed by adCandidateScratch (mutex held).
func getAdCandidateWindows(mainWindow windows.HWND) []windows.HWND {
	var mainRect winapi.Rect
	includeHidden := false
	if winapi.GetWindowRect(mainWindow, &mainRect) {
		_, includeHidden = plausibleExistingClip(mainWindow, mainRect.Right-mainRect.Left, mainRect.Bottom-mainRect.Top)
	}
	adCandidateScratch = append(adCandidateScratch[:0], collectChildWindows(mainWindow)...)
	for handle, owner := range ownedWindowHandleMap {
		// EnumChildWindows does not enumerate owned top-level windows.
		if owner == mainWindow && (includeHidden || winapi.IsWindowVisible(handle)) {
			adCandidateScratch = append(adCandidateScratch, handle)
			adCandidateScratch = append(adCandidateScratch, collectChildWindows(handle)...)
		}
	}
	return adCandidateScratch
}

func clipWindowForAd(mainWindow, adWindow windows.HWND) {
	if !winapi.IsWindow(adWindow) {
		return
	}
	var mainRect winapi.Rect
	if !winapi.GetWindowRect(mainWindow, &mainRect) {
		return
	}
	mainWidth := mainRect.Right - mainRect.Left
	mainHeight := mainRect.Bottom - mainRect.Top
	if mainWidth < 1 || mainHeight < 1 {
		return
	}

	currentDpi := winapi.GetDpiForWindow(mainWindow)
	if currentDpi == 0 {
		currentDpi = snapReferenceDPI
	}

	clip, known := windowClipMap[mainWindow]
	clip.adWindow = adWindow

	var adRect winapi.Rect
	measured := false
	if winapi.GetWindowRect(adWindow, &adRect) {
		if adHeight, bottomInset, ok := measureAd(&mainRect, &adRect); ok {
			clip.adHeight = adHeight
			clip.bottomInset = bottomInset
			clip.dpi = currentDpi
			measured = true
		}
	}

	extraPadding := scaleDpiValue(clipExtraPadding, referenceDPI, currentDpi)
	if !measured {
		if !known || clip.adHeight < 1 || clip.dpi == 0 {
			// Recover after an abrupt exit where adWindow was already collapsed to 0x0
			// while mainWindow still carries our clip region.
			if visHeight, ok := plausibleExistingClip(mainWindow, mainWidth, mainHeight); ok {
				seededAdHeight := (mainHeight - visHeight) - extraPadding
				if seededAdHeight < 1 {
					return
				}
				clip.adHeight = seededAdHeight
				clip.bottomInset = 0
				clip.dpi = currentDpi
				known = true
			} else {
				return
			}
		} else if clip.dpi != currentDpi {
			clip.adHeight = scaleDpiValue(clip.adHeight, clip.dpi, currentDpi)
			clip.bottomInset = scaleDpiValue(clip.bottomInset, clip.dpi, currentDpi)
			clip.dpi = currentDpi
		}
	}

	cropHeight := clip.adHeight + clip.bottomInset + extraPadding
	visibleHeight := mainHeight - cropHeight
	if visibleHeight < 1 {
		return
	}

	if measured || winapi.IsWindowVisible(adWindow) {
		collapseAdWindow(adWindow)
	}
	if !winapi.IsWindow(mainWindow) || !winapi.IsWindowVisible(mainWindow) {
		return
	}
	geometryChanged := clip.appliedWidth != mainWidth ||
		clip.appliedHeight != mainHeight ||
		clip.appliedCropHeight != cropHeight ||
		clip.appliedDpi != currentDpi
	delayedRefresh := clip.refreshTicks > 0
	frameChanged := false
	useDwmMargins := clip.dwmMarginsSupported == 1
	if clip.dwmMarginsSupported == 0 || (clip.dwmMarginsSupported == 1 && geometryChanged) {
		useDwmMargins = winapi.SetDwmBorderMargins(mainWindow, cropHeight)
		if useDwmMargins {
			clip.dwmMarginsSupported = 1
		} else {
			clip.dwmMarginsSupported = -1
		}
	}
	if useDwmMargins {
		if clip.styleChanged {
			currentStyle := winapi.GetWindowStyle(mainWindow)
			restoredStyle := clip.originalStyle | currentStyle&winapi.WindowStateStyles
			winapi.SetWindowStyle(mainWindow, restoredStyle)
			winapi.SetDwmCornerPreference(mainWindow, false)
			clip.styleChanged = false
			frameChanged = true
		}
	} else {
		currentStyle := winapi.GetWindowStyle(mainWindow)
		if !clip.styleChanged {
			clip.originalStyle = currentStyle &^ winapi.WindowStateStyles
		}
		targetStyle := (clip.originalStyle | currentStyle&winapi.WindowStateStyles) &^ winapi.DwmFrameWindowStyles
		if winapi.IsZoomed(mainWindow) {
			targetStyle |= clip.originalStyle & winapi.DwmFrameWindowStyles
		}
		appliedStyle := currentStyle
		if currentStyle != targetStyle && winapi.SetWindowStyle(mainWindow, targetStyle) {
			appliedStyle = targetStyle
			frameChanged = true
		}
		if appliedStyle == targetStyle {
			styleChanged := targetStyle&winapi.DwmFrameWindowStyles != clip.originalStyle&winapi.DwmFrameWindowStyles
			if clip.styleChanged != styleChanged {
				winapi.SetDwmCornerPreference(mainWindow, styleChanged)
				frameChanged = true
			}
			clip.styleChanged = styleChanged
		}
	}

	if frameChanged || delayedRefresh || (clip.dwmMarginsSupported == 1 && geometryChanged) {
		winapi.RefreshWindowFrame(mainWindow)
	}
	if geometryChanged || frameChanged {
		if !winapi.IsWindow(mainWindow) || !winapi.IsWindowVisible(mainWindow) {
			return
		}
		cornerSize := scaleDpiValue(cornerDiameter, referenceDPI, currentDpi)
		region := winapi.CreateRoundRectRgn(0, 0, mainWidth, visibleHeight, cornerSize, cornerSize)
		if region == 0 {
			return
		}
		if !winapi.SetWindowRgn(mainWindow, region, true) {
			winapi.DeleteObject(region)
			return
		}
	}
	if geometryChanged || frameChanged {
		clip.refreshTicks = 2
	}
	if geometryChanged || frameChanged || delayedRefresh {
		winapi.RedrawWindow(mainWindow)
	}
	if delayedRefresh {
		clip.refreshTicks--
	}
	clip.appliedWidth = mainWidth
	clip.appliedHeight = mainHeight
	clip.appliedCropHeight = cropHeight
	clip.appliedDpi = currentDpi
	setSnapTarget(mainWindow, visibleHeight, mainWidth, mainHeight, currentDpi)
	updateBottomSnap(mainWindow, &mainRect, visibleHeight, currentDpi, !known, &clip)
	windowClipMap[mainWindow] = clip
}

// plausibleExistingClip validates that mainWindow carries a full-width top-aligned
// clip region consistent with an ad crop left behind by a prior abrupt exit.
func plausibleExistingClip(mainWindow windows.HWND, mainWidth, mainHeight int32) (int32, bool) {
	if mainWidth < 2 || mainHeight < 2 {
		return 0, false
	}
	var rgnBox winapi.Rect
	if winapi.GetWindowRgnBox(mainWindow, &rgnBox) < 2 {
		return 0, false
	}
	if rgnBox.Left != 0 || rgnBox.Top != 0 || rgnBox.Right < mainWidth-2 || rgnBox.Bottom <= 0 {
		return 0, false
	}
	visibleHeight := rgnBox.Bottom + 1
	crop := mainHeight - visibleHeight
	if visibleHeight <= 1 || crop <= 0 || crop >= mainHeight/2 {
		return 0, false
	}
	return visibleHeight, true
}

// snapExistingClippedWindow keeps bottom-edge magnetic snapping working even
// when a previous abrupt exit already clipped mainWindow and collapsed its owned ad host.
func snapExistingClippedWindow(mainWindow windows.HWND) {
	var mainRect winapi.Rect
	if !winapi.GetWindowRect(mainWindow, &mainRect) {
		return
	}
	mainWidth := mainRect.Right - mainRect.Left
	mainHeight := mainRect.Bottom - mainRect.Top
	visibleHeight, ok := plausibleExistingClip(mainWindow, mainWidth, mainHeight)
	if !ok {
		clearSnapTarget(mainWindow)
		return
	}
	currentDpi := winapi.GetDpiForWindow(mainWindow)
	if currentDpi == 0 {
		currentDpi = snapReferenceDPI
	}
	clip := windowClipMap[mainWindow]
	clip.appliedWidth = mainWidth
	clip.appliedHeight = mainHeight
	clip.appliedCropHeight = mainHeight - visibleHeight
	clip.appliedDpi = currentDpi
	setSnapTarget(mainWindow, visibleHeight, mainWidth, mainHeight, currentDpi)
	updateBottomSnap(mainWindow, &mainRect, visibleHeight, currentDpi, false, &clip)
	windowClipMap[mainWindow] = clip
}

func setSnapTarget(mainWindow windows.HWND, visibleHeight, windowWidth, windowHeight int32, dpi uint32) {
	snapMu.Lock()
	snapTargetMap[mainWindow] = snapTarget{
		visibleHeight: visibleHeight,
		windowWidth:   windowWidth,
		windowHeight:  windowHeight,
		dpi:           dpi,
	}
	snapMu.Unlock()
}

func clearSnapTarget(mainWindow windows.HWND) {
	snapMu.Lock()
	delete(snapTargetMap, mainWindow)
	snapMu.Unlock()
}

func moveWindowTop(hwnd windows.HWND, rect *winapi.Rect, targetTop int32) bool {
	flags := uint32(winapi.SwpNosize | winapi.SwpNozorder | winapi.SwpNoactivate)
	if !winapi.SetWindowPos(hwnd, 0, rect.Left, targetTop, 0, 0, flags) {
		return false
	}
	rect.Top = targetTop
	return true
}

func flushBottomTop(workArea winapi.Rect, visibleHeight int32) (int32, bool) {
	if visibleHeight <= 1 {
		return 0, false
	}
	targetTop := workArea.Bottom - (visibleHeight - 1)
	if targetTop < workArea.Top {
		return 0, false
	}
	return targetTop, true
}

// SnapLiveBottom provides an immediate magnetic snap zone along workArea.Bottom
// while dragging a clipped beta window. Must be called on a Per-Monitor V2
// DPI-aware thread.
func SnapLiveBottom(mainWindow windows.HWND) {
	snapMu.RLock()
	target, ok := snapTargetMap[mainWindow]
	snapMu.RUnlock()
	if !ok || target.visibleHeight <= 1 {
		return
	}
	if !isPrimaryMouseButtonDown() || winapi.IsZoomed(mainWindow) {
		return
	}
	var mainRect winapi.Rect
	if !winapi.GetWindowRect(mainWindow, &mainRect) {
		return
	}
	// Skip when window dimensions changed (resize or DPI change) so a stale
	// visibleHeight never shifts the window.
	if mainRect.Right-mainRect.Left != target.windowWidth || mainRect.Bottom-mainRect.Top != target.windowHeight {
		return
	}
	workArea, ok := winapi.GetMonitorWorkArea(mainWindow)
	if !ok {
		return
	}
	threshold := scaleDpiValue(liveBottomSnapThreshold, snapReferenceDPI, target.dpi)
	if targetTop, snap := computeLiveBottomSnapTop(mainRect, workArea, target.visibleHeight, threshold); snap {
		moveWindowTop(mainWindow, &mainRect, targetTop)
	}
}

func computeLiveBottomSnapTop(mainRect, workArea winapi.Rect, visibleHeight, threshold int32) (int32, bool) {
	if threshold < 0 {
		return 0, false
	}
	targetTop, ok := flushBottomTop(workArea, visibleHeight)
	if !ok {
		return 0, false
	}
	diff := mainRect.Top - targetTop
	if diff == 0 {
		return 0, false
	}
	if diff < 0 {
		diff = -diff
	}
	if diff > threshold {
		return 0, false
	}
	return targetTop, true
}

func updateBottomSnap(mainWindow windows.HWND, mainRect *winapi.Rect, visibleHeight int32, currentDpi uint32, initialClip bool, clip *windowClip) {
	if winapi.IsZoomed(mainWindow) {
		clip.movePending = false
		clip.lastLeft = mainRect.Left
		clip.lastTop = mainRect.Top
		clip.hasPosition = true
		return
	}

	if initialClip {
		if workArea, ok := winapi.GetMonitorWorkArea(mainWindow); ok {
			margin := scaleDpiValue(initialBottomDockMargin, snapReferenceDPI, currentDpi)
			if targetTop, snap := computeInitialBottomDockTop(*mainRect, workArea, visibleHeight, margin); snap {
				moveWindowTop(mainWindow, mainRect, targetTop)
			}
		}
		clip.movePending = false
		clip.lastLeft = mainRect.Left
		clip.lastTop = mainRect.Top
		clip.hasPosition = true
		return
	}

	if clip.hasPosition && (clip.lastLeft != mainRect.Left || clip.lastTop != mainRect.Top) {
		clip.movePending = true
	}

	if clip.movePending && !isPrimaryMouseButtonDown() {
		clip.movePending = false
		if workArea, ok := winapi.GetMonitorWorkArea(mainWindow); ok {
			threshold := scaleDpiValue(bottomSnapThreshold, snapReferenceDPI, currentDpi)
			overshoot := scaleDpiValue(bottomOvershootMargin, snapReferenceDPI, currentDpi)
			unclippedMargin := scaleDpiValue(initialBottomDockMargin, snapReferenceDPI, currentDpi)
			if targetTop, snap := computeBottomSnapTop(*mainRect, workArea, visibleHeight, threshold, overshoot, unclippedMargin); snap {
				moveWindowTop(mainWindow, mainRect, targetTop)
			}
		}
	}

	clip.lastLeft = mainRect.Left
	clip.lastTop = mainRect.Top
	clip.hasPosition = true
}

// computeInitialBottomDockTop keeps a window that was docked to the work-area
// bottom before clipping flush with the work-area bottom after clipping.
func computeInitialBottomDockTop(mainRect, workArea winapi.Rect, visibleHeight, margin int32) (int32, bool) {
	if margin < 0 {
		return 0, false
	}
	targetTop, ok := flushBottomTop(workArea, visibleHeight)
	if !ok || targetTop == mainRect.Top {
		return 0, false
	}
	diff := mainRect.Bottom - workArea.Bottom
	if diff < 0 {
		diff = -diff
	}
	if diff > margin {
		return 0, false
	}
	return targetTop, true
}

// computeBottomSnapTop returns the window Top that aligns the clipped visible
// bottom (mainRect.Top + visibleHeight - 1, matching CreateRoundRectRgn's
// exclusive bottom edge) with workArea.Bottom when:
//   - the visible bottom is within threshold above workArea.Bottom,
//   - the visible bottom overshot into the taskbar within overshoot below workArea.Bottom, or
//   - the unclipped window bottom was caught by KakaoTalk/Windows/FancyZones at workArea.Bottom.
func computeBottomSnapTop(mainRect, workArea winapi.Rect, visibleHeight, threshold, overshoot, unclippedMargin int32) (int32, bool) {
	if threshold < 0 || overshoot < 0 || unclippedMargin < 0 {
		return 0, false
	}
	targetTop, ok := flushBottomTop(workArea, visibleHeight)
	if !ok {
		return 0, false
	}
	delta := mainRect.Top - targetTop
	if delta == 0 {
		return 0, false
	}
	shouldSnap := false
	if delta < 0 && -delta <= threshold {
		shouldSnap = true
	} else if delta > 0 && delta <= overshoot {
		shouldSnap = true
	} else if unclippedDiff := mainRect.Bottom - workArea.Bottom; unclippedDiff >= -unclippedMargin && unclippedDiff <= unclippedMargin {
		shouldSnap = true
	}
	if !shouldSnap {
		return 0, false
	}
	return targetTop, true
}

func measureAd(mainRect, adRect *winapi.Rect) (adHeight, bottomInset int32, ok bool) {
	if mainRect == nil || adRect == nil {
		return 0, 0, false
	}
	mainWidth := mainRect.Right - mainRect.Left
	mainHeight := mainRect.Bottom - mainRect.Top
	adWidth := adRect.Right - adRect.Left
	adHeight = adRect.Bottom - adRect.Top
	bottomInset = mainRect.Bottom - adRect.Bottom
	horizontalOverlap := min(mainRect.Right, adRect.Right) - max(mainRect.Left, adRect.Left)

	if mainWidth < 1 || mainHeight < 1 || adWidth < 1 || adHeight < 1 {
		return 0, 0, false
	}
	if adHeight >= mainHeight/2 || bottomInset < 0 || bottomInset >= mainHeight/3 {
		return 0, 0, false
	}
	if horizontalOverlap < mainWidth/2 {
		return 0, 0, false
	}
	return adHeight, bottomInset, true
}

func scaleDpiValue(value int32, fromDpi, toDpi uint32) int32 {
	if value <= 0 || fromDpi == 0 || toDpi == 0 || fromDpi == toDpi {
		return value
	}
	return int32((int64(value)*int64(toDpi) + int64(fromDpi)/2) / int64(fromDpi))
}

func collapseAdWindow(adWindow windows.HWND) {
	if !winapi.IsWindow(adWindow) {
		return
	}
	winapi.ShowWindow(adWindow, winapi.SwHide)
	if !winapi.IsWindow(adWindow) {
		return
	}
	flags := uint32(winapi.SwpNomove | winapi.SwpNozorder | winapi.SwpNoactivate)
	winapi.SetWindowPos(adWindow, 0, 0, 0, 0, 0, flags)
}

func clearWindowClip(mainWindow windows.HWND) {
	clearSnapTarget(mainWindow)
	if !winapi.IsWindow(mainWindow) {
		return
	}
	clip, known := windowClipMap[mainWindow]
	if known && clip.styleChanged {
		currentStyle := winapi.GetWindowStyle(mainWindow)
		restoredStyle := clip.originalStyle | currentStyle&winapi.WindowStateStyles
		winapi.SetWindowStyle(mainWindow, restoredStyle)
	}
	winapi.SetWindowRgn(mainWindow, 0, true)
	winapi.SetDwmBorderMargins(mainWindow, 0)
	winapi.SetDwmCornerPreference(mainWindow, false)
	if known && clip.appliedCropHeight > 0 && !winapi.IsZoomed(mainWindow) {
		var mainRect winapi.Rect
		if winapi.GetWindowRect(mainWindow, &mainRect) {
			if workArea, ok := winapi.GetMonitorWorkArea(mainWindow); ok {
				maxOverhang := clip.appliedCropHeight + scaleDpiValue(bottomSnapThreshold, snapReferenceDPI, clip.appliedDpi)
				overhang := mainRect.Bottom - workArea.Bottom
				if overhang > 0 && overhang <= maxOverhang {
					restoredTop := workArea.Bottom - (mainRect.Bottom - mainRect.Top)
					if restoredTop < workArea.Top {
						restoredTop = workArea.Top
					}
					moveWindowTop(mainWindow, &mainRect, restoredTop)
				}
			}
		}
	}
	if known && clip.adWindow != 0 && clip.adHeight > 0 {
		restoreAdWindow(mainWindow, clip)
	}
	winapi.RefreshWindowFrame(mainWindow)
	winapi.RedrawWindow(mainWindow)
}

// restoreAdWindow places the collapsed ad window back along the bottom of
// mainWindow after mainWindow has reached its restored position, so a later
// relaunch can measure and re-clip it accurately.
func restoreAdWindow(mainWindow windows.HWND, clip windowClip) {
	var mainRect winapi.Rect
	if !winapi.IsWindow(clip.adWindow) || !belongsToMainWindow(mainWindow, clip.adWindow) || !winapi.GetWindowRect(mainWindow, &mainRect) {
		return
	}
	width := mainRect.Right - mainRect.Left
	if width < 1 {
		width = clip.appliedWidth
	}
	pos := winapi.Point{X: mainRect.Left, Y: mainRect.Bottom - clip.bottomInset - clip.adHeight}
	if winapi.GetWindowStyle(clip.adWindow)&winapi.WsChild != 0 {
		winapi.ScreenToClient(winapi.GetParent(clip.adWindow), &pos)
	}
	flags := uint32(winapi.SwpNozorder | winapi.SwpNoactivate)
	winapi.SetWindowPos(clip.adWindow, 0, pos.X, pos.Y, width, clip.adHeight, flags)
	winapi.ShowWindow(clip.adWindow, winapi.SwShowNA)
}

func containsChromeLegacyWindow(handle windows.HWND) bool {
	nestedChildCollector = nestedChildCollector[:0]
	winapi.EnumChildWindows(handle, nestedChildCollectorCallback, 0)
	for _, child := range nestedChildCollector {
		if winapi.GetWindowText(child) == chromeLegacyTitle {
			return true
		}
	}
	return false
}

func collectChildWindows(parent windows.HWND) []windows.HWND {
	childWindowCollector = childWindowCollector[:0]
	winapi.EnumChildWindows(parent, childWindowCollectorCallback, 0)
	return childWindowCollector
}
