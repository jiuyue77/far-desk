//go:build windows

package audio

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"math"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// WASAPI 常量与接口虚表序号（IUnknown 占 0~2）。
const (
	coCLSCTXAll = 23
	coInitMTA   = 2

	eRender  = 0
	eConsole = 0

	vtRelease = 2

	vtEnumGetDefaultEndpoint = 4
	vtDeviceActivate         = 3

	vtAudioClientInitialize   = 3
	vtAudioClientGetMixFormat = 8
	vtAudioClientStart        = 10
	vtAudioClientStop         = 11
	vtAudioClientGetService   = 14

	vtCaptureGetBuffer     = 3
	vtCaptureReleaseBuffer = 4

	shareModeShared         = 0
	streamFlagsLoopback     = 0x00020000
	audioBufferDuration100s = 2_000_000 // 200ms
	bufferFlagSilent        = 0x2
)

var (
	ole32DLL = windows.NewLazySystemDLL("ole32.dll")

	procCoInitializeEx   = ole32DLL.NewProc("CoInitializeEx")
	procCoCreateInstance = ole32DLL.NewProc("CoCreateInstance")
	procCoUninitialize   = ole32DLL.NewProc("CoUninitialize")
	procCoTaskMemFree    = ole32DLL.NewProc("CoTaskMemFree")
)

var (
	clsidMMDeviceEnumerator = windows.GUID{Data1: 0xBCDE0395, Data2: 0xE52F, Data3: 0x467C,
		Data4: [8]byte{0x8E, 0x3D, 0xC4, 0x57, 0x92, 0x91, 0x69, 0x2E}}
	iidIMMDeviceEnumerator = windows.GUID{Data1: 0xA95664D2, Data2: 0x9614, Data3: 0x4F35,
		Data4: [8]byte{0xA7, 0x46, 0xDE, 0x8D, 0xB6, 0x36, 0x17, 0xE6}}
	iidIAudioClient = windows.GUID{Data1: 0x1CB9AD4C, Data2: 0xDBFA, Data3: 0x4C32,
		Data4: [8]byte{0xB1, 0x78, 0xC2, 0xF5, 0x68, 0xA7, 0x03, 0xB2}}
	iidIAudioCaptureClient = windows.GUID{Data1: 0xC8ADBD64, Data2: 0xE71E, Data3: 0x48A0,
		Data4: [8]byte{0xA4, 0xDE, 0x18, 0x5C, 0x39, 0x5C, 0xD3, 0x17}}
	ksSubtypeIEEEFloat = windows.GUID{Data1: 0x00000003, Data2: 0x0000, Data3: 0x0010,
		Data4: [8]byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71}}
)

// waveFormatExtensible 对应 WAVEFORMATEXTENSIBLE（前 18 字节与 WAVEFORMATEX 相同）。
type waveFormatExtensible struct {
	FormatTag      uint16
	Channels       uint16
	SamplesPerSec  uint32
	AvgBytesPerSec uint32
	BlockAlign     uint16
	BitsPerSample  uint16
	CBSize         uint16
	ValidBits      uint16
	ChannelMask    uint32
	SubFormat      windows.GUID
}

var errNilCOM = errors.New("COM 接口指针为空")

// comCall 调用 COM 方法，负 HRESULT 转为 error。
func comCall(obj uintptr, index int, args ...uintptr) error {
	if obj == 0 {
		return errNilCOM
	}
	vtbl := *(*uintptr)(unsafe.Pointer(obj))
	fn := *(*uintptr)(unsafe.Pointer(vtbl + uintptr(index)*unsafe.Sizeof(uintptr(0))))
	full := make([]uintptr, 0, len(args)+1)
	full = append(full, obj)
	full = append(full, args...)
	r, _, _ := syscall.SyscallN(fn, full...)
	if int32(uint32(r)) < 0 {
		return fmt.Errorf("HRESULT 0x%08X", uint32(r))
	}
	return nil
}

func comRelease(obj uintptr) {
	if obj != 0 {
		_ = comCall(obj, vtRelease)
	}
}

func coCreateInstance(clsid, iid *windows.GUID, out *uintptr) error {
	r, _, _ := procCoCreateInstance.Call(
		uintptr(unsafe.Pointer(clsid)), 0, coCLSCTXAll,
		uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(out)))
	if int32(uint32(r)) < 0 {
		return fmt.Errorf("HRESULT 0x%08X", uint32(r))
	}
	return nil
}

// Capture 一次系统声音环回采集会话。
type Capture struct {
	stop chan struct{}
	done chan struct{}
	once sync.Once
}

