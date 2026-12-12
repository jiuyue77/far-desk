//go:build windows

// Package clipboard 提供剪贴板读写与变化监听（轮询 GetClipboardSequenceNumber，兼容 Win7）。
// 支持文本、文件列表（CF_HDROP）与图片（CF_DIB / PNG 编码）三种格式。
package clipboard

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"path/filepath"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	cfDIB         = 8
	cfUnicodeText = 13
	cfHDrop       = 15
	gmemMoveable  = 0x0002
	// dropeffectCopy 对应 DROPEFFECT_COPY，资源管理器按“复制”而不是“移动”粘贴
	dropeffectCopy = 1
)

// 剪贴板同步上限：主控端与 agent 共用同一份定义。
const (
	MaxFiles      = 5000
	MaxFileBytes  = 2 << 30
	MaxImageBytes = 20 << 20
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")
	shell32  = windows.NewLazySystemDLL("shell32.dll")

	procOpenClipboard        = user32.NewProc("OpenClipboard")
	procCloseClipboard       = user32.NewProc("CloseClipboard")
	procEmptyClipboard       = user32.NewProc("EmptyClipboard")
	procGetClipboardData     = user32.NewProc("GetClipboardData")
	procSetClipboardData     = user32.NewProc("SetClipboardData")
	procGetClipboardSequence = user32.NewProc("GetClipboardSequenceNumber")
	procEnumClipboardFormats = user32.NewProc("EnumClipboardFormats")
	// DragQueryFileW 属于 shell32，放到 user32 下会在首次读取文件剪贴板时 panic。
	procDragQueryFileW       = shell32.NewProc("DragQueryFileW")
	procRegisterClipboardFmt = user32.NewProc("RegisterClipboardFormatW")
	procGlobalAlloc          = kernel32.NewProc("GlobalAlloc")
	procGlobalLock           = kernel32.NewProc("GlobalLock")
	procGlobalUnlock         = kernel32.NewProc("GlobalUnlock")
	procGlobalSize           = kernel32.NewProc("GlobalSize")
	procGlobalFree           = kernel32.NewProc("GlobalFree")
)

// Sequence 返回剪贴板变更序号（每次内容变化递增）。
func Sequence() uint32 {
	v, _, _ := procGetClipboardSequence.Call()
	return uint32(v)
}

// Watcher 通过序号变化判断剪贴板是否被外部修改（并发安全）。
type Watcher struct {
	mu   sync.Mutex
	last uint32
}

// Mark 记录当前序号，跳过本地刚写入的内容，避免回环。
func (w *Watcher) Mark() {
	seq := Sequence()
	w.mu.Lock()
	w.last = seq
	w.mu.Unlock()
}

// Changed 序号变化返回 true 并更新记录。
func (w *Watcher) Changed() bool {
	seq := Sequence()
	w.mu.Lock()
	defer w.mu.Unlock()
	if seq == w.last {
		return false
	}
	w.last = seq
	return true
}

// Formats 报告剪贴板中是否存在文件、图片（CF_DIB）或文本格式。
func Formats() (files, image, text bool) {
	if !open() {
		return false, false, false
	}
	defer procCloseClipboard.Call()
	return hasFormat(cfHDrop), hasFormat(cfDIB), hasFormat(cfUnicodeText)
}

func hasFormat(id uintptr) bool {
	h, _, _ := procGetClipboardData.Call(id)
	return h != 0
}

// Empty 报告剪贴板是否完全没有数据（含不支持的格式也会被视为有数据）。
func Empty() bool {
	if !open() {
		return false
	}
	defer procCloseClipboard.Call()
	format, _, _ := procEnumClipboardFormats.Call(0)
	return format == 0
}

// ReadText 读取剪贴板中的 CF_UNICODETEXT。
func ReadText() (string, bool) {
	if !open() {
		return "", false
	}
	defer procCloseClipboard.Call()
	h, _, _ := procGetClipboardData.Call(cfUnicodeText)
	if h == 0 {
		return "", false
	}
	p, _, _ := procGlobalLock.Call(h)
	if p == 0 {
		return "", false
	}
	defer procGlobalUnlock.Call(h)

	var n int
	for {
		if *(*uint16)(unsafe.Pointer(p + uintptr(n*2))) == 0 {
			break
		}
		n++
		if n > 4<<20 {
			return "", false
		}
	}
	if n == 0 {
		return "", true
	}
	return windows.UTF16ToString(unsafe.Slice((*uint16)(unsafe.Pointer(p)), n)), true
}

// WriteText 把文本写入剪贴板。成功返回 nil。
func WriteText(s string) error {
	u, err := windows.UTF16FromString(s)
	if err != nil {
		return err
	}
	data := make([]byte, len(u)*2)
	for i, v := range u {
		binary.LittleEndian.PutUint16(data[i*2:], v)
	}
	return writeFormat(cfUnicodeText, data)
}

