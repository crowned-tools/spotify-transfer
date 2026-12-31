//go:build windows

// Windows: a native Win32 window with two embedded WebView2 views (the app's interface and Spotify's sign-in),
// plus a tray icon while a copy carries on with the window closed.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

func init() { runtime.LockOSThread() }

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	gdi32    = syscall.NewLazyDLL("gdi32.dll")
	ole32    = syscall.NewLazyDLL("ole32.dll")
	dwmapi   = syscall.NewLazyDLL("dwmapi.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")
	crypt32  = syscall.NewLazyDLL("crypt32.dll")

	pRegisterClassExW = user32.NewProc("RegisterClassExW")
	pCreateWindowExW  = user32.NewProc("CreateWindowExW")
	pDefWindowProcW   = user32.NewProc("DefWindowProcW")
	pGetMessageW      = user32.NewProc("GetMessageW")
	pTranslateMessage = user32.NewProc("TranslateMessage")
	pDispatchMessageW = user32.NewProc("DispatchMessageW")
	pPostMessageW     = user32.NewProc("PostMessageW")
	pPostQuitMessage  = user32.NewProc("PostQuitMessage")
	pShowWindow       = user32.NewProc("ShowWindow")
	pUpdateWindow     = user32.NewProc("UpdateWindow")
	pDestroyWindow    = user32.NewProc("DestroyWindow")
	pGetClientRect    = user32.NewProc("GetClientRect")
	pSetForegroundWnd = user32.NewProc("SetForegroundWindow")
	pLoadCursorW      = user32.NewProc("LoadCursorW")
	pLoadImageW       = user32.NewProc("LoadImageW")
	pGetSystemMetrics = user32.NewProc("GetSystemMetrics")
	pMessageBoxW      = user32.NewProc("MessageBoxW")
	pIsIconic         = user32.NewProc("IsIconic")
	pSetWindowPos     = user32.NewProc("SetWindowPos")
	pCreatePopupMenu  = user32.NewProc("CreatePopupMenu")
	pDestroyMenu      = user32.NewProc("DestroyMenu")
	pAppendMenuW      = user32.NewProc("AppendMenuW")
	pTrackPopupMenu   = user32.NewProc("TrackPopupMenu")
	pGetCursorPos     = user32.NewProc("GetCursorPos")
	pRegisterWindowMs = user32.NewProc("RegisterWindowMessageW")
	pGetDpiForWindow  = user32.NewProc("GetDpiForWindow")
	pGetDpiForSystem  = user32.NewProc("GetDpiForSystem")
	pSetDpiAwareCtx   = user32.NewProc("SetProcessDpiAwarenessContext")
	pSetProcessDPIAwr = user32.NewProc("SetProcessDPIAware")
	pLocalFree        = kernel32.NewProc("LocalFree")
	pSetThreadExec    = kernel32.NewProc("SetThreadExecutionState")
	pCryptProtect     = crypt32.NewProc("CryptProtectData")
	pCryptUnprotect   = crypt32.NewProc("CryptUnprotectData")
	pGetModuleHandleW = kernel32.NewProc("GetModuleHandleW")
	pCreateSolidBrush = gdi32.NewProc("CreateSolidBrush")
	pCoInitializeEx   = ole32.NewProc("CoInitializeEx")
	pDwmSetWindowAttr = dwmapi.NewProc("DwmSetWindowAttribute")
	pShellNotifyIconW = shell32.NewProc("Shell_NotifyIconW")
)

