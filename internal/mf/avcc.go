package mf

import "encoding/binary"

// toAnnexB 把编码器输出统一成 Annex-B（起始码）形式。
// 系统解码器实测只接受 Annex-B；Media Foundation 编码器输出的多是 AVCC，
// 转换的同时顺便解析出关键帧标记。
func toAnnexB(codec string, data []byte) ([]byte, bool) {
	if len(data) < 4 {
		return data, false
	}
	if isAnnexB(data) {
		return data, hasKeyNAL(codec, data)
	}
	out := make([]byte, 0, len(data)+16)
	key := false
	valid := false
	for off := 0; off+4 <= len(data); {
		n := int(binary.BigEndian.Uint32(data[off : off+4]))
		off += 4
		if n <= 0 || off+n > len(data) {
			// 长度前缀不可信，原样透传。
			return data, hasKeyNAL(codec, data)
		}
		nal := data[off : off+n]
		off += n
		valid = true
		if isKeyNAL(codec, nal) {
			key = true
		}
		out = append(out, 0, 0, 0, 1)
		out = append(out, nal...)
	}
	if !valid {
		return data, key
	}
	return out, key
}

func isAnnexB(data []byte) bool {
	if len(data) >= 4 && data[0] == 0 && data[1] == 0 && data[2] == 0 && data[3] == 1 {
		return true
	}
	return len(data) >= 3 && data[0] == 0 && data[1] == 0 && data[2] == 1
}

// hasKeyNAL 判断 Annex-B 码流里是否含 IDR/IRAP 关键帧。
func hasKeyNAL(codec string, data []byte) bool {
	found := false
	forEachNAL(data, func(nal []byte) {
		if !found && isKeyNAL(codec, nal) {
			found = true
		}
	})
	return found
}

// hasParamSets 判断 Annex-B 码流里是否带 SPS/PPS，避免重复拼接序列头。
func hasParamSets(codec string, data []byte) bool {
	found := false
	forEachNAL(data, func(nal []byte) {
		if !found && isParamSet(codec, nal) {
			found = true
		}
	})
	return found
}

// forEachNAL 按起始码拆分 Annex-B 码流；没有起始码时不回调。
func forEachNAL(data []byte, fn func(nal []byte)) {
	var starts []int
	for i := 0; i+3 <= len(data); i++ {
		if data[i] == 0 && data[i+1] == 0 && data[i+2] == 1 {
			starts = append(starts, i+3)
			i += 2
		}
	}
	for k, s := range starts {
		e := len(data)
		if k+1 < len(starts) {
			e = starts[k+1] - 3
		}
		for e > s && data[e-1] == 0 {
			e--
		}
		if e > s {
			fn(data[s:e])
		}
	}
}

// isKeyNAL 判断单个 NAL 是否为关键帧切片。
func isKeyNAL(codec string, nal []byte) bool {
	if len(nal) == 0 {
		return false
	}
	if codec == "hevc" {
		if len(nal) < 2 {
			return false
		}
		t := (nal[0] >> 1) & 0x3F
		return t >= 16 && t <= 23 // BLA / IDR / CRA
	}
	return nal[0]&0x1F == 5 // IDR
}

// isParamSet 判断 NAL 是否为序列/图像参数集。
func isParamSet(codec string, nal []byte) bool {
	if len(nal) == 0 {
		return false
	}
	if codec == "hevc" {
		if len(nal) < 2 {
			return false
		}
		switch (nal[0] >> 1) & 0x3F {
		case 32, 33, 34: // VPS / SPS / PPS
			return true
		}
		return false
	}
	switch nal[0] & 0x1F {
	case 7, 8: // SPS / PPS
		return true
	}
	return false
}
