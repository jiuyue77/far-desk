//go:build windows && amd64

// Package nvenc 封装 NVIDIA NVENC 硬件编码器：输入 RGBA 画面，输出 Annex-B 码流。
//
// 直接用系统驱动自带的 nvEncodeAPI64.dll（不依赖 CUDA Toolkit 与 CGO），
// 通过 CUDA 驱动 API 分配设备显存作为 NV12 输入；所有 NVENC/CUDA 调用固定在
// 一条常驻线程上执行（CUDA 上下文属于线程）。
package nvenc

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// NVENC API 版本与结构版本（与 nvEncodeAPI.h 13.1 一致）。
const (
	apiVersion = 0x0100000D // NVENCAPI_MAJOR_VERSION(13) | (NVENCAPI_MINOR_VERSION(1) << 24)
	apiMajor   = 13
	apiMinor   = 1
)

func structVersion(v uint32) uint32 {
	return apiVersion | v<<16 | 0x7<<28
}

var (
	verOpenSessionEx    = structVersion(1)
	verPresetConfig     = structVersion(5) | 1<<31
	verConfig           = structVersion(9) | 1<<31
	verInitializeParams = structVersion(7) | 1<<31
	verRegisterResource = structVersion(5)
	verMapInputResource = structVersion(4)
	verCreateBitstream  = structVersion(1)
	verLockBitstream    = structVersion(2) | 1<<31
	verPicParams        = structVersion(7) | 1<<31
)

// 枚举常量
const (
	deviceTypeCUDA = 1

	inputResourceCUDADevicePtr = 1
	bufferFormatNV12           = 1
	bufferUsageInputImage      = 0

	rcModeCBR = 2

	tuningLowLatency = 2

	picFlagForceIDR     = 0x2
	picFlagOutputSpsPps = 0x4
	picStructFrame      = 0x01
	picTypeIDR          = 0x03
)

// 媒体格式 GUID
var (
	codecH264GUID = windows.GUID{Data1: 0x6bc82762, Data2: 0x4e63, Data3: 0x4ca4, Data4: [8]byte{0xaa, 0x85, 0x1e, 0x50, 0xf3, 0x21, 0xf6, 0xbf}}
	presetP4GUID  = windows.GUID{Data1: 0x90a7b826, Data2: 0xdf06, Data3: 0x4862, Data4: [8]byte{0xb9, 0xd2, 0xcd, 0x6d, 0x73, 0xa0, 0x86, 0x81}}
)

// 驱动与系统 DLL
var (
	nvDLL   = windows.NewLazySystemDLL("nvEncodeAPI64.dll")
	cudaDLL = windows.NewLazySystemDLL("nvcuda.dll")

	procCreateInstance = nvDLL.NewProc("NvEncodeAPICreateInstance")
	procMaxVersion     = nvDLL.NewProc("NvEncodeAPIGetMaxSupportedVersion")

	procCUInit           = cudaDLL.NewProc("cuInit")
	procCUDeviceGet      = cudaDLL.NewProc("cuDeviceGet")
	procCUCtxCreate      = cudaDLL.NewProc("cuCtxCreate_v2")
	procCUMemAlloc       = cudaDLL.NewProc("cuMemAlloc_v2")
	procCUMemFree        = cudaDLL.NewProc("cuMemFree_v2")
	procCUMemcpyHtoD     = cudaDLL.NewProc("cuMemcpyHtoD_v2")
	procCUGetErrorString = cudaDLL.NewProc("cuGetErrorString")
)

// apiFunctions 保存从 NV_ENCODE_API_FUNCTION_LIST 里取出的函数地址。
type apiFunctions struct {
	openEncodeSessionEx uintptr
	getPresetConfigEx   uintptr
	initializeEncoder   uintptr
	registerResource    uintptr
	unregisterResource  uintptr
	mapInputResource    uintptr
	unmapInputResource  uintptr
	createBitstream     uintptr
	destroyBitstream    uintptr
	encodePicture       uintptr
	lockBitstream       uintptr
	unlockBitstream     uintptr
	destroyEncoder      uintptr
}

