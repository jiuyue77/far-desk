//go:build windows

// Package mf 封装 Media Foundation 的 H.264/H.265 硬件编解码。
//
// 只走 COM vtable，不依赖 CGO 与外部 DLL；所有 Media Foundation 调用都固定在
// 一条常驻的 MTA 线程上执行——Go 协程会在系统线程间迁移，而 COM 套间属于线程，
// 直接在主循环里调用会出现「第一次成功、之后随机失败」。
package mf

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// MFVersion MF_VERSION：MF_SDK_VERSION(2) << 16 | MF_API_VERSION(0x70)
const mfVersion = 0x00020070

// mfStartupFull 加载完整 Media Foundation（含编解码组件），单次启动成本可忽略。
const mfStartupFull = 0x00000000

const (
	mfstartupLite = 0x00002000

	coinitMultithreaded = 0x0

	// MFT 枚举标志
	mftEnumFlagSyncMFT       = 0x00000001
	mftEnumFlagHardware      = 0x00000004
	mftEnumFlagSortAndFilter = 0x00000040

	// MFT_MESSAGE_TYPE
	mftMessageNotifyBeginStreaming = 0x10000000
	mftMessageNotifyEndStreaming   = 0x10000001
	mftMessageNotifyEndOfStream    = 0x10000002
	mftMessageNotifyStartOfStream  = 0x10000003
	mftMessageCommandDrain         = 0x00000001

	// MFT_OUTPUT_STREAM_INFO.dwFlags
	mftOutputStreamProvidesSamples   = 0x00000100
	mftOutputStreamCanProvideSamples = 0x00000200

	// MF_MT_INTERLACE_MODE
	mfVideoInterlaceProgressive = 2

	// IMFMediaEventGenerator::GetEvent 标志
	mfEventFlagNoWait = 0x00000001

	// MFVideoFormat / MFMediaType 等 GUID 的 Data4 固定后缀：{0000-0010-8000-00AA00389B71}
)

// HRESULT
const (
	sOK                       = 0x00000000
	eNotImpl                  = 0x80004001
	rpcEChangedMode           = 0x80010106
	mfENotAccepting           = 0xC00D36B5
	mfETransformNeedMoreInput = 0xC00D6D72
	mfETransformStreamChange  = 0xC00D6D61
)

// COM vtable 方法序号（IUnknown 的 QueryInterface/AddRef/Release 为 0/1/2）。
const (
	vtQueryInterface = 0
	vtRelease        = 2

	// IMFAttributes（IMFSample / IMFActivate / IMFMediaType 都继承它）
	vtGetUINT32   = 7
	vtGetUINT64   = 8
	vtGetGUID     = 10
	vtGetBlobSize = 14
	vtGetBlob     = 15
	vtSetUINT32   = 21
	vtSetUINT64   = 22
	vtSetGUID     = 24
	vtSetBlob     = 26

	// IMFActivate
	vtActivateObject = 33

	// IMFTransform
	vtGetStreamCount         = 4
	vtGetStreamIDs           = 5
	vtGetInputStreamInfo     = 6
	vtGetOutputStreamInfo    = 7
	vtGetAttributes          = 8
	vtGetInputAvailableType  = 13
	vtGetOutputAvailableType = 14
	vtSetInputType           = 15
	vtSetOutputType          = 16
	vtGetOutputCurrentType   = 18
	vtGetOutputStatus        = 20
	vtProcessMessage         = 23
	vtProcessInput           = 24
	vtProcessOutput          = 25

	// IMFMediaEventGenerator
	vtGetEvent = 3

	// IMFMediaEvent（继承 IMFAttributes，GetType/GetStatus 位于属性方法之后）
	vtEventGetType   = 33
	vtEventGetStatus = 35

	// MediaEventType
	meError               = 1
	meTransformHaveOutput = 602

	// IMFSample
	vtSetSampleTime             = 36
	vtSetSampleDuration         = 38
	vtConvertToContiguousBuffer = 41
	vtAddBuffer                 = 42

	// IMFMediaBuffer
	vtLock             = 3
	vtUnlock           = 4
	vtGetCurrentLength = 5
	vtSetCurrentLength = 6
)