const (
	wmDestroy       = 0x0002
	wmSize          = 0x0005
	wmClose         = 0x0010
	wmGetMinMaxInfo = 0x0024
	wmCommand       = 0x0111
	wmLButtonUp     = 0x0202
	wmRButtonUp     = 0x0205
	wmBalloonClick  = 0x0405
	wmDpiChanged    = 0x02E0
	wmRunQueue      = 0x8001
	wmTray          = 0x8002

	idOpen, idQuit = 1001, 1003

	bgColorRef = 0x00141110 // #101114 as BGR
	barHeight  = 76

	envCreateController = 3
	ctlPutIsVisible     = 4
	ctlPutBounds        = 6
	ctlClose            = 24
	ctlGetCoreWebView   = 25
	wvGetSettings       = 3
	wvNavigate          = 5
	wvAddNavStarting    = 7
	wvCallDevTools      = 36
	navArgsGetUri       = 3
	navArgsPutCancel    = 8
	wvExecuteScript     = 29
	wvAddNewWindowReq   = 44
	setPutStatusBar     = 10
	setPutZoomControl   = 18
	nwArgsGetUri        = 3
	nwArgsPutHandled    = 6
)

type wndClassEx struct {
	Size       uint32
	Style      uint32
	WndProc    uintptr
	ClsExtra   int32
	WndExtra   int32
	Instance   uintptr
	Icon       uintptr
	Cursor     uintptr
	Background uintptr
	MenuName   *uint16
	ClassName  *uint16
	IconSm     uintptr
}

type msgT struct {
	Hwnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	PtX     int32
	PtY     int32
	Private uint32
}

type rectT struct{ Left, Top, Right, Bottom int32 }
type pointT struct{ X, Y int32 }

func u16(s string) *uint16 { p, _ := syscall.UTF16PtrFromString(s); return p }

func wstr(p uintptr) string {
	if p == 0 {
		return ""
	}
	var s []uint16
	for i := uintptr(0); ; i += 2 {
		c := *(*uint16)(unsafe.Pointer(p + i))
		if c == 0 {
			break
		}
		s = append(s, c)
	}
	return syscall.UTF16ToString(s)
}

func msgBox(hwnd uintptr, text, title string, flags uintptr) uintptr {
	r, _, _ := pMessageBoxW.Call(hwnd, uintptr(unsafe.Pointer(u16(text))), uintptr(unsafe.Pointer(u16(title))), flags)
	return r
}

type guid struct {
	A    uint32
	B, C uint16
	D    [8]byte
}

type notifyIconData struct {
	Size        uint32
	Hwnd        uintptr
	ID          uint32
	Flags       uint32
	Callback    uint32
	Icon        uintptr
	Tip         [128]uint16
	State       uint32
	StateMask   uint32
	Info        [256]uint16
	Version     uint32
	InfoTitle   [64]uint16
	InfoFlags   uint32
	GUID        guid
	BalloonIcon uintptr
}

func openExternal(u string) { _ = exec.Command("rundll32", "url.dll,FileProtocolHandler", u).Start() }

//go:uintptrescapes
func comCall(obj uintptr, idx int, args ...uintptr) uintptr {
	vtbl := *(*uintptr)(unsafe.Pointer(obj))
	fn := *(*uintptr)(unsafe.Pointer(vtbl + uintptr(idx)*unsafe.Sizeof(uintptr(0))))
	r, _, _ := syscall.SyscallN(fn, append([]uintptr{obj}, args...)...)
	return r
}

// Every WebView2 completion/event handler has the shape IUnknown + Invoke(a, b).
type handlerVtbl struct{ QueryInterface, AddRef, Release, Invoke uintptr }
type comHandler struct {
	vtbl *handlerVtbl
	_    uintptr
}

var (
	hmu      sync.Mutex
	handlers = map[uintptr]func(a, b uintptr) uintptr{}
	keep     []*comHandler
	hvtbl    = &handlerVtbl{
		QueryInterface: syscall.NewCallback(func(this, riid, out uintptr) uintptr {
			*(*uintptr)(unsafe.Pointer(out)) = this
			return 0
		}),
		AddRef:  syscall.NewCallback(func(this uintptr) uintptr { return 1 }),
		Release: syscall.NewCallback(func(this uintptr) uintptr { return 1 }),
		Invoke: syscall.NewCallback(func(this, a, b uintptr) uintptr {
			hmu.Lock()
			f := handlers[this]
			hmu.Unlock()
			if f != nil {
				return f(a, b)
			}
			return 0
		}),
	}
)

