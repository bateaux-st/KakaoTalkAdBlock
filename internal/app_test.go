//go:build windows

package internal

import (
	"context"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func clearWindowMaps() {
	mutex.Lock()
	defer mutex.Unlock()
	clear(mainWindowHandleMap)
	clear(adSubwindowCandidateMap)
	clear(windowClassMap)
	clear(customScrollHandleMap)
}

func desktopWindow(t *testing.T) windows.HWND {
	t.Helper()
	r, _, _ := windows.NewLazySystemDLL("user32.dll").NewProc("GetDesktopWindow").Call()
	if r == 0 {
		t.Fatal("GetDesktopWindow returned 0")
	}
	return windows.HWND(r)
}

func TestEvictDeadWindows(t *testing.T) {
	mutex.Lock()
	defer mutex.Unlock()
	defer func() {
		clear(mainWindowHandleMap)
		clear(adSubwindowCandidateMap)
		clear(windowClassMap)
		clear(customScrollHandleMap)
	}()

	desktop := desktopWindow(t)
	dead := []windows.HWND{0x7fff0001, 0x7fff0002, 0x7fff0003, 0x7fff0004}

	mainWindowHandleMap[dead[0]] = struct{}{}
	adSubwindowCandidateMap[dead[1]] = struct{}{}
	windowClassMap[dead[2]] = "x"
	customScrollHandleMap[dead[3]] = true
	windowClassMap[desktop] = "desktop"
	// One dead handle shared by two maps must be removed from both.
	mainWindowHandleMap[dead[2]] = struct{}{}

	evictDeadWindows()

	sizes := map[string]int{
		"mainWindowHandleMap":     len(mainWindowHandleMap),
		"adSubwindowCandidateMap": len(adSubwindowCandidateMap),
		"customScrollHandleMap":   len(customScrollHandleMap),
	}
	for name, n := range sizes {
		if n != 0 {
			t.Errorf("%s has %d entries, want 0", name, n)
		}
	}
	if len(windowClassMap) != 1 {
		t.Errorf("windowClassMap has %d entries, want 1", len(windowClassMap))
	}
	if _, ok := windowClassMap[desktop]; !ok {
		t.Error("live desktop key was evicted")
	}
}

func TestEvictDeadWindowsAllocs(t *testing.T) {
	clearWindowMaps()
	defer clearWindowMaps()
	desktop := desktopWindow(t)

	mutex.Lock()
	defer mutex.Unlock()
	windowClassMap[desktop] = "desktop"
	customScrollHandleMap[0x7fff0001] = true
	evictDeadWindows()
	customScrollHandleMap[0x7fff0001] = true

	allocs := testing.AllocsPerRun(100, func() {
		evictDeadWindows()
		customScrollHandleMap[0x7fff0001] = true
	})
	if allocs != 0 {
		t.Errorf("evictDeadWindows allocated %v times per run, want 0", allocs)
	}
}

func TestSameKakaoProcessesAllocs(t *testing.T) {
	mutex.Lock()
	defer mutex.Unlock()
	prev := processCache
	processCache = map[uint32]processInfo{
		10: {kakao: true},
		20: {kakao: false},
		30: {kakao: true},
	}
	defer func() { processCache = prev }()

	watched := map[uint32]struct{}{10: {}, 30: {}}
	if !sameKakaoProcesses(watched) {
		t.Fatal("sameKakaoProcesses returned false for equal sets")
	}
	if sameKakaoProcesses(map[uint32]struct{}{10: {}}) {
		t.Fatal("sameKakaoProcesses returned true when watched is missing a pid")
	}
	if sameKakaoProcesses(map[uint32]struct{}{10: {}, 30: {}, 40: {}}) {
		t.Fatal("sameKakaoProcesses returned true when watched has an extra pid")
	}

	allocs := testing.AllocsPerRun(1000, func() {
		if !sameKakaoProcesses(watched) {
			t.Fatal("unexpected mismatch")
		}
	})
	if allocs != 0 {
		t.Errorf("sameKakaoProcesses allocated %v times per run, want 0", allocs)
	}
}

func TestRunClosesDoneOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	// Cancel before Run so the test never runs a live window pass against the desktop.
	cancel()
	done := Run(ctx)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run done channel did not close after cancel")
	}
}