var (
	mfplatDLL = windows.NewLazySystemDLL("mfplat.dll")
	ole32DLL  = windows.NewLazySystemDLL("ole32.dll")

	procMFStartup            = mfplatDLL.NewProc("MFStartup")
	procMFShutdown           = mfplatDLL.NewProc("MFShutdown")
	procMFCreateAttributes   = mfplatDLL.NewProc("MFCreateAttributes")
	procMFCreateMediaType    = mfplatDLL.NewProc("MFCreateMediaType")
	procMFCreateSample       = mfplatDLL.NewProc("MFCreateSample")
	procMFCreateMemoryBuffer = mfplatDLL.NewProc("MFCreateMemoryBuffer")
	procMFTEnumEx            = mfplatDLL.NewProc("MFTEnumEx")
	procCoInitializeEx       = ole32DLL.NewProc("CoInitializeEx")
	procCoUninitialize       = ole32DLL.NewProc("CoUninitialize")
	procCoTaskMemFree        = ole32DLL.NewProc("CoTaskMemFree")
	procCoCreateInstance     = ole32DLL.NewProc("CoCreateInstance")
)

// 媒体类型与属性 GUID
var (
	mfMediaTypeVideo  = windows.GUID{Data1: 0x73646976, Data2: 0x0000, Data3: 0x0010, Data4: [8]byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71}}
	mfVideoFormatH264 = windows.GUID{Data1: 0x34363248, Data2: 0x0000, Data3: 0x0010, Data4: [8]byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71}}
	mfVideoFormatHEVC = windows.GUID{Data1: 0x43564548, Data2: 0x0000, Data3: 0x0010, Data4: [8]byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71}}
	mfVideoFormatNV12 = windows.GUID{Data1: 0x3231564E, Data2: 0x0000, Data3: 0x0010, Data4: [8]byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71}}

	mfMTMajorType     = windows.GUID{Data1: 0x48EBA18E, Data2: 0xF8C9, Data3: 0x4687, Data4: [8]byte{0xBF, 0x11, 0x0A, 0x74, 0xC9, 0xF9, 0x6A, 0x8F}}
	mfMTSubtype       = windows.GUID{Data1: 0xF7E34C9A, Data2: 0x42E8, Data3: 0x4714, Data4: [8]byte{0xB7, 0x4B, 0xCB, 0x29, 0xD7, 0x2C, 0x35, 0xE5}}
	mfMTFrameSize     = windows.GUID{Data1: 0x1652C33D, Data2: 0xD6B2, Data3: 0x4012, Data4: [8]byte{0xB8, 0x34, 0x72, 0x03, 0x08, 0x49, 0xA3, 0x7D}}
	mfMTFrameRate     = windows.GUID{Data1: 0xC459A2E8, Data2: 0x3D2C, Data3: 0x4E44, Data4: [8]byte{0xB1, 0x32, 0xFE, 0xE5, 0x15, 0x6C, 0x7B, 0xB0}}
	mfMTPixelAspect   = windows.GUID{Data1: 0xC6376A1E, Data2: 0x8D0A, Data3: 0x4027, Data4: [8]byte{0xBE, 0x45, 0x6D, 0x9A, 0x0A, 0xD3, 0x9B, 0xB6}}
	mfMTInterlaceMode = windows.GUID{Data1: 0xE2724BB8, Data2: 0xE676, Data3: 0x4806, Data4: [8]byte{0xB4, 0xB2, 0xA8, 0xD6, 0xEF, 0xB4, 0x4C, 0xCD}}
	mfMTAvgBitrate    = windows.GUID{Data1: 0x20332624, Data2: 0xFB0D, Data3: 0x4D9E, Data4: [8]byte{0xBD, 0x0D, 0xCB, 0xF6, 0x78, 0x6C, 0x10, 0x2E}}
	mfMTSeqHeader     = windows.GUID{Data1: 0x3C036DE7, Data2: 0x3AD0, Data3: 0x4C9E, Data4: [8]byte{0x92, 0x16, 0xEE, 0x6D, 0x6A, 0xC2, 0x1C, 0xB3}}
	mfMTDefaultStride = windows.GUID{Data1: 0x644B4E48, Data2: 0x1E02, Data3: 0x4516, Data4: [8]byte{0xB0, 0xEB, 0xC0, 0x1C, 0xA9, 0xD4, 0x9A, 0x45}}

	mfTransformAsyncUnlock = windows.GUID{Data1: 0xE5666D6B, Data2: 0x3422, Data3: 0x4EB6, Data4: [8]byte{0xA4, 0x21, 0xDA, 0x7D, 0xB1, 0xF8, 0xE2, 0x07}}
	mfTransformAsync       = windows.GUID{Data1: 0xF81A699A, Data2: 0x649A, Data3: 0x497D, Data4: [8]byte{0x8C, 0x73, 0x29, 0xF8, 0xFE, 0xD6, 0xAD, 0x7A}}
	mfLowLatency           = windows.GUID{Data1: 0x9C27891A, Data2: 0xED7A, Data3: 0x40E1, Data4: [8]byte{0x88, 0xE8, 0xB2, 0x27, 0x27, 0xA0, 0x24, 0xEE}}
	mfSampleExtCleanPoint  = windows.GUID{Data1: 0x9CDF01D8, Data2: 0xA0F0, Data3: 0x43BA, Data4: [8]byte{0xB0, 0x77, 0xEA, 0xA0, 0x6C, 0xBD, 0x72, 0x8A}}

	iidIMFTransform           = windows.GUID{Data1: 0xBF94C121, Data2: 0x5B05, Data3: 0x4E6F, Data4: [8]byte{0x80, 0x00, 0xBA, 0x59, 0x89, 0x61, 0x41, 0x4D}}
	iidIMFMediaEventGenerator = windows.GUID{Data1: 0x2CD0BD52, Data2: 0xBCD5, Data3: 0x4B89, Data4: [8]byte{0xB6, 0x2C, 0xEA, 0xDC, 0x0C, 0x03, 0x1E, 0x7D}}

	// CLSID_CMSH264DecoderMFT：系统自带的 H.264 解码器。
	clsidMSH264Decoder = windows.GUID{Data1: 0x62CE7E72, Data2: 0x4C71, Data3: 0x4D20, Data4: [8]byte{0xB1, 0x5D, 0x45, 0x28, 0x31, 0xA8, 0x7D, 0x9D}}

	mftCategoryVideoEncoder = windows.GUID{Data1: 0xF79EAC7D, Data2: 0xE545, Data3: 0x4387, Data4: [8]byte{0xBD, 0xEE, 0xD6, 0x47, 0xD7, 0xBD, 0xE4, 0x2A}}
	mftCategoryVideoDecoder = windows.GUID{Data1: 0xD6C02D4B, Data2: 0x6833, Data3: 0x45B4, Data4: [8]byte{0x97, 0x1A, 0x05, 0xA4, 0xB0, 0x4B, 0xAB, 0x91}}
)

