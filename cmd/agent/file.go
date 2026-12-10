package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"fardesk/internal/clipboard"
	"fardesk/internal/filemgr"
	"fardesk/internal/proto"
	"fardesk/internal/transport"
	"fardesk/internal/xfer"
)

var (
	xferMu    sync.Mutex
	xferTable = map[uint32]*xfer.Transfer{}
)

func registerXfer(t *xfer.Transfer) {
	xferMu.Lock()
	xferTable[t.ID] = t
	xferMu.Unlock()
}

func unregisterXfer(id uint32) {
	xferMu.Lock()
	delete(xferTable, id)
	xferMu.Unlock()
}

func setXferStarts(id uint32, starts []int64) {
	xferMu.Lock()
	t := xferTable[id]
	xferMu.Unlock()
	if t != nil {
		t.SetStarts(starts)
	}
}

// handleFileFrame 处理主控端下发的文件通道请求
func handleFileFrame(conn proto.FrameConn, f *proto.Frame, dataAddr string, clipW *clipboard.Watcher) {
	switch f.Type {
	case proto.FileMsgDrivesReq:
		writeFileJSON(conn, proto.FileMsgDrivesResp, filemgr.Drives())
	case proto.FileMsgListReq:
		var req proto.FileListReq
		resp := proto.FileListResp{}
		if err := json.Unmarshal(f.Payload, &req); err != nil {
			resp.Err = err.Error()
		} else {
			resp.Path = req.Path
			entries, err := filemgr.List(req.Path)
			resp.Entries = entries
			if err != nil {
				resp.Err = err.Error()
			}
		}
		writeFileJSON(conn, proto.FileMsgListResp, resp)
	case proto.FileMsgOpReq:
		var req proto.FileOpReq
		resp := proto.FileOpResp{}
		if err := json.Unmarshal(f.Payload, &req); err != nil {
			resp.Err = err.Error()
		} else {
			var err error
			switch req.Op {
			case "mkdir":
				err = filemgr.Mkdir(req.Path)
			case "delete":
				err = filemgr.Delete(req.Path)
			case "rename":
				err = filemgr.Rename(req.Path, req.Dest)
			case "move":
				err = filemgr.Move(req.Path, req.Dest)
			default:
				err = fmt.Errorf("未知操作: %s", req.Op)
			}
			resp.OK = err == nil
			if err != nil {
				resp.Err = err.Error()
			}
		}
		writeFileJSON(conn, proto.FileMsgOpResp, resp)
	case proto.FileMsgXferBegin:
		// 传输协商只做解析，耗时操作放独立协程，避免阻塞输入/心跳。
		payload := f.Payload
		go func() {
			var b proto.FileXferBegin
			if err := json.Unmarshal(payload, &b); err != nil {
				log.Printf("传输协商解析失败: %v", err)
				return
			}
			runTransfer(conn, b, dataAddr, clipW)
		}()
	case proto.FileMsgXferResume:
		var r proto.FileXferResume
		if err := json.Unmarshal(f.Payload, &r); err == nil {
			setXferStarts(r.ID, r.Starts)
		}
	}
}

// runTransfer 协商后由 agent 反向拨号建立旁路连接并执行收发。
// clipup 结束后把暂存文件写入本机剪贴板；drop 落到目标机桌面。
func runTransfer(conn proto.FrameConn, b proto.FileXferBegin, dataAddr string, clipW *clipboard.Watcher) {
	streams := b.Streams
	if streams < 1 {
		streams = 1
	}
	var role xfer.Role
	var files []proto.XferFile
	var root string
	var err error
	switch b.Direction {
	case "download":
		role = xfer.RoleSend
		files, err = xfer.Expand(b.Sources, b.TargetDir)
	case "clipup":
		role = xfer.RoleReceive
		root, err = clipboardStaging(b.ID)
		if err == nil {
			files, err = resolveTargets(b.Files, root, b.Conflict)
		}
	case "drop":
		role = xfer.RoleReceive
		root, err = desktopDir()
		if err == nil {
			files, err = resolveTargets(b.Files, root, b.Conflict)
		}
	default:
		role = xfer.RoleReceive
		files = b.Files
	}
	if err == nil && role == xfer.RoleReceive {
		files = xfer.ApplyConflict(files, b.Conflict)
		if b.Conflict == "overwrite" {
			xfer.RemoveExisting(files)
		} else if b.Conflict == "skip" {
			files = dropSkipped(files)
		}
	}
	if err != nil {
		if root != "" && b.Direction == "clipup" {
			_ = os.RemoveAll(root)
		}
		writeFileJSON(conn, proto.FileMsgXferReady, proto.FileXferReady{ID: b.ID, Err: err.Error()})
		return
	}
	if dataAddr == "" {
		writeFileJSON(conn, proto.FileMsgXferReady, proto.FileXferReady{ID: b.ID, Err: "主控端未启用文件数据传输端口"})
		return
	}

	connCh := make(chan proto.FrameConn, streams)
	t := xfer.NewWithChan(b.ID, b.Token, role, files, streams, connCh)
	t.SetRateLimit(int(sessionRate.Load()))
	registerXfer(t)
	defer unregisterXfer(b.ID)

	// 上传方向 agent 是接收方：扫描已有远端文件，回传续传偏移并在本地预置。
	if role == xfer.RoleReceive {
		starts := xfer.ExistingStarts(files)
		t.SetStarts(starts)
		writeFileJSON(conn, proto.FileMsgXferResume, proto.FileXferResume{ID: b.ID, Starts: starts})
	}
	writeFileJSON(conn, proto.FileMsgXferReady, proto.FileXferReady{ID: b.ID, OK: true, Files: files})

	attached := make([]proto.FrameConn, 0, streams)
	for i := 0; i < streams; i++ {
		c, derr := dialData(dataAddr, b.Token)
		if derr != nil {
			for _, cc := range attached {
				_ = cc.Close()
			}
			if b.Direction == "clipup" {
				_ = os.RemoveAll(root)
			}
			writeFileJSON(conn, proto.FileMsgXferEnd, proto.FileXferEnd{ID: b.ID, Err: "数据连接失败: " + derr.Error()})
			return
		}
		attached = append(attached, c)
		t.Attach(c)
	}
	err = t.Wait()

	// 校验通过后才能写入剪贴板，避免用户粘贴到半成品。
	if err == nil && b.Direction == "clipup" {
		if werr := clipboard.WriteFiles(xfer.TopLevelPaths(files, root)); werr != nil {
			err = fmt.Errorf("写入目标机剪贴板失败: %w", werr)
		} else {
			clipW.Mark()
		}
	}
	if err != nil && b.Direction == "clipup" {
		_ = os.RemoveAll(root)
	}

	end := proto.FileXferEnd{
		ID:        b.ID,
		OK:        err == nil,
		Bytes:     t.Progress(),
		ElapsedMS: t.Elapsed().Milliseconds(),
	}
	if err != nil {
		end.Err = err.Error()
	}
	writeFileJSON(conn, proto.FileMsgXferEnd, end)
	log.Printf("文件传输 #%d 结束: 文件 %d 个, %.1f MB, %s",
		b.ID, len(files), float64(end.Bytes)/(1<<20), t.Elapsed().Truncate(time.Millisecond))
}

