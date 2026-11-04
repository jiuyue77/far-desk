//go:build windows

package capture

import (
	"errors"
	"fmt"
	"log"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// DXGI Desktop Duplication 采集（Windows 8+）。
//
// 与 GDI BitBlt 相比，DXGI 直接拿到 DWM 合成后的桌面图：旋转屏不需要软件旋转，
// 视频/滚动场景也不需要整屏拷贝 + 逐像素转换，帧率明显更高。
// Windows 7 上 IDXGIOutput1 不存在（QueryInterface 返回 E_NOINTERFACE），
// 由 Manager 自动回退 GDI。

// DXGI / D3D11 常量
const (
	dxgiErrorWaitTimeout = 0x887A0027 // 超时：这段时间桌面没有新画面
	dxgiErrorAccessLost  = 0x887A0026 // 桌面被独占（UAC 安全桌面）或显示模式改变

	d3d11SDKVersion    = 7
	d3d11CreateBGRA    = 0x20 // D3D11_CREATE_DEVICE_BGRA_SUPPORT
	d3d11DriverUnknown = 0    // 指定 adapter 时必须用 D3D_DRIVER_TYPE_UNKNOWN
	d3d11UsageStaging  = 3    // D3D11_USAGE_STAGING
	d3d11CPUAccessRead = 0x20000
	d3d11MapRead       = 1
	dxgiFormatB8G8R8A8 = 87

	dxgiRotationIdentity = 1
	dxgiRotation90       = 2
	dxgiRotation180      = 3
	dxgiRotation270      = 4

	// dxgiAcquireTimeoutMS 单次取帧的最长等待（毫秒）。到点没新画面返回超时，
	// 上层据此判定「桌面无变化」并保持零带宽。
	dxgiAcquireTimeoutMS = 16

	coinitMultithreaded = 0x0
)

// COM vtable 方法序号（IUnknown 的 QueryInterface/AddRef/Release 为 0/1/2）。
// IDXGI* 都继承 IDXGIObject，ID3D11* 继承 ID3D11DeviceChild，因此序号需整体偏移。
const (
	vtRelase = 2

	vtGIFactoryEnumAdapters1 = 12 // IDXGIFactory1::EnumAdapters1
	vtGIAdapterEnumOutputs   = 7  // IDXGIAdapter::EnumOutputs
	vtGIOutputGetDesc        = 7  // IDXGIOutput::GetDesc
	vtGIOutput1Duplicate     = 22 // IDXGIOutput1::DuplicateOutput

	vtD11DeviceCreateTexture2D = 5  // ID3D11Device::CreateTexture2D
	vtD11DeviceGetContext      = 40 // ID3D11Device::GetImmediateContext
	vtD11Texture2DGetDesc      = 10 // ID3D11Texture2D::GetDesc

	vtD11CtxMap          = 14 // ID3D11DeviceContext::Map
	vtD11CtxUnmap        = 15 // ID3D11DeviceContext::Unmap
	vtD11CtxCopyResource = 47 // ID3D11DeviceContext::CopyResource

	vtOutduplGetDesc          = 7  // IDXGIOutputDuplication::GetDesc
	vtOutduplAcquireNextFrame = 8  // IDXGIOutputDuplication::AcquireNextFrame
	vtOutduplReleaseFrame     = 14 // IDXGIOutputDuplication::ReleaseFrame
)

var (
	errDXGIAccessLost = errors.New("DXGI 桌面复制失效（锁屏/安全桌面或显示模式变化）")
	errDXGIBlank      = errors.New("DXGI 桌面纹理恒为空，驱动不提供可用画面")

	iidIDXGIFactory1   = windows.GUID{Data1: 0x770AAE78, Data2: 0xF26F, Data3: 0x4DBA, Data4: [8]byte{0xA8, 0x29, 0x25, 0x3C, 0x83, 0xD1, 0xB3, 0x87}}
	iidIDXGIOutput1    = windows.GUID{Data1: 0x00CDDEA8, Data2: 0x939B, Data3: 0x4B83, Data4: [8]byte{0xA3, 0x40, 0xA6, 0x85, 0x22, 0x66, 0x66, 0xCC}}
	iidID3D11Texture2D = windows.GUID{Data1: 0x6F15AAF2, Data2: 0xD208, Data3: 0x4E89, Data4: [8]byte{0x9A, 0xB4, 0x48, 0x95, 0x35, 0xD3, 0x4F, 0x9C}}

	procCreateDXGIFactory1 = dxgiDLL.NewProc("CreateDXGIFactory1")
	procD3D11CreateDevice  = d3d11DLL.NewProc("D3D11CreateDevice")
	procCoInitializeEx     = ole32DLL.NewProc("CoInitializeEx")
)

var (
	dxgiDLL  = windows.NewLazySystemDLL("dxgi.dll")
	d3d11DLL = windows.NewLazySystemDLL("d3d11.dll")
	ole32DLL = windows.NewLazySystemDLL("ole32.dll")
)

type dxgiRect struct {
	Left, Top, Right, Bottom int32
}

type dxgiRational struct {
	Numerator, Denominator uint32
}

type dxgiModeDesc struct {
	Width            uint32
	Height           uint32
	RefreshRate      dxgiRational
	Format           uint32
	ScanlineOrdering uint32
}

type dxgiOutputDesc struct {
	DeviceName         [32]uint16
	DesktopCoordinates dxgiRect
	AttachedToDesktop  int32
	Rotation           uint32
	Monitor            windows.Handle
}

type dxgiOutduplDesc struct {
	ModeDesc                   dxgiModeDesc
	Rotation                   uint32
	DesktopImageInSystemMemory int32
}

type dxgiOutduplFrameInfo struct {
	LastPresentTime      int64
	LastMouseUpdateTime  int64
	AccumulatedFrames    uint32
	RectsCoalesced       int32
	ProtectedContentMask int32
	PointerPosition      struct {
		X, Y    int32
		Visible int32
	}
	TotalMetadataBufferSize uint32
	PointerShapeBufferSize  uint32
}

type d3d11SampleDesc struct {
	Count   uint32
	Quality uint32
}

type d3d11Texture2DDesc struct {
	Width          uint32
	Height         uint32
	MipLevels      uint32
	ArraySize      uint32
	Format         uint32
	SampleDesc     d3d11SampleDesc
	Usage          uint32
	BindFlags      uint32
	CPUAccessFlags uint32
	MiscFlags      uint32
}

// dxgiMappedRect 对应 D3D11_MAPPED_SUBRESOURCE：pData 在前，再是行/深度间距。
type dxgiMappedRect struct {
	Bits       *byte
	Pitch      int32
	DepthPitch int32
}

var errNilCOM = errors.New("COM 接口指针为空")

// comVtbl 取 COM 接口第 index 个方法地址（跳过 IUnknown 的 3 个方法）。
func comVtbl(obj uintptr, index int) uintptr {
	vtbl := *(*uintptr)(unsafe.Pointer(obj))
	return *(*uintptr)(unsafe.Pointer(vtbl + uintptr(index)*unsafe.Sizeof(uintptr(0))))
}

// comCall 调用 COM 方法并把负 HRESULT 转成 error。
func comCall(obj uintptr, index int, args ...uintptr) (uintptr, error) {
	if obj == 0 {
		return 0, errNilCOM
	}
	fn := comVtbl(obj, index)
	full := make([]uintptr, 0, len(args)+1)
	full = append(full, obj)
	full = append(full, args...)
	r, _, _ := syscall.SyscallN(fn, full...)
	if int32(uint32(r)) < 0 {
		return r, fmt.Errorf("HRESULT 0x%08X", uint32(r))
	}
	return r, nil
}

// comRelease 调用 IUnknown::Release，忽略空指针。
func comRelease(obj uintptr) {
	if obj != 0 {
		_, _ = comCall(obj, vtRelase)
	}
}

// comQuery 调用 IUnknown::QueryInterface。
func comQuery(obj uintptr, iid *windows.GUID, out *uintptr) error {
	_, err := comCall(obj, 0, uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(out)))
	return err
}

