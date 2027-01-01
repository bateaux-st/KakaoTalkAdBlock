//! 카카오톡 창의 프레임과 입력 영역을 대상 UI 스레드에서 함께 갱신하는 DLL.
//!
//! 이 경로에서 DWMWA_BORDER_MARGINS는 창을 소유한 프로세스 안에서 설정해야 한다.
//! Go의 c-shared DLL은 런타임까지 안전하게 언로드하기 어려워, 창에 붙였다 떼는
//! 코드만 Rust cdylib로 분리한다. 창 탐색, 광고 측정과 하단 스냅은 Go가 맡는다.
//!
//! ```text
//! Go 호스트 -> 대상 PID별 공유 메모리 + 등록 창 메시지
//!           -> SetWindowsHookExW(WH_CALLWNDPROC) 설치 후 CMD_SYNC 전송
//! 대상 UI   -> CallWndProcHook -> SetWindowSubclass -> 같은 CMD_SYNC 처리
//!           +-> DWMWA_BORDER_MARGINS 설정과 CreateRectRgn 적용을 동기 처리
//!           |   (하단 크기 조절 영역 아래의 클릭은 뒤쪽 창으로 통과)
//!           +-> WM_NCHITTEST로 하단 크기 조절, 광고 창의 재표시 억제
//! 종료      +-> CMD_DETACH -> 원상 복구 및 자체 참조 해제 -> Go가 훅 제거
//!           +-> 호스트 비정상 종료 감지 -> 자체 복구 후 지연 언로드
//! ```
//!
//! 한 대상 프로세스에서 메인 창과 광고 창을 담당하는 단일 UI 스레드만
//! `UI` 정적 상태에 접근한다. 외부 Win32 콜백(`DefSubclassProc`, `SetWindowPos`,
//! `SetWindowRgn` 등)은 같은 스레드에서 동기 재진입할 수 있으므로, 외부 호출 동안
//! `&mut UiState` 참조를 유지하지 않고 raw pointer(`ui_ptr()`)로 짧게 읽고 쓴다.
//!
//! DllMain은 loader lock 안에서 최소한의 초기화만 한다. release의 panic은 대상
//! 프로세스까지 종료하므로 콜백에서 panic!이나 unwrap()을 쓰지 않는다.
//! subclass가 살아 있는 동안 DLL 참조를 하나 더 잡는다. 정상적인 CMD_DETACH에서는
//! 호스트 훅이 유지되므로 FreeLibrary를 동기 호출해 깔끔히 언로드하고, 호스트
//! 비정상 종료·CMD_DETACH 시간 초과·WM_NCDESTROY 경로에서는 `GET_MODULE_HANDLE_EX_FLAG_PIN`으로
//! 모듈을 안전하게 고정해 콜백 복귀 전 언매핑 경합을 원천 차단한다.

#![cfg(windows)]
#![allow(non_snake_case, non_camel_case_types, clippy::missing_safety_doc)]

use core::ffi::c_void;
use core::mem::{size_of, zeroed};
use core::ptr::{null, null_mut};
use core::sync::atomic::{AtomicBool, AtomicIsize, AtomicU32, AtomicUsize, Ordering};

type BOOL = i32;
type DWORD = u32;
type UINT = u32;
type LONG = i32;
type HRESULT = i32;
type HWND = isize;
type HMODULE = isize;
type HANDLE = isize;
type HRGN = isize;
type WPARAM = usize;
type LPARAM = isize;
type LRESULT = isize;
type UINT_PTR = usize;
type DWORD_PTR = usize;

const DLL_PROCESS_ATTACH: DWORD = 1;

const MAGIC: u32 = 0x4B54_4142; // 'KTAB'
const VERSION: u32 = 1;
const FLAG_ACTIVE: u32 = 1 << 0;
const FLAG_DETACHING: u32 = 1 << 1;

const CMD_SYNC: WPARAM = 1;
const CMD_DETACH: WPARAM = 2;

const SUBCLASS_ID: UINT_PTR = 0x4B54_4142;

const REFERENCE_DPI: u32 = 144;
const SNAP_REFERENCE_DPI: u32 = 96;
const CORNER_DIAMETER: i32 = 16;
const RESIZE_GRAB_DIP: i32 = 6;
const CORNER_GRAB_DIP: i32 = 16;

const WM_NCDESTROY: UINT = 0x0082;
const WM_NCHITTEST: UINT = 0x0084;
const WM_ACTIVATE: UINT = 0x0006;
const WM_SIZE: UINT = 0x0005;
const WM_SHOWWINDOW: UINT = 0x0018;
const WM_WINDOWPOSCHANGING: UINT = 0x0046;
const WM_WINDOWPOSCHANGED: UINT = 0x0047;
const WM_DPICHANGED: UINT = 0x02E0;

const HTBOTTOM: LRESULT = 15;
const HTBOTTOMLEFT: LRESULT = 16;
const HTBOTTOMRIGHT: LRESULT = 17;

const SWP_NOSIZE: UINT = 0x0001;
const SWP_NOMOVE: UINT = 0x0002;
const SWP_NOZORDER: UINT = 0x0004;
const SWP_NOACTIVATE: UINT = 0x0010;
const SWP_FRAMECHANGED: UINT = 0x0020;
const SWP_SHOWWINDOW: UINT = 0x0040;
const SWP_HIDEWINDOW: UINT = 0x0080;

const SW_SHOWNA: i32 = 8;

const WS_CHILD: isize = 0x4000_0000;
const GWL_STYLE: i32 = -16;

const DWMWA_EXTENDED_FRAME_BOUNDS: DWORD = 9;
const DWMWA_VISIBLE_FRAME_BORDER_THICKNESS: DWORD = 37;
const DWMWA_BORDER_MARGINS: DWORD = 40;

const FILE_MAP_READ: DWORD = 0x0004;
const SYNCHRONIZE: DWORD = 0x0010_0000;
const WAIT_OBJECT_0: DWORD = 0;

const GET_MODULE_HANDLE_EX_FLAG_PIN: DWORD = 0x0000_0001;
const GET_MODULE_HANDLE_EX_FLAG_FROM_ADDRESS: DWORD = 0x0000_0004;

