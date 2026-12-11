//go:build windows

package ui

import (
	"fmt"
	"strings"

	"github.com/lxn/walk"

	"fardesk/internal/devmgr"
	"fardesk/internal/i18n"
)

// treeNode 设备树节点：group 或 device 二选一。
type treeNode struct {
	tree     *deviceTree
	parent   *treeNode
	group    *devmgr.Group
	device   *devmgr.Device
	children []*treeNode
	text     string
}

func (n *treeNode) Text() string { return n.text }

func (n *treeNode) Parent() walk.TreeItem {
	if n.parent == nil {
		return nil
	}
	return n.parent
}

func (n *treeNode) ChildCount() int { return len(n.children) }

func (n *treeNode) ChildAt(index int) walk.TreeItem { return n.children[index] }

func (n *treeNode) HasChild() bool { return len(n.children) > 0 }

// deviceTree 设备树模型（单个根节点「全部设备」）。
type deviceTree struct {
	walk.TreeModelBase
	root    *treeNode
	groups  map[string]*treeNode
	devices map[string]*treeNode
	sig     string
	filter  string
	visible int // 当前过滤条件下可见的设备数
}

func newDeviceTree() *deviceTree {
	t := &deviceTree{
		groups:  map[string]*treeNode{},
		devices: map[string]*treeNode{},
	}
	t.root = &treeNode{tree: t, text: i18n.T("group.root")}
	return t
}

// resetText 语言切换后重置根节点文案并强制下一次 Refresh 重建文字。
func (t *deviceTree) resetText() {
	t.root.text = i18n.T("group.root")
	t.sig = ""
}

func (t *deviceTree) RootCount() int { return 1 }

func (t *deviceTree) RootAt(index int) walk.TreeItem {
	if index == 0 {
		return t.root
	}
	return nil
}

// SetFilter 设置搜索关键字（设备名称或 IP），条件变化时强制重建树。
func (t *deviceTree) SetFilter(s string) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == t.filter {
		return
	}
	t.filter = s
	t.sig = ""
}

// VisibleDeviceCount 返回当前过滤条件下命中的设备数。
func (t *deviceTree) VisibleDeviceCount() int { return t.visible }

// Refresh 用设备库快照刷新树；结构未变时只更新文字，避免丢失展开状态。
func (t *deviceTree) Refresh(lib devmgr.Library) {
	// 过滤为空时保留全部分组；否则只保留命中设备的所属分组及其上级链。
	keepGroup := make(map[string]bool, len(lib.Groups))
	if t.filter == "" {
		for _, g := range lib.Groups {
			keepGroup[g.ID] = true
		}
	} else {
		byID := make(map[string]devmgr.Group, len(lib.Groups))
		for _, g := range lib.Groups {
			byID[g.ID] = g
		}
		for _, d := range lib.Devices {
			if !deviceMatches(d, t.filter) || d.GroupID == "" {
				continue
			}
			id := d.GroupID
			for depth := 0; depth < 100 && id != "" && !keepGroup[id]; depth++ {
				g, ok := byID[id]
				if !ok {
					break
				}
				keepGroup[id] = true
				id = g.ParentID
			}
		}
	}
	groups := make([]devmgr.Group, 0, len(lib.Groups))
	for _, g := range lib.Groups {
		if keepGroup[g.ID] {
			groups = append(groups, g)
		}
	}
	devices := make([]devmgr.Device, 0, len(lib.Devices))
	for _, d := range lib.Devices {
		if t.filter == "" || deviceMatches(d, t.filter) {
			devices = append(devices, d)
		}
	}
	t.visible = len(devices)

	var b strings.Builder
	b.WriteString("f:" + t.filter + "\n")
	for _, g := range groups {
		b.WriteString(g.ID + "|" + g.ParentID + "\n")
	}
	for _, d := range devices {
		b.WriteString(d.ID + "|" + d.GroupID + "\n")
	}
	sig := b.String()

	if sig == t.sig {
		var changed []walk.TreeItem
		for _, d := range devices {
			n := t.devices[d.ID]
			if n == nil {
				continue
			}
			dd := d
			n.device = &dd
			if text := deviceText(d); n.text != text {
				n.text = text
				changed = append(changed, n)
			}
		}
		for _, g := range groups {
			n := t.groups[g.ID]
			if n == nil {
				continue
			}
			gg := g
			n.group = &gg
			if n.text != g.Name {
				n.text = g.Name
				changed = append(changed, n)
			}
		}
		for _, n := range changed {
			t.PublishItemChanged(n)
		}
		return
	}

	t.sig = sig
	nodes := make(map[string]*treeNode, len(groups))
	for _, g := range groups {
		n := t.groups[g.ID]
		if n == nil {
			n = &treeNode{tree: t}
		}
		gg := g
		n.group = &gg
		n.device = nil
		n.text = g.Name
		n.parent = nil
		n.children = n.children[:0]
		nodes[g.ID] = n
	}
	devNodes := make(map[string]*treeNode, len(devices))
	for _, d := range devices {
		n := t.devices[d.ID]
		if n == nil {
			n = &treeNode{tree: t}
		}
		dd := d
		n.device = &dd
		n.group = nil
		n.text = deviceText(d)
		n.parent = nil
		n.children = nil
		devNodes[d.ID] = n
	}

	t.root.children = t.root.children[:0]
	for _, g := range groups {
		parent := t.root
		if g.ParentID != "" {
			if pn := nodes[g.ParentID]; pn != nil {
				parent = pn
			}
		}
		n := nodes[g.ID]
		n.parent = parent
		parent.children = append(parent.children, n)
	}
	for _, d := range devices {
		parent := t.root
		if d.GroupID != "" {
			if pn := nodes[d.GroupID]; pn != nil {
				parent = pn
			}
		}
		n := devNodes[d.ID]
		n.parent = parent
		parent.children = append(parent.children, n)
	}

	t.groups, t.devices = nodes, devNodes
	t.PublishItemsReset(nil)
}

// deviceMatches 判断设备名称或 IP 是否包含过滤关键字（均已转小写）。
func deviceMatches(d devmgr.Device, filter string) bool {
	return strings.Contains(strings.ToLower(d.Name), filter) ||
		strings.Contains(strings.ToLower(d.IP), filter)
}

func deviceText(d devmgr.Device) string {
	status := i18n.T("status." + d.Status)
	// 连接方式标识：RDP 外部会话与配对码直连一眼可辨，便于选择连接路径。
	tag := ""
	switch {
	case d.ConnMode == devmgr.ModeRDP:
		tag = "[" + i18n.T("connect.mode.rdp") + "] "
	case d.ConnectKeyEnc != "":
		tag = "[" + i18n.T("connect.mode.direct") + "] "
	}
	// 名称默认取 IP 时只显示一次；不同分组出现相同 IP 属于正常情况，设备仍按 ID 独立展示。
	if strings.TrimSpace(d.Name) == "" || d.Name == d.IP {
		return fmt.Sprintf("%s%s  [%s]", tag, d.IP, status)
	}
	return fmt.Sprintf("%s%s  (%s)  [%s]", tag, d.Name, d.IP, status)
}