// clipboardStaging 创建本次剪贴板任务的暂存目录，同名旧任务目录先清空。
func clipboardStaging(id uint32) (string, error) {
	root := filepath.Join(xfer.ClipboardStagingBase(), strconv.FormatUint(uint64(id), 10))
	if err := os.RemoveAll(root); err != nil {
		return "", fmt.Errorf("清理暂存目录失败: %w", err)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", fmt.Errorf("创建暂存目录失败: %w", err)
	}
	return root, nil
}

// desktopDir 返回当前用户桌面目录，不存在时返回错误（不做目录回退）。
func desktopDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("读取用户目录失败: %w", err)
	}
	dir := filepath.Join(home, "Desktop")
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return "", fmt.Errorf("目标机桌面目录不存在: %s", dir)
	}
	return dir, nil
}

// resolveTargets 把相对目标路径拼到接收根目录下，并拒绝越界路径。
// rename 时顶层项与目标目录已有内容同名则追加序号；overwrite/skip 保留原名，
// 由 ApplyConflict 按策略统一处理。
func resolveTargets(files []proto.XferFile, root, policy string) ([]proto.XferFile, error) {
	assigned := make(map[string]string, 4)
	out := make([]proto.XferFile, len(files))
	for i, f := range files {
		rel := filepath.Clean(f.Target)
		if rel == "." || filepath.IsAbs(rel) ||
			rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("非法的相对路径: %s", f.Target)
		}
		top, rest := rel, ""
		if j := strings.IndexRune(rel, filepath.Separator); j >= 0 {
			top, rest = rel[:j], rel[j+1:]
		}
		name, ok := assigned[top]
		if !ok {
			name = top
			if policy == "" || policy == "rename" {
				name = availableName(root, top)
			}
			assigned[top] = name
		}
		out[i] = f
		if rest == "" {
			out[i].Target = filepath.Join(root, name)
		} else {
			out[i].Target = filepath.Join(root, name, rest)
		}
	}
	return out, nil
}

// dropSkipped 过滤掉“跳过”标记的条目；跳过项不参与传输与 Ready 列表。
func dropSkipped(files []proto.XferFile) []proto.XferFile {
	out := make([]proto.XferFile, 0, len(files))
	for _, f := range files {
		if !f.Skip {
			out = append(out, f)
		}
	}
	return out
}

// availableName 返回 root 下未被占用的名称，重复时追加序号。
func availableName(root, name string) string {
	candidate := name
	for n := 1; ; n++ {
		if _, err := os.Stat(filepath.Join(root, candidate)); err != nil {
			return candidate
		}
		candidate = fmt.Sprintf("%s (%d)", name, n)
	}
}

// dialData 建立一条旁路数据连接：MAGIC(4) + token(32)
func dialData(addr, token string) (proto.FrameConn, error) {
	c, err := transport.DialRawTCP(addr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	hdr := make([]byte, 4+len(token))
	copy(hdr[:4], xfer.Magic[:])
	copy(hdr[4:], token)
	if _, err := c.Write(hdr); err != nil {
		_ = c.Close()
		return nil, err
	}
	return transport.WrapTCP(c), nil
}

func writeFileJSON(conn proto.FrameConn, typ uint8, v interface{}) {
	payload, err := json.Marshal(v)
	if err != nil {
		log.Printf("序列化文件消息失败: %v", err)
		return
	}
	if err := conn.WriteFrame(&proto.Frame{Chan: proto.ChanFile, Type: typ, Payload: payload}); err != nil {
		log.Printf("发送文件消息失败: %v", err)
	}
}
