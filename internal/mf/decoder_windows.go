//go:build windows

package mf

import (
	"errors"
	"fmt"
	"image"
	"unsafe"
)

// Decoder 同步解码器：输入 Annex-B 码流，输出 RGBA 画面。
type Decoder struct {
	codec string
	tr    uintptr
	inID  uint32
	outID uint32

	providesSamples bool
	outSize         int
	w, h            int
	stride          int
	canvas          *image.RGBA
	frameIdx        int64
	seqHeader       []byte
}

// OpenDecoder 打开解码器（H.264 系统自带；H.265 需要系统装有 HEVC 解码组件）。
// seqHeader 为 Annex-B 形式的 SPS/PPS（含起始码），系统解码器要求通过输入类型下发。
func OpenDecoder(codec string, w, h int, seqHeader []byte) (*Decoder, error) {
	if codec != "h264" && codec != "hevc" {
		return nil, fmt.Errorf("不支持的解码格式 %q", codec)
	}
	if w < 16 || h < 16 {
		return nil, fmt.Errorf("非法解码尺寸: %dx%d", w, h)
	}
	d := &Decoder{codec: codec, w: w, h: h, stride: w, outSize: 1 << 20, seqHeader: seqHeader}
	var openErr error
	if err := comDo(func() { openErr = d.open() }); err != nil {
		return nil, err
	}
	if openErr != nil {
		d.Close()
		return nil, openErr
	}
	return d, nil
}

func (d *Decoder) open() error {
	// H.264 优先用系统自带解码器：枚举结果里可能混入只能吃 DXVA 表面的厂商解码器。
	if d.codec == "h264" {
		if tr, err := coCreate(clsidMSH264Decoder, &iidIMFTransform); err == nil {
			if err := d.setup(tr); err == nil {
				d.tr = tr
				return nil
			}
			comRelease(tr)
		}
	}

	in := packTypeInfo{mfMediaTypeVideo, codecGUID(d.codec)}
	out := packTypeInfo{mfMediaTypeVideo, mfVideoFormatNV12}
	acts, err := enumTransforms(mftCategoryVideoDecoder, mftEnumFlagSyncMFT|mftEnumFlagSortAndFilter, &in, &out)
	if err != nil {
		return err
	}
	if len(acts) == 0 {
		acts, err = enumTransforms(mftCategoryVideoDecoder, mftEnumFlagSyncMFT, nil, nil)
		if err != nil {
			return err
		}
	}
	defer releaseAll(acts)

	var lastErr error
	for _, act := range acts {
		tr, err := activate(act)
		if err != nil {
			lastErr = err
			continue
		}
		if isAsync(tr) {
			// 异步解码器要配事件循环，这里只接受同步 MFT。
			comRelease(tr)
			lastErr = errors.New("解码器为异步模式")
			continue
		}
		d.tr = tr
		if err := d.setup(tr); err != nil {
			lastErr = err
			comRelease(tr)
			d.tr = 0
			continue
		}
		return nil
	}
	if lastErr == nil {
		lastErr = errors.New("系统没有可用的解码器")
	}
	return fmt.Errorf("初始化 %s 解码器失败: %w", d.codec, lastErr)
}

