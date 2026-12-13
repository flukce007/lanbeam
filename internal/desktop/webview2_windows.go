//go:build windows

package desktop

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"unsafe"
)

// Pure-Go Microsoft Edge WebView2 host using EmbeddedBrowserWebView.dll (already installed on Windows 10/11).
// Zero external packages, zero extra DLLs required next to lanbeam.exe.

var (
	ole32 = syscall.NewLazyDLL("ole32.dll")
	procCoInitializeEx   = ole32.NewProc("CoInitializeEx")
	procCoUninitialize   = ole32.NewProc("CoUninitialize")
)

const (
	coInitApartmentThreaded = 0x2
	coInitDisableOle1DDE    = 0x4
)

type rectWin struct {
	Left   int32
	Top    int32
	Right  int32
	Bottom int32
}

// COM handler structs kept alive in Go memory while WebView2 runs.
type comObject struct {
	vtbl *comVtbl
}

type comVtbl struct {
	QueryInterface uintptr
	AddRef         uintptr
	Release        uintptr
	Invoke         uintptr
}

type webViewHost struct {
	hwnd       uintptr
	url        string
	envHandler *comObject
	ctlHandler *comObject
	controller uintptr // *ICoreWebView2Controller
	webview    uintptr // *ICoreWebView2
	readyCb    func()
	errCb      func(error)
}

var activeHost *webViewHost

func findEmbeddedWebViewDLL() (string, error) {
	// 1. Check standard system-wide EdgeWebView2 runtime folders
	roots := []string{
		filepath.Join(os.Getenv("ProgramFiles(x86)"), "Microsoft", "EdgeWebView", "Application"),
		filepath.Join(os.Getenv("ProgramFiles"), "Microsoft", "EdgeWebView", "Application"),
		filepath.Join(os.Getenv("LOCALAPPDATA"), "Microsoft", "EdgeWebView", "Application"),
		filepath.Join(os.Getenv("ProgramFiles(x86)"), "Microsoft", "Edge", "Application"),
	}
	for _, root := range roots {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		var vers []string
		for _, e := range entries {
			if e.IsDir() {
				p := filepath.Join(root, e.Name(), "EBWebView", "x64", "EmbeddedBrowserWebView.dll")
				if st, err := os.Stat(p); err == nil && !st.IsDir() {
					vers = append(vers, p)
				}
			}
		}
		if len(vers) > 0 {
			sort.Strings(vers)
			return vers[len(vers)-1], nil
		}
	}
	return "", fmt.Errorf("Microsoft Edge WebView2 Runtime not found")
}

func comCall(obj uintptr, vtableIndex uintptr, args ...uintptr) uintptr {
	vtbl := *(*uintptr)(unsafe.Pointer(obj))
	fn := *(*uintptr)(unsafe.Pointer(vtbl + vtableIndex*unsafe.Sizeof(uintptr(0))))
	full := make([]uintptr, 0, len(args)+1)
	full = append(full, obj)
	full = append(full, args...)
	r, _, _ := syscall.SyscallN(fn, full...)
	return r
}

func newHandler(invokeFn func(this, arg1, arg2 uintptr) uintptr) *comObject {
	vtbl := &comVtbl{
		QueryInterface: syscall.NewCallback(func(this, riid, ppv uintptr) uintptr {
			if ppv != 0 {
				*(*uintptr)(unsafe.Pointer(ppv)) = this
			}
			return 0 // S_OK
		}),
		AddRef:  syscall.NewCallback(func(this uintptr) uintptr { return 1 }),
		Release: syscall.NewCallback(func(this uintptr) uintptr { return 1 }),
		Invoke:  syscall.NewCallback(invokeFn),
	}
	return &comObject{vtbl: vtbl}
}