#[repr(C)]
#[derive(Clone, Copy)]
struct RECT {
    left: LONG,
    top: LONG,
    right: LONG,
    bottom: LONG,
}

#[repr(C)]
#[derive(Clone, Copy)]
struct POINT {
    x: LONG,
    y: LONG,
}

#[repr(C)]
struct CWPSTRUCT {
    lparam: LPARAM,
    wparam: WPARAM,
    message: UINT,
    hwnd: HWND,
}

#[repr(C)]
struct WINDOWPOS {
    hwnd: HWND,
    hwnd_insert_after: HWND,
    x: i32,
    y: i32,
    cx: i32,
    cy: i32,
    flags: UINT,
}

#[repr(C)]
#[derive(Clone, Copy)]
struct FRAME_MARGIN {
    left: i16,
    right: i16,
    top: i16,
    bottom: i16,
}

/// Go가 대상 PID별 매핑에 쓰고 DLL이 그대로 읽는 64바이트 C ABI.
/// internal/beta/hook_amd64.go의 sharedHookState와 필드 순서, 폭, 부호,
/// 정렬을 일치시킨다. 호환되지 않는 변경은 양쪽 VERSION도 함께 올린다.
#[repr(C)]
#[derive(Clone, Copy)]
struct SharedHookState {
    magic: u32,         // 'KTAB'으로 이 프로토콜의 매핑인지 확인
    version: u32,       // DLL이 해석할 수 있는 레이아웃 버전
    host_pid: u32,      // 종료를 감시할 Go 프로세스 PID (매핑 이름은 대상 PID 사용)
    source_dpi: u32,    // 광고 측정 시 DPI. 0이면 동기화 시 96으로 대체
    ad_height: i32,     // 측정 당시 광고 높이(px)
    bottom_inset: i32,  // 같은 DPI에서 메인 창 하단과 광고 하단의 차이(px)
    extra_padding: i32, // 추가로 자를 높이(px). 이 값만 144 DPI 기준
    flags: u32,         // bit 0 ACTIVE, bit 1 DETACHING. 해제 요청이 우선하며 나머지는 예약
    main_hwnd: u64,     // CMD_SYNC 수신 창과 대조할 메인 HWND
    ad_hwnd: u64,       // 숨길 광고 HWND. 0이면 대상 없음
    reserved0: u64,     // 확장용 첫 8바이트. Go가 0으로 초기화
    reserved1: u64,     // 확장용 마지막 8바이트. Go가 0으로 초기화
}

type SUBCLASSPROC = unsafe extern "system" fn(
    hwnd: HWND,
    msg: UINT,
    wparam: WPARAM,
    lparam: LPARAM,
    uid_subclass: UINT_PTR,
    dw_ref_data: DWORD_PTR,
) -> LRESULT;

#[link(name = "kernel32")]
extern "system" {
    fn DisableThreadLibraryCalls(hmodule: HMODULE) -> BOOL;
    fn GetCurrentProcessId() -> DWORD;
    fn GetCurrentThreadId() -> DWORD;
    fn OpenFileMappingW(desired_access: DWORD, inherit: BOOL, name: *const u16) -> HANDLE;
    fn MapViewOfFile(
        mapping: HANDLE,
        desired_access: DWORD,
        offset_high: DWORD,
        offset_low: DWORD,
        bytes: usize,
    ) -> *const c_void;
    fn UnmapViewOfFile(base: *const c_void) -> BOOL;
    fn CloseHandle(handle: HANDLE) -> BOOL;
    fn OpenProcess(desired_access: DWORD, inherit: BOOL, pid: DWORD) -> HANDLE;
    fn WaitForSingleObject(handle: HANDLE, ms: DWORD) -> DWORD;
    fn GetModuleHandleExW(flags: DWORD, module_name: *const u16, module: *mut HMODULE) -> BOOL;
    fn FreeLibrary(module: HMODULE) -> BOOL;
}

#[link(name = "user32")]
extern "system" {
    fn CallNextHookEx(hhk: isize, code: i32, wparam: WPARAM, lparam: LPARAM) -> LRESULT;
    fn RegisterWindowMessageW(name: *const u16) -> UINT;
    fn GetWindowRect(hwnd: HWND, rect: *mut RECT) -> BOOL;
    fn GetWindowThreadProcessId(hwnd: HWND, pid: *mut DWORD) -> DWORD;
    fn GetWindowLongPtrW(hwnd: HWND, index: i32) -> isize;
    fn GetParent(hwnd: HWND) -> HWND;
    fn IsWindow(hwnd: HWND) -> BOOL;
    fn IsZoomed(hwnd: HWND) -> BOOL;
    fn SetWindowPos(
        hwnd: HWND,
        insert_after: HWND,
        x: i32,
        y: i32,
        cx: i32,
        cy: i32,
        flags: UINT,
    ) -> BOOL;
    fn ShowWindow(hwnd: HWND, cmd: i32) -> BOOL;
    fn SetWindowRgn(hwnd: HWND, hrgn: HRGN, redraw: BOOL) -> i32;
    fn ScreenToClient(hwnd: HWND, pt: *mut POINT) -> BOOL;
    fn GetDpiForWindow(hwnd: HWND) -> UINT;
    fn SetThreadDpiAwarenessContext(ctx: isize) -> isize;
}

/// GetWindowRect는 호출 스레드의 DPI 설정에 따라 좌표를 가상화하지만
/// DWMWA_EXTENDED_FRAME_BOUNDS는 물리 픽셀을 반환한다. 둘의 차이를 구할 때는
/// 잠시 Per-Monitor V2로 맞추고, 조기 반환해도 Drop에서 원래 컨텍스트로 복원한다.
struct DpiGuard(isize);

impl DpiGuard {
    unsafe fn enter() -> Self {
        // DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 = (DPI_AWARENESS_CONTEXT)-4
        Self(SetThreadDpiAwarenessContext(-4))
    }
}

impl Drop for DpiGuard {
    fn drop(&mut self) {
        if self.0 != 0 {
            // SAFETY: enter가 같은 스레드에서 받은 이전 DPI 컨텍스트로 되돌린다.
            unsafe {
                SetThreadDpiAwarenessContext(self.0);
            }
        }
    }
}