func (d *Decoder) setup(tr uintptr) error {
	// 低延迟解码（CODECAPI_AVLowLatencyMode）：不开时系统 H.264 解码器会攒一大
	// 批帧才吐输出，实时画面会一直拿不到帧；开启后每次 ProcessInput 即可取回画面。
	var attrs uintptr
	if comCall(tr, vtGetAttributes, uintptr(unsafe.Pointer(&attrs))) == nil && attrs != 0 {
		_ = attrSetU32(attrs, &mfLowLatency, 1)
		comRelease(attrs)
	}
	inType, err := createMediaType()
	if err != nil {
		return err
	}
	defer comRelease(inType)
	_ = attrSetGUID(inType, &mfMTMajorType, &mfMediaTypeVideo)
	sub := codecGUID(d.codec)
	_ = attrSetGUID(inType, &mfMTSubtype, &sub)
	_ = attrSetU64(inType, &mfMTFrameSize, packSize(d.w, d.h))
	_ = attrSetU64(inType, &mfMTFrameRate, packRate(30, 1))
	_ = attrSetU32(inType, &mfMTInterlaceMode, mfVideoInterlaceProgressive)
	if len(d.seqHeader) > 0 {
		_ = attrSetBlob(inType, &mfMTSeqHeader, d.seqHeader)
	}
	if err := comCall(tr, vtSetInputType, 0, inType, 0); err != nil {
		return fmt.Errorf("设置解码输入类型失败: %w", err)
	}

	if err := d.applyOutputType(tr); err != nil {
		return err
	}

	var nIn, nOut uint32
	_ = comCall(tr, vtGetStreamCount, uintptr(unsafe.Pointer(&nIn)), uintptr(unsafe.Pointer(&nOut)))
	inID, outID := uint32(0), uint32(0)
	if comCall(tr, vtGetStreamIDs, 1, uintptr(unsafe.Pointer(&inID)), 1, uintptr(unsafe.Pointer(&outID))) != nil {
		inID, outID = 0, 0
	}
	d.inID, d.outID = inID, outID

	var osi mftOutputStreamInfo
	if comCall(tr, vtGetOutputStreamInfo, uintptr(d.outID), uintptr(unsafe.Pointer(&osi))) == nil {
		if osi.Size > 0 {
			d.outSize = int(osi.Size)
		}
		d.providesSamples = osi.Flags&mftOutputStreamProvidesSamples != 0
	}
	_ = comCall(tr, vtProcessMessage, mftMessageNotifyBeginStreaming, 0)
	_ = comCall(tr, vtProcessMessage, mftMessageNotifyStartOfStream, 0)
	return nil
}

// applyOutputType 选择 NV12 输出类型并读回实际尺寸与行跨度。
func (d *Decoder) applyOutputType(tr uintptr) error {
	var chosen uintptr
	chosenIdx := -1
	for i := 0; i < 32; i++ {
		var t uintptr
		if comCall(tr, vtGetOutputAvailableType, 0, uintptr(i), uintptr(unsafe.Pointer(&t))) != nil || t == 0 {
			break
		}
		sub, ok := mediaTypeSubtype(t)
		if ok && guidEqual(sub, mfVideoFormatNV12) {
			chosen = t
			chosenIdx = i
			break
		}
		comRelease(t)
	}
	if chosen == 0 {
		return errors.New("解码器不提供 NV12 输出")
	}
	defer comRelease(chosen)

	_ = attrSetU64(chosen, &mfMTFrameSize, packSize(d.w, d.h))
	_ = attrSetU32(chosen, &mfMTInterlaceMode, mfVideoInterlaceProgressive)
	if err := comCall(tr, vtSetOutputType, 0, chosen, 0); err != nil {
		// 解码器可能已锁定输出分辨率：取未修改的类型原样设置。
		var t uintptr
		if comCall(tr, vtGetOutputAvailableType, 0, uintptr(chosenIdx), uintptr(unsafe.Pointer(&t))) != nil || t == 0 {
			return fmt.Errorf("设置解码输出类型失败: %w", err)
		}
		defer comRelease(t)
		if err2 := comCall(tr, vtSetOutputType, 0, t, 0); err2 != nil {
			return fmt.Errorf("设置解码输出类型失败: %w", err)
		}
	}

	var cur uintptr
	if comCall(tr, vtGetOutputCurrentType, 0, uintptr(unsafe.Pointer(&cur))) == nil && cur != 0 {
		if v, err := attrGetU32(cur, &mfMTDefaultStride); err == nil {
			s := int(int32(v))
			if s < 0 {
				s = -s // 负值表示自下而上的行序，跨度取绝对值
			}
			if s > 0 {
				d.stride = s
			}
		}
		comRelease(cur)
	}
	if d.stride < d.w {
		d.stride = d.w
	}
	d.canvas = nil
	return nil
}

// Decode 送入一段 Annex-B 码流，返回本次解出的画面（可能为 nil：解码器还在缓冲）。
func (d *Decoder) Decode(annexB []byte, key bool) (*image.RGBA, error) {
	if d.tr == 0 {
		return nil, errors.New("解码器未打开")
	}
	if len(annexB) == 0 {
		return nil, nil
	}
	var img *image.RGBA
	var runErr error
	if err := comDo(func() { img, runErr = d.decode(annexB, key) }); err != nil {
		return nil, err
	}
	return img, runErr
}

