// Command build 供 IDE（IntelliJ IDEA / GoLand 的运行配置）一键打包：
// 直接调用仓库根的 build.bat，保证命令行与 IDE 共用同一套构建逻辑。
package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

func main() {
	root, err := findRoot()
	if err != nil {
		fmt.Fprintf(os.Stderr, "定位仓库根失败: %v\n", err)
		os.Exit(1)
	}

	cmd := exec.Command("cmd", "/c", "build.bat")
	cmd.Dir = root
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "构建失败: %v\n", err)
		os.Exit(1)
	}
}

// findRoot 从当前目录向上找到含 go.mod 的目录。
func findRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("未找到 go.mod")
		}
		dir = parent
	}
}
