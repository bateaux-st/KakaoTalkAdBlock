//go:build windows && amd64

package beta

// Windows/amd64용 Go 호스트가 공유 메모리로 측정값을 전달하고 등록 창 메시지로
// 대상 UI 스레드의 Rust DLL에 적용과 복원을 요청한다. hookDLLPathOverride가
// 지정되면 그 경로만, 비어 있으면 실행 파일 옆의 ktab_hook.dll을 확인한다.
// DLL이 없거나 연결에 실패하면 호출자가 기존 Go 방식으로 창을 자른다.

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"

	"kakaotalkadblock/internal/win/winapi"
)

const (
	hookMagic         = 0x4B544142 // 'KTAB'
	hookVersion       = 1
	hookFlagActive    = 1 << 0
	hookFlagDetaching = 1 << 1

	hookCmdSync   = 1
	hookCmdDetach = 2

	whCallWndProc   = 4
	smtoAbortIfHung = 0x0002
	hookSendTimeout = 500
)

// sharedHookState는 hook/src/lib.rs의 #[repr(C)] SharedHookState와 같은 64바이트 C ABI다.
// 직렬화 없이 복사하므로 필드 순서와 부호, 정렬까지 일치시킨다. 앞 32바이트는
// 32비트 값 8개, 뒤 32바이트는 HWND 2개와 예약 값 2개다. 포인터는 넣지 않는다.
// TestSharedHookStateSize는 전체 크기만 검사하므로 필드 변경 시 양쪽 오프셋도 확인한다.
type sharedHookState struct {
	Magic        uint32
	Version      uint32
	HostPID      uint32
	SourceDPI    uint32
	AdHeight     int32
	BottomInset  int32
	ExtraPadding int32
	Flags        uint32
	MainHWND     uint64
	AdHWND       uint64
	Reserved0    uint64
	Reserved1    uint64
}

type hookAttachment struct {
	targetPID        uint32
	threadID         uint32
	dllHandle        windows.Handle
	hhook            uintptr
	mapping          windows.Handle
	view             *sharedHookState
	dwmMarginsActive bool
	lastSynced       sharedHookState
}

var (
	hookUser32            = windows.NewLazySystemDLL("user32.dll")
	procSetWindowsHookExW = hookUser32.NewProc("SetWindowsHookExW")
	procUnhookWindowsHook = hookUser32.NewProc("UnhookWindowsHookEx")
	procRegisterWindowMsg = hookUser32.NewProc("RegisterWindowMessageW")
	procSendMessageTO     = hookUser32.NewProc("SendMessageTimeoutW")

	hookCtrlMsg         uint32
	hookDLLPathOverride string
	hookAttachments     = make(map[windows.HWND]*hookAttachment)
	hookFailedWindows   = make(map[windows.HWND]struct{})
)

func getHookCtrlMsg() uint32 {
	if hookCtrlMsg != 0 {
		return hookCtrlMsg
	}
	name, err := syscall.UTF16PtrFromString("KakaoTalkAdBlock_HookCtrl_v1")
	if err != nil {
		return 0
	}
	r, _, _ := procRegisterWindowMsg.Call(uintptr(unsafe.Pointer(name)))
	hookCtrlMsg = uint32(r)
	return hookCtrlMsg
}

func resolveHookDLLPath() string {
	if hookDLLPathOverride != "" {
		if _, err := os.Stat(hookDLLPathOverride); err == nil {
			return hookDLLPathOverride
		}
		return ""
	}
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	candidate := filepath.Join(filepath.Dir(exe), "ktab_hook.dll")
	if _, err := os.Stat(candidate); err == nil {
		return candidate
	}
	return ""
}

func sendHookCtrl(hwnd windows.HWND, cmd uintptr) (uintptr, bool) {
	msg := getHookCtrlMsg()
	if msg == 0 {
		return 0, false
	}
	var result uintptr
	r, _, _ := procSendMessageTO.Call(
		uintptr(hwnd),
		uintptr(msg),
		cmd,
		0,
		smtoAbortIfHung,
		hookSendTimeout,
		uintptr(unsafe.Pointer(&result)),
	)
	return result, r != 0
}

