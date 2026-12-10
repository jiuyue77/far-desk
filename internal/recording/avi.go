// Package recording 把远程会话画面写成 MJPEG AVI 文件。
//
// 为什么是 MJPEG AVI：受控端本来就逐帧发送 JPEG，主控端只需按固定帧率
// 把最新一帧再编码一次，不用引入额外编解码库；AVI 头部简单，Windows 上
// VLC / PotPlayer / MPC 均可直接播放。
package recording

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
)

// 索引条目上限，避免超长录制把 idx1 撑到几百 MB。
const maxIndexEntries = 4 << 20

// Writer 增量写入 AVI（MJPG）；Close 时回填头部长度并追写索引。
type Writer struct {
	f       *os.File
	width   int
	height  int
	fps     int
	frames  uint32
	maxSize int
	idx     []byte

	// 需要回填的绝对偏移
	riffSizePos   int64
	hdrlSizePos   int64
	avihFramesPos int64
	avihMaxBufPos int64
	strhLengthPos int64
	strhMaxBufPos int64
	moviSizePos   int64
	moviPos       int64 // 'movi' 四字符码所在位置，索引偏移以它为基准

	closed bool
}

// Create 新建录制文件；失败时不会留下半成品文件。
func Create(path string, width, height, fps int) (*Writer, error) {
	if width <= 0 || height <= 0 {
		return nil, fmt.Errorf("画面尺寸无效: %dx%d", width, height)
	}
	if fps <= 0 {
		fps = 10
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	w := &Writer{f: f, width: width, height: height, fps: fps}
	if err := w.writeHeader(); err != nil {
		f.Close()
		os.Remove(path)
		return nil, err
	}
	return w, nil
}

// Width 录制分辨率宽度。
func (w *Writer) Width() int { return w.width }

// Height 录制分辨率高度。
func (w *Writer) Height() int { return w.height }

// Frames 已写入的帧数。
func (w *Writer) Frames() int { return int(w.frames) }

func (w *Writer) writeHeader() error {
	var buf []byte
	put := func(v any) {
		switch x := v.(type) {
		case string:
			buf = append(buf, x...)
		case []byte:
			buf = append(buf, x...)
		case uint32:
			buf = binary.LittleEndian.AppendUint32(buf, x)
		case uint16:
			buf = binary.LittleEndian.AppendUint16(buf, x)
		}
	}
	pos := func() int64 { return int64(len(buf)) }

	put("RIFF")
	w.riffSizePos = pos()
	put(uint32(0))
	put("AVI ")

	put("LIST")
	w.hdrlSizePos = pos()
	put(uint32(0))
	put("hdrl")

	put("avih")
	put(uint32(56))
	put(uint32(1000000 / w.fps)) // dwMicroSecPerFrame
	put(uint32(0))               // dwMaxBytesPerSec
	put(uint32(0))               // dwPaddingGranularity
	put(uint32(0x10))            // AVIF_HASINDEX
	w.avihFramesPos = pos()
	put(uint32(0)) // dwTotalFrames
	put(uint32(0)) // dwInitialFrames
	put(uint32(1)) // dwStreams
	w.avihMaxBufPos = pos()
	put(uint32(0)) // dwSuggestedBufferSize
	put(uint32(w.width))
	put(uint32(w.height))
	put(uint32(0))
	put(uint32(0))
	put(uint32(0))
	put(uint32(0))

	put("LIST")
	strlSizePos := pos()
	put(uint32(0))
	put("strl")

	put("strh")
	put(uint32(56))
	put("vids")
	put("MJPG")
	put(uint32(0)) // dwFlags
	put(uint16(0)) // wPriority
	put(uint16(0)) // wLanguage
	put(uint32(0)) // dwInitialFrames
	put(uint32(1)) // dwScale
	put(uint32(w.fps))
	put(uint32(0)) // dwStart
	w.strhLengthPos = pos()
	put(uint32(0)) // dwLength
	w.strhMaxBufPos = pos()
	put(uint32(0)) // dwSuggestedBufferSize
	put(uint32(0xFFFFFFFF))
	put(uint32(0)) // dwSampleSize
	put(uint16(0))
	put(uint16(0))
	put(uint16(w.width))
	put(uint16(w.height))

	put("strf")
	put(uint32(40))
	put(uint32(40)) // biSize
	put(uint32(w.width))
	put(uint32(w.height))
	put(uint16(1)) // biPlanes
	put(uint16(24))
	put("MJPG")
	put(uint32(w.width * w.height * 3))
	put(uint32(0))
	put(uint32(0))
	put(uint32(0))
	put(uint32(0))

	// 回填 strl 与 hdrl 列表长度（在内存里回填，头部一次写出）。
	binary.LittleEndian.PutUint32(buf[int(strlSizePos):], uint32(len(buf)-int(strlSizePos)-4))
	binary.LittleEndian.PutUint32(buf[int(w.hdrlSizePos):], uint32(len(buf)-int(w.hdrlSizePos)-4))

	put("LIST")
	w.moviSizePos = pos()
	put(uint32(0))
	w.moviPos = pos()
	put("movi")

	// 头部先在内存拼好，一次写入，避免多次小 IO。
	_, err := w.f.Write(buf)
	return err
}

// WriteJPEG 追加一帧 JPEG 数据。
func (w *Writer) WriteJPEG(frame []byte) error {
	if w.closed {
		return errors.New("录制已结束")
	}
	if len(frame) == 0 {
		return nil
	}
	cur, err := w.f.Seek(0, 2)
	if err != nil {
		return err
	}
	var hdr [8]byte
	copy(hdr[0:], "00dc")
	binary.LittleEndian.PutUint32(hdr[4:], uint32(len(frame)))
	if _, err := w.f.Write(hdr[:]); err != nil {
		return err
	}
	if _, err := w.f.Write(frame); err != nil {
		return err
	}
	if len(frame)%2 == 1 {
		if _, err := w.f.Write([]byte{0}); err != nil {
			return err
		}
	}
	if len(w.idx) < maxIndexEntries*16 {
		var e [16]byte
		copy(e[0:], "00dc")
		binary.LittleEndian.PutUint32(e[4:], 0x10) // AVIIF_KEYFRAME
		binary.LittleEndian.PutUint32(e[8:], uint32(cur-w.moviPos))
		binary.LittleEndian.PutUint32(e[12:], uint32(len(frame)))
		w.idx = append(w.idx, e[:]...)
	}
	if len(frame) > w.maxSize {
		w.maxSize = len(frame)
	}
	w.frames++
	return nil
}

// Close 追写索引并回填各段长度；可重复调用。
func (w *Writer) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	idxPos, err := w.f.Seek(0, 2)
	if err != nil {
		w.f.Close()
		return err
	}
	// movi 列表长度：从 'movi' 四字符码到 idx1 之前。
	if err := w.patchU32(w.moviSizePos, uint32(idxPos-w.moviPos)); err != nil {
		w.f.Close()
		return err
	}
	var head [8]byte
	copy(head[0:], "idx1")
	binary.LittleEndian.PutUint32(head[4:], uint32(len(w.idx)))
	if _, err := w.f.Write(head[:]); err != nil {
		w.f.Close()
		return err
	}
	if _, err := w.f.Write(w.idx); err != nil {
		w.f.Close()
		return err
	}
	end, err := w.f.Seek(0, 2)
	if err != nil {
		w.f.Close()
		return err
	}
	if err := w.patchU32(w.riffSizePos, uint32(end-8)); err != nil {
		w.f.Close()
		return err
	}
	if err := w.patchU32(w.avihFramesPos, w.frames); err != nil {
		w.f.Close()
		return err
	}
	if err := w.patchU32(w.strhLengthPos, w.frames); err != nil {
		w.f.Close()
		return err
	}
	if err := w.patchU32(w.avihMaxBufPos, uint32(w.maxSize)); err != nil {
		w.f.Close()
		return err
	}
	if err := w.patchU32(w.strhMaxBufPos, uint32(w.maxSize)); err != nil {
		w.f.Close()
		return err
	}
	return w.f.Close()
}

func (w *Writer) patchU32(pos int64, v uint32) error {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], v)
	_, err := w.f.WriteAt(b[:], pos)
	return err
}
