//go:build windows

package ui

import (
	"bytes"
	"fmt"
	"image/jpeg"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lxn/walk"

	"fardesk/internal/i18n"
	"fardesk/internal/recording"
)

// 录制按固定帧率采样最新画面：AVI 需要恒定帧率，按到达逐帧写会因
// 画面帧率波动导致回放忽快忽慢。
const (
	recordingFPS      = 10
	recordingInterval = time.Second / recordingFPS
)

// toggleSessionRecording 开始/结束当前会话的画面录制。
func (a *App) toggleSessionRecording() {
	s := a.activeSession()
	if s == nil || !s.viewer.IsActive() {
		return
	}
	if s.isRecording() {
		s.stopRecording()
		return
	}
	dlg := walk.FileDialog{
		Title:    i18n.T("session.record.title"),
		Filter:   i18n.T("session.record.filter"),
		FilePath: defaultRecordingPath(s),
	}
	ok, err := dlg.ShowSave(a.sessWin)
	if err != nil {
		log.Printf("选择录制文件失败: %v", err)
		return
	}
	if !ok {
		return
	}
	path := dlg.FilePath
	if !strings.EqualFold(filepath.Ext(path), ".avi") {
		path += ".avi"
	}
	if err := s.startRecording(path); err != nil {
		walk.MsgBox(a.sessWin, i18n.T("session.record.title"), err.Error(),
			walk.MsgBoxIconError|walk.MsgBoxOK)
		return
	}
	a.setStatus(i18n.T("status.recordStart", "path", path))
	a.refreshSessionBar()
}

// defaultRecordingPath 默认保存到「视频」目录，文件名带设备名与时间。
func defaultRecordingPath(s *sessionView) string {
	name := sanitizeFileName(s.name())
	if name == "" {
		name = "FarDesk"
	}
	stamp := time.Now().Format("20060102-150405")
	file := name + "-" + stamp + ".avi"
	home, err := os.UserHomeDir()
	if err != nil {
		return file
	}
	if dir := filepath.Join(home, "Videos"); dirExists(dir) {
		return filepath.Join(dir, file)
	}
	return filepath.Join(home, file)
}

func dirExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

// sanitizeFileName 去掉 Windows 文件名不允许的字符。
func sanitizeFileName(name string) string {
	replacer := strings.NewReplacer(`\`, "-", "/", "-", ":", "-", "*", "-",
		"?", "-", `"`, "-", "<", "-", ">", "-", "|", "-")
	return strings.TrimSpace(replacer.Replace(name))
}

// isRecording 当前会话是否正在录制。
func (s *sessionView) isRecording() bool { return s.recActive.Load() }

// startRecording 开始录制并启动采样协程。
func (s *sessionView) startRecording(path string) error {
	if s.recActive.Swap(true) {
		return fmt.Errorf("该会话已在录制")
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	s.recMu.Lock()
	s.recStop, s.recDone = stop, done
	s.recMu.Unlock()
	s.recFrame.Store(nil)
	go s.recordLoop(path, stop, done)
	s.audit("record", "开始录制: "+path)
	return nil
}

// stopRecording 请求结束录制并等待文件收尾。
//
// 等待是必须的：录制协程收尾时会清 recActive，若用户在返回值后立刻重新开始，
// 旧的收尾会把新录制的状态抹掉。收尾只有一次 JPEG 编码，耗时可控。
func (s *sessionView) stopRecording() {
	s.recMu.Lock()
	stop, done := s.recStop, s.recDone
	s.recStop, s.recDone = nil, nil
	s.recMu.Unlock()
	if stop != nil {
		close(stop)
	}
	if done != nil {
		<-done
	}
}

func (s *sessionView) recordLoop(path string, stop, done chan struct{}) {
	frames, fail := s.captureFrames(path, stop)
	s.recActive.Store(false)
	// 先关闭 done 再与 UI 同步：stopRecording 可能在 UI 线程等待 done，
	// 反过来等 Synchronize 会死锁。
	close(done)
	s.recFrame.Store(nil)
	s.audit("record", fmt.Sprintf("结束录制: %s（%d 帧）", path, frames))
	app := s.app
	app.ui(func() {
		app.refreshSessionBar()
		if fail != "" {
			app.setStatus(i18n.T("status.recordError", "err", fail))
			return
		}
		app.setStatus(i18n.T("status.recordSaved", "path", path, "frames", fmt.Sprint(frames)))
	})
}

// captureFrames 每 100ms 取最新一帧编码为 JPEG 写入 AVI，返回帧数与失败原因。
func (s *sessionView) captureFrames(path string, stop <-chan struct{}) (int, string) {
	ticker := time.NewTicker(recordingInterval)
	defer ticker.Stop()
	var w *recording.Writer
	defer func() {
		if w != nil {
			if err := w.Close(); err != nil {
				log.Printf("录制收尾失败: %v", err)
			}
		}
	}()
	for {
		select {
		case <-stop:
			if w == nil {
				// 还没有收到任何画面，不留下空文件。
				return 0, i18n.T("session.record.empty")
			}
			return w.Frames(), ""
		case <-ticker.C:
		}
		img := s.recFrame.Load()
		if img == nil || img.Rect.Dx() <= 0 || img.Rect.Dy() <= 0 {
			continue
		}
		if w == nil {
			var err error
			w, err = recording.Create(path, img.Rect.Dx(), img.Rect.Dy(), recordingFPS)
			if err != nil {
				return 0, err.Error()
			}
		}
		// 远程分辨率变化时 AVI 尺寸无法中途变更，保留已录内容并结束。
		if img.Rect.Dx() != w.Width() || img.Rect.Dy() != w.Height() {
			return w.Frames(), i18n.T("session.record.resized")
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
			return w.Frames(), err.Error()
		}
		if err := w.WriteJPEG(buf.Bytes()); err != nil {
			return w.Frames(), err.Error()
		}
	}
}
