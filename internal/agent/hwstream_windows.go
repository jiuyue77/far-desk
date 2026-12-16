//go:build windows

package agent

import (
	"fardesk/internal/capture"
	"fardesk/internal/mf"
	"fardesk/internal/nvenc"
)

// encoderChoice 一种编码候选：codec 为 h264/hevc，hardware 表示是否使用 GPU，
// backend 为 "nvenc" 或空（Media Foundation）。
type encoderChoice struct {
	codec    string
	hardware bool
	backend  string
}

// videoEncoder 编码后端（Media Foundation / NVENC）的共同接口。
type videoEncoder interface {
	Encode(pix []byte, stride, w, h int) ([][]byte, bool, error)
	Bitrate() int
	Close()
}

// hwStream 会话内的 H.264/H.265 编码器封装；出错时由主循环切到下一档候选。
type hwStream struct {
	enc    videoEncoder
	choice encoderChoice
	w, h   int
}

func (h *hwStream) opened() bool { return h != nil && h.enc != nil }

func (h *hwStream) open(c encoderChoice, width, height, fps, quality int) error {
	h.close()
	bitrate := mf.BitrateFor(width, height, fps, quality)
	var (
		enc videoEncoder
		err error
	)
	if c.backend == "nvenc" {
		enc, err = nvenc.OpenEncoder(c.codec, width, height, fps, bitrate)
	} else {
		enc, err = mf.OpenEncoder(c.codec, c.hardware, width, height, fps, bitrate)
	}
	if err != nil {
		return err
	}
	h.enc, h.choice, h.w, h.h = enc, c, width, height
	return nil
}

func (h *hwStream) close() {
	if h.enc != nil {
		h.enc.Close()
		h.enc = nil
	}
}

// encode 编码一帧，返回 Annex-B 码流块与是否含关键帧。
func (h *hwStream) encode(f *capture.Frame) (chunks [][]byte, key bool, err error) {
	return h.enc.Encode(f.Pix, f.Stride, f.Width, f.Height)
}

// modeText 返回连接详情里展示的编码方式。
func (h *hwStream) modeText() string {
	if !h.opened() {
		return "JPEG"
	}
	name := "H.264"
	if h.choice.codec == "hevc" {
		name = "H.265"
	}
	if h.choice.hardware {
		return name + " 硬编"
	}
	return name + " 软编"
}

// backendText 返回编码后端名称，用于日志区分 NVENC 与 Media Foundation。
func (c encoderChoice) backendText() string {
	if c.backend == "nvenc" {
		return "NVENC"
	}
	return "Media Foundation"
}

// encoderPlan 按主控端解码能力给出候选顺序：
// NVENC H.264 → MF 硬件 H.264 → MF 硬件 H.265。
// 不提供软件 H.264 候选：1920x1080 软件编码在无独立显卡的机器（虚拟机、
// 集显办公机）上只能跑出个位数帧率，画面严重滞后；硬件档全部失败时
// 直接回退到 JPEG 脏块编码，只编码变化区域，CPU 开销远低于整帧软件编码。
func encoderPlan(decMask uint8) []encoderChoice {
	has := func(list []string, codec string) bool {
		for _, c := range list {
			if c == codec {
				return true
			}
		}
		return false
	}
	nv := nvenc.ProbeEncoders()
	hw := mf.ProbeEncoders()
	plan := make([]encoderChoice, 0, 3)
	if decMask&1 != 0 {
		if has(nv, "h264") {
			plan = append(plan, encoderChoice{codec: "h264", hardware: true, backend: "nvenc"})
		}
		if has(hw, "h264") {
			plan = append(plan, encoderChoice{codec: "h264", hardware: true})
		}
	}
	if decMask&2 != 0 && has(hw, "hevc") {
		plan = append(plan, encoderChoice{codec: "hevc", hardware: true})
	}
	return plan
}
