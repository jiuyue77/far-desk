// Package adapt 根据采集/编码/发送耗时动态调节 JPEG 质量与采集帧率，
// 让推流在弱机、旋转屏、低带宽等场景下自动降级，恢复后再逐步升回。
package adapt

import "time"

const (
	// MinQuality 质量下限：再低画面文字会糊。
	MinQuality = 40
	// MinFPS 帧率下限：低于此值操作手感明显变差。
	MinFPS = 15

	qualityStep = 5
	qualityUp   = 3
	fpsStep     = 5

	defaultInterval = 500 * time.Millisecond
	busyThreshold   = 0.85 // 单帧耗时占预算比例超过该值视为过载
	idleThreshold   = 0.55 // 低于该值视为有余量
)

// Controller 自适应调节器。调节顺序：先降质量，质量到底再降帧率；
// 恢复时先回帧率，帧率满再回质量。
type Controller struct {
	baseQuality int
	quality     int
	maxFPS      int
	fps         int

	busy, idle int
	lastAdjust time.Time
	interval   time.Duration
}

// New 创建调节器；baseQuality 为画质模式给定的基础质量，maxFPS 为用户目标帧率。
func New(baseQuality, maxFPS int) *Controller {
	if baseQuality > 95 {
		baseQuality = 95
	}
	if baseQuality < MinQuality {
		baseQuality = MinQuality
	}
	if maxFPS < MinFPS {
		maxFPS = MinFPS
	}
	if maxFPS > 120 {
		maxFPS = 120
	}
	return &Controller{
		baseQuality: baseQuality,
		quality:     baseQuality,
		maxFPS:      maxFPS,
		fps:         maxFPS,
		interval:    defaultInterval,
	}
}

// Quality 返回当前应使用的 JPEG 质量。
func (c *Controller) Quality() int { return c.quality }

// FPS 返回当前应使用的采集帧率。
func (c *Controller) FPS() int { return c.fps }

// SetBaseQuality 更新用户选择的基础画质，并立即生效；
// 之后仍按负载在质量下限与该值之间自适应。
func (c *Controller) SetBaseQuality(v int) {
	if v > 95 {
		v = 95
	}
	if v < MinQuality {
		v = MinQuality
	}
	c.baseQuality = v
	c.quality = v
	c.busy, c.idle = 0, 0
	// 刚切换画质时先观察一个周期，避免首帧（整屏编码）立即触发降档。
	c.lastAdjust = time.Now()
}

// SetMaxFPS 更新用户目标帧率（设置页 / 文件传输降帧），当前帧率不高于它。
func (c *Controller) SetMaxFPS(v int) {
	if v < MinFPS {
		v = MinFPS
	}
	if v > 120 {
		v = 120
	}
	c.maxFPS = v
	if c.fps > v {
		c.fps = v
	}
}

// Observe 上报一帧的处理耗时（编码+发送，不含等待采集的空闲时间）与本帧时间预算。
// 升降档都受 interval 冷却约束，避免静态画面下质量来回抖动。
func (c *Controller) Observe(cost, budget time.Duration) {
	if budget <= 0 || cost < 0 {
		return
	}
	now := time.Now()
	if c.lastAdjust.IsZero() {
		c.lastAdjust = now
	}
	load := float64(cost) / float64(budget)
	switch {
	case load > busyThreshold:
		c.idle = 0
		c.busy++
		if c.busy >= 3 && now.Sub(c.lastAdjust) >= c.interval {
			c.busy = 0
			c.degrade()
			c.lastAdjust = now
		}
	case load < idleThreshold:
		c.busy = 0
		c.idle++
		if c.idle >= 6 && now.Sub(c.lastAdjust) >= c.interval {
			c.idle = 0
			c.upgrade()
			c.lastAdjust = now
		}
	default:
		c.busy, c.idle = 0, 0
	}
}

func (c *Controller) degrade() {
	if c.quality > MinQuality {
		c.quality -= qualityStep
		if c.quality < MinQuality {
			c.quality = MinQuality
		}
		return
	}
	if c.fps > MinFPS {
		c.fps -= fpsStep
		if c.fps < MinFPS {
			c.fps = MinFPS
		}
	}
}

func (c *Controller) upgrade() {
	if c.fps < c.maxFPS {
		c.fps += fpsStep
		if c.fps > c.maxFPS {
			c.fps = c.maxFPS
		}
		return
	}
	if c.quality < c.baseQuality {
		c.quality += qualityUp
		if c.quality > c.baseQuality {
			c.quality = c.baseQuality
		}
	}
}
