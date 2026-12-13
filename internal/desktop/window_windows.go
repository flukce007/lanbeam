//go:build windows

package desktop

import (
	"fmt"
	"runtime"
	"syscall"
	"unsafe"
)

var (
	user32               = syscall.NewLazyDLL("user32.dll")
	kernel32             = syscall.NewLazyDLL("kernel32.dll")
	gdi32                = syscall.NewLazyDLL("gdi32.dll")
	dwmapi               = syscall.NewLazyDLL("dwmapi.dll")
	shell32              = syscall.NewLazyDLL("shell32.dll")
	procRegisterClassExW = user32.NewProc("RegisterClassExW")
	procCreateWindowExW  = user32.NewProc("CreateWindowExW")
	procDefWindowProcW   = user32.NewProc("DefWindowProcW")
	procShowWindow       = user32.NewProc("ShowWindow")
	procUpdateWindow     = user32.NewProc("UpdateWindow")
	procGetMessageW      = user32.NewProc("GetMessageW")
	procTranslateMessage = user32.NewProc("TranslateMessage")
	procDispatchMessageW = user32.NewProc("DispatchMessageW")
	procPostQuitMessage  = user32.NewProc("PostQuitMessage")
	procDestroyWindow    = user32.NewProc("DestroyWindow")
	procGetClientRect    = user32.NewProc("GetClientRect")
	procGetSystemMetrics = user32.NewProc("GetSystemMetrics")
	procLoadCursorW      = user32.NewProc("LoadCursorW")
	procLoadIconW        = user32.NewProc("LoadIconW")
	procCreateSolidBrush = gdi32.NewProc("CreateSolidBrush")
	procGetModuleHandleW = kernel32.NewProc("GetModuleHandleW")
	procSetProcessDpiCtx = user32.NewProc("SetProcessDpiAwarenessContext")
	procDwmSetAttr       = dwmapi.NewProc("DwmSetWindowAttribute")
	procCreateMutexW     = kernel32.NewProc("CreateMutexW")
	procFindWindowW      = user32.NewProc("FindWindowW")
	procSetForeground    = user32.NewProc("SetForegroundWindow")
	procMessageBoxW      = user32.NewProc("MessageBoxW")
	procCreateIconFromEx = user32.NewProc("CreateIconFromResourceEx")
	procShellNotifyIconW = shell32.NewProc("Shell_NotifyIconW")
	procCreatePopupMenu  = user32.NewProc("CreatePopupMenu")
	procAppendMenuW      = user32.NewProc("AppendMenuW")
	procTrackPopupMenu   = user32.NewProc("TrackPopupMenu")
	procDestroyMenu      = user32.NewProc("DestroyMenu")
	procGetCursorPos     = user32.NewProc("GetCursorPos")
	procPostMessageW     = user32.NewProc("PostMessageW")
	procIsWindowVisible  = user32.NewProc("IsWindowVisible")
	procSendMessageW     = user32.NewProc("SendMessageW")
)

const (
	wsOverlappedWindow = 0x00CF0000
	wsVisible          = 0x10000000
	cwUseDefault       = 0x80000000
	swShow             = 5
	swHide             = 0
	swRestore          = 9

	wmDestroy     = 0x0002
	wmSize        = 0x0005
	wmClose       = 0x0010
	wmCommand     = 0x0111
	wmApp         = 0x8000
	wmTrayIcon    = wmApp + 1
	wmSetIcon     = 0x0080
	wmLButtonUp   = 0x0202
	wmLButtonDbl  = 0x0203
	wmRButtonUp   = 0x0205

	smCXScreen = 0
	smCYScreen = 1
	idcArrow   = 32512
	idiApp     = 32512

	dwmwaUseImmersiveDarkMode = 20
	dpiAwarenessPerMonitorV2  = ^uintptr(3) // (DPI_AWARENESS_CONTEXT)-4

	nimAdd    = 0x00000000
	nimDelete = 0x00000002
	nifMessage = 0x00000001
	nifIcon    = 0x00000002
	nifTip     = 0x00000004

	mfString    = 0x00000000
	mfSeparator = 0x00000800
	tpmRightBtn = 0x0002
	tpmBottom   = 0x0020

	cmdTrayShow = 1001
	cmdTrayOpen = 1002
	cmdTrayExit = 1003
)

type wndClassExW struct {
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

type pointWin struct {
	X int32
	Y int32
}

type msgWin struct {
	Hwnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      pointWin
}

type notifyIconDataW struct {
	CbSize           uint32
	Hwnd             uintptr
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	HIcon            uintptr
	SzTip            [128]uint16
}

type WindowOptions struct {
	Title       string
	URL         string
	Width       int32
	Height      int32
	OnOpenDest  func()
	OnBeforeEnd func()
}

var mainHwnd uintptr

func MainHWND() uintptr {
	return mainHwnd
}

// ActivateExistingInstance brings an already running LanBeam window to foreground.
// Returns true if another instance is already running.
func ActivateExistingInstance() bool {
	namePtr, _ := syscall.UTF16PtrFromString("Global\\LanBeamDesktopSingleInstance_v1")
	h, _, err := procCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(namePtr)))
	if h != 0 && err == syscall.Errno(183) { // ERROR_ALREADY_EXISTS
		clsPtr, _ := syscall.UTF16PtrFromString("LanBeamDesktopWindowClass")
		existing, _, _ := procFindWindowW.Call(uintptr(unsafe.Pointer(clsPtr)), 0)
		if existing != 0 {
			procShowWindow.Call(existing, swRestore)
			procSetForeground.Call(existing)
		}
		return true
	}
	return false
}

