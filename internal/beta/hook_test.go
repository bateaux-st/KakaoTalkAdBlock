//go:build windows && amd64

package beta

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"kakaotalkadblock/internal/win/winapi"
)

func TestSharedHookStateSize(t *testing.T) {
	if got := unsafe.Sizeof(sharedHookState{}); got != 64 {
		t.Fatalf("sharedHookState size = %d, want 64", got)
	}
}

// Helper subprocess hosting a separate-process Qt6-like frameless main window
// (style=0x96CF0000, ex=0x100) + owned MOMENT ad window hierarchy.
func TestInProcessHookHelperProcess(t *testing.T) {
	if os.Getenv("KTAB_HOOK_HELPER") != "1" {
		return
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	winapi.EnableThreadPerMonitorV2DpiAwareness()

	user32 := windows.NewLazySystemDLL("user32.dll")
	registerClass := user32.NewProc("RegisterClassExW")
	createWindow := user32.NewProc("CreateWindowExW")
	destroyWindow := user32.NewProc("DestroyWindow")
	defWindowProc := user32.NewProc("DefWindowProcW")
	translateMsg := user32.NewProc("TranslateMessage")
	dispatchMsg := user32.NewProc("DispatchMessageW")
	postQuit := user32.NewProc("PostQuitMessage")
	instance, _, _ := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetModuleHandleW").Call(0)

	const wmNcCalcSize = 0x0083
	const wmDestroy = 0x0002
	wndProc := syscall.NewCallback(func(hwnd, msg, wParam, lParam uintptr) uintptr {
		if msg == wmNcCalcSize && wParam != 0 {
			return 0
		}
		if msg == wmDestroy {
			postQuit.Call(0)
			return 0
		}
		r, _, _ := defWindowProc.Call(hwnd, msg, wParam, lParam)
		return r
	})

	for _, name := range []string{"Qt6HookTestQWindowIcon", chromeWidgetContainer, chromeWidgetWindow, "Chrome_RenderWidgetHostHWND"} {
		cls, _ := syscall.UTF16PtrFromString(name)
		wc := windowClassEx{
			Size:       uint32(unsafe.Sizeof(windowClassEx{})),
			WindowProc: wndProc,
			Instance:   instance,
			ClassName:  cls,
		}
		if atom, _, err := registerClass.Call(uintptr(unsafe.Pointer(&wc))); atom == 0 {
			fmt.Fprintf(os.Stderr, "RegisterClassExW %s: %v\n", name, err)
			os.Exit(2)
		}
	}

	create := func(class, title string, exStyle, style uintptr, parent windows.HWND, x, y, w, h int32) windows.HWND {
		c, _ := syscall.UTF16PtrFromString(class)
		tt, _ := syscall.UTF16PtrFromString(title)
		hw, _, err := createWindow.Call(exStyle, uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(tt)), style,
			uintptr(x), uintptr(y), uintptr(w), uintptr(h), uintptr(parent), 0, instance, 0)
		if hw == 0 {
			fmt.Fprintf(os.Stderr, "CreateWindowExW %s: %v\n", class, err)
			os.Exit(3)
		}
		return windows.HWND(hw)
	}

	// Main window off-screen/safe position with KakaoTalk-like style 0x96CF0000, ex=0x100.
	main := create("Qt6HookTestQWindowIcon", "카카오톡", 0x00000100, 0x96CF0000, 0, 120, 120, 536, 847)
	defer destroyWindow.Call(uintptr(main))
	ad := create("Qt6HookTestQWindowIcon", qt6AdContainerTitle, 0x08000000, 0x96000000, main, 129, 833, 518, 125)
	defer destroyWindow.Call(uintptr(ad))
	host := create(chromeWidgetContainer, "", 0, 0x50000000, ad, 0, 0, 518, 125)
	renderer := create(chromeWidgetWindow, momentAdWindowTitle, 0, 0x50000000, host, 0, 0, 518, 125)
	create("Chrome_RenderWidgetHostHWND", chromeLegacyTitle, 0, 0x50000000, renderer, 0, 0, 518, 125)

	fmt.Printf("READY %d %d\n", main, ad)
	os.Stdout.Sync()

	// Pump messages until stdin closes or window destroyed.
	go func() {
		_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		winapi.SendMessage(main, winapi.WmClose, 0, 0)
	}()

	var msg winapi.Msg
	for winapi.GetMessage(&msg, 0, 0, 0) > 0 {
		translateMsg.Call(uintptr(unsafe.Pointer(&msg)))
		dispatchMsg.Call(uintptr(unsafe.Pointer(&msg)))
	}
}

