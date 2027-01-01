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
	maxAdoptedCropDIP     = 200 // Allow twice the typical 100-DIP banner on recovery.
)

const (
	liveBottomSnapThreshold = 16
	bottomSnapThreshold     = 24
	bottomOvershootMargin   = 64
	initialBottomDockMargin = 12
	snapReferenceDPI        = 96
)

// The same geometry describes both the applied region and the snap target.
// The crop in physical pixels is windowHeight - visibleHeight.
type clipGeometry struct {
	visibleHeight int32
	windowWidth   int32
	windowHeight  int32
	dpi           uint32
	zoomed        bool
}

type cropSource struct {
	adHeight    int32
	bottomInset int32
	dpi         uint32
	adWindow    windows.HWND
}

type snapTarget struct {
	clipGeometry
	source                cropSource
	dwmMarginsUnavailable bool
	hookManaged           bool
	regionDirty           bool // overlapping writes with different dimensions
}

type windowClip struct {
	cropSource
	originalFrameStyle    uintptr
	originalCorner        int32
	fallbackActive        bool
	dwmMarginsUnavailable bool
	hookManaged           bool
	appliedWidth          int32
	appliedHeight         int32
	appliedCropHeight     int32
	appliedDpi            uint32
	appliedZoomed         bool
	refreshTicks          uint8
	lastLeft              int32
	lastTop               int32
	hasPosition           bool
	movePending           bool
}

var isPrimaryMouseButtonDown = winapi.IsPrimaryMouseButtonDown
var setDwmBorderMargins = winapi.SetDwmBorderMargins
var setDwmBorderColorNone = winapi.SetDwmBorderColorNone

var mutex = &sync.Mutex{}

