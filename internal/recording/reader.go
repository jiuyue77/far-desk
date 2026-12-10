package recording

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
)

// Reader 读取本包生成的 MJPEG AVI（也兼容标准 MJPG AVI 的 movi 块）。
//
// 只做回放需要的最小解析：从 avih 取分辨率/帧率，优先用文件尾部 idx1 建帧索引，
// 索引缺失时顺序扫描 movi 块补齐；帧数据在 Read 时才按偏移读取，不整文件载入。
type Reader struct {
	f       *os.File
	size    int64
	FPS     int
	Width   int
	Height  int
	Frames  int
	offsets []int64
	sizes   []uint32
}

// Open 打开录制文件并建立帧索引。
func Open(path string) (*Reader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	r := &Reader{f: f, size: st.Size()}
	if err := r.parse(); err != nil {
		f.Close()
		return nil, err
	}
	return r, nil
}

// Close 关闭文件。
func (r *Reader) Close() error { return r.f.Close() }

// Frame 返回第 i 帧的 JPEG 数据。
func (r *Reader) Frame(i int) ([]byte, error) {
	if i < 0 || i >= len(r.offsets) {
		return nil, fmt.Errorf("帧序号越界: %d", i)
	}
	buf := make([]byte, r.sizes[i])
	if _, err := r.f.ReadAt(buf, r.offsets[i]); err != nil {
		return nil, err
	}
	return buf, nil
}

// parse 解析头部与帧索引。
func (r *Reader) parse() error {
	headLen := int64(64 << 10)
	if headLen > r.size {
		headLen = r.size
	}
	head := make([]byte, headLen)
	if _, err := r.f.ReadAt(head, 0); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if len(head) < 12 || string(head[0:4]) != "RIFF" || string(head[8:12]) != "AVI " {
		return errors.New("不是有效的 AVI 文件")
	}
	r.FPS = 10
	r.Width, r.Height = 1, 1
	if p := bytes.Index(head, []byte("avih")); p >= 0 && p+40 <= len(head) {
		d := head[p+8:] // 跳过 'avih' 与长度字段
		if micro := binary.LittleEndian.Uint32(d[0:]); micro > 0 {
			r.FPS = int(1000000 / micro)
		}
		r.Width = int(binary.LittleEndian.Uint32(d[32:]))
		r.Height = int(binary.LittleEndian.Uint32(d[36:]))
	}
	if r.Width <= 0 || r.Height <= 0 {
		return errors.New("AVI 缺少视频尺寸")
	}
	moviTag := bytes.Index(head, []byte("movi"))
	if moviTag < 0 {
		return errors.New("AVI 缺少 movi 数据块")
	}
	moviPos := int64(moviTag)
	if r.readIndex(moviPos) {
		return nil
	}
	// 录制中断等情况下没有 idx1，退化为顺序扫描 movi 块。
	r.scanChunks(moviPos + 4)
	if len(r.offsets) == 0 {
		return errors.New("录制中没有可回放的画面")
	}
	return nil
}

// readIndex 从文件尾部查找 idx1 并解析帧索引，成功返回 true。
func (r *Reader) readIndex(moviPos int64) bool {
	tailLen := int64(64 << 20)
	if tailLen > r.size {
		tailLen = r.size
	}
	tail := make([]byte, tailLen)
	if _, err := r.f.ReadAt(tail, r.size-tailLen); err != nil && !errors.Is(err, io.EOF) {
		return false
	}
	p := bytes.LastIndex(tail, []byte("idx1"))
	if p < 0 || p+8 > len(tail) {
		return false
	}
	n := int(binary.LittleEndian.Uint32(tail[p+4:]))
	body := tail[p+8:]
	if n > len(body) {
		n = len(body)
	}
	n -= n % 16
	if n <= 0 {
		return false
	}
	offsets := make([]int64, 0, n/16)
	sizes := make([]uint32, 0, n/16)
	for i := 0; i < n; i += 16 {
		e := body[i:]
		size := binary.LittleEndian.Uint32(e[12:])
		// idx1 的偏移以 'movi' 为基准指向块头，帧数据在 8 字节块头之后。
		off := moviPos + int64(binary.LittleEndian.Uint32(e[8:])) + 8
		if size == 0 || off < 0 || off+int64(size) > r.size {
			continue
		}
		offsets = append(offsets, off)
		sizes = append(sizes, size)
	}
	if len(offsets) == 0 {
		return false
	}
	r.offsets, r.sizes, r.Frames = offsets, sizes, len(offsets)
	return true
}

// scanChunks 顺序扫描 movi 内的块头，收集 00dc 帧偏移。
func (r *Reader) scanChunks(pos int64) {
	var hdr [8]byte
	for pos+8 <= r.size && len(r.offsets) < 1<<20 {
		if _, err := r.f.ReadAt(hdr[:], pos); err != nil {
			return
		}
		id := string(hdr[0:4])
		size := int64(binary.LittleEndian.Uint32(hdr[4:]))
		if size < 0 || pos+8+size > r.size {
			return
		}
		switch id {
		case "00dc", "00db":
			r.offsets = append(r.offsets, pos+8)
			r.sizes = append(r.sizes, uint32(size))
		case "idx1", "LIST":
			r.Frames = len(r.offsets)
			return
		}
		pos += 8 + size
		if size%2 == 1 {
			pos++
		}
	}
	r.Frames = len(r.offsets)
}
