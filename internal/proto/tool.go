package proto

// 远程工具箱操作名：一次请求只执行一个操作，参数放在 Arg/Arg2。
const (
	ToolExec      = "exec"      // Arg: 命令行（cmd /C），返回标准输出与错误输出
	ToolProcesses = "ps"        // 进程列表
	ToolKill      = "kill"      // Arg: 进程 PID
	ToolSvcList   = "svc.list"  // 服务列表
	ToolSvcStart  = "svc.start" // Arg: 服务名
	ToolSvcStop   = "svc.stop"  // Arg: 服务名
	ToolStartup   = "startup"   // 启动项列表（注册表 Run + 启动文件夹）
	ToolSysInfo   = "sysinfo"   // 系统信息
	ToolPower     = "power"     // Arg: shutdown / restart / logoff
)

// ToolRequest 远程工具箱请求。
type ToolRequest struct {
	Op   string `json:"op"`
	Arg  string `json:"arg,omitempty"`
	Arg2 string `json:"arg2,omitempty"`
}

// ToolResponse 远程工具箱执行结果；Output 为终端文本，超长时由受控端截断。
type ToolResponse struct {
	Op     string `json:"op"`
	OK     bool   `json:"ok"`
	Error  string `json:"error,omitempty"`
	Output string `json:"output,omitempty"`
}