// The hook only takes snapMu. Never call Win32 with snapMu held, or take
// mutex from the hook: a cross-process call can dispatch another WinEvent.
var snapMu = &sync.RWMutex{}
var snapTargetMap = make(map[windows.HWND]snapTarget)
var liveAdOwners = make(map[windows.HWND]windows.HWND)
var moveSizeWindows = make(map[windows.HWND]struct{})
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
		detachInProcessHook(handle)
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
			detachInProcessHook(mainWindow)
			clearSnapTarget(mainWindow)
			continue
		}
		if InMoveSize(mainWindow) || !winapi.IsWindowVisible(mainWindow) {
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
		delete(windowClipMap, mainWindow)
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
		clipWindowForAd(mainWindow, 0)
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
	_, includeHidden := windowClipMap[mainWindow]
	if !includeHidden && winapi.GetWindowRect(mainWindow, &mainRect) {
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

// adWindow may be zero while the WebView is missing. A retained clip still
// needs the same region, frame and snap updates as a freshly measured one.
func clipWindowForAd(mainWindow, adWindow windows.HWND) {
	snapMu.RLock()
	previous := snapTargetMap[mainWindow]
	snapMu.RUnlock()
	var mainRect winapi.Rect
	if !winapi.GetWindowRect(mainWindow, &mainRect) {
		return
	}
	mainWidth := mainRect.Right - mainRect.Left
	mainHeight := mainRect.Bottom - mainRect.Top
	if mainWidth < 1 || mainHeight < 1 {
		return
	}

	currentDpi := windowDPI(mainWindow)

	clip, known := windowClipMap[mainWindow]
	adVisible := adWindow != 0 && winapi.IsWindowVisible(adWindow)
	var adRect winapi.Rect
	if adVisible && winapi.GetWindowRect(adWindow, &adRect) {
		if adHeight, bottomInset, ok := measureAd(&mainRect, &adRect); ok {
			clip.adHeight = adHeight
			clip.bottomInset = bottomInset
			clip.dpi = currentDpi
		}
	}

	if clip.adHeight == 0 {
		// Only read the region on adoption. After a resize its bottom still
		// describes the old window and cannot be used to measure the crop.
		visibleHeight, ok := plausibleExistingClip(mainWindow, mainWidth, mainHeight)
		if !ok {
			clearSnapTarget(mainWindow)
			return
		}
		clip.adHeight = mainHeight - visibleHeight - scaleDpiValue(clipExtraPadding, referenceDPI, currentDpi)
		clip.dpi = currentDpi
		known = true
	}

	clip.adWindow = adWindow
	cropHeight := clip.cropHeightAt(currentDpi)
	visibleHeight := mainHeight - cropHeight
	if visibleHeight <= 1 {
		clearSnapTarget(mainWindow)
		return
	}

	// hookManaged이면 DLL이 클리핑과 하단 크기 조절을 맡는다. 드래그 중 SnapLiveBottom은
	// Go에서 계속 실행되므로 잘린 뒤의 높이와 측정값을 snapTargetMap에 게시한다.
	if attached, _ := trySyncInProcessHook(mainWindow, adWindow, &clip); attached {
		zoomed := winapi.IsZoomed(mainWindow)
		geometry := clipGeometry{visibleHeight, mainWidth, mainHeight, currentDpi, zoomed}
		clip.hookManaged = true
		clip.appliedWidth = mainWidth
		clip.appliedHeight = mainHeight
		clip.appliedCropHeight = cropHeight
		clip.appliedDpi = currentDpi
		clip.appliedZoomed = zoomed
		clip.refreshTicks = 0
		publishSnapTarget(mainWindow, previous, snapTarget{
			clipGeometry: geometry, source: clip.cropSource, hookManaged: true,
		}, false)
		updateBottomSnap(mainWindow, &mainRect, visibleHeight, currentDpi, !known, &clip)
		windowClipMap[mainWindow] = clip
		return
	}
	clip.hookManaged = false

	if adVisible {
		collapseAdWindow(adWindow)
	}
	if !winapi.IsWindow(mainWindow) || !winapi.IsWindowVisible(mainWindow) {
		return
	}
	zoomed := winapi.IsZoomed(mainWindow)
	geometry := clipGeometry{visibleHeight, mainWidth, mainHeight, currentDpi, zoomed}
	// The hook owns the latest region, but only a full pass changes the
	// fallback style and NC policy on maximize/restore.
	rgnChanged := previous.regionDirty || previous.clipGeometry != geometry || clip.appliedWidth == 0
	zoomChanged := clip.appliedZoomed != zoomed
	geometryChanged := rgnChanged || zoomChanged
	delayedRefresh := clip.refreshTicks > 0
	frameChanged := clip.updateFrame(mainWindow, cropHeight, zoomed, geometryChanged)
	if rgnChanged || frameChanged {
		// Preserve the original frame even if the following refresh hides
		// the window or applying the region fails. Retry on the next pass.
		clip.appliedWidth = 0
		windowClipMap[mainWindow] = clip
	}

	refresh := frameChanged || (!clip.dwmMarginsUnavailable && geometryChanged)
	if refresh || (!clip.dwmMarginsUnavailable && delayedRefresh) {
		winapi.RefreshWindowFrame(mainWindow)
	}
	if rgnChanged || frameChanged {
		if !winapi.IsWindow(mainWindow) || !winapi.IsWindowVisible(mainWindow) {
			return
		}
		// A live callback can finish during the Win32 calls above. Do not
		// replace its newer region with a stale measurement from this pass.
		snapMu.RLock()
		latest := snapTargetMap[mainWindow]
		snapMu.RUnlock()
		if latest != previous && latest.clipGeometry != geometry {
			return
		}
		if (frameChanged || latest == previous || latest.regionDirty) && !geometry.applyRegion(mainWindow) {
			return
		}
	}
	if refresh {
		clip.refreshTicks = 2
	}
	if refresh || delayedRefresh {
		winapi.RedrawWindow(mainWindow)
	}
	if delayedRefresh {
		clip.refreshTicks--
	}
	clip.appliedWidth = mainWidth
	clip.appliedHeight = mainHeight
	clip.appliedCropHeight = cropHeight
	clip.appliedDpi = currentDpi
	clip.appliedZoomed = zoomed
	publishSnapTarget(mainWindow, previous, snapTarget{
		clipGeometry: geometry, source: clip.cropSource, dwmMarginsUnavailable: clip.dwmMarginsUnavailable,
	}, rgnChanged || frameChanged)
	updateBottomSnap(mainWindow, &mainRect, visibleHeight, currentDpi, !known, &clip)
	windowClipMap[mainWindow] = clip
}

func (clip *windowClip) updateFrame(hwnd windows.HWND, crop int32, zoomed, geometryChanged bool) bool {
	if zoomed {
		// Nonzero margins are invalid while maximized, even in-process.
		if geometryChanged && !clip.dwmMarginsUnavailable {
			clip.dwmMarginsUnavailable = !setDwmBorderMargins(hwnd, 0)
		}
		frameChanged := clip.fallbackActive
		clip.restoreFallbackFrame(hwnd)
		return frameChanged
	}
	if !clip.dwmMarginsUnavailable {
		if !geometryChanged || setDwmBorderMargins(hwnd, crop) {
			return false
		}
		// DWM can deny both setting and clearing margins across processes.
		// Cache this for the lifetime of the clip, including maximize cycles.
		clip.dwmMarginsUnavailable = true
	}

	style := winapi.GetWindowStyle(hwnd)
	if !clip.fallbackActive {
		clip.originalFrameStyle = style & winapi.DwmFrameWindowStyles
		clip.originalCorner, _ = winapi.GetDwmCornerPreference(hwnd)
		clip.fallbackActive = true
	}
	// Disabling NC rendering alone leaves a classic caption and resize frame.
	target := style &^ winapi.DwmFrameWindowStyles
	frameChanged := target != style && winapi.SetWindowStyle(hwnd, target)
	if !geometryChanged && !frameChanged {
		// Qt can request rounded corners again without resizing the window.
		// Repair only the DWM attributes, without another SWP_FRAMECHANGED.
		if corner, ok := winapi.GetDwmCornerPreference(hwnd); !ok || corner == winapi.DwmCornerDoNotRound {
			return false
		}
	}
	winapi.SetDwmNcRenderingDisabled(hwnd, true)
	setDwmBorderColorNone(hwnd, true)
	winapi.SetDwmCornerPreference(hwnd, true)
	if !geometryChanged && !frameChanged {
		// A change in NC rendering policy can also clear the window region.
		var box winapi.Rect
		return winapi.GetWindowRgnBox(hwnd, &box) < 2
	}
	return frameChanged
}

func (clip *windowClip) restoreFallbackFrame(hwnd windows.HWND) {
	if !clip.fallbackActive {
		return
	}
	style := winapi.GetWindowStyle(hwnd)
	restored := style&^winapi.DwmFrameWindowStyles | clip.originalFrameStyle
	if style != restored {
		winapi.SetWindowStyle(hwnd, restored)
	}
	winapi.SetDwmNcRenderingDisabled(hwnd, false)
	setDwmBorderColorNone(hwnd, false)
	winapi.SetDwmCornerPreferenceValue(hwnd, clip.originalCorner)
	clip.fallbackActive = false
}

// Scale the entire original crop once, avoiding drift across DPI changes.
func (clip cropSource) cropHeightAt(dpi uint32) int32 {
	padding := scaleDpiValue(clipExtraPadding, referenceDPI, clip.dpi)
	return scaleDpiValue(clip.adHeight+clip.bottomInset+padding, clip.dpi, dpi)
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
	if rgnBox.Left != 0 || rgnBox.Top != 0 || rgnBox.Right < mainWidth-2 || rgnBox.Right > mainWidth ||
		rgnBox.Bottom <= 0 || rgnBox.Bottom > mainHeight {
		return 0, false
	}
	visibleHeight := rgnBox.Bottom + 1
	if visibleHeight > mainHeight {
		visibleHeight = mainHeight
	}
	// If DWMWA_BORDER_MARGINS was active with a slightly taller click-through
	// grab region, prefer the tighter visible DWM frame bottom to avoid drift.
	var mainRect, extBounds winapi.Rect
	if winapi.GetWindowRect(mainWindow, &mainRect) && winapi.GetDwmExtendedFrameBounds(mainWindow, &extBounds) {
		if extVisible := extBounds.Bottom - mainRect.Top; extVisible > 1 && extVisible < visibleHeight {
			visibleHeight = extVisible
		}
	}
	crop := mainHeight - visibleHeight
	dpi := windowDPI(mainWindow)
	if crop <= scaleDpiValue(clipExtraPadding, referenceDPI, dpi) ||
		crop >= mainHeight/2 || crop > scaleDpiValue(maxAdoptedCropDIP, snapReferenceDPI, dpi) {
		return 0, false
	}
	return visibleHeight, true
}

func windowDPI(hwnd windows.HWND) uint32 {
	if dpi := winapi.GetDpiForWindow(hwnd); dpi != 0 {
		return dpi
	}
	return snapReferenceDPI
}

func (g clipGeometry) applyRegion(hwnd windows.HWND) bool {
	var cornerSize int32
	if !g.zoomed {
		cornerSize = scaleDpiValue(cornerDiameter, referenceDPI, g.dpi)
	}
	region := winapi.CreateRoundRectRgn(0, 0, g.windowWidth, g.visibleHeight, cornerSize, cornerSize)
	if region == 0 {
		return false
	}
	// Growing the region after WM_SIZE can expose unpainted pixels. Let
	// Windows invalidate the strip even during an interactive resize.
	if !winapi.SetWindowRgn(hwnd, region, true) {
		winapi.DeleteObject(region)
		return false
	}
	return true
}

func publishSnapTarget(mainWindow windows.HWND, previous, target snapTarget, wroteRegion bool) {
	snapMu.Lock()
	current := snapTargetMap[mainWindow]
	// A live resize may have completed while the pass was measuring the ad.
	if current != previous {
		// If both paths wrote different regions, let the next event or pass
		// reconcile them. Neither lock covers the native calls themselves.
		target.regionDirty = current.regionDirty || (wroteRegion && current.clipGeometry != target.clipGeometry)
		target.clipGeometry = current.clipGeometry
	}
	if old := current.source.adWindow; old != target.source.adWindow {
		if liveAdOwners[old] == mainWindow {
			delete(liveAdOwners, old)
		}
		if target.source.adWindow != 0 {
			liveAdOwners[target.source.adWindow] = mainWindow
		}
	}
	snapTargetMap[mainWindow] = target
	snapMu.Unlock()
}

func clearSnapTarget(mainWindow windows.HWND) {
	snapMu.Lock()
	if ad := snapTargetMap[mainWindow].source.adWindow; liveAdOwners[ad] == mainWindow {
		delete(liveAdOwners, ad)
	}
	delete(snapTargetMap, mainWindow)
	delete(moveSizeWindows, mainWindow)
	snapMu.Unlock()
}

// SetMoveSize only defers full passes for windows with an active live clip.
// Other windows, including legacy KakaoTalk, still need normal discovery.
func SetMoveSize(hwnd windows.HWND, active bool) bool {
	snapMu.Lock()
	defer snapMu.Unlock()
	_, moving := moveSizeWindows[hwnd]
	if moving == active {
		return false
	}
	if active {
		if _, tracked := snapTargetMap[hwnd]; !tracked {
			return false
		}
		moveSizeWindows[hwnd] = struct{}{}
	} else {
		delete(moveSizeWindows, hwnd)
	}
	return true
}

func InMoveSize(hwnd windows.HWND) bool {
	snapMu.RLock()
	_, moving := moveSizeWindows[hwnd]
	snapMu.RUnlock()
	return moving
}

// RecoverMoveSize handles a dropped MOVESIZEEND at the regular process poll.
func RecoverMoveSize() bool {
	if isPrimaryMouseButtonDown() {
		return false
	}
	snapMu.Lock()
	recovered := len(moveSizeWindows) != 0
	clear(moveSizeWindows)
	snapMu.Unlock()
	return recovered
}

// HandleLiveAdShow runs on the Per-Monitor V2 WinEvent thread.
func HandleLiveAdShow(hwnd windows.HWND) {
	snapMu.RLock()
	owner := liveAdOwners[hwnd]
	snapMu.RUnlock()
	if owner != 0 {
		collapseLiveAd(owner, hwnd)
	}
}

func collapseLiveAd(owner, hwnd windows.HWND) {
	// Ignore the location change generated by our own collapse, and never
	// hide a window that has been reparented since the last discovery pass.
	var rect winapi.Rect
	if !winapi.IsWindowVisible(hwnd) && (!winapi.GetWindowRect(hwnd, &rect) ||
		(rect.Left == rect.Right && rect.Top == rect.Bottom)) {
		return
	}
	if belongsToMainWindow(owner, hwnd) {
		collapseAdWindow(hwnd)
	}
}

// HandleLiveLocationChange applies the region immediately on the WinEvent
// thread. Discovery, frame style transitions and delayed paints stay in RemoveAds.
func HandleLiveLocationChange(hwnd windows.HWND) {
	snapMu.RLock()
	target, ok := snapTargetMap[hwnd]
	owner := liveAdOwners[hwnd]
	snapMu.RUnlock()
	if !ok {
		if owner != 0 {
			collapseLiveAd(owner, hwnd)
		}
		return
	}
	var rect winapi.Rect
	if !winapi.GetWindowRect(hwnd, &rect) {
		return
	}
	width, height := rect.Right-rect.Left, rect.Bottom-rect.Top
	dpi, zoomed := windowDPI(hwnd), winapi.IsZoomed(hwnd)
	if !target.regionDirty && width == target.windowWidth && height == target.windowHeight && dpi == target.dpi && zoomed == target.zoomed {
		if !zoomed && isPrimaryMouseButtonDown() {
			snapLiveBottom(hwnd, target, rect)
		}
		return
	}
	crop := target.source.cropHeightAt(dpi)
	if width < 1 || height-crop <= 1 {
		return
	}
	geometry := clipGeometry{height - crop, width, height, dpi, zoomed}
	// DLL이 설정한 region과 여백을 덮어쓰지 않도록 창 변경만 건너뛴다.
	// 아래의 스냅 좌표 갱신은 크기나 DPI가 바뀐 직후에도 필요하다.
	if !target.hookManaged {
		if !geometry.applyRegion(hwnd) {
			return
		}
		if !target.dwmMarginsUnavailable && !zoomed {
			setDwmBorderMargins(hwnd, crop)
		}
	}
	snapMu.Lock()
	if current, exists := snapTargetMap[hwnd]; exists {
		if current == target {
			current.clipGeometry = geometry
			current.regionDirty = false
		} else if current.clipGeometry != geometry {
			current.regionDirty = true
		}
		snapTargetMap[hwnd] = current
	}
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
	if !ok || target.regionDirty || target.visibleHeight <= 1 {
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
	snapLiveBottom(mainWindow, target, mainRect)
}

func snapLiveBottom(mainWindow windows.HWND, target snapTarget, mainRect winapi.Rect) {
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
	// Hide and resize together to avoid two synchronous calls into Qt.
	flags := uint32(winapi.SwpNomove | winapi.SwpNozorder | winapi.SwpNoactivate | winapi.SwpHidewindow)
	winapi.SetWindowPos(adWindow, 0, 0, 0, 0, 0, flags)
}

func clearWindowClip(mainWindow windows.HWND) {
	clearSnapTarget(mainWindow)
	if !winapi.IsWindow(mainWindow) {
		detachInProcessHook(mainWindow)
		return
	}
	clip, known := windowClipMap[mainWindow]
	// DLL이 관리한 창은 CMD_DETACH에서 프레임과 광고를 복원한다. Go는 위치만 보정한다.
	if clip.hookManaged {
		detachInProcessHook(mainWindow)
	} else {
		clip.restoreFallbackFrame(mainWindow)
		winapi.SetWindowRgn(mainWindow, 0, true)
		if !clip.dwmMarginsUnavailable {
			setDwmBorderMargins(mainWindow, 0)
		}
	}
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
	if !clip.hookManaged {
		if known && clip.adWindow != 0 && clip.adHeight > 0 {
			restoreAdWindow(mainWindow, clip)
		}
		winapi.RefreshWindowFrame(mainWindow)
		winapi.RedrawWindow(mainWindow)
	}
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
	dpi := winapi.GetDpiForWindow(mainWindow)
	height := scaleDpiValue(clip.adHeight, clip.dpi, dpi)
	inset := scaleDpiValue(clip.bottomInset, clip.dpi, dpi)
	pos := winapi.Point{X: mainRect.Left, Y: mainRect.Bottom - inset - height}
	if winapi.GetWindowStyle(clip.adWindow)&winapi.WsChild != 0 {
		winapi.ScreenToClient(winapi.GetParent(clip.adWindow), &pos)
	}
	flags := uint32(winapi.SwpNozorder | winapi.SwpNoactivate)
	winapi.SetWindowPos(clip.adWindow, 0, pos.X, pos.Y, width, height, flags)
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
