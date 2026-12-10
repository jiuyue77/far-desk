//go:build windows

package agent

import (
	"encoding/json"
	"log"
	"os"

	"fardesk/internal/clipboard"
	"fardesk/internal/proto"
	"fardesk/internal/xfer"
)

// sendLocalClipboard 把本机剪贴板变化同步给主控端：文件 > 图片 > 文本 > 空。
// 超过上限或读取失败时静默跳过，避免误复制整个磁盘造成长时间占用。
func sendLocalClipboard(conn proto.FrameConn) error {
	hasFiles, hasImage, hasText := clipboard.Formats()
	switch {
	case hasFiles:
		paths, ok := clipboard.ReadFiles()
		if !ok || len(paths) == 0 {
			return nil
		}
		count, total, err := xfer.Measure(paths)
		if err != nil || count == 0 || count > clipboard.MaxFiles || total > clipboard.MaxFileBytes {
			log.Printf("剪贴板文件超出同步上限或无法读取，已跳过（%d 个，%d 字节）", count, total)
			return nil
		}
		files := make([]proto.ClipFile, 0, len(paths))
		for _, p := range paths {
			var size int64
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				size = st.Size()
			}
			files = append(files, proto.ClipFile{Path: p, Size: size})
		}
		payload, err := json.Marshal(proto.ClipFiles{Files: files, Total: total})
		if err != nil {
			return err
		}
		return conn.WriteFrame(&proto.Frame{Chan: proto.ChanClip, Type: proto.ClipFilesOffer, Payload: payload})
	case hasImage:
		png, ok := clipboard.ReadImage()
		if !ok {
			return nil
		}
		if len(png) > clipboard.MaxImageBytes {
			log.Printf("剪贴板图片超出同步上限（%d 字节），已跳过", len(png))
			return nil
		}
		return conn.WriteFrame(&proto.Frame{Chan: proto.ChanClip, Type: proto.ClipImage, Payload: png})
	case hasText:
		text, ok := clipboard.ReadText()
		if !ok {
			return nil
		}
		if text == "" {
			return conn.WriteFrame(&proto.Frame{Chan: proto.ChanClip, Type: proto.ClipEmpty})
		}
		return conn.WriteFrame(&proto.Frame{Chan: proto.ChanClip, Type: proto.ClipText, Payload: []byte(text)})
	default:
		// 只有剪贴板确实为空时才同步清空，含不支持格式时不打断对端剪贴板。
		if !clipboard.Empty() {
			return nil
		}
		return conn.WriteFrame(&proto.Frame{Chan: proto.ChanClip, Type: proto.ClipEmpty})
	}
}