// mftOutputStreamInfo 对应 MFT_OUTPUT_STREAM_INFO。
type mftOutputStreamInfo struct {
	Flags     uint32
	Size      uint32
	Alignment uint32
}

// mftOutputDataBuffer 对应 MFT_OUTPUT_DATA_BUFFER；字段顺序保证 32/64 位下布局一致。
type mftOutputDataBuffer struct {
	StreamID uint32
	Sample   uintptr
	Status   uint32
	Events   uintptr
}

// hresultError 保留原始 HRESULT，便于对 MF_E_* 做分支。
type hresultError uint32

func (e hresultError) Error() string { return fmt.Sprintf("HRESULT 0x%08X", uint32(e)) }

func hresErr(hr uintptr) error {
	if int32(uint32(hr)) < 0 {
		return hresultError(uint32(hr))
	}
	return nil
}

func hrCode(err error) uint32 {
	var he hresultError
	if errors.As(err, &he) {
		return uint32(he)
	}
	return 0
}

// comVtbl 取 COM 接口第 index 个方法地址。
func comVtbl(obj uintptr, index int) uintptr {
	vtbl := *(*uintptr)(unsafe.Pointer(obj))
	return *(*uintptr)(unsafe.Pointer(vtbl + uintptr(index)*unsafe.Sizeof(uintptr(0))))
}