// nvStatusText 把 NVENCSTATUS 转成可读错误。
func nvStatusText(st uint32) string {
	names := map[uint32]string{
		0: "成功", 1: "没有编码设备", 2: "设备不支持", 3: "编码器设备无效", 4: "设备无效",
		5: "设备已不存在", 6: "指针无效", 7: "事件无效", 8: "参数无效", 9: "调用无效",
		10: "内存不足", 11: "编码器未初始化", 12: "参数不支持", 13: "锁定忙", 14: "缓冲不足",
		15: "版本不支持", 16: "映射失败", 17: "需要更多输入", 18: "编码器忙",
		19: "事件未注册", 20: "通用错误", 21: "客户端密钥不匹配", 22: "尚未实现",
		23: "资源注册失败", 24: "资源未注册", 25: "资源未映射", 26: "需要更多输出",
	}
	if s, ok := names[st]; ok {
		return fmt.Sprintf("NVENC 错误 %d（%s）", st, s)
	}
	return fmt.Sprintf("NVENC 错误 %d", st)
}

func cudaStatusText(st uint32) string {
	if st == 0 {
		return "成功"
	}
	var p *byte
	if procCUGetErrorString.Find() == nil {
		r, _, _ := syscall.SyscallN(procCUGetErrorString.Addr(), uintptr(st), uintptr(unsafe.Pointer(&p)))
		if uint32(r) == 0 && p != nil {
			msg := cString(p)
			if msg != "" {
				return fmt.Sprintf("CUDA 错误 %d（%s）", st, msg)
			}
		}
	}
	return fmt.Sprintf("CUDA 错误 %d", st)
}

func cString(p *byte) string {
	if p == nil {
		return ""
	}
	n := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 && n < 256 {
		n++
	}
	return string(unsafe.Slice(p, n))
}

func callStatus(fn uintptr, args ...uintptr) uint32 {
	r, _, _ := syscall.SyscallN(fn, args...)
	return uint32(r)
}

// ---- 结构定义（与 nvEncodeAPI.h 对应，字段顺序/类型必须一致）----

type functionList struct {
	version   uint32
	reserved  uint32
	funcs     [43]uintptr
	reserved2 [275]uintptr
}

type openSessionExParams struct {
	version    uint32
	deviceType uint32
	device     uintptr
	reserved   uintptr
	apiVersion uint32
	reserved1  [253]uint32
	reserved2  [64]uintptr
}

type qp struct {
	qpInterP uint32
	qpInterB uint32
	qpIntra  uint32
}

type rcParams struct {
	version                uint32
	rateControlMode        uint32
	constQP                qp
	averageBitRate         uint32
	maxBitRate             uint32
	vbvBufferSize          uint32
	vbvInitialDelay        uint32
	bitFields              uint32
	minQP                  qp
	maxQP                  qp
	initialRCQP            qp
	temporallayerIdxMask   uint32
	temporalLayerQP        [8]uint8
	targetQuality          uint8
	targetQualityLSB       uint8
	lookaheadDepth         uint16
	lowDelayKeyFrameScale  uint8
	yDcQPIndexOffset       int8
	uDcQPIndexOffset       int8
	vDcQPIndexOffset       int8
	qpMapMode              uint32
	multiPass              uint32
	alphaLayerBitrateRatio uint32
	cbQPIndexOffset        int8
	crQPIndexOffset        int8
	reserved2              uint16
	lookaheadLevel         uint32
	viewBitrateRatios      [7]uint8
	reserved3              uint8
	reserved1              uint32
}

type config struct {
	version            uint32
	profileGUID        windows.GUID
	gopLength          uint32
	frameIntervalP     int32
	monoChromeEncoding uint32
	frameFieldMode     uint32
	mvPrecision        uint32
	rcParams           rcParams
	encodeCodecConfig  [320]uint32
	reserved           [278]uint32
	reserved2          [64]uintptr
}

type presetConfig struct {
	version   uint32
	reserved  uint32
	presetCfg config
	reserved1 [256]uint32
	reserved2 [64]uintptr
}

type meHintCounts struct {
	bitFields uint32
	reserved1 [3]uint32
}