func newHandler(f func(a, b uintptr) uintptr) *comHandler {
	h := &comHandler{vtbl: hvtbl}
	hmu.Lock()
	handlers[uintptr(unsafe.Pointer(h))] = f
	keep = append(keep, h) // never collected: WebView2 may hold the pointer
	hmu.Unlock()
	return h
}

func dropHandler(h *comHandler) {
	hmu.Lock()
	delete(handlers, uintptr(unsafe.Pointer(h)))
	hmu.Unlock()
}

func versionLess(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) && i < len(pb); i++ {
		x, _ := strconv.Atoi(pa[i])
		y, _ := strconv.Atoi(pb[i])
		if x != y {
			return x < y
		}
	}
	return len(pa) < len(pb)
}

func findWebView2DLL() []string {
	var roots []string
	for _, env := range []string{"ProgramFiles(x86)", "ProgramFiles", "LocalAppData"} {
		if base := os.Getenv(env); base != "" {
			roots = append(roots, filepath.Join(base, `Microsoft\EdgeWebView\Application`))
		}
	}
	for _, env := range []string{"ProgramFiles(x86)", "ProgramFiles"} { // last resort: Edge's own copy
		if base := os.Getenv(env); base != "" {
			roots = append(roots, filepath.Join(base, `Microsoft\Edge\Application`))
		}
	}
	var out []string
	for _, root := range roots {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		var vers []string
		for _, e := range entries {
			if e.IsDir() && len(e.Name()) > 0 && e.Name()[0] >= '0' && e.Name()[0] <= '9' {
				vers = append(vers, e.Name())
			}
		}
		sort.Slice(vers, func(i, j int) bool { return versionLess(vers[j], vers[i]) }) // newest first
		for _, v := range vers {
			p := filepath.Join(root, v, `EBWebView\x64\EmbeddedBrowserWebView.dll`)
			if _, err := os.Stat(p); err == nil {
				out = append(out, p)
			}
		}
	}
	return out
}

// ------------------------------------------------------------------ the window

type winHost struct {
	hwnd, icon, trayIcon uintptr
	uiCtl, uiWv          uintptr
	ogCtl, ogWv          uintptr
	browserMode, hidden  bool // UI thread only
	taskbarMsg           uintptr
	queue                chan func()
	ready                chan struct{}
	pageURL              string
}

var app *winHost

func (w *winHost) uiDo(f func()) {
	w.queue <- f
	pPostMessageW.Call(w.hwnd, wmRunQueue, 0, 0)
}

func (w *winHost) Navigate(u string) {
	<-w.ready
	w.uiDo(func() { comCall(w.ogWv, wvNavigate, uintptr(unsafe.Pointer(u16(u)))) })
}

func (w *winHost) Eval(js string) (string, error) {
	<-w.ready
	type res struct {
		s   string
		err error
	}
	ch := make(chan res, 2)
	w.uiDo(func() {
		var hd *comHandler
		hd = newHandler(func(hr, p uintptr) uintptr {
			dropHandler(hd)
			if hr != 0 {
				ch <- res{"", fmt.Errorf("script error 0x%x", uint32(hr))}
				return 0
			}
			var s string
			if json.Unmarshal([]byte(wstr(p)), &s) != nil {
				ch <- res{"", errors.New("the page didn't answer")}
				return 0
			}
			ch <- res{s, nil}
			return 0
		})
		if r := comCall(w.ogWv, wvExecuteScript, uintptr(unsafe.Pointer(u16(js))), uintptr(unsafe.Pointer(hd))); r != 0 {
			dropHandler(hd)
			ch <- res{"", fmt.Errorf("ExecuteScript failed 0x%x", uint32(r))}
		}
	})
	select {
	case r := <-ch:
		return r.s, r.err
	case <-time.After(10 * time.Second):
		return "", errors.New("the page didn't answer")
	}
}

func (w *winHost) Layout(browserMode bool) {
	w.uiDo(func() { w.browserMode = browserMode; w.layout() })
}