// rawCall 调用 COM 方法并原样返回 HRESULT。
func rawCall(obj uintptr, index int, args ...uintptr) uintptr {
	if obj == 0 {
		return 0x80004003 // E_POINTER
	}
	fn := comVtbl(obj, index)
	full := make([]uintptr, 0, len(args)+1)
	full = append(full, obj)
	full = append(full, args...)
	r, _, _ := syscall.SyscallN(fn, full...)
	return r
}

func comCall(obj uintptr, index int, args ...uintptr) error {
	return hresErr(rawCall(obj, index, args...))
}

func comRelease(obj uintptr) {
	if obj != 0 {
		rawCall(obj, vtRelease)
	}
}

func comQuery(obj uintptr, iid *windows.GUID, out *uintptr) error {
	return comCall(obj, vtQueryInterface, uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(out)))
}

// u64 把 64 位参数拆成调用所需的字长；32 位进程里 __int64 占两个栈槽。
func u64(v uint64) []uintptr {
	if unsafe.Sizeof(uintptr(0)) == 4 {
		return []uintptr{uintptr(uint32(v)), uintptr(uint32(v >> 32))}
	}
	return []uintptr{uintptr(v)}
}

func packSize(w, h int) uint64 { return uint64(uint32(w))<<32 | uint64(uint32(h)) }
func packRate(n, d int) uint64 { return uint64(uint32(n))<<32 | uint64(uint32(d)) }

// attrSetU32 / attrSetU64 / attrSetGUID 设置 IMFAttributes 属性。
func attrSetU32(attr uintptr, key *windows.GUID, v uint32) error {
	return comCall(attr, vtSetUINT32, uintptr(unsafe.Pointer(key)), uintptr(v))
}

func attrSetU64(attr uintptr, key *windows.GUID, v uint64) error {
	args := append([]uintptr{uintptr(unsafe.Pointer(key))}, u64(v)...)
	return comCall(attr, vtSetUINT64, args...)
}

func attrSetGUID(attr uintptr, key, val *windows.GUID) error {
	return comCall(attr, vtSetGUID, uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(val)))
}

// attrSetBlob 写入二进制属性（如解码器要求的 MPEG 序列头）。
func attrSetBlob(attr uintptr, key *windows.GUID, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	return comCall(attr, vtSetBlob, uintptr(unsafe.Pointer(key)),
		uintptr(unsafe.Pointer(&data[0])), uintptr(uint32(len(data))))
}

func attrGetU32(attr uintptr, key *windows.GUID) (uint32, error) {
	var v uint32
	err := comCall(attr, vtGetUINT32, uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(&v)))
	return v, err
}

func attrGetU64(attr uintptr, key *windows.GUID) (uint64, error) {
	var v uint64
	err := comCall(attr, vtGetUINT64, uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(&v)))
	return v, err
}

func attrGetGUID(attr uintptr, key *windows.GUID) (windows.GUID, error) {
	var v windows.GUID
	err := comCall(attr, vtGetGUID, uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(&v)))
	return v, err
}

// attrGetBlob 读取二进制属性（如 MPEG 序列头）。
func attrGetBlob(attr uintptr, key *windows.GUID) []byte {
	var n uint32
	if comCall(attr, vtGetBlobSize, uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(&n))) != nil || n == 0 {
		return nil
	}
	buf := make([]byte, n)
	if comCall(attr, vtGetBlob, uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(&buf[0])), uintptr(n), 0) != nil {
		return nil
	}
	return buf
}

