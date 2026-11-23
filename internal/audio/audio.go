// Package audio 负责受控端系统声音环回采集与主控端 PCM 播放。
//
// 阶段一使用 16bit PCM 直传：局域网带宽充足，且不引入 CGO 版 Opus，
// 保持 Win7 + 单 Go 工具链的可构建性。采样率与声道数以设备混音格式为准，
// 由受控端在采集开始时通过 AUDIO_FORMAT 帧告知主控端。
package audio

// Format 主控端播放使用的 PCM 格式。
type Format struct {
	Rate     int
	Channels int
	Bits     int
}

// ChunkMS 受控端每次回调携带的音频时长（毫秒）。
const ChunkMS = 20
