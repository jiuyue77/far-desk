//go:build windows

package agent

import (
	"encoding/binary"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"fardesk/internal/transport"
)

// TestDirectHandshake 验证无人值守直连协议：配对密码鉴权、会话参数下发、
// 会话 agent 拉起参数与结果回传，两端（主控端 DirectConnect / 受控端监听）可互通。
func TestDirectHandshake(t *testing.T) {
	ln, err := transport.ListenTCP("127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	gotArgs := make(chan []string, 1)
	spawn := func(args []string) (uint32, error) {
		gotArgs <- args
		return 3, nil
	}
	go func() {
		c, err := ln.AcceptRaw()
		if err != nil {
			return
		}
		handleUnattendedConnWith(c, "TESTKEY", port, spawn)
	}()

	if err := DirectConnect("127.0.0.1", port, "TESTKEY", "127.0.0.1:48731",
		"sess-pass", "tcp", 30, 90); err != nil {
		t.Fatalf("直连失败: %v", err)
	}

	select {
	case args := <-gotArgs:
		joined := strings.Join(args, " ")
		for _, want := range []string{"-c 127.0.0.1:48731", "-pass sess-pass", "-approve always"} {
			if !strings.Contains(joined, want) {
				t.Fatalf("拉起参数缺少 %q: %v", want, args)
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("受控端未拉起重连进程")
	}
}

// TestTaskXML 校验开机任务 XML 的结构与关键设置（无时间限制、电池供电也启动）。
func TestTaskXML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "task.xml")
	if err := writeTaskXML(path, `C:\Program Files\FarDesk & Co\FarDesk.exe`); err != nil {
		t.Fatalf("生成任务 XML 失败: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取任务 XML 失败: %v", err)
	}
	if len(data) < 3 || data[0] != 0xFF || data[1] != 0xFE {
		t.Fatal("任务 XML 应为带 BOM 的 UTF-16LE")
	}
	units := make([]uint16, 0, (len(data)-2)/2)
	for i := 2; i+1 < len(data); i += 2 {
		units = append(units, binary.LittleEndian.Uint16(data[i:i+2]))
	}
	text := string(utf16.Decode(units))
	for _, want := range []string{
		"<ExecutionTimeLimit>PT0S</ExecutionTimeLimit>",
		"<DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>",
		"<StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>",
		"<UserId>S-1-5-18</UserId>",
		"<Arguments>-listen -noelevate</Arguments>",
		"FarDesk &amp; Co",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("任务 XML 缺少 %q:\n%s", want, text)
		}
	}
}

func TestDirectWrongKey(t *testing.T) {
	ln, err := transport.ListenTCP("127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	spawned := make(chan struct{}, 1)
	go func() {
		c, err := ln.AcceptRaw()
		if err != nil {
			return
		}
		handleUnattendedConnWith(c, "RIGHTKEY", port, func([]string) (uint32, error) {
			spawned <- struct{}{}
			return 1, nil
		})
	}()

	err = DirectConnect("127.0.0.1", port, "WRONGKEY", "127.0.0.1:48731", "sess-pass", "tcp", 30, 90)
	if err == nil {
		t.Fatal("错误配对密码不应通过认证")
	}
	select {
	case <-spawned:
		t.Fatal("认证失败后不应拉起会话进程")
	case <-time.After(300 * time.Millisecond):
	}
}