func (w *winHost) show() {
	if r, _, _ := pIsIconic.Call(w.hwnd); r != 0 {
		pShowWindow.Call(w.hwnd, 9)
	} else {
		pShowWindow.Call(w.hwnd, 5)
	}
	pSetForegroundWnd.Call(w.hwnd)
	if w.hidden {
		w.hidden = false
		w.tray(2, "", "")
	}
	w.layout()
}

// ClearCookies signs the embedded pages out, so each account gets a clean sign-in
func (w *winHost) ClearCookies() {
	<-w.ready
	done := make(chan struct{}, 1)
	w.uiDo(func() {
		var hd *comHandler
		hd = newHandler(func(_, _ uintptr) uintptr { dropHandler(hd); done <- struct{}{}; return 0 })
		if r := comCall(w.ogWv, wvCallDevTools, uintptr(unsafe.Pointer(u16("Network.clearBrowserCookies"))), uintptr(unsafe.Pointer(u16("{}"))), uintptr(unsafe.Pointer(hd))); r != 0 {
			dropHandler(hd)
			done <- struct{}{}
		}
	})
	select {
	case <-done:
	case <-time.After(4 * time.Second):
	}
}

func (w *winHost) Awake(on bool) {
	f := uintptr(0x80000000) // ES_CONTINUOUS
	if on {
		f |= 1 // ES_SYSTEM_REQUIRED
	}
	w.uiDo(func() { pSetThreadExec.Call(f) })
}

// sign-ins are stored encrypted to this Windows user
type dataBlob struct {
	N uint32
	P *byte
}

func crypt(proc *syscall.LazyProc, in []byte) ([]byte, error) {
	if len(in) == 0 {
		return nil, errors.New("empty")
	}
	a, out := dataBlob{uint32(len(in)), &in[0]}, dataBlob{}
	if r, _, err := proc.Call(uintptr(unsafe.Pointer(&a)), 0, 0, 0, 0, 1, uintptr(unsafe.Pointer(&out))); r == 0 {
		return nil, err
	}
	defer pLocalFree.Call(uintptr(unsafe.Pointer(out.P)))
	return append([]byte(nil), unsafe.Slice(out.P, out.N)...), nil
}

func seal(b []byte) ([]byte, error)   { return crypt(pCryptProtect, b) }
func unseal(b []byte) ([]byte, error) { return crypt(pCryptUnprotect, b) }

func (w *winHost) Show() { w.uiDo(w.show) }
func (w *winHost) Quit() { w.uiDo(func() { pDestroyWindow.Call(w.hwnd) }) }
func (w *winHost) Notify(title, text string) {
	w.uiDo(func() {
		if w.hidden {
			w.tray(1, title, text)
		}
	})
}

func (w *winHost) dpi() int32 {
	if pGetDpiForWindow.Find() == nil {
		if d, _, _ := pGetDpiForWindow.Call(w.hwnd); d != 0 {
			return int32(d)
		}
	}
	return 96
}

func (w *winHost) layout() {
	var rc rectT
	pGetClientRect.Call(w.hwnd, uintptr(unsafe.Pointer(&rc)))
	if rc.Right == 0 || rc.Bottom == 0 { // minimised
		return
	}
	ui, og := rc, rc
	og.Top = barHeight * w.dpi() / 96
	if w.browserMode {
		ui.Bottom = og.Top
	}
	if w.uiCtl != 0 {
		comCall(w.uiCtl, ctlPutBounds, uintptr(unsafe.Pointer(&ui)))
	}
	if w.ogCtl != 0 {
		comCall(w.ogCtl, ctlPutBounds, uintptr(unsafe.Pointer(&og)))
		vis := uintptr(0)
		if w.browserMode {
			vis = 1
		}
		comCall(w.ogCtl, ctlPutIsVisible, vis)
	}
}

func copy16(dst []uint16, s string) {
	src, _ := syscall.UTF16FromString(s)
	if n := copy(dst, src); n == len(dst) {
		dst[n-1] = 0
	}
}

