//go:build windows

package audio

import (
	"fmt"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	waveMapper         = 0xFFFFFFFF
	waveHeaderDoneFlag = 0x00000001
	// 播放队列上限约 500ms，超过后丢弃新数据以控制端到端延迟。
	maxQueuedDivisor = 2
)

var (
	winmmDLL = windows.NewLazySystemDLL("winmm.dll")

	procWaveOutOpen            = winmmDLL.NewProc("waveOutOpen")
	procWaveOutClose           = winmmDLL.NewProc("waveOutClose")
	procWaveOutPrepareHeader   = winmmDLL.NewProc("waveOutPrepareHeader")
	procWaveOutUnprepareHeader = winmmDLL.NewProc("waveOutUnprepareHeader")
	procWaveOutWrite           = winmmDLL.NewProc("waveOutWrite")
	procWaveOutReset           = winmmDLL.NewProc("waveOutReset")
)

// waveFormatPCM 对应 WAVEFORMATEX，CBSize 为 0 时即 18 字节短格式。
type waveFormatPCM struct {
	FormatTag      uint16
	Channels       uint16
	SamplesPerSec  uint32
	AvgBytesPerSec uint32
	BlockAlign     uint16
	BitsPerSample  uint16
	CBSize         uint16
}

// waveHdr 对应 WAVEHDR。
type waveHdr struct {
	Data          *byte
	BufferLength  uint32
	BytesRecorded uint32
	User          uintptr
	Flags         uint32
	Loops         uint32
	Next          *waveHdr
	Reserved      uintptr
}

var waveHdrSize = unsafe.Sizeof(waveHdr{})

type pcmBuf struct {
	hdr  waveHdr
	data []byte
}

// Player 基于 waveOut 的 PCM 播放器，内置有界抖动队列。
type Player struct {
	mu      sync.Mutex
	hwo     uintptr
	format  Format
	active  []*pcmBuf
	free    []*pcmBuf
	pending int
	stop    chan struct{}
	closed  bool
	gen     int
}

// NewPlayer 创建播放器，Start 前写入的数据会被忽略。
func NewPlayer() *Player { return &Player{} }

// Start 按给定格式打开播放设备；重复调用会重建队列。
func (p *Player) Start(f Format) error {
	if f.Bits != 16 || (f.Channels != 1 && f.Channels != 2) || f.Rate < 8000 || f.Rate > 192000 {
		return fmt.Errorf("不支持的播放格式: %d Hz / %d 声道 / %d bit", f.Rate, f.Channels, f.Bits)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closeLocked()

	wfx := waveFormatPCM{
		FormatTag:      1,
		Channels:       uint16(f.Channels),
		SamplesPerSec:  uint32(f.Rate),
		AvgBytesPerSec: uint32(f.Rate * f.Channels * 2),
		BlockAlign:     uint16(f.Channels * 2),
		BitsPerSample:  16,
	}
	var hwo uintptr
	r, _, _ := procWaveOutOpen.Call(
		uintptr(unsafe.Pointer(&hwo)), waveMapper,
		uintptr(unsafe.Pointer(&wfx)), 0, 0, 0)
	if int32(uint32(r)) != 0 {
		return fmt.Errorf("打开音频播放设备失败: MMRESULT 0x%08X", uint32(r))
	}

	p.gen++
	gen := p.gen
	stop := make(chan struct{})
	p.hwo = hwo
	p.format = f
	p.stop = stop
	p.closed = false
	p.pending = 0
	p.active = nil
	go p.reap(stop, gen)
	return nil
}

// Write 把一段 PCM16 数据排入播放队列，不阻塞调用方。
func (p *Player) Write(pcm []byte) {
	if len(pcm) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.hwo == 0 {
		return
	}
	maxPending := p.format.Rate * p.format.Channels * 2 / maxQueuedDivisor
	if p.pending+len(pcm) > maxPending {
		return
	}

	b := p.getBuf(len(pcm))
	copy(b.data, pcm)
	b.hdr = waveHdr{Data: &b.data[0], BufferLength: uint32(len(b.data))}
	if r, _, _ := procWaveOutPrepareHeader.Call(p.hwo, uintptr(unsafe.Pointer(&b.hdr)), waveHdrSize); int32(uint32(r)) != 0 {
		p.putBuf(b)
		return
	}
	if r, _, _ := procWaveOutWrite.Call(p.hwo, uintptr(unsafe.Pointer(&b.hdr)), waveHdrSize); int32(uint32(r)) != 0 {
		_, _, _ = procWaveOutUnprepareHeader.Call(p.hwo, uintptr(unsafe.Pointer(&b.hdr)), waveHdrSize)
		p.putBuf(b)
		return
	}
	p.pending += len(b.data)
	p.active = append(p.active, b)
}

// Close 停止播放并释放设备。
func (p *Player) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closeLocked()
}

func (p *Player) closeLocked() {
	if p.hwo == 0 {
		return
	}
	p.closed = true
	if p.stop != nil {
		close(p.stop)
		p.stop = nil
	}
	_, _, _ = procWaveOutReset.Call(p.hwo)
	for _, b := range p.active {
		_, _, _ = procWaveOutUnprepareHeader.Call(p.hwo, uintptr(unsafe.Pointer(&b.hdr)), waveHdrSize)
	}
	p.active = nil
	p.free = nil
	p.pending = 0
	_, _, _ = procWaveOutClose.Call(p.hwo)
	p.hwo = 0
}

func (p *Player) reap(stop chan struct{}, gen int) {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			p.mu.Lock()
			if p.closed || p.gen != gen {
				p.mu.Unlock()
				return
			}
			keep := p.active[:0]
			for _, b := range p.active {
				if b.hdr.Flags&waveHeaderDoneFlag == 0 {
					keep = append(keep, b)
					continue
				}
				_, _, _ = procWaveOutUnprepareHeader.Call(p.hwo, uintptr(unsafe.Pointer(&b.hdr)), waveHdrSize)
				p.pending -= len(b.data)
				p.putBuf(b)
			}
			p.active = keep
			p.mu.Unlock()
		}
	}
}

func (p *Player) getBuf(n int) *pcmBuf {
	if k := len(p.free); k > 0 {
		b := p.free[k-1]
		p.free = p.free[:k-1]
		if cap(b.data) >= n {
			b.data = b.data[:n]
		} else {
			b.data = make([]byte, n)
		}
		b.hdr = waveHdr{}
		return b
	}
	return &pcmBuf{data: make([]byte, n)}
}

func (p *Player) putBuf(b *pcmBuf) {
	b.hdr = waveHdr{}
	if len(p.free) < 16 {
		p.free = append(p.free, b)
	}
}

// Format 返回当前播放格式，未启动时为零值。
func (p *Player) Format() Format {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.format
}
