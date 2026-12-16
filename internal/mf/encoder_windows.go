//go:build windows

package mf

import (
	"errors"
	"fmt"
	"time"
	"unsafe"
)

// Encoder 视频编码器（硬件优先）：输入 RGBA 帧，输出 Annex-B 码流块。
type Encoder struct {
	codec    string
	hardware bool
	w, h     int
	fps      int
	bitrate  int

	tr       uintptr
	eventGen uintptr
	inID     uint32
	outID    uint32
	// async 表示异步 MFT：输入与输出都由 METransformNeedInput / METransformHaveOutput 事件驱动。
	async bool

	providesSamples bool
	outSize         int
	seqHeader       []byte
	nv12            []byte
	frameIdx        int64
}

// OpenEncoder 打开编码器。hardware 为 true 时只使用 GPU 硬件 MFT；
// 为 false 时使用系统软件编码器（H.264 由 Windows 自带）。
func OpenEncoder(codec string, hardware bool, w, h, fps, bitrate int) (*Encoder, error) {
	if codec != "h264" && codec != "hevc" {
		return nil, fmt.Errorf("不支持的编码格式 %q", codec)
	}
	if w < 16 || h < 16 || w%2 != 0 || h%2 != 0 {
		return nil, fmt.Errorf("硬件编码需要不小于 16 的偶数尺寸: %dx%d", w, h)
	}
	if fps < 1 {
		fps = 30
	}
	e := &Encoder{codec: codec, hardware: hardware, w: w, h: h, fps: fps, bitrate: bitrate, outSize: 1 << 20}
	var openErr error
	if err := comDo(func() { openErr = e.open() }); err != nil {
		return nil, err
	}
	if openErr != nil {
		e.Close()
		return nil, openErr
	}
	return e, nil
}

func (e *Encoder) open() error {
	in := packTypeInfo{mfMediaTypeVideo, mfVideoFormatNV12}
	out := packTypeInfo{mfMediaTypeVideo, codecGUID(e.codec)}
	flags := uint32(mftEnumFlagSyncMFT | mftEnumFlagSortAndFilter)
	if e.hardware {
		flags = mftEnumFlagHardware | mftEnumFlagSortAndFilter
	}
	acts, err := enumTransforms(mftCategoryVideoEncoder, flags, &in, &out)
	if err != nil {
		return err
	}
	if len(acts) == 0 && e.hardware {
		// 驱动未注册 subtype 时退回全量枚举，由类型协商决定是否可用。
		acts, err = enumTransforms(mftCategoryVideoEncoder, mftEnumFlagHardware, nil, nil)
		if err != nil {
			return err
		}
	}
	defer releaseAll(acts)
	if len(acts) == 0 {
		if e.hardware {
			return errors.New("系统没有可用的硬件编码器")
		}
		return errors.New("系统没有可用的软件编码器")
	}

	var lastErr error
	for _, act := range acts {
		tr, err := activate(act)
		if err != nil {
			lastErr = err
			continue
		}
		if err := e.setup(tr); err != nil {
			lastErr = err
			comRelease(tr)
			continue
		}
		e.tr = tr
		e.nv12 = make([]byte, e.w*e.h*3/2)
		return nil
	}
	if lastErr == nil {
		lastErr = errors.New("没有匹配的编码器")
	}
	return fmt.Errorf("初始化 %s 硬件编码器失败: %w", e.codec, lastErr)
}