#[link(name = "gdi32")]
extern "system" {
    fn CreateRectRgn(x1: i32, y1: i32, x2: i32, y2: i32) -> HRGN;
    fn CreateRoundRectRgn(x1: i32, y1: i32, x2: i32, y2: i32, w: i32, h: i32) -> HRGN;
    fn DeleteObject(obj: HRGN) -> BOOL;
}

#[link(name = "dwmapi")]
extern "system" {
    fn DwmSetWindowAttribute(
        hwnd: HWND,
        attr: DWORD,
        value: *const c_void,
        size: DWORD,
    ) -> HRESULT;
    fn DwmGetWindowAttribute(hwnd: HWND, attr: DWORD, value: *mut c_void, size: DWORD) -> HRESULT;
}

#[link(name = "comctl32")]
extern "system" {
    fn SetWindowSubclass(
        hwnd: HWND,
        pfn: SUBCLASSPROC,
        uid: UINT_PTR,
        ref_data: DWORD_PTR,
    ) -> BOOL;
    fn RemoveWindowSubclass(hwnd: HWND, pfn: SUBCLASSPROC, uid: UINT_PTR) -> BOOL;
    fn DefSubclassProc(hwnd: HWND, msg: UINT, wparam: WPARAM, lparam: LPARAM) -> LRESULT;
}

// 대상 프로세스당 하나만 둔다. 창마다 독립적인 Go 측 hookAttachment와 범위가 다르다.
struct UiState {
    // 읽기 전용 매핑과 그 안의 view. host_handle은 호스트 종료를 대기 없이 확인할 때 쓴다.
    mapping: HANDLE,
    view: *const SharedHookState,
    host_handle: HANDLE,
    host_pid: u32,
    // HWND를 알아도 subclass 설치가 실패하거나 광고 창이 교체될 수 있어 별도로 추적한다.
    main_hwnd: HWND,
    ad_hwnd: HWND,
    main_subclassed: bool,
    ad_subclassed: bool,
    // 0은 미시도, 1은 설정 성공, -1은 실패 후 detach까지 region만 사용하는 상태다.
    dwm_margins_supported: i8,
    // 원래 프레임의 보이지 않는 여백과 측정 DPI. 하단은 광고를 자를 높이로 대체한다.
    frame_insets_measured: bool,
    inset_left: i32,
    inset_right: i32,
    inset_top: i32,
    inset_dpi: u32,
    // Go가 준 원본을 보관해야 모니터를 옮길 때마다 반올림 오차가 누적되지 않는다.
    ad_height: i32,
    bottom_inset: i32,
    extra_padding: i32,
    source_dpi: u32,
    // 마지막 적용 시도의 입력값. 크기, 잘린 높이, DPI와 최대화 상태가 같으면 재적용을 생략한다.
    applied_w: i32,
    applied_h: i32,
    applied_crop: i32,
    applied_dpi: u32,
    applied_zoomed: bool,
    has_applied: bool,
    // SetWindowPos/SetWindowRgn이 동기적으로 보낸 메시지에서 클리핑을 재귀 적용하지 않는다.
    reentering: bool,
}

impl UiState {
    const fn new() -> Self {
        Self {
            mapping: 0,
            view: null(),
            host_handle: 0,
            host_pid: 0,
            main_hwnd: 0,
            ad_hwnd: 0,
            main_subclassed: false,
            ad_subclassed: false,
            dwm_margins_supported: 0,
            frame_insets_measured: false,
            inset_left: 0,
            inset_right: 0,
            inset_top: 0,
            inset_dpi: SNAP_REFERENCE_DPI,
            ad_height: 0,
            bottom_inset: 0,
            extra_padding: 6,
            source_dpi: SNAP_REFERENCE_DPI,
            applied_w: 0,
            applied_h: 0,
            applied_crop: 0,
            applied_dpi: 0,
            applied_zoomed: false,
            has_applied: false,
            reentering: false,
        }
    }
}

static DLL_MODULE: AtomicIsize = AtomicIsize::new(0);
static CTRL_MSG: AtomicU32 = AtomicU32::new(0);
static SELF_PINNED: AtomicBool = AtomicBool::new(false);
static UI_THREAD_ID: AtomicU32 = AtomicU32::new(0);
static SHARED_VIEW_PTR: AtomicUsize = AtomicUsize::new(0);
// SAFETY: 모든 접근은 대상 UI 스레드로 제한된다. 재진입 시 가변 참조(&mut)가
// 겹치지 않도록 항상 ui_ptr() raw pointer로 필요한 필드만 짧게 읽고 쓴다.
static mut UI: UiState = UiState::new();

#[inline]
fn ui_ptr() -> *mut UiState {
    core::ptr::addr_of_mut!(UI)
}

#[no_mangle]
pub unsafe extern "system" fn DllMain(
    hmodule: HMODULE,
    reason: DWORD,
    _reserved: *mut c_void,
) -> BOOL {
    if reason == DLL_PROCESS_ATTACH {
        DLL_MODULE.store(hmodule, Ordering::Release);
        DisableThreadLibraryCalls(hmodule);
    }
    1
}

unsafe fn ctrl_message() -> UINT {
    let cached = CTRL_MSG.load(Ordering::Acquire);
    if cached != 0 {
        return cached;
    }
    // "KakaoTalkAdBlock_HookCtrl_v1\0"
    let name: [u16; 29] = [
        b'K' as u16, b'a' as u16, b'k' as u16, b'a' as u16, b'o' as u16, b'T' as u16,
        b'a' as u16, b'l' as u16, b'k' as u16, b'A' as u16, b'd' as u16, b'B' as u16,
        b'l' as u16, b'o' as u16, b'c' as u16, b'k' as u16, b'_' as u16, b'H' as u16,
        b'o' as u16, b'o' as u16, b'k' as u16, b'C' as u16, b't' as u16, b'r' as u16,
        b'l' as u16, b'_' as u16, b'v' as u16, b'1' as u16, 0,
    ];
    // SAFETY: Go와 동일한 이름의 NUL 종료 UTF-16 배열이 호출이 끝날 때까지 유효하다.
    let msg = RegisterWindowMessageW(name.as_ptr());
    if msg != 0 {
        CTRL_MSG.store(msg, Ordering::Release);
    }
    msg
}

