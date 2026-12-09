package proto

// DisplayInfo 一台显示器：坐标为虚拟桌面像素坐标，主显示器位于 (0,0)。
type DisplayInfo struct {
	Index   int    `json:"index"`
	Left    int    `json:"left"`
	Top     int    `json:"top"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
	Primary bool   `json:"primary"`
	Name    string `json:"name,omitempty"`
}

// Displays 受控端显示器列表与当前采集目标。
type Displays struct {
	Items   []DisplayInfo `json:"items"`
	Current int           `json:"current"`
}