// setup 完成类型协商、码流头提取与事件接口准备。
func (e *Encoder) setup(tr uintptr) error {
	// 硬件编码器基本都是异步 MFT：必须先解锁才能设置类型。
	e.async = isAsync(tr)
	var attrs uintptr
	if comCall(tr, vtGetAttributes, uintptr(unsafe.Pointer(&attrs))) == nil && attrs != 0 {
		if e.async {
			_ = attrSetU32(attrs, &mfTransformAsyncUnlock, 1)
		}
		// 低延迟模式：减少内部排队帧数，并尽量关闭 B 帧。
		_ = attrSetU32(attrs, &mfLowLatency, 1)
	}

	outType := e.pickOutputType(tr)
	if outType == 0 {
		return errors.New("编码器不支持目标码流格式")
	}
	defer comRelease(outType)
	_ = attrSetU64(outType, &mfMTFrameSize, packSize(e.w, e.h))
	_ = attrSetU64(outType, &mfMTFrameRate, packRate(e.fps, 1))
	_ = attrSetU32(outType, &mfMTInterlaceMode, mfVideoInterlaceProgressive)
	_ = attrSetU32(outType, &mfMTAvgBitrate, uint32(e.bitrate))

	if err := e.setupTypes(tr, outType); err != nil {
		return err
	}

	var nIn, nOut uint32
	_ = comCall(tr, vtGetStreamCount, uintptr(unsafe.Pointer(&nIn)), uintptr(unsafe.Pointer(&nOut)))
	inID, outID := uint32(0), uint32(0)
	if comCall(tr, vtGetStreamIDs, 1, uintptr(unsafe.Pointer(&inID)), 1, uintptr(unsafe.Pointer(&outID))) != nil {
		inID, outID = 0, 0
	}
	e.inID, e.outID = inID, outID

	var osi mftOutputStreamInfo
	if comCall(tr, vtGetOutputStreamInfo, uintptr(e.outID), uintptr(unsafe.Pointer(&osi))) == nil {
		if osi.Size > 0 {
			e.outSize = int(osi.Size)
		}
		e.providesSamples = osi.Flags&mftOutputStreamProvidesSamples != 0
	}

	var cur uintptr
	if comCall(tr, vtGetOutputCurrentType, uintptr(e.outID), uintptr(unsafe.Pointer(&cur))) == nil && cur != 0 {
		// 序列头是 AVCC 形式，转成 Annex-B 后与码流保持一致。
		if blob := attrGetBlob(cur, &mfMTSeqHeader); len(blob) > 0 {
			e.seqHeader, _ = toAnnexB(e.codec, blob)
		}
		comRelease(cur)
	}

	if err := comQuery(tr, &iidIMFMediaEventGenerator, &e.eventGen); err != nil {
		e.eventGen = 0
	}
	_ = comCall(tr, vtProcessMessage, mftMessageNotifyBeginStreaming, 0)
	_ = comCall(tr, vtProcessMessage, mftMessageNotifyStartOfStream, 0)
	return nil
}

// setupTypes 先输出后输入地协商类型；不同厂商的 MFT 对顺序要求不一致。
func (e *Encoder) setupTypes(tr, outType uintptr) error {
	inType := e.buildInputType()
	defer comRelease(inType)

	if inType != 0 && comCall(tr, vtSetOutputType, 0, outType, 0) == nil {
		if comCall(tr, vtSetInputType, 0, inType, 0) == nil {
			return nil
		}
	}
	if inType != 0 && comCall(tr, vtSetInputType, 0, inType, 0) == nil {
		if comCall(tr, vtSetOutputType, 0, outType, 0) == nil {
			return nil
		}
	}
	// 最后尝试编码器自己提供的输入类型（同样是 NV12，但可能带额外约束）。
	for i := 0; i < 16; i++ {
		var t uintptr
		if comCall(tr, vtGetInputAvailableType, 0, uintptr(i), uintptr(unsafe.Pointer(&t))) != nil || t == 0 {
			break
		}
		sub, ok := mediaTypeSubtype(t)
		if !ok || !guidEqual(sub, mfVideoFormatNV12) {
			comRelease(t)
			continue
		}
		_ = attrSetU64(t, &mfMTFrameSize, packSize(e.w, e.h))
		err := comCall(tr, vtSetInputType, 0, t, 0)
		comRelease(t)
		if err == nil && comCall(tr, vtSetOutputType, 0, outType, 0) == nil {
			return nil
		}
	}
	return errors.New("编码器输入/输出类型协商失败")
}

func (e *Encoder) buildInputType() uintptr {
	t, err := createMediaType()
	if err != nil {
		return 0
	}
	ok := attrSetGUID(t, &mfMTMajorType, &mfMediaTypeVideo) == nil &&
		attrSetGUID(t, &mfMTSubtype, &mfVideoFormatNV12) == nil &&
		attrSetU64(t, &mfMTFrameSize, packSize(e.w, e.h)) == nil &&
		attrSetU64(t, &mfMTFrameRate, packRate(e.fps, 1)) == nil &&
		attrSetU32(t, &mfMTInterlaceMode, mfVideoInterlaceProgressive) == nil
	if !ok {
		comRelease(t)
		return 0
	}
	return t
}

// pickOutputType 在编码器可用的输出类型里挑目标码流格式。
func (e *Encoder) pickOutputType(tr uintptr) uintptr {
	want := codecGUID(e.codec)
	for i := 0; i < 32; i++ {
		var t uintptr
		if comCall(tr, vtGetOutputAvailableType, 0, uintptr(i), uintptr(unsafe.Pointer(&t))) != nil || t == 0 {
			return 0
		}
		sub, ok := mediaTypeSubtype(t)
		if ok && guidEqual(sub, want) {
			return t
		}
		comRelease(t)
	}
	return 0
}