// StartCapture 打开默认播放设备的环回采集，回调按 20ms 分块返回 PCM16。
// 返回后采集在独立线程运行；Stop 会等待线程清理完成。
func StartCapture(onFrame func(Format, []byte) error) (*Capture, error) {
	c := &Capture{stop: make(chan struct{}), done: make(chan struct{})}
	ready := make(chan error, 1)
	go c.run(onFrame, ready)
	if err := <-ready; err != nil {
		<-c.done
		return nil, err
	}
	return c, nil
}

// Stop 停止采集并释放 COM 资源，可重复调用。
func (c *Capture) Stop() {
	if c == nil {
		return
	}
	c.once.Do(func() { close(c.stop) })
	<-c.done
}

func (c *Capture) run(onFrame func(Format, []byte) error, ready chan<- error) {
	// WASAPI 对象与调用线程绑定，固定在当前 OS 线程创建和使用。
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(c.done)

	_, _, _ = procCoInitializeEx.Call(0, coInitMTA)
	defer procCoUninitialize.Call()

	st, err := newLoopback()
	if err != nil {
		ready <- err
		return
	}
	defer st.close()
	ready <- nil

	format := Format{Rate: int(st.rate), Channels: st.outChannels, Bits: 16}
	framesPerChunk := int(st.rate) / (1000 / ChunkMS)
	if framesPerChunk <= 0 {
		framesPerChunk = 480
	}
	chunkBytes := framesPerChunk * format.Channels * 2
	pending := make([]byte, 0, chunkBytes*2)

	for {
		select {
		case <-c.stop:
			return
		default:
		}
		pcm, err := st.read()
		if err != nil {
			log.Printf("音频环回采集中断: %v", err)
			return
		}
		if len(pcm) == 0 {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		pending = append(pending, pcm...)
		for len(pending) >= chunkBytes {
			chunk := make([]byte, chunkBytes)
			copy(chunk, pending[:chunkBytes])
			pending = pending[chunkBytes:]
			if err := onFrame(format, chunk); err != nil {
				log.Printf("发送音频失败: %v", err)
				return
			}
		}
		// 网络阻塞时丢弃积压，避免播放端延迟持续膨胀。
		if len(pending) > chunkBytes*4 {
			pending = pending[:0]
		}
	}
}

// loopback 默认播放设备的 WASAPI 环回客户端。
type loopback struct {
	enum, device, client, capture uintptr

	rate        uint32
	inChannels  int
	outChannels int
	inBits      int
	inFloat     bool
}

func newLoopback() (*loopback, error) {
	l := &loopback{}
	var enum uintptr
	if err := coCreateInstance(&clsidMMDeviceEnumerator, &iidIMMDeviceEnumerator, &enum); err != nil {
		return nil, fmt.Errorf("创建音频设备枚举器失败: %w", err)
	}
	l.enum = enum
	ok := false
	defer func() {
		if !ok {
			l.close()
		}
	}()

	if err := comCall(l.enum, vtEnumGetDefaultEndpoint, eRender, eConsole,
		uintptr(unsafe.Pointer(&l.device))); err != nil {
		return nil, fmt.Errorf("获取默认播放设备失败: %w", err)
	}
	if err := comCall(l.device, vtDeviceActivate,
		uintptr(unsafe.Pointer(&iidIAudioClient)), coCLSCTXAll, 0,
		uintptr(unsafe.Pointer(&l.client))); err != nil {
		return nil, fmt.Errorf("激活音频客户端失败: %w", err)
	}

	var mix *waveFormatExtensible
	if err := comCall(l.client, vtAudioClientGetMixFormat,
		uintptr(unsafe.Pointer(&mix))); err != nil {
		return nil, fmt.Errorf("获取设备混音格式失败: %w", err)
	}
	if mix == nil {
		return nil, errors.New("设备混音格式为空")
	}
	defer procCoTaskMemFree.Call(uintptr(unsafe.Pointer(mix)))

	// WAVEFORMATEX 可能是 18 字节短格式，按 cbSize 拷贝到固定大小结构再读扩展字段。
	rawLen := 18 + int(mix.CBSize)
	raw := unsafe.Slice((*byte)(unsafe.Pointer(mix)), rawLen)
	buf := make([]byte, unsafe.Sizeof(waveFormatExtensible{}))
	copy(buf, raw)
	wfx := (*waveFormatExtensible)(unsafe.Pointer(&buf[0]))

	if wfx.Channels == 0 || wfx.SamplesPerSec < 8000 || wfx.SamplesPerSec > 192000 {
		return nil, fmt.Errorf("设备音频格式异常: %d Hz / %d 声道", wfx.SamplesPerSec, wfx.Channels)
	}
	l.rate = wfx.SamplesPerSec
	l.inChannels = int(wfx.Channels)
	l.inBits = int(wfx.BitsPerSample)
	l.outChannels = l.inChannels
	if l.outChannels > 2 {
		l.outChannels = 2
	}
	switch {
	case wfx.FormatTag == 3: // WAVE_FORMAT_IEEE_FLOAT
		l.inFloat = true
		if l.inBits != 32 {
			return nil, fmt.Errorf("不支持的浮点音频位宽: %d", l.inBits)
		}
	case wfx.FormatTag == 0xFFFE && mix.CBSize >= 22:
		l.inFloat = wfx.SubFormat == ksSubtypeIEEEFloat
		if l.inFloat && l.inBits != 32 {
			return nil, fmt.Errorf("不支持的浮点音频位宽: %d", l.inBits)
		}
	case wfx.FormatTag == 1: // WAVE_FORMAT_PCM
	default:
		return nil, fmt.Errorf("不支持的音频编码格式: 0x%X", wfx.FormatTag)
	}
	if !l.inFloat && l.inBits != 16 && l.inBits != 24 && l.inBits != 32 {
		return nil, fmt.Errorf("不支持的 PCM 位宽: %d", l.inBits)
	}

	if err := comCall(l.client, vtAudioClientInitialize,
		shareModeShared, streamFlagsLoopback, audioBufferDuration100s, 0,
		uintptr(unsafe.Pointer(mix)), 0); err != nil {
		return nil, fmt.Errorf("初始化环回采集失败: %w", err)
	}
	if err := comCall(l.client, vtAudioClientGetService,
		uintptr(unsafe.Pointer(&iidIAudioCaptureClient)),
		uintptr(unsafe.Pointer(&l.capture))); err != nil {
		return nil, fmt.Errorf("获取采集客户端失败: %w", err)
	}
	if err := comCall(l.client, vtAudioClientStart); err != nil {
		return nil, fmt.Errorf("启动环回采集失败: %w", err)
	}
	ok = true
	return l, nil
}

// read 取走当前可读的全部数据并转换成 PCM16；无数据时返回空切片。
func (l *loopback) read() ([]byte, error) {
	var data *byte
	var frames uint32
	var flags uint32
	if err := comCall(l.capture, vtCaptureGetBuffer,
		uintptr(unsafe.Pointer(&data)),
		uintptr(unsafe.Pointer(&frames)),
		uintptr(unsafe.Pointer(&flags)), 0, 0); err != nil {
		return nil, err
	}
	if frames == 0 {
		return nil, nil
	}
	defer comCall(l.capture, vtCaptureReleaseBuffer, uintptr(frames))

	out := make([]byte, int(frames)*l.outChannels*2)
	if flags&bufferFlagSilent != 0 || data == nil {
		return out, nil
	}
	src := unsafe.Slice(data, int(frames)*l.inChannels*(l.inBits/8))
	l.convert(out, src)
	return out, nil
}

// convert 把设备混音格式转换成 16bit PCM，多于双声道时只保留前两路。
func (l *loopback) convert(dst, src []byte) {
	inCh, outCh := l.inChannels, l.outChannels
	frames := len(src) / (inCh * (l.inBits / 8))
	for i := 0; i < frames; i++ {
		for ch := 0; ch < outCh; ch++ {
			srcCh := ch
			if srcCh >= inCh {
				srcCh = inCh - 1
			}
			idx := i*inCh + srcCh
			var v int16
			switch {
			case l.inFloat:
				f := math.Float32frombits(binary.LittleEndian.Uint32(src[idx*4:]))
				if f > 1 {
					f = 1
				} else if f < -1 {
					f = -1
				}
				v = int16(f * 32767)
			case l.inBits == 16:
				v = int16(binary.LittleEndian.Uint16(src[idx*2:]))
			case l.inBits == 24:
				b := src[idx*3:]
				x := int32(b[0]) | int32(b[1])<<8 | int32(b[2])<<16
				if x&0x800000 != 0 {
					x |= ^0xFFFFFF
				}
				v = int16(x >> 8)
			default: // 32bit PCM
				x := int32(binary.LittleEndian.Uint32(src[idx*4:]))
				v = int16(x >> 16)
			}
			o := (i*outCh + ch) * 2
			binary.LittleEndian.PutUint16(dst[o:], uint16(v))
		}
	}
}

func (l *loopback) close() {
	if l.client != 0 {
		_ = comCall(l.client, vtAudioClientStop)
	}
	comRelease(l.capture)
	comRelease(l.client)
	comRelease(l.device)
	comRelease(l.enum)
	l.capture, l.client, l.device, l.enum = 0, 0, 0, 0
}