fn format_mapping_name(pid: u32, buf: &mut [u16; 64]) {
    let prefix = b"Local\\KakaoTalkAdBlock_HookV1_";
    let mut i = 0;
    while i < prefix.len() {
        buf[i] = prefix[i] as u16;
        i += 1;
    }
    let mut digits = [0u16; 12];
    let mut n = pid;
    let mut d = 0;
    if n == 0 {
        digits[0] = b'0' as u16;
        d = 1;
    } else {
        while n > 0 {
            digits[d] = (b'0' + (n % 10) as u8) as u16;
            n /= 10;
            d += 1;
        }
    }
    while d > 0 {
        d -= 1;
        buf[i] = digits[d];
        i += 1;
    }
    buf[i] = 0;
}

fn scale_dpi(value: i32, from_dpi: u32, to_dpi: u32) -> i32 {
    if value <= 0 || from_dpi == 0 || to_dpi == 0 || from_dpi == to_dpi {
        return value;
    }
    ((value as i64 * to_dpi as i64 + (from_dpi as i64) / 2) / from_dpi as i64) as i32
}

unsafe fn window_dpi(hwnd: HWND) -> u32 {
    let dpi = GetDpiForWindow(hwnd);
    if dpi != 0 {
        dpi
    } else {
        SNAP_REFERENCE_DPI
    }
}

// 호스트가 갑자기 종료되면 훅 참조가 먼저 사라져도 subclass 함수 주소는 창에 남는다.
// 최초 설치 전에만 참조 수를 하나 늘린다. 반복 CMD_SYNC마다 늘리면 해제 시 누수된다.
unsafe fn ensure_self_ref() {
    if !SELF_PINNED.swap(true, Ordering::AcqRel) {
        let mut h: HMODULE = 0;
        // SAFETY: FROM_ADDRESS는 이 DLL 안의 코드 주소를 받으며 UTF-16 문자열로 읽지 않는다.
        let addr = CallWndProcHook as *const () as *const u16;
        if GetModuleHandleExW(GET_MODULE_HANDLE_EX_FLAG_FROM_ADDRESS, addr, &mut h) == 0 {
            SELF_PINNED.store(false, Ordering::Release);
        }
    }
}

unsafe fn release_self_ref(pin_for_safety: bool) {
    if SELF_PINNED.swap(false, Ordering::AcqRel) {
        if !pin_for_safety {
            // 정상적인 CMD_DETACH 응답 전에는 Go가 WH_CALLWNDPROC를 유지한다.
            // 대상 프로세스의 참조가 훅과 자체 참조를 합쳐 2개 이상이므로
            // 여기서 하나를 빼도 콜백이 DLL 코드로 안전하게 복귀하고,
            // 이후 Go가 UnhookWindowsHookEx를 호출할 때 DLL이 깔끔히 언로드된다.
            let h = DLL_MODULE.load(Ordering::Acquire);
            if h != 0 {
                FreeLibrary(h);
            }
        } else {
            // 호스트 강제 종료, CMD_DETACH 시간 초과, WM_NCDESTROY 경로에서는
            // 훅 참조가 이미 사라졌을 수 있다(refcount == 1). Sleep 기반 지연
            // 언로드 대신 PIN으로 모듈을 대상 프로세스 종료까지 안전하게 고정해
            // 콜백 복귀 전 언매핑 경합 가능성을 완전히 제거한다.
            let mut h: HMODULE = 0;
            // SAFETY: FROM_ADDRESS|PIN은 이 DLL 코드 주소로 모듈을 영구 고정한다.
            let addr = CallWndProcHook as *const () as *const u16;
            let _ = GetModuleHandleExW(
                GET_MODULE_HANDLE_EX_FLAG_FROM_ADDRESS | GET_MODULE_HANDLE_EX_FLAG_PIN,
                addr,
                &mut h,
            );
        }
    }
}

unsafe fn open_shared_state() -> Option<SharedHookState> {
    let ui = ui_ptr();
    if (*ui).view.is_null() {
        let mut name = [0u16; 64];
        format_mapping_name(GetCurrentProcessId(), &mut name);
        // SAFETY: 접두사와 PID(최대 10자리), 종료 NUL까지 배열에 들어가며 호출 동안 유효하다.
        let h = OpenFileMappingW(FILE_MAP_READ, 0, name.as_ptr());
        if h == 0 {
            return None;
        }
        let p = MapViewOfFile(h, FILE_MAP_READ, 0, 0, size_of::<SharedHookState>());
        if p.is_null() {
            CloseHandle(h);
            return None;
        }
        (*ui).mapping = h;
        (*ui).view = p as *const SharedHookState;
        SHARED_VIEW_PTR.store(p as usize, Ordering::Release);
    }
    let view = (*ui).view;
    // SAFETY: 매핑 시작 주소는 정렬되어 있고 구조체 전체를 매핑했다. 모든 필드가
    // 정수라 비트 패턴에 제약이 없다. Go는 CMD_SYNC 전에 쓰기를 마쳐야 한다.
    // volatile 자체는 64바이트 전체의 원자적 읽기나 프로세스 간 동기화를 보장하지 않는다.
    let st = core::ptr::read_volatile(view);
    if st.magic != MAGIC || st.version != VERSION {
        return None;
    }
    Some(st)
}

unsafe fn close_shared_state() {
    let ui = ui_ptr();
    let view = (*ui).view;
    if !view.is_null() {
        (*ui).view = null();
        SHARED_VIEW_PTR.store(0, Ordering::Release);
        // SAFETY: MapViewOfFile의 원래 시작 주소를 한 번만 해제하고 즉시 무효화한다.
        UnmapViewOfFile(view as *const c_void);
    }
    let mapping = (*ui).mapping;
    if mapping != 0 {
        (*ui).mapping = 0;
        CloseHandle(mapping);
    }
    let host_handle = (*ui).host_handle;
    if host_handle != 0 {
        (*ui).host_handle = 0;
        CloseHandle(host_handle);
    }
    (*ui).host_pid = 0;
}

