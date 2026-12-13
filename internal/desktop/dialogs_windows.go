//go:build windows

package desktop

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

var (
	comdlg32            = syscall.NewLazyDLL("comdlg32.dll")
	procGetOpenFileName = comdlg32.NewProc("GetOpenFileNameW")
	procCoCreateInst    = ole32.NewProc("CoCreateInstance")
	procCoTaskMemFree   = ole32.NewProc("CoTaskMemFree")
)

type guidWin struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

var (
	// CLSID_FileOpenDialog = {DC1C5A9C-E88A-4DDE-A5A1-60F82A20AEF7}
	clsidFileOpenDialog = guidWin{
		0xDC1C5A9C, 0xE88A, 0x4DDE, [8]byte{0xA5, 0xA1, 0x60, 0xF8, 0x2A, 0x20, 0xAE, 0xF7},
	}
	// IID_IFileOpenDialog = {D57C7288-D4AD-4768-BE02-9D969532D960}
	iidFileOpenDialog = guidWin{
		0xD57C7288, 0xD4AD, 0x4768, [8]byte{0xBE, 0x02, 0x9D, 0x96, 0x95, 0x32, 0xD9, 0x60},
	}
)

const (
	clsctxInprocServer = 0x1
	fosPickFolders     = 0x00000020
	fosForceFileSystem = 0x00000040
	fosPathMustExist   = 0x00000800
	sigdnFileSysPath   = 0x80058000

	ofnAllowMultiSelect = 0x00000200
	ofnExplorer         = 0x00080000
	ofnFileMustExist    = 0x00001000
	ofnNoChangeDir      = 0x00000008
)

// PickFolderNative opens the modern Windows 11 Folder Picker dialog.
// Returns ("", nil) if the user cancels.
func PickFolderNative(owner uintptr, title string) (string, error) {
	ch := make(chan struct {
		path string
		err  error
	}, 1)

	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		procCoInitializeEx.Call(0, coInitApartmentThreaded|coInitDisableOle1DDE)
		defer procCoUninitialize.Call()

		var dlg uintptr
		hr, _, _ := procCoCreateInst.Call(
			uintptr(unsafe.Pointer(&clsidFileOpenDialog)),
			0,
			clsctxInprocServer,
			uintptr(unsafe.Pointer(&iidFileOpenDialog)),
			uintptr(unsafe.Pointer(&dlg)),
		)
		if int32(hr) < 0 || dlg == 0 {
			ch <- struct {
				path string
				err  error
			}{"", fmt.Errorf("CoCreateInstance FileOpenDialog failed: 0x%x", uint32(hr))}
			return
		}
		defer comCall(dlg, 2) // Release

		var opts uint32
		comCall(dlg, 10, uintptr(unsafe.Pointer(&opts))) // GetOptions
		opts |= fosPickFolders | fosForceFileSystem | fosPathMustExist
		comCall(dlg, 9, uintptr(opts)) // SetOptions

		if title != "" {
			tPtr, _ := syscall.UTF16PtrFromString(title)
			comCall(dlg, 17, uintptr(unsafe.Pointer(tPtr))) // SetTitle
		}

		// Show(owner) -> vtable index 3
		hrShow := comCall(dlg, 3, owner)
		if int32(hrShow) < 0 {
			// HRESULT_FROM_WIN32(ERROR_CANCELLED) == 0x800704C7
			ch <- struct {
				path string
				err  error
			}{"", nil}
			return
		}

		var shellItem uintptr
		if int32(comCall(dlg, 20, uintptr(unsafe.Pointer(&shellItem)))) < 0 || shellItem == 0 {
			ch <- struct {
				path string
				err  error
			}{"", nil}
			return
		}
		defer comCall(shellItem, 2) // Release

		var namePtr uintptr
		if int32(comCall(shellItem, 5, sigdnFileSysPath, uintptr(unsafe.Pointer(&namePtr)))) < 0 || namePtr == 0 {
			ch <- struct {
				path string
				err  error
			}{"", nil}
			return
		}
		defer procCoTaskMemFree.Call(namePtr)

		selected := utf16PtrToString(namePtr)
		ch <- struct {
			path string
			err  error
		}{selected, nil}
	}()

	res := <-ch
	return res.path, res.err
}

type openFileNameW struct {
	LStructSize       uint32
	HwndOwner         uintptr
	HInstance         uintptr
	LpstrFilter       *uint16
	LpstrCustomFilter *uint16
	NMaxCustFilter    uint32
	NFilterIndex      uint32
	LpstrFile         *uint16
	NMaxFile          uint32
	LpstrFileTitle    *uint16
	NMaxFileTitle     uint32
	LpstrInitialDir   *uint16
	LpstrTitle        *uint16
	Flags             uint32
	NFileOffset       uint16
	NFileExtension    uint16
	LpstrDefExt       *uint16
	LCustData         uintptr
	LpfnHook          uintptr
	LpTemplateName    *uint16
	PvReserved        unsafe.Pointer
	DwReserved        uint32
	FlagsEx           uint32
}

// PickFilesNative opens the native Windows multi-file picker dialog.
func PickFilesNative(owner uintptr, title string) ([]string, error) {
	ch := make(chan []string, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		buf := make([]uint16, 65536)
		filter := append(syscall.StringToUTF16("All Files (*.*)"), syscall.StringToUTF16("*.*")...)
		filter = append(filter, 0)
		titlePtr, _ := syscall.UTF16PtrFromString(title)

		ofn := openFileNameW{
			LStructSize: uint32(unsafe.Sizeof(openFileNameW{})),
			HwndOwner:   owner,
			LpstrFilter: &filter[0],
			LpstrFile:   &buf[0],
			NMaxFile:    uint32(len(buf)),
			LpstrTitle:  titlePtr,
			Flags:       ofnExplorer | ofnAllowMultiSelect | ofnFileMustExist | ofnNoChangeDir,
		}
		ok, _, _ := procGetOpenFileName.Call(uintptr(unsafe.Pointer(&ofn)))
		if ok == 0 {
			ch <- nil
			return
		}

		// Parse double-null terminated UTF-16 list
		var parts []string
		start := 0
		for i := 0; i < len(buf); i++ {
			if buf[i] == 0 {
				if i == start {
					break
				}
				parts = append(parts, syscall.UTF16ToString(buf[start:i]))
				start = i + 1
			}
		}
		if len(parts) == 0 {
			ch <- nil
			return
		}
		if len(parts) == 1 {
			ch <- parts
			return
		}
		dir := parts[0]
		out := make([]string, 0, len(parts)-1)
		for _, f := range parts[1:] {
			out = append(out, filepath.Join(dir, f))
		}
		ch <- out
	}()
	return <-ch, nil
}

func utf16PtrToString(p uintptr) string {
	if p == 0 {
		return ""
	}
	var out []uint16
	for i := uintptr(0); i < 32768; i++ {
		c := *(*uint16)(unsafe.Pointer(p + i*2))
		if c == 0 {
			break
		}
		out = append(out, c)
	}
	return strings.TrimSpace(syscall.UTF16ToString(out))
}
