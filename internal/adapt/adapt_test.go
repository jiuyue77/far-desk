package adapt

import (
	"testing"
	"time"
)

const budget30 = time.Second / 30

func TestDegradeQualityThenFPS(t *testing.T) {
	c := New(90, 30)
	c.interval = 0
	heavy := budget30 * 95 / 100 // 95% 预算
	for i := 0; i < 3; i++ {
		c.Observe(heavy, budget30)
	}
	if c.Quality() != 85 {
		t.Fatalf("连续 3 帧过载应只降质量到 85，实际 %d", c.Quality())
	}
	// 持续过载：质量降到下限后开始降帧率
	for i := 0; i < 200; i++ {
		c.Observe(heavy, budget30)
	}
	if c.Quality() != MinQuality {
		t.Fatalf("持续过载质量应到底 %d，实际 %d", MinQuality, c.Quality())
	}
	if c.FPS() >= 30 {
		t.Fatalf("质量到底后应继续降帧率，实际 %d", c.FPS())
	}
	if c.FPS() < MinFPS {
		t.Fatalf("帧率不应低于下限 %d，实际 %d", MinFPS, c.FPS())
	}
}

func TestRecoverFPSFirstThenQuality(t *testing.T) {
	c := New(90, 30)
	c.interval = 0
	heavy := budget30 * 95 / 100
	for i := 0; i < 200; i++ {
		c.Observe(heavy, budget30)
	}
	lowQ, lowFPS := c.Quality(), c.FPS()
	if lowQ != MinQuality || lowFPS != MinFPS {
		t.Fatalf("应先降到最低档，实际质量 %d 帧率 %d", lowQ, lowFPS)
	}

	light := budget30 / 4 // 25% 预算
	for i := 0; i < 300; i++ {
		c.Observe(light, budget30)
	}
	if c.FPS() != 30 {
		t.Fatalf("恢复时帧率应先回到目标 30，实际 %d", c.FPS())
	}
	if c.Quality() != 90 {
		t.Fatalf("帧率恢复后质量应回到基础值 90，实际 %d", c.Quality())
	}
}

func TestNeverExceedBaseQuality(t *testing.T) {
	c := New(60, 30)
	c.interval = 0
	light := budget30 / 5
	for i := 0; i < 500; i++ {
		c.Observe(light, budget30)
	}
	if c.Quality() != 60 {
		t.Fatalf("质量不应超过基础值 60，实际 %d", c.Quality())
	}
}

func TestSetMaxFPSClampsCurrent(t *testing.T) {
	c := New(90, 60)
	c.SetMaxFPS(5) // 文件传输降帧，低于下限被抬到 MinFPS
	if c.FPS() != MinFPS {
		t.Fatalf("目标帧率应被抬到下限 %d，实际 %d", MinFPS, c.FPS())
	}
	// 目标帧率回升不会立刻跳档，交给 Observe 逐步恢复，避免画面突变
	c.SetMaxFPS(30)
	if c.FPS() != MinFPS {
		t.Fatalf("目标帧率回升时当前帧率应保持 %d，实际 %d", MinFPS, c.FPS())
	}
	c.interval = 0
	light := budget30 / 5
	for i := 0; i < 100; i++ {
		c.Observe(light, time.Second/30)
	}
	if c.FPS() != 30 {
		t.Fatalf("空闲后应逐步恢复到 30fps，实际 %d", c.FPS())
	}
	if c.Quality() < 60 {
		t.Fatalf("恢复过程不应继续降质量，实际 %d", c.Quality())
	}
}

func TestStableLoadKeepsSettings(t *testing.T) {
	c := New(90, 30)
	c.interval = 0
	mid := budget30 * 70 / 100 // 介于两阈值之间
	for i := 0; i < 100; i++ {
		c.Observe(mid, budget30)
	}
	if c.Quality() != 90 || c.FPS() != 30 {
		t.Fatalf("负载居中时不应调整，实际质量 %d 帧率 %d", c.Quality(), c.FPS())
	}
}
