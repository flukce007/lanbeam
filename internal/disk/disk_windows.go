//go:build windows

package disk

import (
	"fmt"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

var (
	kernel32                 = syscall.NewLazyDLL("kernel32.dll")
	procGetLogicalDrives     = kernel32.NewProc("GetLogicalDrives")
	procGetDriveTypeW        = kernel32.NewProc("GetDriveTypeW")
	procGetVolumeInformation = kernel32.NewProc("GetVolumeInformationW")
	procGetDiskFreeSpaceExW  = kernel32.NewProc("GetDiskFreeSpaceExW")
)

type DriveInfo struct {
	Root       string `json:"root"`
	Label      string `json:"label"`
	FileSystem string `json:"fileSystem"`
	FreeBytes  uint64 `json:"freeBytes"`
	TotalBytes uint64 `json:"totalBytes"`
	DriveType  string `json:"driveType"`
}

func FreeSpace(path string) (freeBytes uint64, totalBytes uint64, err error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return 0, 0, err
	}
	root := filepath.VolumeName(abs) + `\`
	ptr, err := syscall.UTF16PtrFromString(root)
	if err != nil {
		return 0, 0, err
	}
	var freeAvail, total, totalFree uint64
	r1, _, e1 := procGetDiskFreeSpaceExW.Call(
		uintptr(unsafe.Pointer(ptr)),
		uintptr(unsafe.Pointer(&freeAvail)),
		uintptr(unsafe.Pointer(&total)),
		uintptr(unsafe.Pointer(&totalFree)),
	)
	if r1 == 0 {
		return 0, 0, fmt.Errorf("GetDiskFreeSpaceExW(%s): %w", root, e1)
	}
	return freeAvail, total, nil
}

func VolumeInfo(path string) (label string, fsName string) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", ""
	}
	root := filepath.VolumeName(abs) + `\`
	ptr, err := syscall.UTF16PtrFromString(root)
	if err != nil {
		return "", ""
	}
	volBuf := make([]uint16, 261)
	fsBuf := make([]uint16, 261)
	r1, _, _ := procGetVolumeInformation.Call(
		uintptr(unsafe.Pointer(ptr)),
		uintptr(unsafe.Pointer(&volBuf[0])),
		uintptr(len(volBuf)),
		0, 0, 0,
		uintptr(unsafe.Pointer(&fsBuf[0])),
		uintptr(len(fsBuf)),
	)
	if r1 == 0 {
		return "", ""
	}
	return syscall.UTF16ToString(volBuf), syscall.UTF16ToString(fsBuf)
}

// IsExternalOrExFAT returns true when path resides on exFAT, FAT32, FAT, or a Removable USB drive.
// On exFAT/USB HDD volumes, concurrent out-of-order random WriteAt causes zero-fill write amplification
// and heavy HDD seek/power spikes that can reset the USB volume and set the Dirty bit.
func IsExternalOrExFAT(path string) (bool, string) {
	_, fsName := VolumeInfo(path)
	lowFS := strings.ToLower(strings.TrimSpace(fsName))
	if lowFS == "exfat" || lowFS == "fat32" || lowFS == "fat" {
		return true, fsName
	}
	abs, err := filepath.Abs(path)
	if err == nil {
		root := filepath.VolumeName(abs) + `\`
		if ptr, err := syscall.UTF16PtrFromString(root); err == nil {
			dt, _, _ := procGetDriveTypeW.Call(uintptr(unsafe.Pointer(ptr)))
			if dt == 2 { // DRIVE_REMOVABLE
				return true, "Removable"
			}
		}
	}
	return false, fsName
}

func ListDrives() []DriveInfo {
	mask, _, _ := procGetLogicalDrives.Call()
	var drives []DriveInfo
	for i := 0; i < 26; i++ {
		if (mask & (1 << uint(i))) == 0 {
			continue
		}
		letter := string(rune('A' + i))
		root := letter + `:\`
		ptr, _ := syscall.UTF16PtrFromString(root)
		dt, _, _ := procGetDriveTypeW.Call(uintptr(unsafe.Pointer(ptr)))
		// 2 = Removable, 3 = Fixed, 4 = Remote
		if dt != 2 && dt != 3 && dt != 4 {
			continue
		}
		freeB, totalB, err := FreeSpace(root)
		if err != nil || totalB == 0 {
			continue
		}
		label, fs := VolumeInfo(root)
		typeStr := "Fixed"
		if dt == 2 {
			typeStr = "Removable"
		} else if dt == 4 {
			typeStr = "Network"
		}
		drives = append(drives, DriveInfo{
			Root:       root,
			Label:      strings.TrimSpace(label),
			FileSystem: strings.TrimSpace(fs),
			FreeBytes:  freeB,
			TotalBytes: totalB,
			DriveType:  typeStr,
		})
	}
	return drives
}
