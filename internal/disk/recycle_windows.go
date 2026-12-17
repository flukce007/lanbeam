//go:build windows

package disk

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

var (
	shell32                      = syscall.NewLazyDLL("shell32.dll")
	advapi32                     = syscall.NewLazyDLL("advapi32.dll")
	procSHQueryRecycleBinW       = shell32.NewProc("SHQueryRecycleBinW")
	procSHFileOperationW         = shell32.NewProc("SHFileOperationW")
	procGetVolumeNameForMountW   = kernel32.NewProc("GetVolumeNameForVolumeMountPointW")
	procRegOpenKeyExW            = advapi32.NewProc("RegOpenKeyExW")
	procRegQueryValueExW         = advapi32.NewProc("RegQueryValueExW")
	procRegCloseKey              = advapi32.NewProc("RegCloseKey")
)

var (
	ErrRecycleBinFull        = errors.New("recycle bin full or unsupported for this file")
	ErrRecycleBinUnsupported = errors.New("drive does not support recycle bin")
)

const (
	hkeyCurrentUser = uintptr(0x80000001)
	keyQueryValue   = 0x0001

	foDelete          = 0x0003
	fofSilent         = 0x0004
	fofNoConfirmation = 0x0010
	fofAllowUndo      = 0x0040
	fofNoErrorUI      = 0x0400
)

type shQueryRBInfo struct {
	CbSize      uint32
	_pad        uint32
	I64Size     int64
	I64NumItems int64
}

// SHFILEOPSTRUCTW on 64-bit Windows (packed alignment matches Win64 ABI).
type shFileOpStructW struct {
	Hwnd                  uintptr
	WFunc                 uint32
	PFrom                 *uint16
	PTo                   *uint16
	FFlags                uint16
	FAnyOperationsAborted int32
	HNameMappings         uintptr
	LpszProgressTitle     *uint16
}

type RecycleCheck struct {
	CanRecycle     bool   `json:"canRecycle"`
	DriveRoot      string `json:"driveRoot"`
	FileSystem     string `json:"fileSystem"`
	DriveType      string `json:"driveType"`
	NukeOnDelete   bool   `json:"nukeOnDelete"`
	MaxBytes       uint64 `json:"maxBytes"`
	UsedBytes      uint64 `json:"usedBytes"`
	RemainingBytes uint64 `json:"remainingBytes"`
	FileSize       int64  `json:"fileSize"`
	Reason         string `json:"reason,omitempty"`
}

type DriveRecycleStatus struct {
	DriveRoot      string `json:"driveRoot"`
	Label          string `json:"label"`
	FileSystem     string `json:"fileSystem"`
	DriveType      string `json:"driveType"`
	Supported      bool   `json:"supported"`
	NukeOnDelete   bool   `json:"nukeOnDelete"`
	MaxBytes       uint64 `json:"maxBytes"`
	UsedBytes      uint64 `json:"usedBytes"`
	RemainingBytes uint64 `json:"remainingBytes"`
	NumItems       int64  `json:"numItems"`
}

func queryRecycleBinUsage(root string) (usedBytes uint64, numItems int64) {
	var ptr *uint16
	if root != "" {
		p, err := syscall.UTF16PtrFromString(root)
		if err == nil {
			ptr = p
		}
	}
	var info shQueryRBInfo
	info.CbSize = uint32(unsafe.Sizeof(info))
	hr, _, _ := procSHQueryRecycleBinW.Call(uintptr(unsafe.Pointer(ptr)), uintptr(unsafe.Pointer(&info)))
	if hr == 0 {
		if info.I64Size > 0 {
			usedBytes = uint64(info.I64Size)
		}
		numItems = info.I64NumItems
	}
	return
}