unsafe fn refresh_host_handle(host_pid: u32) {
    let ui = ui_ptr();
    if host_pid == 0 || host_pid == (*ui).host_pid {
        return;
    }
    let old = (*ui).host_handle;
    if old != 0 {
        (*ui).host_handle = 0;
        CloseHandle(old);
    }
    (*ui).host_pid = host_pid;
    (*ui).host_handle = OpenProcess(SYNCHRONIZE, 0, host_pid);
}

unsafe fn host_is_dead() -> bool {
    let h = (*ui_ptr()).host_handle;
    if h == 0 {
        return false;
    }
    WaitForSingleObject(h, 0) == WAIT_OBJECT_0
}

// 호스트가 강제 종료됐거나, CMD_DETACH 시간 초과 등으로 공유 메모리에
// FLAG_DETACHING / 비활성 표시가 남겨졌는지 확인한다.
unsafe fn should_self_detach() -> bool {
    if host_is_dead() {
        return true;
    }
    let view = (*ui_ptr()).view;
    if !view.is_null() {
        // SAFETY: open_shared_state에서 매핑된 유효한 64바이트 읽기 전용 뷰다.
        let st = core::ptr::read_volatile(view);
        if st.magic == MAGIC
            && st.version == VERSION
            && ((st.flags & FLAG_DETACHING) != 0 || (st.flags & FLAG_ACTIVE) == 0)
        {
            return true;
        }
    }
    false
}

unsafe fn dwm_border_thickness(hwnd: HWND) -> i32 {
    let mut thickness: i32 = 0;
    // SAFETY: 이 속성의 4바이트 출력 버퍼와 그 크기를 함께 넘긴다.
    let hr = DwmGetWindowAttribute(
        hwnd,
        DWMWA_VISIBLE_FRAME_BORDER_THICKNESS,
        &mut thickness as *mut i32 as *mut c_void,
        size_of::<i32>() as DWORD,
    );
    if hr >= 0 && thickness > 0 {
        thickness
    } else {
        1
    }
}

unsafe fn set_dwm_border_margins_raw(hwnd: HWND, m: FRAME_MARGIN) -> bool {
    // SAFETY: 호출 동안 유효한 repr(C) 구조체 주소와 실제 크기를 전달한다.
    let hr = DwmSetWindowAttribute(
        hwnd,
        DWMWA_BORDER_MARGINS,
        &m as *const FRAME_MARGIN as *const c_void,
        size_of::<FRAME_MARGIN>() as DWORD,
    );
    hr >= 0
}

unsafe fn reset_dwm_border_margins(hwnd: HWND) {
    let zero = FRAME_MARGIN {
        left: 0,
        right: 0,
        top: 0,
        bottom: 0,
    };
    let _ = set_dwm_border_margins_raw(hwnd, zero);
}

fn clamp_margin_i16(v: i32) -> i16 {
    if v <= 1 {
        1
    } else if v >= i16::MAX as i32 {
        i16::MAX
    } else {
        v as i16
    }
}

// Windows 11의 GetWindowRect에는 좌우 약 8px씩 보이지 않는 크기 조절 영역도 포함된다.
// DWMWA_BORDER_MARGINS를 바꾸기 전에 실제 보이는 경계와의 차이를 재 둔다.
// 이 차이를 빼먹으면 새 테두리가 양옆으로 그만큼 넓어 보인다. 고정값은 DPI마다 어긋난다.
unsafe fn measure_frame_insets(hwnd: HWND) {
    let ui = ui_ptr();
    if (*ui).frame_insets_measured {
        return;
    }
    let _dpi = DpiGuard::enter();
    // SAFETY: RECT는 정수 필드만 있어 0 초기화가 가능하다. 각 호출이 성공한 값만 쓴다.
    let mut wr: RECT = zeroed();
    let mut eb: RECT = zeroed();
    if GetWindowRect(hwnd, &mut wr) == 0 {
        return;
    }
    let hr = DwmGetWindowAttribute(
        hwnd,
        DWMWA_EXTENDED_FRAME_BOUNDS,
        &mut eb as *mut RECT as *mut c_void,
        size_of::<RECT>() as DWORD,
    );
    if hr >= 0 {
        (*ui).inset_left = (eb.left - wr.left).max(0);
        (*ui).inset_right = (wr.right - eb.right).max(0);
        (*ui).inset_top = (eb.top - wr.top).max(0);
        (*ui).inset_dpi = window_dpi(hwnd);
        (*ui).frame_insets_measured = true;
    }
}

// Go의 cropHeightAt과 반올림 순서까지 맞춰야 하단 스냅 위치와 실제 경계가 일치한다.
unsafe fn current_crop_height(dpi: u32) -> i32 {
    let ui = ui_ptr();
    let ad_height = (*ui).ad_height;
    let source_dpi = (*ui).source_dpi;
    if ad_height <= 0 || source_dpi == 0 {
        return 0;
    }
    let pad = scale_dpi((*ui).extra_padding, REFERENCE_DPI, source_dpi);
    scale_dpi(ad_height + (*ui).bottom_inset + pad, source_dpi, dpi)
}