func startWebView2(hwnd uintptr, targetURL string, onReady func(), onErr func(error)) (*webViewHost, error) {
	dllPath, err := findEmbeddedWebViewDLL()
	if err != nil {
		return nil, err
	}
	dll := syscall.NewLazyDLL(dllPath)
	procCreateEnv := dll.NewProc("CreateWebViewEnvironmentWithOptionsInternal")
	if err := procCreateEnv.Find(); err != nil {
		return nil, fmt.Errorf("CreateWebViewEnvironmentWithOptionsInternal not found: %w", err)
	}

	userDataDir := filepath.Join(os.Getenv("LOCALAPPDATA"), "LanBeam", "WebView2")
	_ = os.MkdirAll(userDataDir, 0o755)
	userDataPtr, _ := syscall.UTF16PtrFromString(userDataDir)

	h := &webViewHost{
		hwnd:    hwnd,
		url:     targetURL,
		readyCb: onReady,
		errCb:   onErr,
	}
	activeHost = h

	h.ctlHandler = newHandler(func(this, hr, controller uintptr) uintptr {
		if int32(hr) < 0 || controller == 0 {
			if h.errCb != nil {
				h.errCb(fmt.Errorf("CreateCoreWebView2Controller failed: 0x%x", uint32(hr)))
			}
			return 0
		}
		h.controller = controller
		// AddRef controller so it stays alive
		comCall(controller, 1)

		// get_CoreWebView2 (vtable index 25)
		var wv uintptr
		comCall(controller, 25, uintptr(unsafe.Pointer(&wv)))
		h.webview = wv

		if wv != 0 {
			comCall(wv, 1) // AddRef webview
			// Configure settings for native desktop feel
			var settings uintptr
			if comCall(wv, 3, uintptr(unsafe.Pointer(&settings))) == 0 && settings != 0 {
				comCall(settings, 10, 0) // put_IsStatusBarEnabled(FALSE)
				comCall(settings, 12, 0) // put_AreDevToolsEnabled(FALSE)
				comCall(settings, 14, 0) // put_AreDefaultContextMenusEnabled(FALSE)
				comCall(settings, 18, 0) // put_IsZoomControlEnabled(FALSE)
				comCall(settings, 2)     // Release
			}
			// Navigate (vtable index 5)
			urlPtr, _ := syscall.UTF16PtrFromString(h.url)
			comCall(wv, 5, uintptr(unsafe.Pointer(urlPtr)))
		}

		h.Resize()
		// put_IsVisible(TRUE) (vtable index 4)
		comCall(controller, 4, 1)
		if h.readyCb != nil {
			h.readyCb()
		}
		return 0
	})

	h.envHandler = newHandler(func(this, hr, env uintptr) uintptr {
		if int32(hr) < 0 || env == 0 {
			if h.errCb != nil {
				h.errCb(fmt.Errorf("CreateWebViewEnvironment failed: 0x%x", uint32(hr)))
			}
			return 0
		}
		// ICoreWebView2Environment::CreateCoreWebView2Controller (vtable index 3)
		comCall(env, 3, h.hwnd, uintptr(unsafe.Pointer(h.ctlHandler)))
		return 0
	})

	// CreateWebViewEnvironmentWithOptionsInternal(false, 0, userDataDir, nil, envHandler)
	r, _, _ := procCreateEnv.Call(
		0,
		0,
		uintptr(unsafe.Pointer(userDataPtr)),
		0,
		uintptr(unsafe.Pointer(h.envHandler)),
	)
	if int32(r) < 0 {
		return nil, fmt.Errorf("CreateWebViewEnvironmentWithOptionsInternal returned 0x%x", uint32(r))
	}
	return h, nil
}

func (h *webViewHost) Resize() {
	if h == nil || h.controller == 0 || h.hwnd == 0 {
		return
	}
	var rc rectWin
	procGetClientRect.Call(h.hwnd, uintptr(unsafe.Pointer(&rc)))
	// On Windows x64 ABI, RECT (16 bytes) is passed by pointer to put_Bounds (vtable index 6).
	comCall(h.controller, 6, uintptr(unsafe.Pointer(&rc)))
}

func (h *webViewHost) Close() {
	if h == nil {
		return
	}
	if h.controller != 0 {
		comCall(h.controller, 24) // Close()
		comCall(h.controller, 2)  // Release()
		h.controller = 0
	}
	if h.webview != 0 {
		comCall(h.webview, 2) // Release()
		h.webview = 0
	}
}

func sanitizeWinTitle(s string) string {
	return strings.TrimSpace(s)
}