// buildAppIcon creates a crisp 32x32 lightning bolt blue icon in memory (no .ico file needed).
func buildAppIcon() uintptr {
	const w, h = 32, 32
	// Build a minimal 32bpp BITMAPINFOHEADER + BGRA pixels + AND mask for CreateIconFromResourceEx
	headerSize := 40
	xorSize := w * h * 4
	andRow := ((w + 31) / 32) * 4
	andSize := andRow * h
	buf := make([]byte, headerSize+xorSize+andSize)

	putU32 := func(off int, v uint32) {
		buf[off] = byte(v)
		buf[off+1] = byte(v >> 8)
		buf[off+2] = byte(v >> 16)
		buf[off+3] = byte(v >> 24)
	}
	putU16 := func(off int, v uint16) {
		buf[off] = byte(v)
		buf[off+1] = byte(v >> 8)
	}

	putU32(0, 40)         // biSize
	putU32(4, w)          // biWidth
	putU32(8, h*2)        // biHeight (XOR + AND)
	putU16(12, 1)         // biPlanes
	putU16(14, 32)        // biBitCount
	putU32(20, uint32(xorSize+andSize))

	// Draw rounded blue gradient square + white lightning bolt (bottom-up DIB)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			// Normalized coords (0..31), top-down
			dx := x - 15
			dy := y - 15
			if dx < 0 {
				dx = -dx
			}
			if dy < 0 {
				dy = -dy
			}
			// Rounded corners
			alpha := byte(255)
			if dx > 12 && dy > 12 && (dx-12)*(dx-12)+(dy-12)*(dy-12) > 10 {
				alpha = 0
			}
			// Blue -> cyan gradient
			r := byte(37 + (x*20)/32)
			g := byte(99 + (y*80)/32)
			b := byte(235)

			// Simple bold lightning bolt shape in center
			inBolt := false
			if y >= 5 && y <= 17 {
				// Upper diagonal from (19,5) down-left to (10,17)
				left := 18 - (y-5)*7/12
				right := left + 5
				if y >= 14 {
					right = 21
				}
				if x >= left && x <= right {
					inBolt = true
				}
			}
			if y >= 15 && y <= 27 {
				// Lower diagonal from (21,15) down-left to (13,27)
				right := 22 - (y-15)*8/12
				left := right - 5
				if y <= 17 {
					left = 10
				}
				if x >= left && x <= right {
					inBolt = true
				}
			}
			if inBolt && alpha > 0 {
				r, g, b = 255, 255, 255
			}

			dibY := (h - 1 - y)
			off := headerSize + (dibY*w+x)*4
			buf[off] = b
			buf[off+1] = g
			buf[off+2] = r
			buf[off+3] = alpha
		}
	}

	hIcon, _, _ := procCreateIconFromEx.Call(
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
		1,          // fIcon = TRUE
		0x00030000, // dwVer
		w, h,
		0,
	)
	if hIcon == 0 {
		hIcon, _, _ = procLoadIconW.Call(0, idiApp)
	}
	return hIcon
}