// ReadFiles 读取 CF_HDROP 中的文件路径列表。
func ReadFiles() ([]string, bool) {
	if !open() {
		return nil, false
	}
	defer procCloseClipboard.Call()
	h, _, _ := procGetClipboardData.Call(cfHDrop)
	if h == 0 {
		return nil, false
	}
	count, _, _ := procDragQueryFileW.Call(h, 0xFFFFFFFF, 0, 0)
	n := int(count)
	if n <= 0 || n > MaxFiles {
		return nil, false
	}
	paths := make([]string, 0, n)
	for i := 0; i < n; i++ {
		length, _, _ := procDragQueryFileW.Call(h, uintptr(i), 0, 0)
		if length == 0 {
			continue
		}
		buf := make([]uint16, int(length)+1)
		if r, _, _ := procDragQueryFileW.Call(h, uintptr(i),
			uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf))); r == 0 {
			continue
		}
		paths = append(paths, windows.UTF16ToString(buf))
	}
	return paths, len(paths) > 0
}

// WriteFiles 把一组路径写入剪贴板 CF_HDROP，并标记为“复制”粘贴效果。
func WriteFiles(paths []string) error {
	if len(paths) == 0 {
		return fmt.Errorf("没有可写入剪贴板的文件")
	}
	data, err := dropFilesData(paths)
	if err != nil {
		return err
	}
	formats := []clipFormat{{id: cfHDrop, data: data}}
	// Preferred DropEffect 只决定资源管理器按复制还是移动处理，缺失时按复制处理；
	// 它必须和 CF_HDROP 在同一次 OpenClipboard 会话里写入。
	if p, err := windows.UTF16PtrFromString("Preferred DropEffect"); err == nil {
		if format, _, _ := procRegisterClipboardFmt.Call(uintptr(unsafe.Pointer(p))); format != 0 {
			formats = append(formats, clipFormat{id: format, data: []byte{dropeffectCopy, 0, 0, 0}})
		}
	}
	return writeFormats(formats...)
}

// dropFilesData 构造 CF_HDROP 负载：DROPFILES 头 + UTF-16 路径列表。
// 头部的 pFiles=20、pt=(0,0)、fNC=0、fWide=1；每项路径自带结尾 NUL，
// 列表末尾再补一个 NUL 组成双 NUL 结尾。
func dropFilesData(paths []string) ([]byte, error) {
	buf := []uint16{20, 0, 0, 0, 0, 0, 0, 0, 1, 0}
	for _, p := range paths {
		u, err := windows.UTF16FromString(filepath.Clean(p))
		if err != nil {
			return nil, err
		}
		buf = append(buf, u...)
	}
	buf = append(buf, 0)
	data := make([]byte, len(buf)*2)
	for i, v := range buf {
		binary.LittleEndian.PutUint16(data[i*2:], v)
	}
	return data, nil
}

// ReadImage 读取剪贴板图片并编码为 PNG；仅支持 BI_RGB 的 24/32 位 CF_DIB。
func ReadImage() ([]byte, bool) {
	if !open() {
		return nil, false
	}
	defer procCloseClipboard.Call()
	h, _, _ := procGetClipboardData.Call(cfDIB)
	if h == 0 {
		return nil, false
	}
	p, _, _ := procGlobalLock.Call(h)
	if p == 0 {
		return nil, false
	}
	defer procGlobalUnlock.Call(h)
	size, _, _ := procGlobalSize.Call(h)
	if size < 40 || size > 256<<20 {
		return nil, false
	}
	img, ok := dibToImage(unsafe.Slice((*byte)(unsafe.Pointer(p)), int(size)))
	if !ok {
		return nil, false
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, false
	}
	return buf.Bytes(), true
}

// WriteImage 把 PNG 写入剪贴板 CF_DIB（32 位 BI_RGB）。
func WriteImage(pngData []byte) error {
	img, err := png.Decode(bytes.NewReader(pngData))
	if err != nil {
		return fmt.Errorf("解析图片失败: %w", err)
	}
	b := img.Bounds()
	width, height := b.Dx(), b.Dy()
	if width <= 0 || height <= 0 || width*height > 40<<20 {
		return fmt.Errorf("图片尺寸非法: %dx%d", width, height)
	}
	src := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(src, src.Rect, img, b.Min, draw.Src)

	stride := width * 4
	data := make([]byte, 40+stride*height)
	binary.LittleEndian.PutUint32(data[0:4], 40)
	binary.LittleEndian.PutUint32(data[4:8], uint32(width))
	binary.LittleEndian.PutUint32(data[8:12], uint32(height))
	binary.LittleEndian.PutUint16(data[12:14], 1)
	binary.LittleEndian.PutUint16(data[14:16], 32)
	binary.LittleEndian.PutUint32(data[20:24], uint32(stride*height))
	for y := 0; y < height; y++ {
		dst := data[40+(height-1-y)*stride:]
		row := src.Pix[y*src.Stride:]
		for x := 0; x < width; x++ {
			i := x * 4
			dst[i] = row[i+2]
			dst[i+1] = row[i+1]
			dst[i+2] = row[i]
			dst[i+3] = row[i+3]
		}
	}
	return writeFormat(cfDIB, data)
}

