package internal

import (
	"context"
	"kakaotalkadblock/internal/beta"
	"kakaotalkadblock/internal/win/winapi"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

const (
	executable          = "kakaotalk.exe"
	processPollInterval = time.Second
	minPassInterval     = 100 * time.Millisecond
	eventSettleDelay    = 16 * time.Millisecond
)

type processInfo struct {
	// Kept open so the process ID cannot be reused while cached.
	handle windows.Handle
	kakao  bool
}

// mutex guards the maps below so the optional -tags timing reporter can read
// their sizes concurrently with the single run goroutine.
var mutex = &sync.Mutex{}
var processCache = make(map[uint32]processInfo)
var mainWindowHandleMap = make(map[windows.HWND]struct{})
var adSubwindowCandidateMap = make(map[windows.HWND]struct{})
var windowClassMap = make(map[windows.HWND]string)
var customScrollHandleMap = make(map[windows.HWND]bool)

var childCollector []windows.HWND
var childCollectorCallback = syscall.NewCallback(func(handle windows.HWND, _ uintptr) uintptr {
	childCollector = append(childCollector, handle)
	return 1
})

// collectChildren returns every descendant of parent. The slice is backed by
// childCollector, so the next call overwrites it.
func collectChildren(parent windows.HWND) []windows.HWND {
	childCollector = childCollector[:0]
	winapi.EnumChildWindows(parent, childCollectorCallback, 0)
	return childCollector
}

func queryProcessImageName(handle windows.Handle) (string, error) {
	var stackBuf [512]uint16
	size := uint32(len(stackBuf))
	err := windows.QueryFullProcessImageName(handle, 0, &stackBuf[0], &size)
	if err == nil {
		return windows.UTF16ToString(stackBuf[:size]), nil
	}
	if err != windows.ERROR_INSUFFICIENT_BUFFER {
		return "", err
	}
	longBuf := make([]uint16, windows.MAX_LONG_PATH)
	size = uint32(len(longBuf))
	if err := windows.QueryFullProcessImageName(handle, 0, &longBuf[0], &size); err != nil {
		return "", err
	}
	return windows.UTF16ToString(longBuf[:size]), nil
}

func isKakaoProcess(processId uint32) bool {
	if info, ok := processCache[processId]; ok {
		return info.kakao
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, processId)
	if err != nil {
		processCache[processId] = processInfo{}
		return false
	}
	fullPath, err := queryProcessImageName(handle)
	if err != nil {
		windows.CloseHandle(handle)
		processCache[processId] = processInfo{}
		return false
	}
	name := filepath.Base(fullPath)
	kakao := strings.EqualFold(name, executable) || beta.IsExecutable(name)
	processCache[processId] = processInfo{handle: handle, kakao: kakao}
	return kakao
}

func forgetExitedProcesses() {
	for processId, info := range processCache {
		if info.handle == 0 {
			delete(processCache, processId)
			continue
		}
		if event, _ := windows.WaitForSingleObject(info.handle, 0); event == windows.WAIT_OBJECT_0 {
			windows.CloseHandle(info.handle)
			delete(processCache, processId)
		}
	}
}

func sameKakaoProcesses(watched map[uint32]struct{}) bool {
	count := 0
	for processId, info := range processCache {
		if !info.kakao {
			continue
		}
		if _, ok := watched[processId]; !ok {
			return false
		}
		count++
	}
	return count == len(watched)
}

func kakaoProcesses() map[uint32]struct{} {
	processIds := make(map[uint32]struct{})
	for processId, info := range processCache {
		if info.kakao {
			processIds[processId] = struct{}{}
		}
	}
	return processIds
}

// Declared outside the callback so &trackWindowPid is not heap-allocated per window.
var trackWindowPid uint32

var trackWindowCallback = syscall.NewCallback(func(handle windows.HWND, _ uintptr) uintptr {
	if winapi.GetWindowThreadProcessId(handle, &trackWindowPid) == 0 {
		return 1
	}
	if !isKakaoProcess(trackWindowPid) {
		return 1
	}
	className := getWindowClass(handle)
	if beta.IsQt6WindowClass(className) {
		beta.TrackWindow(handle, className, winapi.GetParent(handle))
		return 1
	}
	if className == "EVA_Window_Dblclk" || className == "EVA_Window" {
		parentHandle := winapi.GetParent(handle)
		hasTitle := winapi.GetWindowTextLength(handle) > 0
		switch className {
		case "EVA_Window_Dblclk":
			if hasTitle && parentHandle == 0 {
				mainWindowHandleMap[handle] = struct{}{}
			} else if !hasTitle && parentHandle != 0 {
				if _, ok := mainWindowHandleMap[parentHandle]; ok {
					adSubwindowCandidateMap[handle] = struct{}{}
				}
			}
		case "EVA_Window":
			if !hasTitle && parentHandle == 0 {
				adSubwindowCandidateMap[handle] = struct{}{}
			}
		}
	}
	return 1
})

// windowLiveness is reused by every evictDeadWindows pass so the pass does not allocate.
var windowLiveness = make(map[windows.HWND]bool)

// evictDeadWindows drops handles of destroyed windows from the per-window
// caches. The caller must hold mutex.
func evictDeadWindows() {
	clear(windowLiveness)
	for h := range mainWindowHandleMap {
		evictIfDead(h)
	}
	for h := range adSubwindowCandidateMap {
		evictIfDead(h)
	}
	for h := range windowClassMap {
		evictIfDead(h)
	}
	for h := range customScrollHandleMap {
		evictIfDead(h)
	}
}

func evictIfDead(h windows.HWND) {
	alive, checked := windowLiveness[h]
	if !checked {
		alive = winapi.IsWindow(h)
		windowLiveness[h] = alive
	}
	if alive {
		return
	}
	delete(mainWindowHandleMap, h)
	delete(adSubwindowCandidateMap, h)
	delete(windowClassMap, h)
	delete(customScrollHandleMap, h)
}

var passChildHandles []windows.HWND

func processWindows(discover bool) bool {
	if discover {
		winapi.EnumWindows(trackWindowCallback, 0)
	}
	return removeAds()
}

func removeAds() bool {
	var rect winapi.Rect
	for wnd := range mainWindowHandleMap {
		if wnd == 0 {
			continue
		}
		// Copy: classNameStartsWith below reuses the collector.
		passChildHandles = append(passChildHandles[:0], collectChildren(wnd)...)
		if !isMainWindow(passChildHandles) || len(passChildHandles) == 0 {
			continue
		}

		rect = winapi.Rect{}
		winapi.GetWindowRect(wnd, &rect)
		for i, childHandle := range passChildHandles {
			if winapi.GetParent(childHandle) != wnd {
				continue
			}
			className := getWindowClass(childHandle)
			// Read fresh text so late-titled OnlineMainView/LockModeView children are never missed.
			windowText := winapi.GetWindowText(childHandle)
			// The top-most child is never sent WM_CLOSE (video playback window).
			if i > 0 {
				if className == "EVA_ChildWindow" && windowText == "" && winapi.GetWindowTextLength(wnd) > 0 {
					hasCustomScroll, ok := customScrollHandleMap[wnd]
					if !ok {
						hasCustomScroll = classNameStartsWith(childHandle, "_EVA_")
						customScrollHandleMap[wnd] = hasCustomScroll
					}
					if !hasCustomScroll {
						winapi.SendMessage(childHandle, winapi.WmClose, 0, 0)
					}
				}
			}
			HideMainViewAdArea(windowText, &rect, childHandle)
			HideLockScreenAdArea(windowText, &rect, childHandle)
		}
	}
	for wnd := range adSubwindowCandidateMap {
		if !winapi.IsWindow(wnd) {
			delete(adSubwindowCandidateMap, wnd)
			delete(windowClassMap, wnd)
			continue
		}
		if winapi.IsWindowVisible(wnd) && hasChromeLegacyWindow(wnd) {
			markPopupHide(wnd)
			winapi.ShowWindow(wnd, winapi.SwHide)
		}
	}
	return beta.RemoveAds()
}

func classNameStartsWith(handle windows.HWND, className string) bool {
	if strings.HasPrefix(getWindowClass(handle), className) {
		return true
	}
	for _, wnd := range collectChildren(handle) {
		if strings.HasPrefix(getWindowClass(wnd), className) {
			return true
		}
	}
	return false
}

func hasChromeLegacyWindow(handle windows.HWND) bool {
	if winapi.GetWindowText(handle) == "Chrome Legacy Window" {
		return true
	}
	for _, wnd := range collectChildren(handle) {
		if winapi.GetWindowText(wnd) == "Chrome Legacy Window" {
			return true
		}
	}
	return false
}

func isMainWindow(handles []windows.HWND) bool {
	for _, wnd := range handles {
		windowClass := getWindowClass(wnd)
		if windowClass != "EVA_ChildWindow" {
			continue
		}

		windowText := winapi.GetWindowText(wnd)
		if strings.HasPrefix(windowText, "OnlineMainView") || strings.HasPrefix(windowText, "LockModeView") {
			return true
		}
	}
	return false
}

func getWindowClass(handle windows.HWND) string {
	class, ok := windowClassMap[handle]
	if !ok {
		class = winapi.GetClassName(handle)
		windowClassMap[handle] = class
	}
	return class
}

// Run starts the ad-block loop and returns a channel that closes after WinEvent
// hooks are removed and clipped windows are restored.
func Run(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	hooks := startWinEventHooks()
	go func() {
		defer close(done)
		run(ctx, hooks)
	}()
	return done
}

func run(ctx context.Context, hooks *winEventHooks) {
	defer beta.Restore()
	defer hooks.stop()

	poll := time.NewTicker(processPollInterval)
	defer poll.Stop()
	pass := time.NewTimer(0)
	defer pass.Stop()
	passPending := true
	discoveryDirty.Store(true)
	var lastPass time.Time

	schedule := func(delay time.Duration) {
		if passPending {
			return
		}
		if wait := minPassInterval - time.Since(lastPass); wait > delay {
			delay = wait
		}
		pass.Reset(delay)
		passPending = true
	}
	watched := make(map[uint32]struct{})

	for {
		select {
		case <-ctx.Done():
			return
		case <-poll.C:
			if ctx.Err() != nil {
				return
			}
			Mark("poll_tick")
			mutex.Lock()
			forgetExitedProcesses()
			evictDeadWindows()
			mutex.Unlock()
			discoveryDirty.Store(true)
			if beta.RecoverMoveSize() {
				expeditePass(pass, passPending)
				passPending = true
			} else {
				schedule(0)
			}
		case <-moveSizeEnded:
			if ctx.Err() != nil {
				return
			}
			expeditePass(pass, passPending)
			passPending = true
		case <-winEvents:
			if ctx.Err() != nil {
				return
			}
			schedule(eventSettleDelay)
		case <-pass.C:
			if ctx.Err() != nil {
				return
			}
			Mark("pass_tick")
			passPending = false
			lastPass = time.Now()
			discover := discoveryDirty.Swap(false)
			mutex.Lock()
			refreshPending := processWindows(discover)
			var updatedWatched map[uint32]struct{}
			if discover && !sameKakaoProcesses(watched) {
				updatedWatched = kakaoProcesses()
			}
			mutex.Unlock()
			if updatedWatched != nil {
				watched = updatedWatched
				hooks.watch(watched)
			}
			if refreshPending {
				schedule(minPassInterval)
			}
		}
	}
}

// A release supersedes both the settle delay and the minimum pass interval,
// even when an unrelated event has already armed the timer. The run loop is
// the sole receiver, so an expired pending tick can be drained here.
func expeditePass(pass *time.Timer, pending bool) {
	if pending && !pass.Stop() {
		select {
		case <-pass.C:
		default:
		}
	}
	pass.Reset(0)
}
