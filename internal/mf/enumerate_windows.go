//go:build windows

package mf

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// CodecID 把编码名映射为协议里的数值：1=H.264，2=H.265。
func CodecID(codec string) uint8 {
	switch codec {
	case "h264":
		return 1
	case "hevc":
		return 2
	}
	return 0
}

// CodecName 把协议里的数值还原为编码名。
func CodecName(id uint8) string {
	switch id {
	case 1:
		return "h264"
	case 2:
		return "hevc"
	}
	return ""
}

func codecGUID(codec string) windows.GUID {
	if codec == "hevc" {
		return mfVideoFormatHEVC
	}
	return mfVideoFormatH264
}

// ProbeEncoders 枚举本机可用的硬件 H.264/H.265 编码器。
// 只反映「系统注册了硬件 MFT」，真正能否出流由 OpenEncoder 决定。
func ProbeEncoders() []string {
	out := make([]string, 0, 2)
	for _, codec := range []string{"h264", "hevc"} {
		if available(mftCategoryVideoEncoder, mftEnumFlagHardware|mftEnumFlagSortAndFilter, false, codec) {
			out = append(out, codec)
		}
	}
	return out
}

// ProbeDecoders 枚举本机可用的同步解码器（H.264 系统自带；H.265 需系统装有 HEVC 解码器）。
func ProbeDecoders() []string {
	out := make([]string, 0, 2)
	for _, codec := range []string{"h264", "hevc"} {
		if available(mftCategoryVideoDecoder, mftEnumFlagSyncMFT|mftEnumFlagSortAndFilter, true, codec) {
			out = append(out, codec)
		}
	}
	return out
}

// available 先用类型过滤枚举，过滤不到再退回全量枚举逐个核对类型。
// 部分显卡驱动注册 MFT 时不写 subtype 信息，只靠过滤会误判为「不支持」。
func available(category windows.GUID, flags uint32, decoder bool, codec string) bool {
	g := codecGUID(codec)
	in, out := &packTypeInfo{mfMediaTypeVideo, mfVideoFormatNV12}, &packTypeInfo{mfMediaTypeVideo, g}
	if decoder {
		in, out = &packTypeInfo{mfMediaTypeVideo, g}, &packTypeInfo{mfMediaTypeVideo, mfVideoFormatNV12}
	}
	if items, err := enumTransforms(category, flags, in, out); err == nil && len(items) > 0 {
		releaseAll(items)
		return true
	}
	items, err := enumTransforms(category, flags&^mftEnumFlagSyncMFT, nil, nil)
	if err != nil {
		return false
	}
	defer releaseAll(items)
	for _, act := range items {
		if transformMatches(act, decoder, codec) {
			return true
		}
	}
	return false
}

// transformMatches 激活 MFT 后核对码流格式；解码器还要求是同步 MFT。
func transformMatches(act uintptr, decoder bool, codec string) bool {
	tr, err := activate(act)
	if err != nil {
		return false
	}
	defer comRelease(tr)
	if decoder && isAsync(tr) {
		return false
	}
	role := uintptr(vtGetOutputAvailableType) // 编码器看输出类型
	if decoder {
		role = vtGetInputAvailableType
	}
	want := codecGUID(codec)
	for i := 0; i < 16; i++ {
		var t uintptr
		if comCall(tr, int(role), 0, uintptr(i), uintptr(unsafe.Pointer(&t))) != nil || t == 0 {
			return false
		}
		sub, ok := mediaTypeSubtype(t)
		comRelease(t)
		if ok && guidEqual(sub, want) {
			return true
		}
	}
	return false
}

// isAsync 判断 MFT 是否为异步模式（异步 MFT 必须解锁并处理事件，这里只用于跳过）。
func isAsync(tr uintptr) bool {
	var attr uintptr
	if comCall(tr, vtGetAttributes, uintptr(unsafe.Pointer(&attr))) != nil || attr == 0 {
		return false
	}
	v, err := attrGetU32(attr, &mfTransformAsync)
	return err == nil && v != 0
}

// BitrateFor 按分辨率、帧率与质量估算目标码率（bps）。
// 桌面画面细节多，码率过低会把文字糊成色块，这里按 0.06–0.16 bit/像素 取值。
func BitrateFor(w, h, fps, quality int) int {
	if w <= 0 || h <= 0 {
		return 4 << 20
	}
	if fps < 1 {
		fps = 30
	}
	if quality < 40 {
		quality = 40
	}
	if quality > 95 {
		quality = 95
	}
	bpp := 0.06 + float64(quality-40)/55*0.10
	bps := float64(w) * float64(h) * float64(fps) * bpp
	const mib = 1024 * 1024
	if bps < 1.5*mib {
		bps = 1.5 * mib
	}
	if bps > 25*mib {
		bps = 25 * mib
	}
	return int(bps)
}