// DWM은 보이는 테두리를, window region은 그릴 수 있고 마우스를 받는 범위를 정한다.
// 세 경로 모두 SetWindowRgn 성공 시 HRGN 소유권이 시스템으로 넘어가므로 실패할 때만 삭제한다.
unsafe fn apply_main_clip(hwnd: HWND, force: bool) {
    let ui = ui_ptr();
    if (*ui).reentering || hwnd == 0 || IsWindow(hwnd) == 0 {
        return;
    }
    let _dpi = DpiGuard::enter();
    let mut wr: RECT = zeroed();
    if GetWindowRect(hwnd, &mut wr) == 0 {
        return;
    }
    let w = wr.right - wr.left;
    let h = wr.bottom - wr.top;
    if w < 2 || h < 2 {
        return;
    }
    let dpi = window_dpi(hwnd);
    let crop = current_crop_height(dpi);
    let visible_h = h - crop;
    if crop <= 0 || visible_h <= 1 {
        return;
    }
    let zoomed = IsZoomed(hwnd) != 0;

    let has_applied = (*ui).has_applied;
    let size_changed = !has_applied || (*ui).applied_w != w || (*ui).applied_h != h;
    let crop_or_dpi_changed = !has_applied || (*ui).applied_crop != crop || (*ui).applied_dpi != dpi;
    let zoom_changed = !has_applied || (*ui).applied_zoomed != zoomed;
    if !force && !size_changed && !crop_or_dpi_changed && !zoom_changed {
        return;
    }

    (*ui).reentering = true;

    if zoomed {
        // 1. 최대화 시 DWM은 양수 여백을 거부한다. 기존 여백을 0으로 되돌리고
        // 크기 조절 띠 없이 보이는 높이까지만 직사각형으로 남긴다.
        if (*ui).dwm_margins_supported == 1 && (zoom_changed || force) {
            reset_dwm_border_margins(hwnd);
            SetWindowPos(
                hwnd,
                0,
                0,
                0,
                0,
                0,
                SWP_NOSIZE | SWP_NOMOVE | SWP_NOZORDER | SWP_NOACTIVATE | SWP_FRAMECHANGED,
            );
        }
        let rgn = CreateRectRgn(0, 0, w, visible_h);
        if rgn != 0 && SetWindowRgn(hwnd, rgn, 1) == 0 {
            DeleteObject(rgn);
        }
    } else {
        // 2. 일반 창의 좌우와 위는 원래 경계에, 아래는 잘린 경계에 맞춘다.
        // 창 크기만 바뀌면 여백 값은 같으므로 region만 다시 만든다.
        let dwm_state = (*ui).dwm_margins_supported;
        if dwm_state == 0 || (dwm_state == 1 && (crop_or_dpi_changed || zoom_changed || force)) {
            let border = dwm_border_thickness(hwnd);
            let inset_dpi = (*ui).inset_dpi;
            let left_in = scale_dpi((*ui).inset_left, inset_dpi, dpi);
            let right_in = scale_dpi((*ui).inset_right, inset_dpi, dpi);
            let top_in = scale_dpi((*ui).inset_top, inset_dpi, dpi);
            let m = FRAME_MARGIN {
                left: clamp_margin_i16(left_in + border),
                right: clamp_margin_i16(right_in + border),
                top: clamp_margin_i16(top_in + border),
                bottom: clamp_margin_i16(crop + border),
            };
            if set_dwm_border_margins_raw(hwnd, m) {
                (*ui).dwm_margins_supported = 1;
                SetWindowPos(
                    hwnd,
                    0,
                    0,
                    0,
                    0,
                    0,
                    SWP_NOSIZE | SWP_NOMOVE | SWP_NOZORDER | SWP_NOACTIVATE | SWP_FRAMECHANGED,
                );
            } else {
                (*ui).dwm_margins_supported = -1;
            }
        }

        if (*ui).dwm_margins_supported == 1 {
            // 둥근 테두리와 그림자는 DWM에 맡긴다. visible_h 아래로 grab만큼은
            // WM_NCHITTEST가 도달하게 남기고 그 아래 클릭은 뒤쪽 창으로 통과시킨다.
            let grab = scale_dpi(RESIZE_GRAB_DIP, SNAP_REFERENCE_DPI, dpi);
            let rgn_bottom = (visible_h + grab).min(h);
            let rgn = CreateRectRgn(0, 0, w, rgn_bottom);
            if rgn != 0 && SetWindowRgn(hwnd, rgn, 1) == 0 {
                DeleteObject(rgn);
            }
        } else {
            // 3. 구버전 Windows 등에서 여백 설정이 실패하면 GDI가 둥근 모서리까지 자른다.
            let corner = scale_dpi(CORNER_DIAMETER, REFERENCE_DPI, dpi);
            let rgn = CreateRoundRectRgn(0, 0, w, visible_h, corner, corner);
            if rgn != 0 && SetWindowRgn(hwnd, rgn, 1) == 0 {
                DeleteObject(rgn);
            }
        }
    }

    (*ui).applied_w = w;
    (*ui).applied_h = h;
    (*ui).applied_crop = crop;
    (*ui).applied_dpi = dpi;
    (*ui).applied_zoomed = zoomed;
    (*ui).has_applied = true;
    (*ui).reentering = false;
}

unsafe fn restore_ad_window() {
    let ui = ui_ptr();
    let ad_hwnd = (*ui).ad_hwnd;
    let main_hwnd = (*ui).main_hwnd;
    if ad_hwnd == 0 || main_hwnd == 0 || IsWindow(ad_hwnd) == 0 || IsWindow(main_hwnd) == 0 {
        return;
    }
    let ad_height = (*ui).ad_height;
    let bottom_inset = (*ui).bottom_inset;
    let source_dpi = (*ui).source_dpi;
    let inset_left = (*ui).inset_left;
    let inset_right = (*ui).inset_right;
    let inset_dpi = (*ui).inset_dpi;

    let _dpi = DpiGuard::enter();
    let mut mr: RECT = zeroed();
    if GetWindowRect(main_hwnd, &mut mr) == 0 {
        return;
    }
    let dpi = window_dpi(main_hwnd);
    let h = scale_dpi(ad_height, source_dpi, dpi);
    let inset = scale_dpi(bottom_inset, source_dpi, dpi);
    if h < 1 {
        return;
    }
    let left_in = scale_dpi(inset_left, inset_dpi, dpi);
    let right_in = scale_dpi(inset_right, inset_dpi, dpi);
    let width = ((mr.right - mr.left) - left_in - right_in).max(1);
    let mut pt = POINT {
        x: mr.left + left_in,
        y: mr.bottom - inset - h,
    };
    if (GetWindowLongPtrW(ad_hwnd, GWL_STYLE) & WS_CHILD) != 0 {
        let parent = GetParent(ad_hwnd);
        if parent != 0 {
            ScreenToClient(parent, &mut pt);
        }
    }
    SetWindowPos(
        ad_hwnd,
        0,
        pt.x,
        pt.y,
        width,
        h,
        SWP_NOZORDER | SWP_NOACTIVATE,
    );
    ShowWindow(ad_hwnd, SW_SHOWNA);
}