func RunWindow(opts WindowOptions) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	procSetProcessDpiCtx.Call(dpiAwarenessPerMonitorV2)
	procCoInitializeEx.Call(0, coInitApartmentThreaded|coInitDisableOle1DDE)
	defer procCoUninitialize.Call()

	hInst, _, _ := procGetModuleHandleW.Call(0)
	clsName, _ := syscall.UTF16PtrFromString("LanBeamDesktopWindowClass")
	titlePtr, _ := syscall.UTF16PtrFromString(sanitizeWinTitle(opts.Title))
	cursor, _, _ := procLoadCursorW.Call(0, idcArrow)
	hIcon := buildAppIcon()
	// Dark background brush (#0B1020 -> COLORREF 0x0020100B)
	bgBrush, _, _ := procCreateSolidBrush.Call(0x0020100B)

	var host *webViewHost
	var trayAdded bool

	removeTray := func(hwnd uintptr) {
		if !trayAdded {
			return
		}
		var nid notifyIconDataW
		nid.CbSize = uint32(unsafe.Sizeof(nid))
		nid.Hwnd = hwnd
		nid.UID = 1
		procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
		trayAdded = false
	}

	showTrayMenu := func(hwnd uintptr) {
		menu, _, _ := procCreatePopupMenu.Call()
		if menu == 0 {
			return
		}
		defer procDestroyMenu.Call(menu)
		addItem := func(id uintptr, label string) {
			p, _ := syscall.UTF16PtrFromString(label)
			procAppendMenuW.Call(menu, mfString, id, uintptr(unsafe.Pointer(p)))
		}
		addItem(cmdTrayShow, "เปิดหน้าต่าง LanBeam")
		addItem(cmdTrayOpen, "เปิดโฟลเดอร์ปลายทาง")
		procAppendMenuW.Call(menu, mfSeparator, 0, 0)
		addItem(cmdTrayExit, "ออกจากโปรแกรม LanBeam")

		var pt pointWin
		procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
		procSetForeground.Call(hwnd)
		procTrackPopupMenu.Call(menu, tpmRightBtn|tpmBottom, uintptr(pt.X), uintptr(pt.Y), 0, hwnd, 0)
	}

	wndProc := syscall.NewCallback(func(hwnd, msg, wParam, lParam uintptr) uintptr {
		switch msg {
		case wmSize:
			if host != nil {
				host.Resize()
			}
			return 0
		case wmTrayIcon:
			switch lParam & 0xFFFF {
			case wmLButtonUp, wmLButtonDbl:
				procShowWindow.Call(hwnd, swRestore)
				procSetForeground.Call(hwnd)
			case wmRButtonUp:
				showTrayMenu(hwnd)
			}
			return 0
		case wmCommand:
			switch wParam & 0xFFFF {
			case cmdTrayShow:
				procShowWindow.Call(hwnd, swRestore)
				procSetForeground.Call(hwnd)
			case cmdTrayOpen:
				if opts.OnOpenDest != nil {
					go opts.OnOpenDest()
				}
			case cmdTrayExit:
				removeTray(hwnd)
				procDestroyWindow.Call(hwnd)
			}
			return 0
		case wmClose:
			removeTray(hwnd)
			procDestroyWindow.Call(hwnd)
			return 0
		case wmDestroy:
			removeTray(hwnd)
			if host != nil {
				host.Close()
				host = nil
			}
			if opts.OnBeforeEnd != nil {
				opts.OnBeforeEnd()
			}
			procPostQuitMessage.Call(0)
			return 0
		}
		r, _, _ := procDefWindowProcW.Call(hwnd, msg, wParam, lParam)
		return r
	})

	wc := wndClassExW{
		Size:       uint32(unsafe.Sizeof(wndClassExW{})),
		WndProc:    wndProc,
		Instance:   hInst,
		Icon:       hIcon,
		IconSm:     hIcon,
		Cursor:     cursor,
		Background: bgBrush,
		ClassName:  clsName,
	}
	if r, _, err := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
		return fmt.Errorf("RegisterClassExW failed: %w", err)
	}

	w := opts.Width
	h := opts.Height
	if w <= 0 {
		w = 1040
	}
	if h <= 0 {
		h = 700
	}
	sw, _, _ := procGetSystemMetrics.Call(smCXScreen)
	sh, _, _ := procGetSystemMetrics.Call(smCYScreen)
	x := int32((int(sw) - int(w)) / 2)
	y := int32((int(sh) - int(h)) / 2)
	if x < 0 {
		x = 60
	}
	if y < 0 {
		y = 40
	}

	hwnd, _, err := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(clsName)),
		uintptr(unsafe.Pointer(titlePtr)),
		wsOverlappedWindow,
		uintptr(x), uintptr(y), uintptr(w), uintptr(h),
		0, 0, hInst, 0,
	)
	if hwnd == 0 {
		return fmt.Errorf("CreateWindowExW failed: %w", err)
	}
	mainHwnd = hwnd

	// Enable Windows 11 Dark Title Bar
	dark := int32(1)
	procDwmSetAttr.Call(hwnd, dwmwaUseImmersiveDarkMode, uintptr(unsafe.Pointer(&dark)), unsafe.Sizeof(dark))
	procSendMessageW.Call(hwnd, wmSetIcon, 0, hIcon)
	procSendMessageW.Call(hwnd, wmSetIcon, 1, hIcon)

	// Add System Tray icon
	var nid notifyIconDataW
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.Hwnd = hwnd
	nid.UID = 1
	nid.UFlags = nifMessage | nifIcon | nifTip
	nid.UCallbackMessage = wmTrayIcon
	nid.HIcon = hIcon
	tip, _ := syscall.UTF16FromString("LanBeam — รับส่งไฟล์ผ่าน Wi-Fi (IPv4)")
	copy(nid.SzTip[:], tip)
	if r, _, _ := procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&nid))); r != 0 {
		trayAdded = true
	}

	procShowWindow.Call(hwnd, swShow)
	procUpdateWindow.Call(hwnd)

	host, err = startWebView2(hwnd, opts.URL, nil, func(wvErr error) {
		msgText, _ := syscall.UTF16PtrFromString("ไม่สามารถเปิด WebView2 ได้: " + wvErr.Error())
		capText, _ := syscall.UTF16PtrFromString("LanBeam")
		procMessageBoxW.Call(hwnd, uintptr(unsafe.Pointer(msgText)), uintptr(unsafe.Pointer(capText)), 0x10)
	})
	if err != nil {
		removeTray(hwnd)
		procDestroyWindow.Call(hwnd)
		return err
	}

	var m msgWin
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
	return nil
}