func volumeGUID(root string) string {
	ptr, err := syscall.UTF16PtrFromString(root)
	if err != nil {
		return ""
	}
	buf := make([]uint16, 128)
	r, _, _ := procGetVolumeNameForMountW.Call(
		uintptr(unsafe.Pointer(ptr)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
	)
	if r == 0 {
		return ""
	}
	s := syscall.UTF16ToString(buf)
	// Format: \\?\Volume{GUID}\  -> extract {GUID}
	start := strings.IndexByte(s, '{')
	end := strings.IndexByte(s, '}')
	if start >= 0 && end > start {
		return s[start : end+1]
	}
	return ""
}

func readRegDWORD(subkey, valueName string) (uint32, bool) {
	skPtr, err := syscall.UTF16PtrFromString(subkey)
	if err != nil {
		return 0, false
	}
	var hKey uintptr
	r, _, _ := procRegOpenKeyExW.Call(hkeyCurrentUser, uintptr(unsafe.Pointer(skPtr)), 0, keyQueryValue, uintptr(unsafe.Pointer(&hKey)))
	if r != 0 {
		return 0, false
	}
	defer procRegCloseKey.Call(hKey)

	valPtr, err := syscall.UTF16PtrFromString(valueName)
	if err != nil {
		return 0, false
	}
	var typ uint32
	var data uint32
	size := uint32(4)
	r, _, _ = procRegQueryValueExW.Call(
		hKey,
		uintptr(unsafe.Pointer(valPtr)),
		0,
		uintptr(unsafe.Pointer(&typ)),
		uintptr(unsafe.Pointer(&data)),
		uintptr(unsafe.Pointer(&size)),
	)
	if r != 0 {
		return 0, false
	}
	return data, true
}

func defaultRecycleMaxBytes(totalDriveBytes uint64) uint64 {
	// Windows Vista/10/11 default formula: 10% of first 40 GiB + 5% of remaining space
	const fortyGB = uint64(40) << 30
	if totalDriveBytes <= fortyGB {
		return totalDriveBytes / 10
	}
	return (fortyGB / 10) + ((totalDriveBytes - fortyGB) / 20)
}

func readDriveRecyclePolicy(root string, totalDriveBytes uint64) (maxBytes uint64, nukeOnDelete bool) {
	maxBytes = defaultRecycleMaxBytes(totalDriveBytes)
	guid := volumeGUID(root)
	if guid == "" {
		return maxBytes, false
	}
	subkey := `Software\Microsoft\Windows\CurrentVersion\Explorer\BitBucket\Volume\` + guid
	if nuke, ok := readRegDWORD(subkey, "NukeOnDelete"); ok && nuke != 0 {
		nukeOnDelete = true
	}
	if maxMB, ok := readRegDWORD(subkey, "MaxCapacity"); ok && maxMB > 0 {
		maxBytes = uint64(maxMB) << 20 // stored in MiB
	}
	return maxBytes, nukeOnDelete
}

// CheckRecycleBinCapacity inspects the volume's Recycle Bin support, policy, and remaining quota
// BEFORE attempting a move so we never accidentally permanently-delete a file without user consent.
func CheckRecycleBinCapacity(filePath string, fileSize int64) RecycleCheck {
	abs, err := filepath.Abs(filePath)
	if err != nil {
		return RecycleCheck{CanRecycle: false, FileSize: fileSize, Reason: "ไม่สามารถตรวจสอบเส้นทางไฟล์ได้"}
	}
	if fileSize < 0 {
		if st, err := os.Stat(abs); err == nil {
			fileSize = st.Size()
		}
	}
	vol := filepath.VolumeName(abs)
	if vol == "" || strings.HasPrefix(abs, `\\`) {
		return RecycleCheck{CanRecycle: false, FileSize: fileSize, DriveType: "Network", Reason: "ไฟล์บนเครือข่าย (UNC) ไม่รองรับ Windows Recycle Bin"}
	}
	root := vol + `\`
	ptr, _ := syscall.UTF16PtrFromString(root)
	dt, _, _ := procGetDriveTypeW.Call(uintptr(unsafe.Pointer(ptr)))
	driveType := "Fixed"
	if dt == 2 {
		driveType = "Removable"
	} else if dt == 4 {
		driveType = "Network"
	}
	_, fsName := VolumeInfo(root)
	_, totalB, _ := FreeSpace(root)

	res := RecycleCheck{
		DriveRoot:  root,
		FileSystem: strings.TrimSpace(fsName),
		DriveType:  driveType,
		FileSize:   fileSize,
	}

	// Windows does not provide a Recycle Bin on Removable (USB/SD) or Network drives
	if dt != 3 {
		res.CanRecycle = false
		res.Reason = fmt.Sprintf("ไดรฟ์ %s (%s) ไม่รองรับถังขยะ Windows", root, driveType)
		return res
	}

	maxB, nuke := readDriveRecyclePolicy(root, totalB)
	usedB, _ := queryRecycleBinUsage(root)
	var remB uint64
	if maxB > usedB {
		remB = maxB - usedB
	}
	res.MaxBytes = maxB
	res.UsedBytes = usedB
	res.RemainingBytes = remB
	res.NukeOnDelete = nuke

	if nuke {
		res.CanRecycle = false
		res.Reason = fmt.Sprintf("ไดรฟ์ %s ถูกตั้งค่าปิดถังขยะไว้ (ลบถาวรทันที)", root)
		return res
	}
	if uint64(fileSize) > maxB {
		res.CanRecycle = false
		res.Reason = fmt.Sprintf("ขนาดไฟล์ใหญ่กว่าความจุสูงสุดของถังขยะไดรฟ์ %s", root)
		return res
	}
	if uint64(fileSize) > remB {
		res.CanRecycle = false
		res.Reason = fmt.Sprintf("ถังขยะไดรฟ์ %s เต็ม (เหลือพื้นที่ถังขยะไม่พอสำหรับไฟล์นี้)", root)
		return res
	}

	res.CanRecycle = true
	return res
}

func GetRecycleBinStatus() []DriveRecycleStatus {
	drives := ListDrives()
	out := make([]DriveRecycleStatus, 0, len(drives))
	for _, dr := range drives {
		st := DriveRecycleStatus{
			DriveRoot:  dr.Root,
			Label:      dr.Label,
			FileSystem: dr.FileSystem,
			DriveType:  dr.DriveType,
			Supported:  dr.DriveType == "Fixed",
		}
		if st.Supported {
			maxB, nuke := readDriveRecyclePolicy(dr.Root, dr.TotalBytes)
			usedB, items := queryRecycleBinUsage(dr.Root)
			st.MaxBytes = maxB
			st.UsedBytes = usedB
			st.NumItems = items
			st.NukeOnDelete = nuke
			if maxB > usedB {
				st.RemainingBytes = maxB - usedB
			}
			if nuke {
				st.Supported = false
			}
		}
		out = append(out, st)
	}
	return out
}

// MoveToRecycleBin safely moves a file to Windows Recycle Bin.
// It checks capacity first so Windows will NOT silently permanently-delete an oversized file.
func MoveToRecycleBin(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	st, err := os.Stat(abs)
	if err != nil {
		return err
	}
	chk := CheckRecycleBinCapacity(abs, st.Size())
	if !chk.CanRecycle {
		return fmt.Errorf("%w: %s", ErrRecycleBinFull, chk.Reason)
	}

	// Double-null terminated UTF-16 string required by SHFileOperationW
	u16, err := syscall.UTF16FromString(abs)
	if err != nil {
		return err
	}
	u16 = append(u16, 0)

	op := shFileOpStructW{
		WFunc:  foDelete,
		PFrom:  &u16[0],
		FFlags: fofAllowUndo | fofNoConfirmation | fofNoErrorUI | fofSilent,
	}
	r, _, _ := procSHFileOperationW.Call(uintptr(unsafe.Pointer(&op)))
	if r != 0 {
		return fmt.Errorf("SHFileOperationW failed with code 0x%x", r)
	}
	if op.FAnyOperationsAborted != 0 {
		return errors.New("recycle bin operation aborted")
	}
	return nil
}

func DeletePermanently(path string) error {
	return os.Remove(path)
}

func OpenRecycleBin() error {
	return exec.Command("explorer.exe", "shell:RecycleBinFolder").Start()
}
