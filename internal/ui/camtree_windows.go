//go:build windows

package ui

import (
	"fmt"

	"github.com/lxn/walk"

	"github.com/ammarnabileg/nvr/internal/catalog"
)

// Device → cameras tree (design: right-hand panel). Built from catalog rows
// only; opening it never opens video.

type devNode struct {
	name string
	cams []*camNode
}

type camNode struct {
	dev *devNode
	cam catalog.Camera
}

func (d *devNode) Text() string {
	return fmt.Sprintf("%s  (%d)", d.name, len(d.cams))
}
func (d *devNode) Parent() walk.TreeItem       { return nil }
func (d *devNode) ChildCount() int             { return len(d.cams) }
func (d *devNode) ChildAt(i int) walk.TreeItem { return d.cams[i] }
func (c *camNode) Text() string {
	s := c.cam.Label()
	switch {
	case !c.cam.Available:
		s += "  — غير متاحة"
	case !c.cam.Online:
		s += "  — غير متصلة"
	}
	return s
}
func (c *camNode) Parent() walk.TreeItem     { return c.dev }
func (c *camNode) ChildCount() int           { return 0 }
func (c *camNode) ChildAt(int) walk.TreeItem { return nil }

type camTree struct {
	walk.TreeModelBase
	roots []*devNode
}

func newCamTree(cs []catalog.Camera) *camTree {
	m := &camTree{}
	idx := map[string]*devNode{}
	for _, c := range cs {
		d := idx[c.DeviceID]
		if d == nil {
			d = &devNode{name: c.DeviceName}
			idx[c.DeviceID] = d
			m.roots = append(m.roots, d)
		}
		d.cams = append(d.cams, &camNode{dev: d, cam: c})
	}
	return m
}

func (m *camTree) LazyPopulation() bool       { return false }
func (m *camTree) RootCount() int             { return len(m.roots) }
func (m *camTree) RootAt(i int) walk.TreeItem { return m.roots[i] }

// selectedCamera returns the camera under the tree's current item, if any.
func selectedCamera(tv *walk.TreeView) (catalog.Camera, bool) {
	if c, ok := tv.CurrentItem().(*camNode); ok {
		return c.cam, true
	}
	return catalog.Camera{}, false
}

// loadTree fills tv from a catalog search; expands everything when filtering.
func loadTree(tv *walk.TreeView, cat *catalog.Service, q string) {
	cs, err := cat.Search(q, 2000)
	if err != nil {
		return
	}
	m := newCamTree(cs)
	tv.SetModel(m)
	if q != "" || len(m.roots) == 1 {
		for _, r := range m.roots {
			tv.SetExpanded(r, true)
		}
	}
}