func (d *Decoder) decode(annexB []byte, key bool) (*image.RGBA, error) {
	const dur = int64(10_000_000 / 30)
	ts := d.frameIdx * dur
	d.frameIdx++

	sample, err := sampleFromBytes(annexB, ts, dur)
	if err != nil {
		return nil, err
	}
	if key {
		_ = attrSetU32(sample, &mfSampleExtCleanPoint, 1)
	}
	hr := rawCall(d.tr, vtProcessInput, uintptr(d.inID), sample, 0)
	comRelease(sample)
	var prev *image.RGBA
	if uint32(hr) == mfENotAccepting {
		// 上一批还没取走：先抽出已解出的画面，再重试一次。
		var err error
		if prev, err = d.pump(); err != nil {
			return nil, err
		}
		sample, err = sampleFromBytes(annexB, ts, dur)
		if err != nil {
			return prev, err
		}
		hr = rawCall(d.tr, vtProcessInput, uintptr(d.inID), sample, 0)
		comRelease(sample)
		if uint32(hr) == mfENotAccepting {
			return prev, nil
		}
	}
	if uint32(hr) != 0 && uint32(hr) != mfETransformNeedMoreInput {
		return prev, hresErr(hr)
	}
	img, err := d.pump()
	if img == nil {
		img = prev
	}
	return img, err
}

// pump 循环取解码输出，返回最后一帧画面。
func (d *Decoder) pump() (*image.RGBA, error) {
	var img *image.RGBA
	for i := 0; i < 16; i++ {
		var buf mftOutputDataBuffer
		buf.StreamID = d.outID
		var own uintptr
		if !d.providesSamples {
			var err error
			own, err = sampleOfSize(d.outSize)
			if err != nil {
				return img, err
			}
			buf.Sample = own
		}
		var status uint32
		hr := rawCall(d.tr, vtProcessOutput, 0, 1,
			uintptr(unsafe.Pointer(&buf)), uintptr(unsafe.Pointer(&status)))
		switch uint32(hr) {
		case sOK:
			if buf.Sample != 0 {
				if raw, ok := sampleBytes(buf.Sample); ok {
					if frame := d.convert(raw); frame != nil {
						img = frame
					}
				}
				comRelease(buf.Sample)
			}
			if buf.Events != 0 {
				comRelease(buf.Events)
			}
			if status&1 == 0 {
				return img, nil
			}
		case mfETransformNeedMoreInput:
			if own != 0 {
				comRelease(own)
			}
			return img, nil
		case mfETransformStreamChange:
			if own != 0 {
				comRelease(own)
			}
			if err := d.applyOutputType(d.tr); err != nil {
				return img, err
			}
		default:
			if own != 0 {
				comRelease(own)
			}
			return img, hresErr(hr)
		}
	}
	return img, nil
}

// convert 把 NV12 输出转成 RGBA 画布。
func (d *Decoder) convert(src []byte) *image.RGBA {
	w, h, stride := d.w, d.h, d.stride
	if w <= 0 || h <= 0 {
		return nil
	}
	// 解码器按宏块对齐输出（如 360 行补到 368），色度平面从对齐后的行数开始。
	codedH := h
	if stride > 0 {
		if n := len(src) * 2 / (3 * stride); n >= h {
			codedH = n
		}
	}
	if len(src) < stride*codedH*3/2 {
		if s := len(src) * 2 / (3 * h); s > stride {
			stride = s
			codedH = h
		}
		if len(src) < stride*codedH*3/2 {
			return nil
		}
	}
	if d.canvas == nil || d.canvas.Rect.Dx() != w || d.canvas.Rect.Dy() != h {
		d.canvas = image.NewRGBA(image.Rect(0, 0, w, h))
	}
	nv12ToRGBA(src, stride, w, codedH, h, d.canvas)
	return d.canvas
}

// flush 送 drain 消息并取出剩余输出，用于会话结束或测试收尾。
func (d *Decoder) flush() *image.RGBA {
	if d.tr == 0 {
		return nil
	}
	var img *image.RGBA
	_ = comDo(func() {
		_ = comCall(d.tr, vtProcessMessage, mftMessageCommandDrain, 0)
		img, _ = d.pump()
	})
	return img
}

// Size 返回当前解码尺寸。
func (d *Decoder) Size() (int, int) { return d.w, d.h }

// Close 释放解码器。
func (d *Decoder) Close() {
	tr := d.tr
	d.tr = 0
	if tr == 0 {
		return
	}
	_ = comDo(func() {
		_ = comCall(tr, vtProcessMessage, mftMessageNotifyEndOfStream, 0)
		_ = comCall(tr, vtProcessMessage, mftMessageNotifyEndStreaming, 0)
		comRelease(tr)
	})
}
