package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/xlab/treeprint"
)

// WalkDir keeps each subtree contiguous, even after filtering. Reuse the
// shared prefix of consecutive paths without searching the tree for parents.
func (opts listOptions) writeTree(baseDir string, entries []listEntry, out io.Writer) error {
	if len(entries) == 0 {
		return nil
	}
	var roots []treeprint.Tree
	var root treeprint.Tree
	if opts.fullPath && entries[0].dir != "." {
		root = treeprint.NewWithRoot(opts.treeGroupLabel(baseDir))
		roots = append(roots, root)
	}
	type branch struct {
		name string
		node treeprint.Tree
	}
	var parents []branch
	for _, entry := range entries {
		parent := root
		depth := 0
		dir := entry.dir
		for {
			name, rest, more := strings.Cut(dir, "/")
			if !more {
				break
			}
			if depth == len(parents) || parents[depth].name != name {
				var node treeprint.Tree
				if parent == nil {
					node = treeprint.NewWithRoot(opts.treeGroupLabel(name))
					roots = append(roots, node)
				} else {
					node = parent.AddBranch(opts.treeGroupLabel(name))
				}
				parents = append(parents[:depth], branch{name, node})
			}
			parent = parents[depth].node
			depth++
			dir = rest
		}

		label := opts.treeRepoLabel(baseDir, dir, &entry)
		if parent == nil {
			roots = append(roots, treeprint.NewWithRoot(label))
		} else {
			parent.AddNode(label)
		}
	}
	for _, tree := range roots {
		if _, err := out.Write(tree.Bytes()); err != nil {
			return err
		}
	}
	return nil
}

func (opts listOptions) treeGroupLabel(name string) string {
	label := displayName(name)
	if opts.status {
		// Keep tabwriter's columns aligned across directory rows.
		label += "\t\t"
	}
	return label
}

func (opts listOptions) treeRepoLabel(baseDir, name string, entry *listEntry) string {
	if opts.fullPath && entry.dir == "." {
		name = baseDir
	}
	label := displayName(name)
	if opts.status {
		label += fmt.Sprintf("\t%s\t%s", entry.status.branch, entry.status.summary())
	}
	return label
}