type initializeParams struct {
	version           uint32
	encodeGUID        windows.GUID
	presetGUID        windows.GUID
	encodeWidth       uint32
	encodeHeight      uint32
	darWidth          uint32
	darHeight         uint32
	frameRateNum      uint32
	frameRateDen      uint32
	enableEncodeAsync uint32
	enablePTD         uint32
	bitFields         uint32
	privDataSize      uint32
	reserved          uint32
	privData          uintptr
	encodeConfig      uintptr
	maxEncodeWidth    uint32
	maxEncodeHeight   uint32
	maxMEHintCounts   [2]meHintCounts
	tuningInfo        uint32
	bufferFormat      uint32
	numStateBuffers   uint32
	outputStatsLevel  uint32
	reserved1         [284]uint32
	reserved2         [64]uintptr
}

type registerResource struct {
	version            uint32
	resourceType       uint32
	width              uint32
	height             uint32
	pitch              uint32
	subResourceIndex   uint32
	resourceToRegister uintptr
	registeredResource uintptr
	bufferFormat       uint32
	bufferUsage        uint32
	pInputFencePoint   uintptr
	chromaOffset       [2]uint32
	chromaOffsetIn     [2]uint32
	reserved1          [244]uint32
	reserved2          [61]uintptr
}

type mapInputResource struct {
	version            uint32
	subResourceIndex   uint32
	inputResource      uintptr
	registeredResource uintptr
	mappedResource     uintptr
	mappedBufferFmt    uint32
	reserved1          [251]uint32
	reserved2          [63]uintptr
}

type createBitstreamBuffer struct {
	version            uint32
	size               uint32
	memoryHeap         uint32
	reserved           uint32
	bitstreamBuffer    uintptr
	bitstreamBufferPtr uintptr
	reserved1          [58]uint32
	reserved2          [64]uintptr
}

type lockBitstream struct {
	version               uint32
	bitFields             uint32
	outputBitstream       uintptr
	sliceOffsets          uintptr
	frameIdx              uint32
	hwEncodeStatus        uint32
	numSlices             uint32
	bitstreamSizeInBytes  uint32
	outputTimeStamp       uint64
	outputDuration        uint64
	bitstreamBufferPtr    uintptr
	pictureType           uint32
	pictureStruct         uint32
	frameAvgQP            uint32
	frameSatd             uint32
	ltrFrameIdx           uint32
	ltrFrameBitmap        uint32
	temporalId            uint32
	intraMBCount          uint32
	interMBCount          uint32
	averageMVX            int32
	averageMVY            int32
	alphaLayerSizeInBytes uint32
	outputStatsPtrSize    uint32
	reserved              uint32
	outputStatsPtr        uintptr
	frameIdxDisplay       uint32
	reserved1             [219]uint32
	reserved2             [63]uintptr
	reservedInternal      [8]uint32
}

type picParams struct {
	version           uint32
	inputWidth        uint32
	inputHeight       uint32
	inputPitch        uint32
	encodePicFlags    uint32
	frameIdx          uint32
	inputTimeStamp    uint64
	inputDuration     uint64
	inputBuffer       uintptr
	outputBitstream   uintptr
	completionEvent   uintptr
	bufferFmt         uint32
	pictureStruct     uint32
	pictureType       uint32
	codecPicParams    [256]uint32
	meHintCounts      [2]meHintCounts
	meExternalHints   uintptr
	reserved2         [7]uint32
	reserved5         [2]uintptr
	qpDeltaMap        uintptr
	qpDeltaMapSize    uint32
	reservedBitFields uint32
	meHintRefPicDist  [2]uint16
	diffPicNumHint    int32
	alphaBuffer       uintptr
	meExternalSbHints uintptr
	meSbHintsCount    uint32
	stateBufferIdx    uint32
	outputReconBuffer uintptr
	reserved3         [284]uint32
	reserved6         [57]uintptr
}

// ---- 初始化与常驻线程 ----

var (
	probeOnce sync.Once
	probeOK   bool
	probeErr  error

	workerOnce sync.Once
	workerErr  error
	workerCh   chan func()

	api     apiFunctions
	cudaCtx uintptr
)

