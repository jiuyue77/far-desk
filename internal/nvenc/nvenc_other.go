//go:build windows && !amd64

// Package nvenc 在 32 位构建里禁用：NVENC 结构体布局按 64 位对齐，
// 32 位目标机继续使用 Media Foundation 硬件编码或 JPEG。
package nvenc

import "errors"

type Encoder struct{}

func ProbeEncoders() []string { return nil }

func OpenEncoder(codec string, w, h, fps, bitrate int) (*Encoder, error) {
	return nil, errors.New("NVENC 仅支持 64 位构建")
}

func (e *Encoder) Encode(pix []byte, stride, w, h int) ([][]byte, bool, error) {
	return nil, false, errors.New("NVENC 不可用")
}

func (e *Encoder) Bitrate() int { return 0 }

func (e *Encoder) Close() {}