// Encode 转换一帧并取出编码结果；chunks 为 Annex-B 码流，key 表示其中含关键帧。
func (e *Encoder) Encode(pix []byte, stride, w, h int) (chunks [][]byte, key bool, err error) {
	if e.tr == 0 {
		return nil, false, errors.New("编码器未打开")
	}
	if w != e.w || h != e.h {
		return nil, false, fmt.Errorf("帧尺寸 %dx%d 与编码器 %dx%d 不一致", w, h, e.w, e.h)
	}
	if len(pix) < stride*h {
		return nil, false, errors.New("帧数据长度不足")
	}
	// 颜色转换不碰 COM，放在调用方线程完成，避免占用 MTA 线程。
	rgbaToNV12(pix, stride, w, h, e.nv12)

	var runErr error
	if cerr := comDo(func() { chunks, key, runErr = e.process() }); cerr != nil {
		return nil, false, cerr
	}
	return chunks, key, runErr
}

func (e *Encoder) process() (chunks [][]byte, key bool, err error) {
	dur := int64(10_000_000 / e.fps)
	ts := e.frameIdx * dur
	first := e.frameIdx == 0
	e.frameIdx++

	// 异步硬件 MFT 输入/输出都由事件驱动：
	//   METransformNeedInput 之前 ProcessInput 返回 MF_E_NOTACCEPTING；
	//   METransformHaveOutput 之前调用 ProcessOutput，NVIDIA 硬件编码器会直接返回 E_UNEXPECTED。
	// 首帧给驱动留初始化时间，之后按帧节拍等待。
	wait := time.Second / time.Duration(e.fps)
	if wait < 8*time.Millisecond {
		wait = 8 * time.Millisecond
	}
	if wait > 33*time.Millisecond {
		wait = 33 * time.Millisecond
	}
	if first {
		wait = 300 * time.Millisecond
	}
	deadline := time.Now().Add(wait)

	for {
		sample, err := sampleFromBytes(e.nv12, ts, dur)
		if err != nil {
			return nil, false, err
		}
		hr := rawCall(e.tr, vtProcessInput, uintptr(e.inID), sample, 0)
		comRelease(sample)
		switch uint32(hr) {
		case sOK:
		case mfENotAccepting:
			if !e.waitEvent(deadline) {
				return nil, false, nil // 本帧丢弃，下个节拍再试
			}
			continue
		default:
			return nil, false, fmt.Errorf("ProcessInput(%dx%d): %w", e.w, e.h, hresErr(hr))
		}
		break
	}

	if e.async {
		ready, werr := e.waitOutput(deadline)
		if werr != nil {
			return nil, false, werr
		}
		if !ready {
			return nil, false, nil
		}
	}
	for {
		data, isKey, more, err := e.readOutput()
		if err != nil {
			return chunks, key, err
		}
		if data != nil {
			if isKey && len(e.seqHeader) > 0 && !hasParamSets(e.codec, data) {
				data = append(append(make([]byte, 0, len(e.seqHeader)+len(data)), e.seqHeader...), data...)
			}
			chunks = append(chunks, data)
			key = key || isKey
		}
		if more {
			continue
		}
		if len(chunks) > 0 || !e.async {
			break
		}
		ready, werr := e.waitOutput(deadline)
		if werr != nil {
			return chunks, key, werr
		}
		if !ready {
			break
		}
	}
	return chunks, key, nil
}