// tray: op 0 adds the icon, 1 updates it (with a balloon if title is set), 2 removes it
func (w *winHost) tray(op uintptr, title, text string) {
	d := notifyIconData{Hwnd: w.hwnd, ID: 1, Flags: 0x1 | 0x2 | 0x4, Callback: wmTray, Icon: w.trayIcon}
	d.Size = uint32(unsafe.Sizeof(d))
	copy16(d.Tip[:], appName)
	if title != "" {
		d.Flags |= 0x10
		copy16(d.InfoTitle[:], title)
		copy16(d.Info[:], text)
		d.InfoFlags = 0x4 | 0x20 // our own icon, large
		d.BalloonIcon = w.icon
	}
	pShellNotifyIconW.Call(op, uintptr(unsafe.Pointer(&d)))
}

func (w *winHost) trayMenu() {
	m, _, _ := pCreatePopupMenu.Call()
	add := func(id uintptr, s string) { pAppendMenuW.Call(m, 0, id, uintptr(unsafe.Pointer(u16(s)))) }
	add(idOpen, "Open Spotify Transfer")
	pAppendMenuW.Call(m, 0x800, 0, 0)
	add(idQuit, "Quit")
	var pt pointT
	pGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	pSetForegroundWnd.Call(w.hwnd)
	pTrackPopupMenu.Call(m, 0x2, uintptr(pt.X), uintptr(pt.Y), 0, w.hwnd, 0)
	pPostMessageW.Call(w.hwnd, 0, 0, 0)
	pDestroyMenu.Call(m)
}

func wndProc(hwnd, msg, wp, lp uintptr) uintptr {
	w := app
	if w == nil || w.hwnd == 0 {
		r, _, _ := pDefWindowProcW.Call(hwnd, msg, wp, lp)
		return r
	}
	switch msg {
	case wmRunQueue:
		for {
			select {
			case f := <-w.queue:
				f()
			default:
				return 0
			}
		}
	case wmTray:
		switch lp & 0xffff {
		case wmLButtonUp, wmBalloonClick:
			w.show()
		case wmRButtonUp:
			w.trayMenu()
		}
		return 0
	case wmCommand:
		switch wp & 0xffff {
		case idOpen:
			w.show()
		case idQuit:
			w.Quit()
		}
		return 0
	case wmSize:
		w.layout()
		return 0
	case wmDpiChanged:
		r := (*rectT)(unsafe.Pointer(lp))
		pSetWindowPos.Call(hwnd, 0, uintptr(r.Left), uintptr(r.Top), uintptr(r.Right-r.Left), uintptr(r.Bottom-r.Top), 0x14)
		return 0
	case wmGetMinMaxInfo:
		d := w.dpi()
		(*[5]pointT)(unsafe.Pointer(lp))[3] = pointT{X: 1000 * d / 96, Y: 640 * d / 96}
		return 0
	case wmClose: // a copy in progress carries on from the tray
		mu.Lock()
		run := busy
		mu.Unlock()
		if !run {
			pDestroyWindow.Call(hwnd)
			return 0
		}
		pShowWindow.Call(hwnd, 0)
		w.hidden = true
		w.tray(0, "", "")
		w.tray(1, "Still copying", "Spotify Transfer carries on in the background. Click its icon to open it again.")
		return 0
	case wmDestroy:
		w.tray(2, "", "")
		for _, c := range []uintptr{w.ogCtl, w.uiCtl} {
			if c != 0 {
				comCall(c, ctlClose)
			}
		}
		pPostQuitMessage.Call(0)
		return 0
	}
	if msg == w.taskbarMsg && msg != 0 && w.hidden { // Explorer restarted: put the tray icon back
		w.tray(0, "", "")
		return 0
	}
	r, _, _ := pDefWindowProcW.Call(hwnd, msg, wp, lp)
	return r
}

// ------------------------------------------------------------------ WebView2 setup

