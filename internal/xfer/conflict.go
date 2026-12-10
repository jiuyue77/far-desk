package xfer

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"fardesk/internal/proto"
)

// ApplyConflict 按冲突策略调整接收端目标，保持列表顺序与数量不变。
// rename（默认）：同名文件/目录追加序号；skip：目标已存在则标记 Skip；
// overwrite：保留原路径，由 RemoveExisting 先清掉旧文件。
func ApplyConflict(files []proto.XferFile, policy string) []proto.XferFile {
	return ApplyConflictWith(files, policy, nil)
}

// ApplyConflictWith 与 ApplyConflict 相同，额外用 res 预留并发任务的目标路径：
// 同一会话两路下载同名文件时，后一路自动改名，避免两路写同一目标。
func ApplyConflictWith(files []proto.XferFile, policy string, res *Reservations) []proto.XferFile {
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
		if policy == "skip" {
			if pathExists(target) {
				skipped = append(skipped, target)
				out[i].Target = target
				out[i].Skip = true
			}
			continue
		}
		target = availablePathReserved(target, res)
		dirMap[out[i].Target] = target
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
		if policy == "skip" {
			if pathExists(target) {
				out[i].Skip = true
			}
			continue
		}
		out[i].Target = availablePathReserved(target, res)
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

// availablePathReserved 返回未被磁盘占用且未被并发任务预留的路径；
// res 为 nil 时退化为「存在则追加序号」的改名行为。
func availablePathReserved(path string, res *Reservations) string {
	if !pathExists(path) && res.Reserve(path) {
		return path
	}
	dir, base := filepath.Split(path)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	for n := 1; ; n++ {
		candidate := filepath.Join(dir, fmt.Sprintf("%s (%d)%s", stem, n, ext))
		if pathExists(candidate) {
			continue
		}
		if res.Reserve(candidate) {
			return candidate
		}
	}
}

// Reservations 记录同一会话内已被并发传输占用的目标路径。
type Reservations struct {
	mu    sync.Mutex
	paths map[string]struct{}
}

// NewReservations 创建路径预留表。
func NewReservations() *Reservations {
	return &Reservations{paths: make(map[string]struct{})}
}

// Reserve 尝试占用路径；已被占用返回 false。
func (r *Reservations) Reserve(path string) bool {
	if r == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.paths == nil {
		r.paths = make(map[string]struct{})
	}
	if _, ok := r.paths[path]; ok {
		return false
	}
	r.paths[path] = struct{}{}
	return true
}

// Release 释放路径占用。
func (r *Reservations) Release(paths ...string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	for _, p := range paths {
		delete(r.paths, p)
	}
	r.mu.Unlock()
}

// ReleaseFiles 释放一批文件条目的目标路径。
func (r *Reservations) ReleaseFiles(files []proto.XferFile) {
	if r == nil {
		return
	}
	paths := make([]string, 0, len(files))
	for _, f := range files {
		paths = append(paths, f.Target)
	}
	r.Release(paths...)
}
