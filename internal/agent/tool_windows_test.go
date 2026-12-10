//go:build windows

package agent

import (
	"strings"
	"testing"

	"fardesk/internal/proto"
)

// TestRunToolExec 验证终端命令的输出回传与退出码处理。
func TestRunToolExec(t *testing.T) {
	res := runTool(proto.ToolRequest{Op: proto.ToolExec, Arg: "echo fardesk-tool"})
	if !res.OK || !strings.Contains(res.Output, "fardesk-tool") {
		t.Fatalf("exec 结果异常: ok=%v err=%q out=%q", res.OK, res.Error, res.Output)
	}
	res = runTool(proto.ToolRequest{Op: proto.ToolExec, Arg: "exit /b 3"})
	if res.OK || res.Error == "" {
		t.Fatalf("非零退出码应回传错误: %+v", res)
	}
}

// TestRunToolProcessList 验证进程列表至少包含表头。
func TestRunToolProcessList(t *testing.T) {
	res := runTool(proto.ToolRequest{Op: proto.ToolProcesses})
	if !res.OK || !strings.Contains(res.Output, "PID") {
		t.Fatalf("进程列表异常: %+v", res)
	}
}

// TestRunToolSysInfo 验证系统信息包含主机名与内存。
func TestRunToolSysInfo(t *testing.T) {
	res := runTool(proto.ToolRequest{Op: proto.ToolSysInfo})
	if !res.OK || !strings.Contains(res.Output, "主机名") || !strings.Contains(res.Output, "内存") {
		t.Fatalf("系统信息异常: %+v", res)
	}
}