// 복원 작업도 창 메시지를 발생시킨다. 먼저 subclass를 제거해야 광고를 다시 숨기거나
// region을 덮어쓰지 않는다. 창과 매핑 정리를 마친 뒤 마지막으로 DLL 참조를 처리한다.
unsafe fn detach_all(restore_ad: bool, pin_for_safety: bool) {
    let ui = ui_ptr();
    let main = (*ui).main_hwnd;
    let ad = (*ui).ad_hwnd;
    let dwm_supported = (*ui).dwm_margins_supported;

    if (*ui).ad_subclassed && ad != 0 {
        (*ui).ad_subclassed = false;
        RemoveWindowSubclass(ad, ad_subclass_proc, SUBCLASS_ID);
    }
    if (*ui).main_subclassed && main != 0 {
        (*ui).main_subclassed = false;
        RemoveWindowSubclass(main, main_subclass_proc, SUBCLASS_ID);
    }
    if main != 0 && IsWindow(main) != 0 {
        if dwm_supported == 1 {
            reset_dwm_border_margins(main);
        }
        SetWindowRgn(main, 0, 1);
        SetWindowPos(
            main,
            0,
            0,
            0,
            0,
            0,
            SWP_NOSIZE | SWP_NOMOVE | SWP_NOZORDER | SWP_NOACTIVATE | SWP_FRAMECHANGED,
        );
    }
    if restore_ad {
        restore_ad_window();
    }
    close_shared_state();
    *ui = UiState::new();
    UI_THREAD_ID.store(0, Ordering::Release);
    release_self_ref(pin_for_safety);
}

unsafe fn sync_from_shared(target_hwnd: HWND) -> LRESULT {
    let st = match open_shared_state() {
        Some(s) => s,
        None => return 0,
    };
    if (st.flags & FLAG_DETACHING) != 0 || (st.flags & FLAG_ACTIVE) == 0 {
        detach_all(true, false);
        return 1;
    }
    let main = st.main_hwnd as HWND;
    if main == 0 || main != target_hwnd || IsWindow(main) == 0 {
        return 0;
    }
    let tid = GetCurrentThreadId();
    if GetWindowThreadProcessId(main, null_mut()) != tid {
        return 0;
    }
    UI_THREAD_ID.store(tid, Ordering::Release);
    refresh_host_handle(st.host_pid);

    let ui = ui_ptr();
    if (*ui).main_hwnd != 0 && (*ui).main_hwnd != main {
        detach_all(true, false);
    }

    if !(*ui).main_subclassed {
        measure_frame_insets(main);
        ensure_self_ref();
        if SetWindowSubclass(main, main_subclass_proc, SUBCLASS_ID, 0) == 0 {
            release_self_ref(false);
            return 0;
        }
        (*ui).main_hwnd = main;
        (*ui).main_subclassed = true;
    }

    let new_ad = st.ad_hwnd as HWND;
    if (*ui).ad_hwnd != new_ad {
        let old_ad = (*ui).ad_hwnd;
        if (*ui).ad_subclassed && old_ad != 0 {
            (*ui).ad_subclassed = false;
            RemoveWindowSubclass(old_ad, ad_subclass_proc, SUBCLASS_ID);
        }
        (*ui).ad_hwnd = new_ad;
    }
    // SetWindowSubclass는 다른 스레드의 창에 설치할 수 없다. 그런 광고도 아래에서 한 번은 숨긴다.
    if new_ad != 0 && !(*ui).ad_subclassed && IsWindow(new_ad) != 0 {
        if GetWindowThreadProcessId(new_ad, null_mut()) == tid {
            if SetWindowSubclass(new_ad, ad_subclass_proc, SUBCLASS_ID, 0) != 0 {
                (*ui).ad_subclassed = true;
            }
        }
    }
    if new_ad != 0 && IsWindow(new_ad) != 0 {
        SetWindowPos(
            new_ad,
            0,
            0,
            0,
            0,
            0,
            SWP_NOMOVE | SWP_NOZORDER | SWP_NOACTIVATE | SWP_HIDEWINDOW,
        );
    }

    (*ui).ad_height = st.ad_height;
    (*ui).bottom_inset = st.bottom_inset;
    (*ui).extra_padding = st.extra_padding;
    (*ui).source_dpi = if st.source_dpi != 0 {
        st.source_dpi
    } else {
        SNAP_REFERENCE_DPI
    };

    apply_main_clip(main, true);
    if (*ui).dwm_margins_supported == 1 {
        2
    } else {
        1
    }
}

// 원래 창 하단은 잘려서 마우스가 닿지 않는다. 보이는 하단(wr.bottom - crop)의
// 위아래 grab 범위에서만 기본 판정을 바꾸고, 최대화 시에는 그대로 둔다.
unsafe fn adjust_bottom_nchittest(hwnd: HWND, lparam: LPARAM, default_ht: LRESULT) -> LRESULT {
    let ui = ui_ptr();
    if !(*ui).has_applied || (*ui).applied_zoomed || (*ui).applied_crop <= 0 {
        return default_ht;
    }
    let applied_crop = (*ui).applied_crop;
    let inset_left = (*ui).inset_left;
    let inset_right = (*ui).inset_right;
    let inset_dpi = (*ui).inset_dpi;

    let _dpi = DpiGuard::enter();
    let mut wr: RECT = zeroed();
    if GetWindowRect(hwnd, &mut wr) == 0 {
        return default_ht;
    }
    let dpi = window_dpi(hwnd);
    let visible_bottom = wr.bottom - applied_crop;
    let grab = scale_dpi(RESIZE_GRAB_DIP, SNAP_REFERENCE_DPI, dpi);
    let corner_w = scale_dpi(CORNER_GRAB_DIP, SNAP_REFERENCE_DPI, dpi);
    let left_in = scale_dpi(inset_left, inset_dpi, dpi);
    let right_in = scale_dpi(inset_right, inset_dpi, dpi);

    // WM_NCHITTEST의 lParam은 화면 좌표다. 왼쪽이나 위쪽 모니터의 음수 좌표를
    // 보존하려면 하위 16비트(x)와 상위 16비트(y)를 각각 부호 확장해야 한다.
    let x = (lparam as i16) as i32;
    let y = ((lparam >> 16) as i16) as i32;

    if y >= visible_bottom - grab && y <= visible_bottom + grab {
        // 보이는 좌우 끝부터 HTBOTTOMLEFT/HTBOTTOMRIGHT를 먼저 판정하고 중앙은 HTBOTTOM으로 둔다.
        let vis_left = wr.left + left_in;
        let vis_right = wr.right - right_in;
        if x >= vis_left - grab && x <= vis_left + corner_w {
            return HTBOTTOMLEFT;
        }
        if x >= vis_right - corner_w && x <= vis_right + grab {
            return HTBOTTOMRIGHT;
        }
        if x >= vis_left && x <= vis_right {
            return HTBOTTOM;
        }
    }
    default_ht
}

