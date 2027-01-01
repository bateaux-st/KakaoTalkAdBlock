//go:build !windows || !amd64

package beta

// Windows/amd64 전용 브리지와 같은 호출 형태를 유지한다. 이 빌드에서는
// ktab_hook.dll을 찾거나 64바이트 공유 메모리를 만들지 않는다. 연결 실패를
// 반환해 Go 대체 경로를 사용하며, 해제할 훅이나 매핑도 없다.

import "golang.org/x/sys/windows"

func trySyncInProcessHook(_, _ windows.HWND, _ *windowClip) (bool, bool) {
	return false, false
}

func detachInProcessHook(_ windows.HWND) {}

func resetHookStateForTest() {}