func buildHookState(mainWindow, adWindow windows.HWND, clip *windowClip, active bool) sharedHookState {
	flags := uint32(0)
	if active {
		flags = hookFlagActive
	} else {
		flags = hookFlagDetaching
	}
	return sharedHookState{
		Magic:        hookMagic,
		Version:      hookVersion,
		HostPID:      uint32(os.Getpid()),
		SourceDPI:    clip.dpi,
		AdHeight:     clip.adHeight,
		BottomInset:  clip.bottomInset,
		ExtraPadding: clipExtraPadding,
		Flags:        flags,
		MainHWND:     uint64(mainWindow),
		AdHWND:       uint64(adWindow),
	}
}

// trySyncInProcessHook은 DLL이 클리핑을 맡았는지와 마지막 CMD_SYNC에서 DWM 여백
// 지원을 보고했는지를 반환한다. 응답 1(region만 사용)과 2(여백 지원) 모두 연결 성공이다.
func trySyncInProcessHook(mainWindow, adWindow windows.HWND, clip *windowClip) (attached, dwmMargins bool) {
	if att, ok := hookAttachments[mainWindow]; ok {
		if !winapi.IsWindow(mainWindow) {
			detachInProcessHook(mainWindow)
			return false, false
		}
		st := buildHookState(mainWindow, adWindow, clip, true)
		// 마지막으로 응답받은 측정값과 같으면 공유 메모리 쓰기와 동기 메시지를 생략한다.
		// 크기나 모니터만 바뀌는 경우 DLL이 창 메시지에서 직접 다시 계산한다.
		if st == att.lastSynced {
			return true, att.dwmMarginsActive
		}
		*att.view = st
		res, ok := sendHookCtrl(mainWindow, hookCmdSync)
		if !ok || (res != 1 && res != 2) {
			detachInProcessHook(mainWindow)
			hookFailedWindows[mainWindow] = struct{}{}
			return false, false
		}
		att.lastSynced = st
		att.dwmMarginsActive = res == 2
		return true, att.dwmMarginsActive
	}

	if _, failed := hookFailedWindows[mainWindow]; failed {
		return false, false
	}
	dllPath := resolveHookDLLPath()
	if dllPath == "" {
		return false, false
	}

	// 1. PID로 매핑 이름을 정하고, 창을 소유한 스레드 ID로 훅의 범위를 제한한다.
	var targetPID uint32
	tid := winapi.GetWindowThreadProcessId(mainWindow, &targetPID)
	if tid == 0 || targetPID == 0 {
		return false, false
	}
	// 테스트에서 DLL 경로를 직접 지정한 경우에만 호스트 자신에게도 설치한다.
	if targetPID == uint32(os.Getpid()) && hookDLLPathOverride == "" {
		return false, false
	}

	// 2. 호스트에서 먼저 DLL을 열어 SetWindowsHookExW에 넘길 함수 주소를 구한다.
	dllHandle, err := windows.LoadLibrary(dllPath)
	if err != nil {
		hookFailedWindows[mainWindow] = struct{}{}
		return false, false
	}
	procAddr, err := windows.GetProcAddress(dllHandle, "CallWndProcHook")
	if err != nil {
		windows.FreeLibrary(dllHandle)
		hookFailedWindows[mainWindow] = struct{}{}
		return false, false
	}

	// 3. 대상 DLL은 자신의 PID로 같은 매핑을 연다. 첫 CMD_SYNC 전에 내용을 채운다.
	mapName, err := syscall.UTF16PtrFromString(fmt.Sprintf("Local\\KakaoTalkAdBlock_HookV1_%d", targetPID))
	if err != nil {
		windows.FreeLibrary(dllHandle)
		return false, false
	}
	mapping, err := windows.CreateFileMapping(
		windows.InvalidHandle,
		nil,
		windows.PAGE_READWRITE,
		0,
		uint32(unsafe.Sizeof(sharedHookState{})),
		mapName,
	)
	if err != nil {
		windows.FreeLibrary(dllHandle)
		hookFailedWindows[mainWindow] = struct{}{}
		return false, false
	}
	viewAddr, err := windows.MapViewOfFile(mapping, windows.FILE_MAP_WRITE, 0, 0, unsafe.Sizeof(sharedHookState{}))
	if err != nil {
		windows.CloseHandle(mapping)
		windows.FreeLibrary(dllHandle)
		hookFailedWindows[mainWindow] = struct{}{}
		return false, false
	}
	// MapViewOfFile이 반환한 주소는 Go 힙 밖에 있다. go vet이 경고하는
	// unsafe.Pointer(viewAddr) 변환을 피하려고 같은 폭의 포인터 변수에 주소 비트를 쓴다.
	// 수명은 Windows가 관리하므로 UnmapViewOfFile 이후에는 view를 역참조하면 안 된다.
	var view *sharedHookState
	*(*uintptr)(unsafe.Pointer(&view)) = viewAddr
	st := buildHookState(mainWindow, adWindow, clip, true)
	*view = st

	// 4. 대상 스레드의 WH_CALLWNDPROC가 첫 CMD_SYNC 전달 직전에 subclass를 설치한다.
	hhook, _, _ := procSetWindowsHookExW.Call(
		whCallWndProc,
		procAddr,
		uintptr(dllHandle),
		uintptr(tid),
	)
	if hhook == 0 {
		windows.UnmapViewOfFile(viewAddr)
		windows.CloseHandle(mapping)
		windows.FreeLibrary(dllHandle)
		hookFailedWindows[mainWindow] = struct{}{}
		return false, false
	}

	// 5. 첫 CMD_SYNC에서 DLL이 원래 프레임의 보이지 않는 여백을 측정한다.
	// Go 대체 경로가 바꾼 스타일과 region을 먼저 복원해야 좌우 경계가 어긋나지 않는다.
	if clip.fallbackActive {
		clip.restoreFallbackFrame(mainWindow)
		winapi.SetWindowRgn(mainWindow, 0, true)
		winapi.RefreshWindowFrame(mainWindow)
	}

	// 6. 같은 메시지에 대한 subclass의 응답을 확인한 뒤에만 연결을 기록한다.
	res, ok := sendHookCtrl(mainWindow, hookCmdSync)
	if !ok || (res != 1 && res != 2) {
		st.Flags = hookFlagDetaching
		*view = st
		_, _ = sendHookCtrl(mainWindow, hookCmdDetach)
		procUnhookWindowsHook.Call(hhook)
		windows.UnmapViewOfFile(viewAddr)
		windows.CloseHandle(mapping)
		windows.FreeLibrary(dllHandle)
		hookFailedWindows[mainWindow] = struct{}{}
		return false, false
	}

	hookAttachments[mainWindow] = &hookAttachment{
		targetPID:        targetPID,
		threadID:         tid,
		dllHandle:        dllHandle,
		hhook:            hhook,
		mapping:          mapping,
		view:             view,
		dwmMarginsActive: res == 2,
		lastSynced:       st,
	}
	return true, res == 2
}