// waitEvent 在 deadline 前等待任意一个 Media Foundation 事件。
func (e *Encoder) waitEvent(deadline time.Time) bool {
	for {
		if ev, ok := e.pollEvent(); ok {
			comRelease(ev)
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
}

// waitOutput 等待 METransformHaveOutput 事件；期间到达的其他事件（如 NeedInput）直接跳过。
func (e *Encoder) waitOutput(deadline time.Time) (bool, error) {
	for {
		ev, ok := e.pollEvent()
		if !ok {
			if !time.Now().Before(deadline) {
				return false, nil
			}
			time.Sleep(time.Millisecond)
			continue
		}
		met := eventType(ev)
		if met == meError {
			var status uint32
			_ = rawCall(ev, vtEventGetStatus, uintptr(unsafe.Pointer(&status)))
			comRelease(ev)
			return false, fmt.Errorf("编码器事件错误: %w", hresErr(uintptr(status)))
		}
		comRelease(ev)
		if met == meTransformHaveOutput {
			return true, nil
		}
	}
}

// pollEvent 非阻塞地取一个事件；没有事件时返回 false。
func (e *Encoder) pollEvent() (uintptr, bool) {
	if e.eventGen == 0 {
		return 0, false
	}
	var ev uintptr
	if comCall(e.eventGen, vtGetEvent, mfEventFlagNoWait, uintptr(unsafe.Pointer(&ev))) == nil && ev != 0 {
		return ev, true
	}
	return 0, false
}

// eventType 读取 IMFMediaEvent::GetType。
func eventType(ev uintptr) uint32 {
	var met uint32
	if rawCall(ev, vtEventGetType, uintptr(unsafe.Pointer(&met))) != sOK {
		return 0
	}
	return met
}

// readOutput 读取一次 ProcessOutput；more 表示还有后续输出可立刻取。
func (e *Encoder) readOutput() (data []byte, key, more bool, err error) {
	var buf mftOutputDataBuffer
	buf.StreamID = e.outID
	var own uintptr
	if !e.providesSamples {
		own, err = sampleOfSize(e.outSize)
		if err != nil {
			return nil, false, false, err
		}
		buf.Sample = own
	}
	var status uint32
	hr := rawCall(e.tr, vtProcessOutput, 0, 1,
		uintptr(unsafe.Pointer(&buf)), uintptr(unsafe.Pointer(&status)))
	switch uint32(hr) {
	case sOK:
		if buf.Sample != 0 {
			if raw, ok := sampleBytes(buf.Sample); ok {
				var keyNAL bool
				data, keyNAL = toAnnexB(e.codec, raw)
				key = key || keyNAL || sampleIsKey(buf.Sample)
			}
			comRelease(buf.Sample)
		}
		if buf.Events != 0 {
			comRelease(buf.Events)
		}
		return data, key, status&1 != 0, nil
	case mfETransformNeedMoreInput:
		if own != 0 {
			comRelease(own)
		}
		return nil, false, false, nil
	case mfETransformStreamChange:
		if own != 0 {
			comRelease(own)
		}
		if err := e.renegotiate(); err != nil {
			return nil, false, false, err
		}
		return nil, false, true, nil
	default:
		if own != 0 {
			comRelease(own)
		}
		return nil, false, false, fmt.Errorf("ProcessOutput: %w", hresErr(hr))
	}
}

// renegotiate 码流参数变化后重新设置输出类型并刷新序列头。
func (e *Encoder) renegotiate() error {
	t := e.pickOutputType(e.tr)
	if t == 0 {
		return errors.New("编码器未提供新的输出类型")
	}
	defer comRelease(t)
	_ = attrSetU64(t, &mfMTFrameSize, packSize(e.w, e.h))
	_ = attrSetU64(t, &mfMTFrameRate, packRate(e.fps, 1))
	_ = attrSetU32(t, &mfMTInterlaceMode, mfVideoInterlaceProgressive)
	_ = attrSetU32(t, &mfMTAvgBitrate, uint32(e.bitrate))
	if err := comCall(e.tr, vtSetOutputType, 0, t, 0); err != nil {
		return err
	}
	if blob := attrGetBlob(t, &mfMTSeqHeader); len(blob) > 0 {
		e.seqHeader, _ = toAnnexB(e.codec, blob)
	}
	return nil
}

// drainOutput 丢弃已产出的码流，用于腾出编码器内部队列。
func (e *Encoder) drainOutput() {
	for i := 0; i < 8; i++ {
		_, _, more, err := e.readOutput()
		if err != nil || !more {
			return
		}
	}
}

// Size 返回编码尺寸。
func (e *Encoder) Size() (int, int) { return e.w, e.h }

// Hardware 返回是否使用 GPU 硬件编码器。
func (e *Encoder) Hardware() bool { return e.hardware }

// Bitrate 返回当前目标码率（bps）。
func (e *Encoder) Bitrate() int { return e.bitrate }

// Close 结束流并释放编码器。
func (e *Encoder) Close() {
	tr, gen := e.tr, e.eventGen
	e.tr, e.eventGen = 0, 0
	if tr == 0 {
		return
	}
	_ = comDo(func() {
		_ = comCall(tr, vtProcessMessage, mftMessageNotifyEndOfStream, 0)
		_ = comCall(tr, vtProcessMessage, mftMessageNotifyEndStreaming, 0)
		comRelease(gen)
		comRelease(tr)
	})
}

// sampleOfSize 创建指定缓冲大小的 IMFSample（供 ProcessOutput 写入）。
func sampleOfSize(size int) (uintptr, error) {
	sample, err := createSample()
	if err != nil {
		return 0, err
	}
	buf, err := createBuffer(size)
	if err != nil {
		comRelease(sample)
		return 0, err
	}
	if err := comCall(sample, vtAddBuffer, buf); err != nil {
		comRelease(buf)
		comRelease(sample)
		return 0, err
	}
	comRelease(buf)
	return sample, nil
}