// driverReady 检查驱动是否提供足够新的 NVENC API（不创建 CUDA 上下文）。
func driverReady() error {
	probeOnce.Do(func() {
		if err := nvDLL.Load(); err != nil {
			probeErr = errors.New("未找到 nvEncodeAPI64.dll（非 NVIDIA 显卡或驱动过旧）")
			return
		}
		var v uint32
		r, _, _ := procMaxVersion.Call(uintptr(unsafe.Pointer(&v)))
		if uint32(r) != 0 {
			probeErr = fmt.Errorf("查询 NVENC 版本失败: %s", nvStatusText(uint32(r)))
			return
		}
		major, minor := v>>4, v&0xF
		if major < apiMajor || (major == apiMajor && minor < apiMinor) {
			probeErr = fmt.Errorf("NVIDIA 驱动 NVENC API 版本过旧（%d.%d，需要 %d.%d）",
				major, minor, apiMajor, apiMinor)
			return
		}
		probeOK = true
	})
	if probeOK {
		return nil
	}
	return probeErr
}

// ProbeEncoders 返回 NVENC 可用的编码格式。
// 目前只开放 H.264：实测系统 HEVC 解码器对我们的 HEVC 码流不兼容，暂不启用。
func ProbeEncoders() []string {
	if err := driverReady(); err != nil {
		return nil
	}
	return []string{"h264"}
}

func ensureWorker() error {
	workerOnce.Do(func() {
		if err := driverReady(); err != nil {
			workerErr = err
			return
		}
		workerCh = make(chan func(), 8)
		ready := make(chan error, 1)
		go func() {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			err := initWorker()
			ready <- err
			if err != nil {
				return
			}
			for fn := range workerCh {
				fn()
			}
		}()
		workerErr = <-ready
	})
	return workerErr
}

// initWorker 在常驻线程内创建 NVENC 函数表与 CUDA 上下文。
func initWorker() error {
	var fl functionList
	fl.version = structVersion(2)
	r, _, _ := procCreateInstance.Call(uintptr(unsafe.Pointer(&fl)))
	if uint32(r) != 0 {
		return fmt.Errorf("NvEncodeAPICreateInstance 失败: %s", nvStatusText(uint32(r)))
	}
	api = apiFunctions{
		openEncodeSessionEx: fl.funcs[29],
		getPresetConfigEx:   fl.funcs[39],
		initializeEncoder:   fl.funcs[11],
		registerResource:    fl.funcs[30],
		unregisterResource:  fl.funcs[31],
		mapInputResource:    fl.funcs[25],
		unmapInputResource:  fl.funcs[26],
		createBitstream:     fl.funcs[14],
		destroyBitstream:    fl.funcs[15],
		encodePicture:       fl.funcs[16],
		lockBitstream:       fl.funcs[17],
		unlockBitstream:     fl.funcs[18],
		destroyEncoder:      fl.funcs[27],
	}
	for name, p := range map[string]uintptr{
		"OpenEncodeSessionEx": api.openEncodeSessionEx, "GetEncodePresetConfigEx": api.getPresetConfigEx,
		"InitializeEncoder": api.initializeEncoder, "RegisterResource": api.registerResource,
		"UnregisterResource": api.unregisterResource, "MapInputResource": api.mapInputResource,
		"UnmapInputResource": api.unmapInputResource, "CreateBitstreamBuffer": api.createBitstream,
		"DestroyBitstreamBuffer": api.destroyBitstream, "EncodePicture": api.encodePicture,
		"LockBitstream": api.lockBitstream, "UnlockBitstream": api.unlockBitstream,
		"DestroyEncoder": api.destroyEncoder,
	} {
		if p == 0 {
			return fmt.Errorf("NVENC 函数表缺少 %s", name)
		}
	}

	if err := cudaDLL.Load(); err != nil {
		return errors.New("未找到 nvcuda.dll（CUDA 驱动不可用）")
	}
	if st := callStatus(procCUInit.Addr(), 0); st != 0 {
		return fmt.Errorf("cuInit 失败: %s", cudaStatusText(st))
	}
	var dev int32
	if st := callStatus(procCUDeviceGet.Addr(), uintptr(unsafe.Pointer(&dev)), 0); st != 0 {
		return fmt.Errorf("cuDeviceGet 失败: %s", cudaStatusText(st))
	}
	if st := callStatus(procCUCtxCreate.Addr(), uintptr(unsafe.Pointer(&cudaCtx)), 0, uintptr(uint32(dev))); st != 0 {
		return fmt.Errorf("cuCtxCreate 失败: %s", cudaStatusText(st))
	}
	return nil
}

