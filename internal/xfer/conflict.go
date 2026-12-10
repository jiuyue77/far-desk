package xfer

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"fardesk/internal/proto"
)

// ApplyConflict 按冲突策略调整接收端目标，保持列表顺序与数量不变。
// rename（默认）：同名文件/目录追加序号；skip：目标已存在则标记 Skip；
// overwrite：保留原路径，由 RemoveExisting 先清掉旧文件。
func ApplyConflict(files []proto.XferFile, policy string) []proto.XferFile {
	switch policy {
	case "skip", "overwrite", "rename":
	default:
		policy = "rename"
	}
	out := make([]proto.XferFile, len(files))
	copy(out, files)
	if policy == "overwrite" {
		return out
	}

	// 目录先于子项处理：目录改名后，子项通过前缀映射继承新路径。
	dirMap := make(map[string]string)
	var skipped []string
	dirs := make([]int, 0, len(out))
	for i := range out {
		if out[i].Dir {
			dirs = append(dirs, i)
		}
	}
	sort.SliceStable(dirs, func(a, b int) bool {
		return strings.Count(out[dirs[a]].Target, string(filepath.Separator)) <
			strings.Count(out[dirs[b]].Target, string(filepath.Separator))
	})
	for _, i := range dirs {
		target := remapTarget(out[i].Target, dirMap)
		if underAny(target, skipped) {
			out[i].Target = target
			out[i].Skip = true
			continue
		}
		if pathExists(target) {
			if policy == "skip" {
				skipped = append(skipped, target)
				out[i].Target = target
				out[i].Skip = true
				continue
			}
			renamed := availablePath(target)
			dirMap[target] = renamed
			target = renamed
		}
		out[i].Target = target
	}
	for i := range out {
		if out[i].Dir {
			continue
		}
		target := remapTarget(out[i].Target, dirMap)
		out[i].Target = target
		if underAny(target, skipped) {
			out[i].Skip = true
			continue
		}
		if !pathExists(target) {
			continue
		}
		if policy == "skip" {
			out[i].Skip = true
			continue
		}
		out[i].Target = availablePath(target)
	}
	return out
}

// RemoveExisting 覆盖策略下删除已存在的同名文件，避免旧内容被当成断点续传。
func RemoveExisting(files []proto.XferFile) {
	for _, f := range files {
		if f.Dir || f.Skip {
			continue
		}
		_ = os.Remove(f.Target)
	}
}

// remapTarget 用已改名的目录前缀替换目标路径。
func remapTarget(target string, dirMap map[string]string) string {
	bestOld, bestNew := "", ""
	for old, renamed := range dirMap {
		if target == old || strings.HasPrefix(target, old+string(filepath.Separator)) {
			if len(old) > len(bestOld) {
				bestOld, bestNew = old, renamed
			}
		}
	}
	if bestOld == "" {
		return target
	}
	return bestNew + target[len(bestOld):]
}

func underAny(target string, prefixes []string) bool {
	for _, p := range prefixes {
		if target == p || strings.HasPrefix(target, p+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// availablePath 返回同目录下未被占用的名称，追加序号并保留扩展名。
func availablePath(path string) string {
	dir, base := filepath.Split(path)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	for n := 1; ; n++ {
		candidate := filepath.Join(dir, fmt.Sprintf("%s (%d)%s", stem, n, ext))
		if !pathExists(candidate) {
			return candidate
		}
	}
}