func (w *winHost) fatal(msg string) {
	msgBox(w.hwnd, msg, appName, 0x10)
	w.tray(2, "", "")
	os.Exit(1)
}

func (w *winHost) startWebView() {
	dlls := findWebView2DLL()
	if len(dlls) == 0 {
		if msgBox(w.hwnd, appName+" needs the Microsoft WebView2 Runtime (normally built into Windows 10/11).\n\nOpen the download page now?",
			appName, 0x4|0x30) == 6 {
			openExternal("https://developer.microsoft.com/microsoft-edge/webview2/")
		}
		w.tray(2, "", "")
		os.Exit(1)
	}
	dir := filepath.Join(dataDir, "webview")
	_ = os.MkdirAll(dir, 0755)
	type try struct {
		dll string
		rt  uintptr
	}
	var tries []try
	for _, d := range dlls {
		tries = append(tries, try{d, 0}, try{d, 1})
	}
	var next func(i int)
	next = func(i int) {
		if i >= len(tries) {
			w.fatal("Couldn't start the built-in web engine (WebView2).\nTry updating Windows or reinstalling the WebView2 Runtime.")
			return
		}
		fail := func() { w.uiDo(func() { next(i + 1) }) }
		proc := syscall.NewLazyDLL(tries[i].dll).NewProc("CreateWebViewEnvironmentWithOptionsInternal")
		if proc.Find() != nil {
			fail()
			return
		}
		var hd *comHandler
		hd = newHandler(func(hr, env uintptr) uintptr {
			dropHandler(hd)
			if hr != 0 || env == 0 {
				fail()
				return 0
			}
			comCall(env, 1) // AddRef
			w.createView(env, true)
			return 0
		})
		if r, _, _ := proc.Call(1, tries[i].rt, uintptr(unsafe.Pointer(u16(dir))), 0, uintptr(unsafe.Pointer(hd))); r != 0 {
			dropHandler(hd)
			fail()
		}
	}
	next(0)
}

// createView makes the interface view first, then the one for Spotify's pages.
func (w *winHost) createView(env uintptr, isUI bool) {
	var hd *comHandler
	hd = newHandler(func(hr, ctl uintptr) uintptr {
		dropHandler(hd)
		if hr != 0 || ctl == 0 {
			w.fatal(fmt.Sprintf("Couldn't create the web view (0x%x).", uint32(hr)))
			return 0
		}
		comCall(ctl, 1)
		var wv, st uintptr
		comCall(ctl, ctlGetCoreWebView, uintptr(unsafe.Pointer(&wv)))
		comCall(wv, 1)
		comCall(wv, wvGetSettings, uintptr(unsafe.Pointer(&st)))
		if st != 0 {
			comCall(st, setPutStatusBar, 0)
			if isUI {
				comCall(st, setPutZoomControl, 0)
			}
		}
		if isUI {
			w.uiCtl, w.uiWv = ctl, wv
			w.layout()
			comCall(wv, wvNavigate, uintptr(unsafe.Pointer(u16(w.pageURL))))
			w.createView(env, false)
			return 0
		}
		// links that would open a new window stay inside the app
		var tok int64
		comCall(wv, wvAddNewWindowReq, uintptr(unsafe.Pointer(newHandler(func(_, args uintptr) uintptr {
			var uri uintptr
			comCall(args, nwArgsGetUri, uintptr(unsafe.Pointer(&uri)))
			comCall(args, nwArgsPutHandled, 1)
			if uri != 0 {
				comCall(wv, wvNavigate, uri)
			}
			return 0
		}))), uintptr(unsafe.Pointer(&tok)))
		// catch Spotify's answer on its way back to 127.0.0.1, before anything loads
		comCall(wv, wvAddNavStarting, uintptr(unsafe.Pointer(newHandler(func(_, args uintptr) uintptr {
			var uri uintptr
			comCall(args, navArgsGetUri, uintptr(unsafe.Pointer(&uri)))
			if u := wstr(uri); isCallback(u) {
				comCall(args, navArgsPutCancel, 1)
				go callback(u)
			}
			return 0
		}))), uintptr(unsafe.Pointer(&tok)))
		w.ogCtl, w.ogWv = ctl, wv
		w.layout()
		close(w.ready)
		return 0
	})
	if r := comCall(env, envCreateController, w.hwnd, uintptr(unsafe.Pointer(hd))); r != 0 {
		w.fatal(fmt.Sprintf("Couldn't create the web view (0x%x).", uint32(r)))
	}
}

