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

// Refresh 用设备库快照刷新树；结构未变时只更新文字，避免丢失展开状态。
func (t *deviceTree) Refresh(lib devmgr.Library) {
	var b strings.Builder
	for _, g := range lib.Groups {
		b.WriteString(g.ID + "|" + g.ParentID + "\n")
	}
	for _, d := range lib.Devices {
		b.WriteString(d.ID + "|" + d.GroupID + "\n")
	}
	sig := b.String()

	if sig == t.sig {
		var changed []walk.TreeItem
		for _, d := range lib.Devices {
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
		for _, g := range lib.Groups {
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
	groups := make(map[string]*treeNode, len(lib.Groups))
	for _, g := range lib.Groups {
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
		groups[g.ID] = n
	}
	devices := make(map[string]*treeNode, len(lib.Devices))
	for _, d := range lib.Devices {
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
		devices[d.ID] = n
	}

	t.root.children = t.root.children[:0]
	for _, g := range lib.Groups {
		parent := t.root
		if g.ParentID != "" {
			if pn := groups[g.ParentID]; pn != nil {
				parent = pn
			}
		}
		n := groups[g.ID]
		n.parent = parent
		parent.children = append(parent.children, n)
	}
	for _, d := range lib.Devices {
		parent := t.root
		if d.GroupID != "" {
			if pn := groups[d.GroupID]; pn != nil {
				parent = pn
			}
		}
		n := devices[d.ID]
		n.parent = parent
		parent.children = append(parent.children, n)
	}

	t.groups, t.devices = groups, devices
	t.PublishItemsReset(nil)
}

func deviceText(d devmgr.Device) string {
	status := i18n.T("status." + d.Status)
	// 名称默认取 IP 时只显示一次；不同分组出现相同 IP 属于正常情况，设备仍按 ID 独立展示。
	if strings.TrimSpace(d.Name) == "" || d.Name == d.IP {
		return fmt.Sprintf("%s  [%s]", d.IP, status)
	}
	return fmt.Sprintf("%s  (%s)  [%s]", d.Name, d.IP, status)
}