// mediaTypeSize 读取媒体类型里的 MF_MT_FRAME_SIZE。
func mediaTypeSize(t uintptr) (int, int, bool) {
	v, err := attrGetU64(t, &mfMTFrameSize)
	if err != nil {
		return 0, 0, false
	}
	return int(uint32(v >> 32)), int(uint32(v)), true
}

func mediaTypeSubtype(t uintptr) (windows.GUID, bool) {
	g, err := attrGetGUID(t, &mfMTSubtype)
	return g, err == nil
}

func guidEqual(a, b windows.GUID) bool { return a == b }

func createMediaType() (uintptr, error) {
	var p uintptr
	r, _, _ := procMFCreateMediaType.Call(uintptr(unsafe.Pointer(&p)))
	if err := hresErr(r); err != nil {
		return 0, err
	}
	return p, nil
}

func createAttributes(n int) (uintptr, error) {
	var p uintptr
	r, _, _ := procMFCreateAttributes.Call(uintptr(unsafe.Pointer(&p)), uintptr(n))
	if err := hresErr(r); err != nil {
		return 0, err
	}
	return p, nil
}

func createSample() (uintptr, error) {
	var p uintptr
	r, _, _ := procMFCreateSample.Call(uintptr(unsafe.Pointer(&p)))
	if err := hresErr(r); err != nil {
		return 0, err
	}
	return p, nil
}

func createBuffer(size int) (uintptr, error) {
	var p uintptr
	if size < 1 {
		size = 1
	}
	r, _, _ := procMFCreateMemoryBuffer.Call(uintptr(uint32(size)), uintptr(unsafe.Pointer(&p)))
	if err := hresErr(r); err != nil {
		return 0, err
	}
	return p, nil
}

// sampleFromBytes 把一段字节包装成 IMFSample（含时间戳）。
func sampleFromBytes(data []byte, ts, dur int64) (uintptr, error) {
	sample, err := createSample()
	if err != nil {
		return 0, err
	}
	buf, err := createBuffer(len(data))
	if err != nil {
		comRelease(sample)
		return 0, err
	}
	var p *byte
	if err := comCall(buf, vtLock, uintptr(unsafe.Pointer(&p)), 0, 0); err != nil {
		comRelease(buf)
		comRelease(sample)
		return 0, err
	}
	if len(data) > 0 {
		copy(unsafe.Slice(p, len(data)), data)
	}
	comCall(buf, vtUnlock)
	comCall(buf, vtSetCurrentLength, uintptr(uint32(len(data))))
	if err := comCall(sample, vtAddBuffer, buf); err != nil {
		comRelease(buf)
		comRelease(sample)
		return 0, err
	}
	comRelease(buf) // sample 已持有引用
	args := u64(uint64(ts))
	_ = comCall(sample, vtSetSampleTime, args...)
	args = u64(uint64(dur))
	_ = comCall(sample, vtSetSampleDuration, args...)
	return sample, nil
}

// sampleBytes 读取 IMFSample 的输出字节（不含持有的 COM 对象）。
func sampleBytes(sample uintptr) ([]byte, bool) {
	var buf uintptr
	if comCall(sample, vtConvertToContiguousBuffer, uintptr(unsafe.Pointer(&buf))) != nil || buf == 0 {
		return nil, false
	}
	defer comRelease(buf)
	var n uint32
	if comCall(buf, vtGetCurrentLength, uintptr(unsafe.Pointer(&n))) != nil || n == 0 {
		return nil, false
	}
	var p *byte
	if comCall(buf, vtLock, uintptr(unsafe.Pointer(&p)), 0, 0) != nil || p == nil {
		return nil, false
	}
	out := make([]byte, n)
	copy(out, unsafe.Slice(p, int(n)))
	comCall(buf, vtUnlock)
	return out, true
}

