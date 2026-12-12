package runner

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"agentrepo/internal/devices"
)

const maxBrowseDirectoryEntries = 500

// handleBrowseDirectory lists immediate subdirectories of req.Path on this
// Runner. It never lists regular files or reads file contents.
func (c *Client) handleBrowseDirectory(req devices.BrowseDirectory) devices.BrowseDirectory {
	return browseDirectory(req)
}

func browseDirectory(req devices.BrowseDirectory) devices.BrowseDirectory {
	res := devices.BrowseDirectory{
		RequestID: req.RequestID,
		Roots:     localBrowseRoots(),
	}
	target := strings.TrimSpace(req.Path)
	if target == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			target = home
		} else if len(res.Roots) > 0 {
			target = res.Roots[0]
		} else {
			target = string(filepath.Separator)
		}
	}
	if strings.ContainsAny(target, "\x00\r\n") {
		res.Error = "目录路径包含非法字符"
		return res
	}
	abs, err := filepath.Abs(target)
	if err != nil {
		res.Error = fmt.Sprintf("无法解析路径：%v", err)
		return res
	}
	abs = filepath.Clean(abs)
	info, err := os.Stat(abs)
	if err != nil {
		res.Error = fmt.Sprintf("无法访问目录：%v", err)
		return res
	}
	if !info.IsDir() {
		res.Error = "目标路径不是目录"
		return res
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		res.Error = fmt.Sprintf("无法读取目录：%v", err)
		return res
	}
	res.Path = abs
	parent := filepath.Dir(abs)
	if parent != abs {
		res.Parent = parent
	}
	dirs := make([]devices.DirectoryEntry, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		isDir := entry.IsDir()
		if !isDir && entry.Type()&os.ModeSymlink != 0 {
			if st, statErr := os.Stat(filepath.Join(abs, name)); statErr == nil && st.IsDir() {
				isDir = true
			}
		}
		if !isDir {
			continue
		}
		full := filepath.Join(abs, name)
		_, gitErr := os.Stat(filepath.Join(full, ".git"))
		dirs = append(dirs, devices.DirectoryEntry{
			Name:  name,
			Path:  full,
			IsGit: gitErr == nil,
		})
	}
	sort.Slice(dirs, func(i, j int) bool {
		hi := strings.HasPrefix(dirs[i].Name, ".")
		hj := strings.HasPrefix(dirs[j].Name, ".")
		if hi != hj {
			return !hi
		}
		li := strings.ToLower(dirs[i].Name)
		lj := strings.ToLower(dirs[j].Name)
		if li != lj {
			return li < lj
		}
		return dirs[i].Name < dirs[j].Name
	})
	if len(dirs) > maxBrowseDirectoryEntries {
		dirs = dirs[:maxBrowseDirectoryEntries]
	}
	res.Entries = dirs
	return res
}

func localBrowseRoots() []string {
	var roots []string
	seen := map[string]bool{}
	add := func(p string) {
		p = filepath.Clean(p)
		key := p
		if runtime.GOOS == "windows" {
			key = strings.ToLower(p)
		}
		if p == "" || seen[key] {
			return
		}
		seen[key] = true
		roots = append(roots, p)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		add(home)
	}
	if runtime.GOOS == "windows" {
		for letter := 'A'; letter <= 'Z'; letter++ {
			drive := string(letter) + `:\`
			if info, err := os.Stat(drive); err == nil && info.IsDir() {
				add(drive)
			}
		}
	} else {
		add("/")
	}
	return roots
}