// nvDo 把 fn 投递到常驻 NVENC/CUDA 线程同步执行。
func nvDo(fn func()) error {
	if err := ensureWorker(); err != nil {
		return err
	}
	done := make(chan struct{})
	workerCh <- func() {
		defer close(done)
		fn()
	}
	<-done
	return nil
}

// ---- 编码器 ----

// Encoder NVENC 编码器：输入 RGBA 帧，输出 Annex-B 码流。
type Encoder struct {
	codec   string
	w, h    int
	fps     int
	bitrate int
	pitch   int
	nv12    []byte

	// 以下字段只在常驻线程内读写
	enc        uintptr
	bs         uintptr
	registered uintptr
	cudaPtr    uintptr
	frameIdx   uint32
	forceKey   bool
}

// OpenEncoder 打开 NVENC 编码器，codec 目前仅支持 h264。
func OpenEncoder(codec string, w, h, fps, bitrate int) (*Encoder, error) {
	if codec != "h264" {
		return nil, fmt.Errorf("NVENC 不支持的编码格式 %q", codec)
	}
	if w < 16 || h < 16 || w%2 != 0 || h%2 != 0 {
		return nil, fmt.Errorf("NVENC 需要不小于 16 的偶数尺寸: %dx%d", w, h)
	}
	if fps < 1 {
		fps = 30
	}
	e := &Encoder{
		codec: codec, w: w, h: h, fps: fps, bitrate: bitrate,
		pitch: (w + 3) &^ 3,
	}
	e.nv12 = make([]byte, e.pitch*h*3/2)
	var openErr error
	if err := nvDo(func() { openErr = e.open() }); err != nil {
		return nil, err
	}
	if openErr != nil {
		_ = nvDo(func() { e.closeLocked() })
		return nil, openErr
	}
	return e, nil
}

