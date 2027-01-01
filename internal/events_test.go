//go:build windows

package internal

import (
	"runtime"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"kakaotalkadblock/internal/beta"
	"kakaotalkadblock/internal/win/winapi"
)

func TestMoveSizeEvents(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer winapi.RestoreThreadDpiAwareness(winapi.EnableThreadPerMonitorV2DpiAwareness())
	user32 := windows.NewLazySystemDLL("user32.dll")
	name, _ := syscall.UTF16PtrFromString("STATIC")
	pos := int32(-30000)
	h, _, err := user32.NewProc("CreateWindowExW").Call(0x08000080, uintptr(unsafe.Pointer(name)), 0,
		0x90000000, uintptr(pos), uintptr(pos), 400, 600, 0, 0, 0, 0)
	if h == 0 {
		t.Fatalf("CreateWindowExW: %v", err)
	}
	defer user32.NewProc("DestroyWindow").Call(h)
	main := windows.HWND(h)
	rgn := winapi.CreateRoundRectRgn(0, 0, 400, 500, 14, 14)
	if rgn == 0 || !winapi.SetWindowRgn(main, rgn, true) {
		winapi.DeleteObject(rgn)
		t.Fatal("failed to seed region")
	}
	beta.TrackWindow(main, "Qt6MoveSizeTestQWindowIcon", 0)
	beta.RemoveAds()
	defer beta.Restore()
	oldEvents, oldEnd := winEvents, moveSizeEnded
	winEvents, moveSizeEnded = make(chan struct{}, 1), make(chan struct{}, 1)
	defer func() { winEvents, moveSizeEnded = oldEvents, oldEnd }()
	defer discoveryDirty.Store(discoveryDirty.Swap(false))

	handleWinEvent(winapi.EventSystemMovesizestart, main)
	if !beta.InMoveSize(main) || !winapi.SetWindowPos(main, 0, 0, 0, 410, 750, winapi.SwpNomove|winapi.SwpNozorder|winapi.SwpNoactivate) {
		t.Fatal("failed to start resize")
	}
	handleWinEvent(winapi.EventObjectLocationchange, main)
	var box winapi.Rect
	if winapi.GetWindowRgnBox(main, &box) < 2 || box.Right != 409 || box.Bottom != 649 {
		t.Fatalf("live region not updated: %+v", box)
	}
	if allocs := testing.AllocsPerRun(200, func() {
		handleWinEvent(winapi.EventObjectLocationchange, main)
	}); allocs != 0 {
		t.Errorf("live event allocated %v times/op", allocs)
	}
	if len(winEvents) != 0 || len(moveSizeEnded) != 0 || discoveryDirty.Load() {
		t.Fatal("drag woke the full pass")
	}
	const other windows.HWND = 0x7fff0099
	handleWinEvent(winapi.EventSystemMovesizestart, other)
	handleWinEvent(winapi.EventObjectLocationchange, other)
	handleWinEvent(winapi.EventSystemMovesizeend, other)
	if len(winEvents) != 1 || len(moveSizeEnded) != 0 || discoveryDirty.Load() {
		t.Fatal("untracked window should use the regular location path")
	}
	<-winEvents
	for _, event := range []uint32{winapi.EventObjectCreate, winapi.EventObjectShow} {
		handleWinEvent(event, other)
		if len(winEvents) != 1 || !discoveryDirty.Swap(false) {
			t.Fatalf("popup event %#x did not request discovery", event)
		}
		<-winEvents
	}
	handleWinEvent(winapi.EventSystemMovesizeend, main)
	if beta.InMoveSize(main) || len(moveSizeEnded) != 1 || len(winEvents) != 0 {
		t.Fatal("release did not request immediate settlement")
	}
	<-moveSizeEnded
	handleWinEvent(winapi.EventSystemMovesizeend, main)
	handleWinEvent(winapi.EventObjectLocationchange, main)
	if len(moveSizeEnded) != 0 || len(winEvents) != 1 {
		t.Fatal("ordinary scheduling was not restored after release")
	}
	handleWinEvent(winapi.EventSystemMovesizestart, main)
	handleWinEvent(winapi.EventObjectDestroy, main)
	if beta.InMoveSize(main) {
		t.Fatal("destroyed window was left in move/size mode")
	}
}

func TestExpeditePass(t *testing.T) {
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for _, pending := range []bool{true, false} {
		expeditePass(timer, pending)
		select {
		case <-timer.C:
		case <-time.After(time.Second):
			t.Fatal("release did not supersede the pending timer")
		}
	}
	// Already-expired timer must not deadlock even under Go 1.23+ timer semantics.
	expired := time.NewTimer(0)
	defer expired.Stop()
	time.Sleep(10 * time.Millisecond)
	expeditePass(expired, true)
	select {
	case <-expired.C:
	case <-time.After(time.Second):
		t.Fatal("expeditePass failed on already-expired timer")
	}
}

// Exercise the candidate priorities on an isolated test thread. Production
// retains normal priority because the latency gains were inconsistent.
func TestHookThreadPriority(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	kernel := windows.NewLazySystemDLL("kernel32.dll")
	get := kernel.NewProc("GetThreadPriority")
	set := kernel.NewProc("SetThreadPriority")
	thread, _, _ := kernel.NewProc("GetCurrentThread").Call()
	original, _, err := get.Call(thread)
	if original == 0x7fffffff {
		t.Fatal(err)
	}
	defer func() {
		if ok, _, err := set.Call(thread, original); ok == 0 {
			t.Errorf("restoring thread priority: %v", err)
		}
	}()
	for _, priority := range []uintptr{1, 2} {
		if ok, _, err := set.Call(thread, priority); ok == 0 {
			t.Fatalf("SetThreadPriority(%d): %v", priority, err)
		}
		if got, _, _ := get.Call(thread); got != priority {
			t.Errorf("thread priority = %d, want %d", got, priority)
		}
	}
}