// detachInProcessHook은 먼저 공유 메모리에 FLAG_DETACHING을 기록한 뒤 CMD_DETACH의
// 동기 응답을 기다렸다가 UnhookWindowsHookEx를 호출한다. 대상 DLL이 subclass를 제거하고
// 자체 참조를 FreeLibrary로 내리는 동안 훅 참조가 남아 있어야 콜백이 안전하게 반환할 수 있다.
// 시간 초과가 나더라도 대상 DLL은 다음 활성화/위치 변경에서 FLAG_DETACHING을 감지해
// 스스로 원복하고 모듈을 PIN 고정해 크래시를 방지한다. 최초 동기화 실패 경로도 같은 순서를 지킨다.
func detachInProcessHook(mainWindow windows.HWND) {
	delete(hookFailedWindows, mainWindow)
	att, ok := hookAttachments[mainWindow]
	if !ok {
		return
	}
	delete(hookAttachments, mainWindow)

	if att.view != nil {
		st := att.lastSynced
		st.Flags = hookFlagDetaching
		*att.view = st
	}
	if winapi.IsWindow(mainWindow) {
		_, _ = sendHookCtrl(mainWindow, hookCmdDetach)
	}
	if att.hhook != 0 {
		procUnhookWindowsHook.Call(att.hhook)
	}
	if att.view != nil {
		windows.UnmapViewOfFile(uintptr(unsafe.Pointer(att.view)))
	}
	if att.mapping != 0 {
		windows.CloseHandle(att.mapping)
	}
	if att.dllHandle != 0 {
		windows.FreeLibrary(att.dllHandle)
	}
}

func resetHookStateForTest() {
	for hwnd := range hookAttachments {
		detachInProcessHook(hwnd)
	}
	hookFailedWindows = make(map[windows.HWND]struct{})
}
