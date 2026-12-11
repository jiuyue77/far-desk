package session

import (
	"image"
	"image/color"
	"testing"
	"time"
)

func TestCloneRGBAIsIndependentFromDecoderBuffer(t *testing.T) {
	src := image.NewRGBA(image.Rect(3, 5, 5, 7))
	src.SetRGBA(3, 5, color.RGBA{R: 10, G: 20, B: 30, A: 255})

	got := cloneRGBA(src)
	src.SetRGBA(3, 5, color.RGBA{R: 90, G: 80, B: 70, A: 255})

	if got.Rect != src.Rect {
		t.Fatalf("clone bounds = %v, want %v", got.Rect, src.Rect)
	}
	if pixel := got.RGBAAt(3, 5); pixel.R != 10 || pixel.G != 20 || pixel.B != 30 || pixel.A != 255 {
		t.Fatalf("clone pixel changed with source: %+v", pixel)
	}
}

func TestDetailsRetainsSenderAndReceiverFrameMetrics(t *testing.T) {
	st := &connStats{}
	st.setStats(agentStats{FPS: 24, KBps: 96, CaptureMode: "dxgi"})
	st.addFrame(1920, 1080)
	st.addBytes(2048)
	st.last = time.Now().Add(-time.Second)
	st.sample()

	var got Details
	st.apply(&got)
	if got.AgentFPS != 24 || got.AgentKBps != 96 {
		t.Fatalf("sender metrics = %.1f fps / %.1f KB/s, want 24 fps / 96 KB/s", got.AgentFPS, got.AgentKBps)
	}
	if got.CaptureMode != "dxgi" {
		t.Fatalf("capture mode = %q, want dxgi", got.CaptureMode)
	}
	if got.FPS <= 0 || got.KBps <= 0 {
		t.Fatalf("receiver metrics were not tracked: %.1f fps / %.1f KB/s", got.FPS, got.KBps)
	}
}