// Clear 清空剪贴板。
func Clear() error {
	if !open() {
		return fmt.Errorf("打开剪贴板失败（可能被其他程序占用）")
	}
	defer procCloseClipboard.Call()
	if r, _, e := procEmptyClipboard.Call(); r == 0 {
		return fmt.Errorf("清空剪贴板失败: %v", e)
	}
	return nil
}

// dibToImage 解析 CF_DIB（BITMAPINFOHEADER + 像素），不支持的位深返回 false。
func dibToImage(raw []byte) (*image.RGBA, bool) {
	if len(raw) < 40 {
		return nil, false
	}
	headerSize := int(binary.LittleEndian.Uint32(raw[0:4]))
	if headerSize < 40 || headerSize > len(raw) {
		return nil, false
	}
	width := int(int32(binary.LittleEndian.Uint32(raw[4:8])))
	height := int(int32(binary.LittleEndian.Uint32(raw[8:12])))
	bits := int(binary.LittleEndian.Uint16(raw[14:16]))
	if binary.LittleEndian.Uint32(raw[16:20]) != 0 { // 只处理 BI_RGB
		return nil, false
	}
	topDown := height < 0
	if topDown {
		height = -height
	}
	if width <= 0 || height <= 0 || (bits != 24 && bits != 32) {
		return nil, false
	}
	stride := ((width*bits + 31) / 32) * 4
	if headerSize+stride*height > len(raw) {
		return nil, false
	}
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	step := bits / 8
	for y := 0; y < height; y++ {
		row := y
		if !topDown {
			row = height - 1 - y
		}
		src := raw[headerSize+row*stride:]
		dst := img.Pix[y*img.Stride:]
		for x := 0; x < width; x++ {
			i, j := x*step, x*4
			dst[j] = src[i+2]
			dst[j+1] = src[i+1]
			dst[j+2] = src[i]
			// BI_RGB 的 alpha 字节未定义，统一按不透明处理
			dst[j+3] = 0xFF
		}
	}
	return img, true
}

// clipFormat 一个待写入的剪贴板格式。
type clipFormat struct {
	id   uintptr
	data []byte
}

// writeFormat 用 data 替换剪贴板中指定格式的内容。
func writeFormat(format uintptr, data []byte) error {
	return writeFormats(clipFormat{id: format, data: data})
}

// writeFormats 在一次 OpenClipboard 会话里写入多个格式。
// EmptyClipboard 会清掉此前写入的格式，因此 CF_HDROP 与 Preferred DropEffect
// 必须在同一会话内一起写；SetClipboardData 也要求剪贴板当前处于打开状态。
func writeFormats(formats ...clipFormat) error {
	if len(formats) == 0 {
		return fmt.Errorf("没有可写入剪贴板的格式")
	}
	if !open() {
		return fmt.Errorf("打开剪贴板失败（可能被其他程序占用）")
	}
	defer procCloseClipboard.Call()
	if r, _, e := procEmptyClipboard.Call(); r == 0 {
		return fmt.Errorf("清空剪贴板失败: %v", e)
	}
	for _, f := range formats {
		h, err := allocGlobal(f.data)
		if err != nil {
			return err
		}
		if r, _, e := procSetClipboardData.Call(f.id, h); r == 0 {
			_, _, _ = procGlobalFree.Call(h)
			return fmt.Errorf("SetClipboardData 失败: %v", e)
		}
		// 成功后内存归系统所有，不能再 GlobalFree
	}
	return nil
}

// allocGlobal 把 data 拷入 GMEM_MOVEABLE 内存块，返回句柄。
func allocGlobal(data []byte) (uintptr, error) {
	h, _, e := procGlobalAlloc.Call(gmemMoveable, uintptr(len(data)))
	if h == 0 {
		return 0, fmt.Errorf("GlobalAlloc 失败: %v", e)
	}
	p, _, e := procGlobalLock.Call(h)
	if p == 0 {
		_, _, _ = procGlobalFree.Call(h)
		return 0, fmt.Errorf("GlobalLock 失败: %v", e)
	}
	copy(unsafe.Slice((*byte)(unsafe.Pointer(p)), len(data)), data)
	_, _, _ = procGlobalUnlock.Call(h)
	return h, nil
}

func open() bool {
	for i := 0; i < 10; i++ {
		if r, _, _ := procOpenClipboard.Call(0); r != 0 {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}
