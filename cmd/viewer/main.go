// FarDesk 主控端 viewer：Walk 图形界面（M4）。
//
// 启动后监听主控端口等待受控端反向回连；设备列表、分组与设置保存在
// %APPDATA%\FarDesk，管理员密码经 DPAPI 加密。
package main

import (
	"github.com/lxn/walk"

	"fardesk/internal/ui"
)

func main() {
	if err := ui.Run(); err != nil {
		walk.MsgBox(nil, "FarDesk", err.Error(), walk.MsgBoxIconError|walk.MsgBoxOK)
	}
}
