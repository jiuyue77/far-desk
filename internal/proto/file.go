package proto

// file 通道消息类型（技术方案 §7.3）
const (
	FileMsgDrivesReq  uint8 = 1  // 空负载
	FileMsgDrivesResp uint8 = 2  // JSON []FileDrive
	FileMsgListReq    uint8 = 3  // JSON FileListReq
	FileMsgListResp   uint8 = 4  // JSON FileListResp
	FileMsgOpReq      uint8 = 5  // JSON FileOpReq
	FileMsgOpResp     uint8 = 6  // JSON FileOpResp
	FileMsgXferBegin  uint8 = 7  // JSON FileXferBegin（viewer → agent）
	FileMsgXferReady  uint8 = 8  // JSON FileXferReady（agent → viewer）
	FileMsgXferChunk  uint8 = 9  // 二进制分块（旁路连接）
	FileMsgXferEnd    uint8 = 10 // JSON FileXferEnd（接收方 → 发起方）
	FileMsgXferResume uint8 = 11 // JSON FileXferResume（接收方 → 发送方，断点续传偏移）
)

// FileEntry 目录项
type FileEntry struct {
	Name    string `json:"name"`
	Dir     bool   `json:"dir"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"modTime"` // Unix 秒
}

// FileDrive 盘符信息
type FileDrive struct {
	Path  string `json:"path"` // C:\
	Type  string `json:"type"` // 固定/可移动/网络/光驱/内存盘
	Label string `json:"label"`
	Free  int64  `json:"free"`
	Total int64  `json:"total"`
}

// FileListReq 目录浏览请求
type FileListReq struct {
	Path string `json:"path"`
}

// FileListResp 目录浏览结果
type FileListResp struct {
	Path    string      `json:"path"`
	Entries []FileEntry `json:"entries"`
	Err     string      `json:"err,omitempty"`
}

// FileOpReq 文件操作请求：mkdir / delete / rename / move
type FileOpReq struct {
	Op   string `json:"op"`
	Path string `json:"path"`
	Dest string `json:"dest,omitempty"` // rename: 新名称；move: 目标路径
}

// FileOpResp 文件操作结果
type FileOpResp struct {
	OK  bool   `json:"ok"`
	Err string `json:"err,omitempty"`
}

// XferFile 一个待传输文件（Source 在发送方，Target 在接收方）
type XferFile struct {
	Source string `json:"source"`
	Target string `json:"target"`
	Size   int64  `json:"size"`
	// Dir 目录项：接收方只创建目录，不传输数据
	Dir bool `json:"dir,omitempty"`
	// SHA256 发送方预计算的文件摘要（hex），接收方落盘后终校验
	SHA256 string `json:"sha256,omitempty"`
	// Skip 冲突策略为“跳过”且目标已存在：不传输、不落盘
	Skip bool `json:"skip,omitempty"`
}

// FileXferBegin 传输协商请求
//
// Direction 取值：
//   - "download"：agent → viewer，Sources + TargetDir 由 agent 展开为文件列表并在 Ready 中返回；
//   - "upload"：viewer → agent，Files 由 viewer 展开好，Target 为目标机绝对路径；
//   - "clipup"：viewer → agent，用于文件剪贴板，Target 为相对路径，由 agent 落到暂存目录；
//   - "drop"：viewer → agent，用于拖拽上传，Target 为相对路径，由 agent 落到目标机桌面。
type FileXferBegin struct {
	ID        uint32     `json:"id"`
	Direction string     `json:"direction"`
	Token     string     `json:"token"`
	Streams   int        `json:"streams"`
	Sources   []string   `json:"sources,omitempty"`
	TargetDir string     `json:"targetDir,omitempty"`
	Files     []XferFile `json:"files,omitempty"`
	// Conflict 目标同名处理：rename（默认）/ overwrite / skip
	Conflict string `json:"conflict,omitempty"`
}

// FileXferReady 传输协商结果（含 agent 展开后的文件列表）
type FileXferReady struct {
	ID    uint32     `json:"id"`
	OK    bool       `json:"ok"`
	Err   string     `json:"err,omitempty"`
	Files []XferFile `json:"files,omitempty"`
}

// FileXferResume 断点续传偏移（接收方扫描已有文件后发给发送方）。
// Starts 与 Begin/Ready 中的文件列表一一对应，0 表示从头传输。
type FileXferResume struct {
	ID     uint32  `json:"id"`
	Starts []int64 `json:"starts"`
}

// FileXferEnd 接收方在落盘校验后上报结果
type FileXferEnd struct {
	ID        uint32 `json:"id"`
	OK        bool   `json:"ok"`
	Err       string `json:"err,omitempty"`
	Bytes     int64  `json:"bytes"`
	ElapsedMS int64  `json:"elapsedMs"`
}
