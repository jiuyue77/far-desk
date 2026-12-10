package mf

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// avccSample 构造一段 AVCC：AUD + SPS + PPS + IDR。
func avccSample() []byte {
	nals := [][]byte{
		{0x09, 0x10},
		{0x67, 0x42, 0x00, 0x1e},
		{0x68, 0xce, 0x3c, 0x80},
		{0x65, 0x88, 0x84, 0x00},
	}
	var out []byte
	for _, nal := range nals {
		var hdr [4]byte
		binary.BigEndian.PutUint32(hdr[:], uint32(len(nal)))
		out = append(out, hdr[:]...)
		out = append(out, nal...)
	}
	return out
}

func TestToAnnexB(t *testing.T) {
	avcc := avccSample()
	annex, key := toAnnexB("h264", avcc)
	if !key {
		t.Fatal("未识别出关键帧")
	}
	if !bytes.HasPrefix(annex, []byte{0, 0, 0, 1}) {
		t.Fatalf("缺少起始码: % x", annex[:8])
	}
	if bytes.Contains(annex[:4], []byte{0x09}) {
		t.Fatalf("长度前缀未转换: % x", annex[:8])
	}
	if n := bytes.Count(annex, []byte{0, 0, 0, 1}); n != 4 {
		t.Fatalf("NAL 数量错误: %d", n)
	}
	if !hasParamSets("h264", annex) {
		t.Fatal("参数集识别失败")
	}

	// 已是 Annex-B 时应原样返回
	again, key2 := toAnnexB("h264", annex)
	if !key2 || !bytes.Equal(again, annex) {
		t.Fatal("Annex-B 码流不应被改写")
	}

	// 非关键帧
	p := []byte{0, 0, 0, 1, 0x41, 0x9a, 0x00}
	if _, k := toAnnexB("h264", p); k {
		t.Fatal("P 帧被误判为关键帧")
	}
}

func TestIsKeyHEVC(t *testing.T) {
	// HEVC IDR_W_RADL：nal_unit_type = 19，首字节 0x26
	nal := []byte{0x26, 0x01, 0xaf}
	if !isKeyNAL("hevc", nal) {
		t.Fatal("HEVC IDR 未识别")
	}
	if isKeyNAL("hevc", []byte{0x02, 0x01}) {
		t.Fatal("HEVC 非关键帧误判")
	}
}