var coInitOnce sync.Once

// dxgiCapturer 基于 Desktop Duplication 的采集器。
type dxgiCapturer struct {
	factory, adapter, output, output1, dupl uintptr
	device, ctx                             uintptr
	staging                                 uintptr
	stagingW, stagingH, stagingFormat       uint32

	rotation uint32
	surfW    int
	surfH    int

	w, h  int // 逻辑（用户看到）方向的分辨率
	pix   []byte
	frame Frame

	haveFrame bool
	blankRuns int

	rotatedLogged bool
}

// newDXGI 初始化 Desktop Duplication。Windows 7 / 远程会话 / 不支持时返回错误，
// 由调用方回退 GDI。
func newDXGI() (*dxgiCapturer, error) {
	// 未声明 DPI 感知时桌面坐标返回缩放后的虚拟分辨率（如 1536x864）。
	InitDPI()
	coInitOnce.Do(func() {
		// 已是其它模式时返回 RPC_E_CHANGED_MODE，可忽略。
		_, _, _ = procCoInitializeEx.Call(0, coinitMultithreaded)
	})

	var factory uintptr
	iid := iidIDXGIFactory1
	if r, _, err := procCreateDXGIFactory1.Call(
		uintptr(unsafe.Pointer(&iid)), uintptr(unsafe.Pointer(&factory)),
	); r != 0 || factory == 0 {
		return nil, fmt.Errorf("CreateDXGIFactory1 失败: %v", err)
	}

	c := &dxgiCapturer{factory: factory}
	if err := c.setup(); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (c *dxgiCapturer) setup() error {
	outDesc, err := c.pickPrimaryOutput()
	if err != nil {
		return err
	}
	if err := comQuery(c.output, &iidIDXGIOutput1, &c.output1); err != nil {
		return fmt.Errorf("IDXGIOutput1 不可用（Windows 7 或旧驱动）: %v", err)
	}

	// 用该适配器创建设备：指定 adapter 时 DriverType 必须为 UNKNOWN
	levels := []uint32{0xb000, 0xa000, 0x9200, 0x9100}
	var featureLevel uint32
	if r, _, err := procD3D11CreateDevice.Call(
		c.adapter, d3d11DriverUnknown, 0, d3d11CreateBGRA,
		uintptr(unsafe.Pointer(&levels[0])), uintptr(len(levels)), d3d11SDKVersion,
		uintptr(unsafe.Pointer(&c.device)), uintptr(unsafe.Pointer(&featureLevel)),
		uintptr(unsafe.Pointer(&c.ctx)),
	); int32(uint32(r)) < 0 || c.device == 0 {
		return fmt.Errorf("D3D11CreateDevice 失败: %v", err)
	}
	if c.ctx == 0 {
		if _, err := comCall(c.device, vtD11DeviceGetContext, uintptr(unsafe.Pointer(&c.ctx))); err != nil {
			return fmt.Errorf("取 D3D11 设备上下文失败: %v", err)
		}
	}

	// DuplicateOutput 需要设备与输出属于同一适配器
	if _, err := comCall(c.output1, vtGIOutput1Duplicate, c.device, uintptr(unsafe.Pointer(&c.dupl))); err != nil {
		return fmt.Errorf("DuplicateOutput 失败（远程会话或驱动不支持）: %v", err)
	}

	var desc dxgiOutduplDesc
	if _, err := comCall(c.dupl, vtOutduplGetDesc, uintptr(unsafe.Pointer(&desc))); err != nil {
		return fmt.Errorf("读取桌面复制描述失败: %v", err)
	}
	c.rotation = desc.Rotation
	c.surfW, c.surfH = int(desc.ModeDesc.Width), int(desc.ModeDesc.Height)
	if c.surfW <= 0 || c.surfH <= 0 {
		return fmt.Errorf("桌面复制尺寸异常: %dx%d", c.surfW, c.surfH)
	}
	log.Printf("DXGI 桌面复制: 表面 %dx%d 旋转 %d°", c.surfW, c.surfH, rotationDegrees(c.rotation))

	// 逻辑分辨率以桌面坐标为准；旋转屏下它可能与复制表面互换
	w := int(outDesc.DesktopCoordinates.Right - outDesc.DesktopCoordinates.Left)
	h := int(outDesc.DesktopCoordinates.Bottom - outDesc.DesktopCoordinates.Top)
	if w <= 0 || h <= 0 {
		w, h = c.surfW, c.surfH
	}
	c.w, c.h = w, h
	c.pix = make([]byte, w*h*4)
	c.frame = Frame{Width: w, Height: h, Stride: w * 4, Pix: c.pix}
	return nil
}

// pickPrimaryOutput 枚举全部适配器/输出，选出主桌面所在的输出（左上角 0,0）。
// 多显卡机器上 0 号适配器未必驱动当前屏幕，硬编码会导致采到黑屏。
func (c *dxgiCapturer) pickPrimaryOutput() (dxgiOutputDesc, error) {
	var (
		bestAdapter, bestOutput uintptr
		bestDesc                dxgiOutputDesc
		bestPrimary             bool
	)
	for ai := 0; ai < 8; ai++ {
		var adapter uintptr
		if _, err := comCall(c.factory, vtGIFactoryEnumAdapters1, uintptr(ai),
			uintptr(unsafe.Pointer(&adapter))); err != nil || adapter == 0 {
			break
		}
		keepAdapter := false
		for oi := 0; oi < 8; oi++ {
			var output uintptr
			if _, err := comCall(adapter, vtGIAdapterEnumOutputs, uintptr(oi),
				uintptr(unsafe.Pointer(&output))); err != nil || output == 0 {
				break
			}
			var d dxgiOutputDesc
			if _, err := comCall(output, vtGIOutputGetDesc, uintptr(unsafe.Pointer(&d))); err != nil || d.AttachedToDesktop == 0 {
				comRelease(output)
				continue
			}
			primary := d.DesktopCoordinates.Left == 0 && d.DesktopCoordinates.Top == 0
			if bestOutput == 0 || (primary && !bestPrimary) {
				if bestOutput != 0 {
					comRelease(bestOutput)
					if bestAdapter != adapter {
						comRelease(bestAdapter)
					}
				}
				bestAdapter, bestOutput, bestDesc, bestPrimary = adapter, output, d, primary
				keepAdapter = true
				continue
			}
			comRelease(output)
		}
		if !keepAdapter {
			comRelease(adapter)
		}
		if bestPrimary {
			break
		}
	}
	if bestOutput == 0 {
		return bestDesc, errors.New("未找到可用的显示输出")
	}
	c.adapter, c.output = bestAdapter, bestOutput
	return bestDesc, nil
}

// pickRotation 判断把复制表面还原成逻辑桌面需要做的旋转。
//
// 不能只信 DXGI_OUTDUPL_DESC.Rotation：实测部分驱动（如本项目的目标机）在
// 竖屏下报 Rotation=IDENTITY、ModeDesc 报旋转后的 1080x1920，而
// AcquireNextFrame 拿到的纹理其实是未旋转的 1920x1080，桌面内容横躺在里面。
// 因此以「纹理实际尺寸 vs 可见桌面尺寸」为准：
//   - 尺寸一致：不旋转（驱动已按逻辑方向合成）
//   - 宽高互换：需要 90/270 旋转，方向优先取驱动声明，缺失时按实测顺时针 90°
func (c *dxgiCapturer) pickRotation(srcW, srcH int) uint32 {
	if srcW == c.w && srcH == c.h {
		if c.rotation == dxgiRotation180 {
			return dxgiRotation180
		}
		return dxgiRotationIdentity
	}
	if srcW == c.h && srcH == c.w {
		if c.rotation == dxgiRotation90 || c.rotation == dxgiRotation270 {
			return c.rotation
		}
		return dxgiRotation90
	}
	return dxgiRotationIdentity
}

func rotationDegrees(r uint32) int {
	switch r {
	case dxgiRotation90:
		return 90
	case dxgiRotation180:
		return 180
	case dxgiRotation270:
		return 270
	default:
		return 0
	}
}

// Capture 取一帧。桌面无变化时返回 (nil, nil)，调用方跳过编码。
func (c *dxgiCapturer) Capture() (*Frame, error) {
	var info dxgiOutduplFrameInfo
	var res uintptr
	// 超时只等到下一帧的时间片：桌面静止时也不要阻塞采集循环，
	// 否则一次取帧就占满 1/2 秒，帧率会直接掉到 1~2 fps。
	hr, err := comCall(c.dupl, vtOutduplAcquireNextFrame, dxgiAcquireTimeoutMS,
		uintptr(unsafe.Pointer(&info)), uintptr(unsafe.Pointer(&res)))
	if err != nil {
		switch uint32(hr) {
		case dxgiErrorWaitTimeout:
			return nil, nil
		case dxgiErrorAccessLost:
			return nil, errDXGIAccessLost
		}
		return nil, fmt.Errorf("AcquireNextFrame 失败: %v", err)
	}
	// ReleaseFrame 必须与 AcquireNextFrame 配对，且在释放复制表面之后调用。
	defer func() { _, _ = comCall(c.dupl, vtOutduplReleaseFrame) }()
	// 驱动偶尔会在成功返回的同时给出空桌面资源（典型场景：显示模式切换后第一帧），
	// 此时直接跳过本帧，避免后续 QueryInterface 解引用空指针把 agent 打死。
	if res == 0 {
		return nil, nil
	}
	defer comRelease(res)

	// 只有光标移动时桌面图未更新
	if c.haveFrame && info.LastPresentTime == 0 {
		return nil, nil
	}
	f, err := c.captureGPU(res)
	if err != nil {
		return nil, err
	}
	// 首帧偶尔会是未初始化的空白纹理（桌面自复制创建后尚未真正呈现），
	// 连续空白才判定驱动不可用，避免误回退 GDI。
	if blankFrame(f.Pix) {
		c.blankRuns++
		if c.blankRuns >= 3 {
			return nil, errDXGIBlank
		}
		return nil, nil
	}
	c.blankRuns = 0
	return f, nil
}

// blankFrame 抽样判断整帧是否全 0。
func blankFrame(pix []byte) bool {
	for i := 0; i < len(pix); i += 1024 {
		if pix[i] != 0 {
			return false
		}
	}
	return true
}

// captureGPU 走 D3D11 暂存纹理：桌面纹理 → CopyResource → Map 读取。
func (c *dxgiCapturer) captureGPU(res uintptr) (*Frame, error) {
	var tex uintptr
	if err := comQuery(res, &iidID3D11Texture2D, &tex); err != nil {
		return nil, fmt.Errorf("取纹理接口失败: %v", err)
	}
	defer comRelease(tex)

	var desc d3d11Texture2DDesc
	if _, err := comCall(tex, vtD11Texture2DGetDesc, uintptr(unsafe.Pointer(&desc))); err != nil {
		return nil, fmt.Errorf("读取纹理描述失败: %v", err)
	}
	if desc.Format != dxgiFormatB8G8R8A8 {
		return nil, fmt.Errorf("不支持的桌面格式 %d（HDR 等），回退 GDI", desc.Format)
	}
	if err := c.ensureStaging(&desc); err != nil {
		return nil, err
	}

	if _, err := comCall(c.ctx, vtD11CtxCopyResource, c.staging, tex); err != nil {
		return nil, fmt.Errorf("拷贝画面失败: %v", err)
	}
	var mapped dxgiMappedRect
	if _, err := comCall(c.ctx, vtD11CtxMap, c.staging, 0, d3d11MapRead, 0,
		uintptr(unsafe.Pointer(&mapped))); err != nil {
		return nil, fmt.Errorf("映射画面失败: %v", err)
	}
	defer func() { _, _ = comCall(c.ctx, vtD11CtxUnmap, c.staging, 0) }()

	if mapped.Bits == nil || mapped.Pitch <= 0 {
		return nil, fmt.Errorf("映射结果异常: pitch=%d", mapped.Pitch)
	}
	return c.frameFrom(mapped.Bits, int(mapped.Pitch), int(desc.Width), int(desc.Height))
}

// frameFrom 把 BGRA 表面按需旋转/转换到逻辑方向的 RGBA 帧。
func (c *dxgiCapturer) frameFrom(bits *byte, pitch, srcW, srcH int) (*Frame, error) {
	if srcW <= 0 || srcH <= 0 || pitch < srcW*4 {
		return nil, fmt.Errorf("桌面表面尺寸异常: %dx%d pitch=%d", srcW, srcH, pitch)
	}
	src := unsafe.Slice(bits, pitch*srcH)
	switch rot := c.pickRotation(srcW, srcH); rot {
	case dxgiRotationIdentity:
		c.copyStraight(src, srcW, srcH, pitch)
	default:
		if !c.rotatedLogged {
			c.rotatedLogged = true
			log.Printf("DXGI 画面按 %d° 旋转: 表面 %dx%d -> %dx%d",
				rotationDegrees(rot), srcW, srcH, c.w, c.h)
		}
		c.rotate(src, srcW, srcH, pitch, rot)
	}
	c.haveFrame = true
	return &c.frame, nil
}

// ensureStaging 按桌面纹理格式创建/复用 CPU 可读的暂存纹理。
func (c *dxgiCapturer) ensureStaging(src *d3d11Texture2DDesc) error {
	if c.staging != 0 && c.stagingW == src.Width && c.stagingH == src.Height && c.stagingFormat == src.Format {
		return nil
	}
	if c.staging != 0 {
		comRelease(c.staging)
		c.staging = 0
	}
	desc := d3d11Texture2DDesc{
		Width:          src.Width,
		Height:         src.Height,
		MipLevels:      1,
		ArraySize:      1,
		Format:         src.Format,
		SampleDesc:     d3d11SampleDesc{Count: 1},
		Usage:          d3d11UsageStaging,
		CPUAccessFlags: d3d11CPUAccessRead,
	}
	if _, err := comCall(c.device, vtD11DeviceCreateTexture2D,
		uintptr(unsafe.Pointer(&desc)), 0, uintptr(unsafe.Pointer(&c.staging))); err != nil {
		return fmt.Errorf("创建暂存纹理失败: %v", err)
	}
	c.stagingW, c.stagingH, c.stagingFormat = src.Width, src.Height, src.Format
	return nil
}

// copyStraight 表面与逻辑方向一致时直接逐行拷贝，并按 32 位整字做 BGRA→RGBA。
func (c *dxgiCapturer) copyStraight(src []byte, srcW, srcH, srcPitch int) {
	rowBytes := c.w * 4
	if max := srcW * 4; rowBytes > max {
		rowBytes = max
	}
	n := srcH
	if n > c.h {
		n = c.h
	}
	for y := 0; y < n; y++ {
		row := c.pix[y*c.frame.Stride : y*c.frame.Stride+rowBytes]
		copy(row, src[y*srcPitch:y*srcPitch+rowBytes])
		bgraToRGBA(row)
	}
}

// bgraToRGBA 按 32 位整字交换 R/B 通道并补齐 alpha。
func bgraToRGBA(p []byte) {
	for i := 0; i+3 < len(p); i += 4 {
		v := *(*uint32)(unsafe.Pointer(&p[i]))
		v = (v & 0xff00ff00) | ((v & 0x00ff0000) >> 16) | ((v & 0x000000ff) << 16) | 0xff000000
		*(*uint32)(unsafe.Pointer(&p[i])) = v
	}
}

// rotate 把原生方向的复制表面旋转到逻辑方向，同时完成 BGRA→RGBA。
func (c *dxgiCapturer) rotate(src []byte, srcW, srcH, srcPitch int, rot uint32) {
	dstW, dstH := c.w, c.h
	for y := 0; y < dstH; y++ {
		dstRow := c.pix[y*dstW*4:]
		for x := 0; x < dstW; x++ {
			var sx, sy int
			switch rot {
			case dxgiRotation90:
				sx, sy = y, srcH-1-x
			case dxgiRotation270:
				sx, sy = srcW-1-y, x
			case dxgiRotation180:
				sx, sy = srcW-1-x, srcH-1-y
			default:
				sx, sy = x, y
			}
			if sx < 0 || sy < 0 || sx >= srcW || sy >= srcH {
				continue
			}
			s := src[sy*srcPitch+sx*4:]
			v := *(*uint32)(unsafe.Pointer(&s[0]))
			v = (v & 0xff00ff00) | ((v & 0x00ff0000) >> 16) | ((v & 0x000000ff) << 16) | 0xff000000
			*(*uint32)(unsafe.Pointer(&dstRow[x*4])) = v
		}
	}
}

// Close 释放全部 COM 对象。
func (c *dxgiCapturer) Close() error {
	comRelease(c.staging)
	comRelease(c.dupl)
	comRelease(c.ctx)
	comRelease(c.device)
	comRelease(c.output1)
	comRelease(c.output)
	comRelease(c.adapter)
	comRelease(c.factory)
	c.staging, c.dupl, c.ctx, c.device = 0, 0, 0, 0
	c.output1, c.output, c.adapter, c.factory = 0, 0, 0, 0
	return nil
}