// 첫 CMD_SYNC부터 이 함수가 창 프로시저의 결과를 Go의 SendMessageTimeoutW에 돌려준다.
// 활성 동기화가 성공하면 DWM 여백 지원 상태가 1일 때 2를, 그 외에는 1을 반환한다.
// 0은 실패다. 최대화 중에는 지원 상태가 1이어도 실제 여백은 0일 수 있다.
// 일반 메시지는 원래 창이 배치를 마친 뒤 새 크기와 기본 hit test 결과를 기준으로 보정한다.
unsafe extern "system" fn main_subclass_proc(
    hwnd: HWND,
    msg: UINT,
    wparam: WPARAM,
    lparam: LPARAM,
    _uid: UINT_PTR,
    _ref_data: DWORD_PTR,
) -> LRESULT {
    let ctrl = ctrl_message();
    if ctrl != 0 && msg == ctrl {
        return match wparam {
            CMD_SYNC => sync_from_shared(hwnd),
            CMD_DETACH => {
                detach_all(true, false);
                1
            }
            _ => 0,
        };
    }

    if msg == WM_NCDESTROY {
        let res = DefSubclassProc(hwnd, msg, wparam, lparam);
        detach_all(false, true);
        return res;
    }

    // 호스트 강제 종료나 CMD_DETACH 시간 초과 시 다음 활성화·위치 변경 때 스스로 복원한다.
    if (msg == WM_ACTIVATE || msg == WM_WINDOWPOSCHANGED) && should_self_detach() {
        let res = DefSubclassProc(hwnd, msg, wparam, lparam);
        detach_all(true, true);
        return res;
    }

    let res = DefSubclassProc(hwnd, msg, wparam, lparam);

    match msg {
        WM_WINDOWPOSCHANGED | WM_SIZE | WM_DPICHANGED => {
            apply_main_clip(hwnd, false);
        }
        WM_NCHITTEST => {
            return adjust_bottom_nchittest(hwnd, lparam, res);
        }
        _ => {}
    }
    res
}

// 광고 창은 제어 메시지에 응답하지 않는다. 호스트가 살아 있는 동안 재배치 요청을
// 표시 전에 수정해 광고가 다시 나타나는 것을 억제하고, 창이 사라지면 추적을 끝낸다.
unsafe extern "system" fn ad_subclass_proc(
    hwnd: HWND,
    msg: UINT,
    wparam: WPARAM,
    lparam: LPARAM,
    _uid: UINT_PTR,
    _ref_data: DWORD_PTR,
) -> LRESULT {
    if msg == WM_NCDESTROY {
        let res = DefSubclassProc(hwnd, msg, wparam, lparam);
        let ui = ui_ptr();
        if (*ui).ad_hwnd == hwnd {
            (*ui).ad_subclassed = false;
            (*ui).ad_hwnd = 0;
            RemoveWindowSubclass(hwnd, ad_subclass_proc, SUBCLASS_ID);
        }
        return res;
    }

    if msg == WM_WINDOWPOSCHANGING && lparam != 0 && !should_self_detach() {
        // SAFETY: 이 메시지에서 lParam은 처리 중 수정 가능한 WINDOWPOS 주소다.
        // 다음 프로시저로 넘기기 전에 수정을 끝내고 주소를 보관하지 않는다.
        let wp = &mut *(lparam as *mut WINDOWPOS);
        wp.flags &= !SWP_SHOWWINDOW;
        wp.flags |= SWP_HIDEWINDOW;
        wp.cx = 0;
        wp.cy = 0;
    } else if msg == WM_SHOWWINDOW && wparam != 0 && !should_self_detach() {
        return 0;
    }

    DefSubclassProc(hwnd, msg, wparam, lparam)
}

// WH_CALLWNDPROC는 창 프로시저가 메시지를 받기 직전에 실행된다. 첫 CMD_SYNC에서
// subclass만 설치하면 같은 메시지가 곧바로 main_subclass_proc에 도착한다.
// 훅은 CallNextHookEx로 체인을 잇고, 실제 응답(1 또는 2)은 subclass가 반환한다.
#[no_mangle]
pub unsafe extern "system" fn CallWndProcHook(
    code: i32,
    wparam: WPARAM,
    lparam: LPARAM,
) -> LRESULT {
    if code >= 0 && lparam != 0 {
        // SAFETY: WH_CALLWNDPROC가 콜백 동안 제공한 CWPSTRUCT를 읽기 전용으로 빌린다.
        let cwp = &*(lparam as *const CWPSTRUCT);
        let ctrl = ctrl_message();
        if ctrl != 0 && cwp.message == ctrl {
            let ui = ui_ptr();
            if cwp.wparam == CMD_SYNC && !(*ui).main_subclassed {
                if let Some(st) = open_shared_state() {
                    if (st.flags & FLAG_ACTIVE) != 0
                        && (st.flags & FLAG_DETACHING) == 0
                        && st.main_hwnd as HWND == cwp.hwnd
                    {
                        measure_frame_insets(cwp.hwnd);
                        ensure_self_ref();
                        if SetWindowSubclass(cwp.hwnd, main_subclass_proc, SUBCLASS_ID, 0) != 0 {
                            (*ui).main_hwnd = cwp.hwnd;
                            (*ui).main_subclassed = true;
                        } else {
                            release_self_ref(false);
                        }
                    }
                }
            }
        }
    }
    CallNextHookEx(0, code, wparam, lparam)
}