func sampleIsKey(sample uintptr) bool {
	v, err := attrGetU32(sample, &mfSampleExtCleanPoint)
	return err == nil && v != 0
}

// ---- 常驻 MTA 线程 ----

var (
	comOnce sync.Once
	comCh   chan func()
	comErr  error
)

// comDo 把 fn 投递到常驻 MTA 线程同步执行。
func comDo(fn func()) error {
	comOnce.Do(startCOM)
	if comErr != nil {
		return comErr
	}
	done := make(chan struct{})
	comCh <- func() {
		defer close(done)
		fn()
	}
	<-done
	return nil
}

func startCOM() {
	comCh = make(chan func(), 8)
	ready := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if r, _, _ := procCoInitializeEx.Call(0, coinitMultithreaded); int32(uint32(r)) < 0 && uint32(r) != rpcEChangedMode {
			ready <- fmt.Errorf("CoInitializeEx 失败: HRESULT 0x%08X", uint32(r))
			return
		}
		if r, _, _ := procMFStartup.Call(uintptr(mfVersion), uintptr(mfStartupFull)); int32(uint32(r)) < 0 {
			ready <- fmt.Errorf("MFStartup 失败: HRESULT 0x%08X", uint32(r))
			return
		}
		ready <- nil
		for fn := range comCh {
			fn()
		}
		procMFShutdown.Call()
		procCoUninitialize.Call()
	}()
	comErr = <-ready
}

// ready 判断 Media Foundation 是否可用（缺失时全部调用返回错误）。
func ready() error {
	comOnce.Do(startCOM)
	return comErr
}

// packTypeInfo 对应 MFT_REGISTER_TYPE_INFO。
type packTypeInfo struct {
	Major windows.GUID
	Sub   windows.GUID
}

// enumTransforms 枚举 MFT，返回 IMFActivate 列表（调用方负责 Release）。
func enumTransforms(category windows.GUID, flags uint32, in, out *packTypeInfo) ([]uintptr, error) {
	if err := ready(); err != nil {
		return nil, err
	}
	var list uintptr
	var count uint32
	r, _, _ := syscall.SyscallN(procMFTEnumEx.Addr(),
		uintptr(unsafe.Pointer(&category)),
		uintptr(flags),
		uintptr(unsafe.Pointer(in)),
		uintptr(unsafe.Pointer(out)),
		uintptr(unsafe.Pointer(&list)),
		uintptr(unsafe.Pointer(&count)))
	if err := hresErr(r); err != nil {
		return nil, err
	}
	if list == 0 || count == 0 {
		return nil, nil
	}
	raw := unsafe.Slice((*uintptr)(unsafe.Pointer(list)), int(count))
	items := make([]uintptr, count)
	copy(items, raw)
	procCoTaskMemFree.Call(list)
	return items, nil
}

func releaseAll(items []uintptr) {
	for _, p := range items {
		comRelease(p)
	}
}

// coCreate 直接按 CLSID 创建 COM 对象。
func coCreate(clsid windows.GUID, iid *windows.GUID) (uintptr, error) {
	if err := ready(); err != nil {
		return 0, err
	}
	var p uintptr
	const clsctxInprocServer = 1
	r, _, _ := procCoCreateInstance.Call(
		uintptr(unsafe.Pointer(&clsid)), 0, clsctxInprocServer,
		uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&p)))
	if err := hresErr(r); err != nil {
		return 0, err
	}
	if p == 0 {
		return 0, errors.New("CoCreateInstance 返回空接口")
	}
	return p, nil
}

// activate 从 IMFActivate 激活 IMFTransform。
func activate(act uintptr) (uintptr, error) {
	var tr uintptr
	if err := comCall(act, vtActivateObject,
		uintptr(unsafe.Pointer(&iidIMFTransform)), uintptr(unsafe.Pointer(&tr))); err != nil {
		return 0, err
	}
	if tr == 0 {
		return 0, errors.New("ActivateObject 返回空接口")
	}
	return tr, nil
}
