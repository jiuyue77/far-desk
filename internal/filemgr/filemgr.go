// Package filemgr 提供受控端本地文件系统操作：盘符枚举、目录浏览、新建/删除/重命名/移动。
package filemgr

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unsafe"

	"fardesk/internal/proto"

	"golang.org/x/sys/windows"
)

const maxPath = 260

var (
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	procGetLogicalDrives      = kernel32.NewProc("GetLogicalDrives")
	procGetDriveTypeW         = kernel32.NewProc("GetDriveTypeW")
	procGetDiskFreeSpaceExW   = kernel32.NewProc("GetDiskFreeSpaceExW")
	procGetVolumeInformationW = kernel32.NewProc("GetVolumeInformationW")
)

// Drives 枚举本机盘符（含类型/卷标/容量）
func Drives() []proto.FileDrive {
	mask, _, _ := procGetLogicalDrives.Call()
	out := make([]proto.FileDrive, 0, 8)
	for i := 0; i < 26; i++ {
		if mask&(1<<uint(i)) == 0 {
			continue
		}
		root := string(rune('A'+i)) + ":\\"
		d := proto.FileDrive{Path: root, Type: driveTypeName(root)}
		ptr, err := windows.UTF16PtrFromString(root)
		if err == nil {
			var freeAvail, total, totalFree uint64
			r, _, _ := procGetDiskFreeSpaceExW.Call(
				uintptr(unsafe.Pointer(ptr)),
				uintptr(unsafe.Pointer(&freeAvail)),
				uintptr(unsafe.Pointer(&total)),
				uintptr(unsafe.Pointer(&totalFree)),
			)
			if r != 0 {
				d.Free = int64(freeAvail)
				d.Total = int64(total)
			}
			var label [maxPath + 1]uint16
			var fsName [maxPath + 1]uint16
			var serial, maxLen, flags uint32
			r, _, _ = procGetVolumeInformationW.Call(
				uintptr(unsafe.Pointer(ptr)),
				uintptr(unsafe.Pointer(&label[0])), uintptr(len(label)),
				uintptr(unsafe.Pointer(&serial)),
				uintptr(unsafe.Pointer(&maxLen)),
				uintptr(unsafe.Pointer(&flags)),
				uintptr(unsafe.Pointer(&fsName[0])), uintptr(len(fsName)),
			)
			if r != 0 {
				d.Label = windows.UTF16ToString(label[:])
			}
		}
		out = append(out, d)
	}
	return out
}

func driveTypeName(root string) string {
	ptr, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return "未知"
	}
	t, _, _ := procGetDriveTypeW.Call(uintptr(unsafe.Pointer(ptr)))
	switch t {
	case 0, 1:
		return "未知"
	case 2:
		return "可移动"
	case 3:
		return "固定"
	case 4:
		return "网络"
	case 5:
		return "光驱"
	case 6:
		return "内存盘"
	default:
		return "未知"
	}
}

// List 浏览目录；目录在前、名称不区分大小写排序
func List(dir string) ([]proto.FileEntry, error) {
	dir = cleanDir(dir)
	items, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	entries := make([]proto.FileEntry, 0, len(items))
	for _, it := range items {
		info, err := it.Info()
		if err != nil {
			continue
		}
		entries = append(entries, proto.FileEntry{
			Name:    it.Name(),
			Dir:     it.IsDir(),
			Size:    info.Size(),
			ModTime: info.ModTime().Unix(),
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Dir != entries[j].Dir {
			return entries[i].Dir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
	return entries, nil
}

// Mkdir 创建目录（等价 mkdir -p）
func Mkdir(path string) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("路径为空")
	}
	return os.MkdirAll(path, 0o755)
}

// Delete 删除文件或目录（目录递归）
func Delete(path string) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("路径为空")
	}
	return os.RemoveAll(path)
}

// Rename 在同一目录内重命名
func Rename(path, newName string) error {
	if newName == "" || strings.ContainsAny(newName, `\/:*?"<>|`) {
		return fmt.Errorf("名称非法: %q", newName)
	}
	dst := filepath.Join(filepath.Dir(path), newName)
	if _, err := os.Stat(dst); err == nil {
		return fmt.Errorf("目标已存在: %s", dst)
	}
	return os.Rename(path, dst)
}

// Move 移动文件/目录：同盘直接改名，跨盘复制后删除源
func Move(src, dst string) error {
	if src == "" || dst == "" {
		return fmt.Errorf("路径为空")
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	if err := copyTree(src, dst); err != nil {
		return err
	}
	return os.RemoveAll(src)
}

func copyTree(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return copyFile(src, dst, info.Mode())
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	items, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, it := range items {
		if err := copyTree(filepath.Join(src, it.Name()), filepath.Join(dst, it.Name())); err != nil {
			return err
		}
	}
	return nil
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode.Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func cleanDir(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		dir = "C:\\"
	}
	return filepath.Clean(dir)
}