// open 在常驻线程内打开编码会话并完成初始化。
func (e *Encoder) open() error {
	var p openSessionExParams
	p.version = verOpenSessionEx
	p.deviceType = deviceTypeCUDA
	p.device = cudaCtx
	p.apiVersion = apiVersion
	var enc uintptr
	if st := callStatus(api.openEncodeSessionEx, uintptr(unsafe.Pointer(&p)), uintptr(unsafe.Pointer(&enc))); st != 0 {
		return fmt.Errorf("打开 NVENC 会话失败: %s", nvStatusText(st))
	}
	e.enc = enc

	// 取预设再改成低延迟 CBR，码率与帧间结构由 FarDesk 控制。
	var pc presetConfig
	pc.version = verPresetConfig
	pc.presetCfg.version = verConfig
	encGUID := codecH264GUID
	presetGUID := presetP4GUID
	if st := callStatus(api.getPresetConfigEx, e.enc,
		uintptr(unsafe.Pointer(&encGUID)), uintptr(unsafe.Pointer(&presetGUID)),
		tuningLowLatency, uintptr(unsafe.Pointer(&pc))); st != 0 {
		return fmt.Errorf("读取 NVENC 预设配置失败: %s", nvStatusText(st))
	}
	cfg := &pc.presetCfg
	cfg.gopLength = uint32(e.fps * 2)
	if cfg.gopLength < 30 {
		cfg.gopLength = 30
	}
	cfg.frameIntervalP = 1 // 不使用 B 帧，降低延迟
	rc := &cfg.rcParams
	rc.rateControlMode = rcModeCBR
	rc.averageBitRate = uint32(e.bitrate)
	rc.maxBitRate = uint32(e.bitrate)

	var ip initializeParams
	ip.version = verInitializeParams
	ip.encodeGUID = encGUID
	ip.presetGUID = presetGUID
	ip.encodeWidth = uint32(e.w)
	ip.encodeHeight = uint32(e.h)
	ip.darWidth = uint32(e.w)
	ip.darHeight = uint32(e.h)
	ip.frameRateNum = uint32(e.fps)
	ip.frameRateDen = 1
	ip.enablePTD = 1
	ip.tuningInfo = tuningLowLatency
	ip.bufferFormat = bufferFormatNV12
	ip.encodeConfig = uintptr(unsafe.Pointer(cfg))
	if st := callStatus(api.initializeEncoder, e.enc, uintptr(unsafe.Pointer(&ip))); st != 0 {
		return fmt.Errorf("初始化 NVENC 编码器失败: %s", nvStatusText(st))
	}

	var cb createBitstreamBuffer
	cb.version = verCreateBitstream
	cb.size = 8 << 20
	cb.memoryHeap = 0 // NV_ENC_MEMORY_HEAP_AUTOSELECT
	if st := callStatus(api.createBitstream, e.enc, uintptr(unsafe.Pointer(&cb))); st != 0 {
		return fmt.Errorf("创建 NVENC 码流缓冲失败: %s", nvStatusText(st))
	}
	e.bs = cb.bitstreamBuffer

	if st := callStatus(procCUMemAlloc.Addr(), uintptr(unsafe.Pointer(&e.cudaPtr)), uintptr(len(e.nv12))); st != 0 {
		e.cudaPtr = 0
		return fmt.Errorf("分配 CUDA 显存失败: %s", cudaStatusText(st))
	}

	var rr registerResource
	rr.version = verRegisterResource
	rr.resourceType = inputResourceCUDADevicePtr
	rr.width = uint32(e.w)
	rr.height = uint32(e.h)
	rr.pitch = uint32(e.pitch)
	rr.resourceToRegister = e.cudaPtr
	rr.bufferFormat = bufferFormatNV12
	rr.bufferUsage = bufferUsageInputImage
	if st := callStatus(api.registerResource, e.enc, uintptr(unsafe.Pointer(&rr))); st != 0 {
		return fmt.Errorf("注册 NVENC 输入资源失败: %s", nvStatusText(st))
	}
	e.registered = rr.registeredResource
	e.forceKey = true
	return nil
}

// Encode 编码一帧，返回 Annex-B 码流块与是否关键帧。
func (e *Encoder) Encode(pix []byte, stride, w, h int) (chunks [][]byte, key bool, err error) {
	if e.enc == 0 {
		return nil, false, errors.New("编码器未打开")
	}
	if w != e.w || h != e.h {
		return nil, false, fmt.Errorf("帧尺寸 %dx%d 与编码器 %dx%d 不一致", w, h, e.w, e.h)
	}
	if len(pix) < stride*h {
		return nil, false, errors.New("帧数据长度不足")
	}
	rgbaToNV12(pix, stride, w, h, e.pitch, e.nv12)

	var runErr error
	if err := nvDo(func() { chunks, key, runErr = e.encode() }); err != nil {
		return nil, false, err
	}
	return chunks, key, runErr
}

