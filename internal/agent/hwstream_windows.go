//go:build windows

package agent

import (
	"fardesk/internal/capture"
	"fardesk/internal/mf"
)

// encoderChoice 一种编码候选：codec 为 h264/hevc，hardware 表示是否使用 GPU。
type encoderChoice struct {
	codec    string
	hardware bool
}

// hwStream 会话内的 H.264/H.265 编码器封装；出错时由主循环切到下一档候选。
type hwStream struct {
	enc    *mf.Encoder
	choice encoderChoice
	w, h   int
}

func (h *hwStream) opened() bool { return h != nil && h.enc != nil }

func (h *hwStream) open(c encoderChoice, width, height, fps, quality int) error {
	h.close()
	enc, err := mf.OpenEncoder(c.codec, c.hardware, width, height, fps, mf.BitrateFor(width, height, fps, quality))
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

// encoderPlan 按主控端解码能力给出候选顺序：硬件 H.264 → 硬件 H.265。
// 不提供软件 H.264 候选：1920x1080 软件编码在无独立显卡的机器（虚拟机、
// 集显办公机）上只能跑出个位数帧率，画面严重滞后；硬件档全部失败时
// 直接回退到 JPEG 脏块编码，只编码变化区域，CPU 开销远低于整帧软件编码。
func encoderPlan(decMask uint8) []encoderChoice {
	hw := mf.ProbeEncoders()
	hasHW := func(codec string) bool {
		for _, c := range hw {
			if c == codec {
				return true
			}
		}
		return false
	}
	plan := make([]encoderChoice, 0, 2)
	if decMask&1 != 0 && hasHW("h264") {
		plan = append(plan, encoderChoice{"h264", true})
	}
	if decMask&2 != 0 && hasHW("hevc") {
		plan = append(plan, encoderChoice{"hevc", true})
	}
	return plan
}