// ------------------------------------------------------------------ entry point

func main() {
	var ln net.Listener
	ln, err := listen()
	if err != nil {
		msgBox(0, err.Error(), appName, 0x30)
		return
	}
	if ln == nil {
		return // already open, now in front
	}
	setupData()
	loadConfig()

	if pSetDpiAwareCtx.Find() == nil {
		pSetDpiAwareCtx.Call(^uintptr(3)) // per-monitor v2
	} else if pSetProcessDPIAwr.Find() == nil {
		pSetProcessDPIAwr.Call()
	}
	pCoInitializeEx.Call(0, 0x2)

	w := &winHost{queue: make(chan func(), 1024), ready: make(chan struct{}), pageURL: "http://" + ln.Addr().String() + "/"}
	app, b = w, w

	hinst, _, _ := pGetModuleHandleW.Call(0)
	metric := func(i uintptr) uintptr { r, _, _ := pGetSystemMetrics.Call(i); return r }
	w.icon, _, _ = pLoadImageW.Call(hinst, 1, 1, metric(11), metric(12), 0)
	w.trayIcon, _, _ = pLoadImageW.Call(hinst, 1, 1, metric(49), metric(50), 0)
	cursor, _, _ := pLoadCursorW.Call(0, 32512)
	brush, _, _ := pCreateSolidBrush.Call(bgColorRef)
	className := u16("SpotifyTransferWindow")
	wc := wndClassEx{WndProc: syscall.NewCallback(wndProc), Instance: hinst, Icon: w.icon, IconSm: w.trayIcon,
		Cursor: cursor, Background: brush, ClassName: className}
	wc.Size = uint32(unsafe.Sizeof(wc))
	pRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	w.taskbarMsg, _, _ = pRegisterWindowMs.Call(uintptr(unsafe.Pointer(u16("TaskbarCreated"))))

	dpi := int32(96)
	if pGetDpiForSystem.Find() == nil {
		if d, _, _ := pGetDpiForSystem.Call(); d != 0 {
			dpi = int32(d)
		}
	}
	sw, sh := int32(metric(0)), int32(metric(1))
	ww, wh := min(1240*dpi/96, sw-40), min(800*dpi/96, sh-60)
	hwnd, _, _ := pCreateWindowExW.Call(0, uintptr(unsafe.Pointer(className)), uintptr(unsafe.Pointer(u16(appName))),
		0x00CF0000|0x02000000, uintptr((sw-ww)/2), uintptr((sh-wh)/2), uintptr(ww), uintptr(wh), 0, 0, hinst, 0)
	if hwnd == 0 {
		msgBox(0, "Couldn't create the window.", appName, 0x10)
		return
	}
	w.hwnd = hwnd
	if pDwmSetWindowAttr.Find() == nil { // dark title bar in the app's own colour
		one, col := int32(1), uint32(bgColorRef)
		pDwmSetWindowAttr.Call(hwnd, 20, uintptr(unsafe.Pointer(&one)), 4)
		pDwmSetWindowAttr.Call(hwnd, 35, uintptr(unsafe.Pointer(&col)), 4)
	}
	pShowWindow.Call(hwnd, 5)
	pUpdateWindow.Call(hwnd)

	go serve(ln)
	scanAll()
	go updater()
	w.startWebView()

	var m msgT
	for {
		r, _, _ := pGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		pTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		pDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
	time.Sleep(1500 * time.Millisecond) // let the web engine save cookies
	os.Exit(0)
}