func (e *Encoder) encode() (chunks [][]byte, key bool, err error) {
	if e.enc == 0 {
		return nil, false, errors.New("编码器未打开")
	}
	if st := callStatus(procCUMemcpyHtoD.Addr(), e.cudaPtr,
		uintptr(unsafe.Pointer(&e.nv12[0])), uintptr(len(e.nv12))); st != 0 {
		return nil, false, fmt.Errorf("上传帧到显存失败: %s", cudaStatusText(st))
	}

	var mp mapInputResource
	mp.version = verMapInputResource
	mp.registeredResource = e.registered
	if st := callStatus(api.mapInputResource, e.enc, uintptr(unsafe.Pointer(&mp))); st != 0 {
		return nil, false, fmt.Errorf("映射 NVENC 输入资源失败: %s", nvStatusText(st))
	}
	mapped := mp.mappedResource

	var pp picParams
	pp.version = verPicParams
	pp.inputWidth = uint32(e.w)
	pp.inputHeight = uint32(e.h)
	pp.inputPitch = uint32(e.pitch)
	flags := uint32(picFlagOutputSpsPps)
	if e.forceKey {
		flags |= picFlagForceIDR
		e.forceKey = false
	}
	pp.encodePicFlags = flags
	pp.frameIdx = e.frameIdx
	dur := uint64(10_000_000 / e.fps)
	pp.inputTimeStamp = uint64(e.frameIdx) * dur
	pp.inputDuration = dur
	e.frameIdx++
	pp.inputBuffer = mapped
	pp.outputBitstream = e.bs
	pp.bufferFmt = bufferFormatNV12
	pp.pictureStruct = picStructFrame
	if st := callStatus(api.encodePicture, e.enc, uintptr(unsafe.Pointer(&pp))); st != 0 {
		callStatus(api.unmapInputResource, e.enc, mapped)
		return nil, false, fmt.Errorf("NVENC 编码失败: %s", nvStatusText(st))
	}

	var lb lockBitstream
	lb.version = verLockBitstream
	lb.outputBitstream = e.bs
	if st := callStatus(api.lockBitstream, e.enc, uintptr(unsafe.Pointer(&lb))); st != 0 {
		callStatus(api.unmapInputResource, e.enc, mapped)
		return nil, false, fmt.Errorf("锁定码流失败: %s", nvStatusText(st))
	}
	var data []byte
	if lb.bitstreamBufferPtr != 0 && lb.bitstreamSizeInBytes > 0 {
		n := int(lb.bitstreamSizeInBytes)
		src := unsafe.Slice((*byte)(unsafe.Pointer(lb.bitstreamBufferPtr)), n)
		data = make([]byte, n)
		copy(data, src)
	}
	key = lb.pictureType == picTypeIDR
	callStatus(api.unlockBitstream, e.enc, e.bs)
	callStatus(api.unmapInputResource, e.enc, mapped)
	if len(data) == 0 {
		return nil, false, nil
	}
	return [][]byte{data}, key, nil
}

// Bitrate 返回目标码率（bps）。
func (e *Encoder) Bitrate() int { return e.bitrate }

// Close 释放编码器与会话资源。
func (e *Encoder) Close() {
	if e == nil || e.enc == 0 {
		return
	}
	_ = nvDo(func() { e.closeLocked() })
}

func (e *Encoder) closeLocked() {
	if e.enc == 0 {
		return
	}
	if e.registered != 0 {
		callStatus(api.unregisterResource, e.enc, e.registered)
		e.registered = 0
	}
	if e.bs != 0 {
		callStatus(api.destroyBitstream, e.enc, e.bs)
		e.bs = 0
	}
	if e.cudaPtr != 0 {
		callStatus(procCUMemFree.Addr(), e.cudaPtr)
		e.cudaPtr = 0
	}
	callStatus(api.destroyEncoder, e.enc)
	e.enc = 0
}

// rgbaToNV12 把 RGBA 帧转成 NV12（BT.601 有限范围），行跨度按 pitch 对齐。
func rgbaToNV12(pix []byte, stride, w, h, pitch int, dst []byte) {
	for y := 0; y < h; y++ {
		row := pix[y*stride:]
		out := dst[y*pitch:]
		for x := 0; x < w; x++ {
			p := row[x*4:]
			yv := (66*int(p[0]) + 129*int(p[1]) + 25*int(p[2]) + 128) >> 8
			out[x] = byte(yv + 16)
		}
	}
	uv := dst[pitch*h:]
	cw, ch := w/2, h/2
	for y := 0; y < ch; y++ {
		r0 := pix[(y*2)*stride:]
		r1 := r0[stride:]
		out := uv[y*pitch:]
		for x := 0; x < cw; x++ {
			p00 := r0[x*8:]
			p01 := p00[4:]
			p10 := r1[x*8:]
			p11 := p10[4:]
			r := (int(p00[0]) + int(p01[0]) + int(p10[0]) + int(p11[0])) / 4
			g := (int(p00[1]) + int(p01[1]) + int(p10[1]) + int(p11[1])) / 4
			b := (int(p00[2]) + int(p01[2]) + int(p10[2]) + int(p11[2])) / 4
			out[x*2] = byte(((-38*r - 74*g + 112*b + 128) >> 8) + 128)
			out[x*2+1] = byte(((112*r - 94*g - 18*b + 128) >> 8) + 128)
		}
	}
}