func TestInProcessHookCrossProcess(t *testing.T) {
	dllPath, err := filepath.Abs(filepath.Join("..", "..", "hook", "target", "release", "ktab_hook.dll"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dllPath); err != nil {
		t.Skipf("ktab_hook.dll not built at %s: %v", dllPath, err)
	}

	build := windows.RtlGetVersion().BuildNumber
	if build < 26100 {
		t.Skipf("DWMWA_BORDER_MARGINS requires Windows 11 build 26100+ (have %d)", build)
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer winapi.RestoreThreadDpiAwareness(winapi.EnableThreadPerMonitorV2DpiAwareness())

	resetBetaState()
	resetHookStateForTest()
	origOverride := hookDLLPathOverride
	hookDLLPathOverride = dllPath
	defer func() {
		Restore()
		resetHookStateForTest()
		resetBetaState()
		hookDLLPathOverride = origOverride
	}()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestInProcessHookHelperProcess$")
	cmd.Env = append(os.Environ(), "KTAB_HOOK_HELPER=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = stdin.Write([]byte("quit\n"))
		_ = stdin.Close()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	}()

	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("helper failed to start: %v", err)
	}
	fields := strings.Fields(line)
	if len(fields) != 3 || fields[0] != "READY" {
		t.Fatalf("unexpected helper output: %q", line)
	}
	mainVal, _ := strconv.ParseUint(fields[1], 10, 64)
	adVal, _ := strconv.ParseUint(fields[2], 10, 64)
	main := windows.HWND(mainVal)
	ad := windows.HWND(adVal)

	dwmapi := windows.NewLazySystemDLL("dwmapi.dll")
	dwmGet := dwmapi.NewProc("DwmGetWindowAttribute")
	dwmFlush := dwmapi.NewProc("DwmFlush")
	getExt := func(h windows.HWND) winapi.Rect {
		var r winapi.Rect
		hr, _, _ := dwmGet.Call(uintptr(h), 9, uintptr(unsafe.Pointer(&r)), unsafe.Sizeof(r))
		if uint32(hr) != 0 {
			t.Fatalf("DwmGetWindowAttribute(9) failed: 0x%08x", uint32(hr))
		}
		return r
	}

	dwmFlush.Call()
	time.Sleep(40 * time.Millisecond)

	var rect0 winapi.Rect
	if !winapi.GetWindowRect(main, &rect0) {
		t.Fatal("GetWindowRect failed")
	}
	ext0 := getExt(main)
	style0 := winapi.GetWindowStyle(main)
	dpi := windowDPI(main)
	var adRect0 winapi.Rect
	winapi.GetWindowRect(ad, &adRect0)
	bottomInset := rect0.Bottom - adRect0.Bottom
	adHeight := adRect0.Bottom - adRect0.Top
	wantCrop := adHeight + bottomInset + scaleDpiValue(clipExtraPadding, referenceDPI, dpi)
	t.Logf("initial: rect=%+v ext=%+v style=0x%x dpi=%d adH=%d inset=%d wantCrop=%d",
		rect0, ext0, style0, dpi, adHeight, bottomInset, wantCrop)

	// 1. Track and RemoveAds -> must attach in-process hook with DWMWA_BORDER_MARGINS.
	TrackWindow(main, "Qt6HookTestQWindowIcon", 0)
	TrackWindow(ad, "Qt6HookTestQWindowIcon", main)
	RemoveAds()
	dwmFlush.Call()
	time.Sleep(30 * time.Millisecond)

	att, ok := hookAttachments[main]
	if !ok {
		t.Fatal("in-process hook did not attach")
	}
	if !att.dwmMarginsActive {
		t.Fatal("in-process hook attached, but DWMWA_BORDER_MARGINS was not active")
	}
	if gotStyle := winapi.GetWindowStyle(main); gotStyle != style0 {
		t.Errorf("native window style changed: got 0x%x, want 0x%x", gotStyle, style0)
	}
	if winapi.IsWindowVisible(ad) {
		t.Error("ad window still visible after hook attach")
	}
	ext1 := getExt(main)
	if ext1.Left != ext0.Left || ext1.Right != ext0.Right || ext1.Top != ext0.Top {
		t.Errorf("DWM frame side insets shifted: got %+v, want L=%d R=%d T=%d", ext1, ext0.Left, ext0.Right, ext0.Top)
	}
	if gotCrop := rect0.Bottom - ext1.Bottom; gotCrop != wantCrop {
		t.Errorf("DWM bottom crop = %d (ext=%+v rect=%+v), want %d", gotCrop, ext1, rect0, wantCrop)
	}

	// 2. Synchronous 0-frame resize WITHOUT calling RemoveAds()!
	for _, sz := range [][2]int32{{536, 960}, {536, 640}, {680, 780}} {
		if !winapi.SetWindowPos(main, 0, 0, 0, sz[0], sz[1], winapi.SwpNomove|winapi.SwpNozorder|winapi.SwpNoactivate) {
			t.Fatalf("SetWindowPos %v failed", sz)
		}
		var r winapi.Rect
		winapi.GetWindowRect(main, &r)
		ext := getExt(main)
		if gotCrop := r.Bottom - ext.Bottom; gotCrop != wantCrop {
			t.Errorf("sync resize %v: DWM bottom crop = %d, want %d (ext=%+v rect=%+v)", sz, gotCrop, wantCrop, ext, r)
		}
		var box winapi.Rect
		grab := scaleDpiValue(6, snapReferenceDPI, dpi)
		wantBoxB := sz[1] - wantCrop + grab - 1
		if winapi.GetWindowRgnBox(main, &box) < 2 || box.Bottom < wantBoxB-2 || box.Bottom > wantBoxB+2 {
			t.Errorf("sync resize %v: click-through rgnBox=%+v, want bottom ~%d", sz, box, wantBoxB)
		}
	}

	// 3. WM_NCHITTEST at the visible cropped bottom must return HTBOTTOM / HTBOTTOMLEFT / HTBOTTOMRIGHT.
	const wmNcHitTest = 0x0084
	var curRect winapi.Rect
	winapi.GetWindowRect(main, &curRect)
	curExt := getExt(main)
	visBottom := curRect.Bottom - wantCrop
	packPt := func(x, y int32) uintptr {
		return uintptr(uint16(int16(x))) | (uintptr(uint16(int16(y))) << 16)
	}
	htMid := winapi.SendMessage(main, wmNcHitTest, 0, packPt((curExt.Left+curExt.Right)/2, visBottom))
	htLeft := winapi.SendMessage(main, wmNcHitTest, 0, packPt(curExt.Left+2, visBottom))
	htRight := winapi.SendMessage(main, wmNcHitTest, 0, packPt(curExt.Right-2, visBottom))
	if htMid != 15 || htLeft != 16 || htRight != 17 {
		t.Errorf("WM_NCHITTEST at visible bottom=%d: mid=%d left=%d right=%d, want 15/16/17", visBottom, htMid, htLeft, htRight)
	}

	// 4. Ad window re-show attempt must be blocked synchronously at 0 frames.
	winapi.SetWindowPos(ad, 0, 129, 600, 518, 125, winapi.SwpNozorder|winapi.SwpNoactivate|0x0040)
	winapi.ShowWindow(ad, winapi.SwShowNA)
	var adR winapi.Rect
	winapi.GetWindowRect(ad, &adR)
	if winapi.IsWindowVisible(ad) || (adR.Right-adR.Left) != 0 || (adR.Bottom-adR.Top) != 0 {
		t.Errorf("ad re-show was not blocked: vis=%v rect=%+v", winapi.IsWindowVisible(ad), adR)
	}

	// 5. Maximize must clear DWM border margins (0) and unmaximize must restore them.
	const wsMaximize = 0x01000000
	winapi.SetWindowStyle(main, style0|wsMaximize)
	winapi.SetWindowPos(main, 0, 0, 0, 0, 0, winapi.SwpNomove|winapi.SwpNosize|winapi.SwpNozorder|winapi.SwpNoactivate|winapi.SwpFramechanged)
	var zRect winapi.Rect
	winapi.GetWindowRect(main, &zRect)
	zExt := getExt(main)
	if zRect.Bottom-zExt.Bottom > 16 {
		t.Errorf("maximized window still had large DWM bottom crop: rect=%+v ext=%+v", zRect, zExt)
	}
	winapi.SetWindowStyle(main, style0)
	winapi.SetWindowPos(main, 0, 0, 0, 0, 0, winapi.SwpNomove|winapi.SwpNosize|winapi.SwpNozorder|winapi.SwpNoactivate|winapi.SwpFramechanged)
	var uRect winapi.Rect
	winapi.GetWindowRect(main, &uRect)
	uExt := getExt(main)
	if gotCrop := uRect.Bottom - uExt.Bottom; gotCrop != wantCrop {
		t.Errorf("unmaximized DWM bottom crop = %d, want %d", gotCrop, wantCrop)
	}

	// 6. Restore() must detach cleanly, restore DWM frame & ad window, and keep helper alive.
	Restore()
	dwmFlush.Call()
	time.Sleep(30 * time.Millisecond)
	if len(hookAttachments) != 0 {
		t.Errorf("hookAttachments not empty after Restore: %d", len(hookAttachments))
	}
	if !winapi.IsWindow(main) {
		t.Fatal("helper main window crashed/disappeared after Restore")
	}
	var finalBox winapi.Rect
	if rgnType := winapi.GetWindowRgnBox(main, &finalBox); rgnType != 0 {
		t.Errorf("window region not cleared after Restore: type=%d box=%+v", rgnType, finalBox)
	}
	finalExt := getExt(main)
	var finalRect winapi.Rect
	winapi.GetWindowRect(main, &finalRect)
	origInset := rect0.Bottom - ext0.Bottom
	if gotInset := finalRect.Bottom - finalExt.Bottom; gotInset < 0 || gotInset > origInset {
		t.Errorf("DWM frame crop not restored: rect=%+v ext=%+v gotInset=%d (origInset=%d)", finalRect, finalExt, gotInset, origInset)
	}
	if !winapi.IsWindowVisible(ad) {
		t.Error("ad window was not restored to visible after Restore")
	}
	// Verify helper window still processes messages cleanly after DLL unhook/unload.
	winapi.SendMessage(main, 0, 0, 0)
	if !winapi.IsWindow(main) {
		t.Fatal("helper crashed after post-Restore message")
	}
}

func TestInProcessHookMissingDLLFallsBack(t *testing.T) {
	origOverride := hookDLLPathOverride
	hookDLLPathOverride = filepath.Join(t.TempDir(), "nonexistent_ktab_hook.dll")
	defer func() {
		hookDLLPathOverride = origOverride
		resetHookStateForTest()
		resetBetaState()
	}()
	resetBetaState()
	resetHookStateForTest()

	var clip windowClip
	clip.adHeight = 125
	clip.dpi = 120
	if attached, margins := trySyncInProcessHook(0, 0, &clip); attached || margins {
		t.Fatalf("expected fallback when DLL missing, got attached=%v margins=%v", attached, margins)
	}
}
