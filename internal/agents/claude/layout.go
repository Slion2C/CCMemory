package claude

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	agentstate "agentrepo/internal/agentstate"
)

// EncodeProjectDir mirrors how Claude Code names a project directory: every
// rune outside [A-Za-z0-9] becomes one '-'. The mapping is lossy, so there is
// deliberately no inverse; callers keep the original cwd in the manifest.
func EncodeProjectDir(cwd string) string {
	var b strings.Builder
	b.Grow(len(cwd))
	for _, r := range cwd {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			continue
		}
		b.WriteByte('-')
	}
	return b.String()
}

// collectCompanions returns the session's companion files and the names of
// credential-shaped files it left out. The documented layout never puts login
// material there, but a stray file must not reach the upload path.
func collectCompanions(sessionDir, projectDir, sessionID string) ([]agentstate.SourceFile, []string, error) {
	info, err := os.Lstat(sessionDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("无法读取会话伴随目录：%w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, nil, fmt.Errorf("%w：%s 不是普通目录", agentstate.ErrUnsafePath, sessionDir)
	}
	var out []agentstate.SourceFile
	var skipped []string
	err = filepath.WalkDir(sessionDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == sessionDir {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w：伴随路径是符号链接：%s", agentstate.ErrUnsafePath, path)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w：伴随路径不是普通文件：%s", agentstate.ErrUnsafePath, path)
		}
		if agentstate.IsCredentialName(entry.Name()) {
			skipped = append(skipped, entry.Name())
			return nil
		}
		rel, err := filepath.Rel(sessionDir, path)
		if err != nil {
			return err
		}
		logicalRel := filepath.ToSlash(rel)
		out = append(out, agentstate.SourceFile{
			NativePath: path,
			Logical:    "projects/" + projectDir + "/" + sessionID + "/" + logicalRel,
			Kind:       ClassifyCompanion(logicalRel),
			Size:       info.Size(),
			ModTime:    info.ModTime(),
		})
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return out, skipped, nil
}

// classifyCompanion follows the documented Claude layout: only subagents/*.jsonl
// carries a rewritable transcript. Anything else, including a tool-results file
// with a .jsonl name, is copied verbatim.
func ClassifyCompanion(rel string) string {
	lower := strings.ToLower(rel)
	first, _, _ := strings.Cut(rel, "/")
	switch {
	case first == "tool-results":
		return agentstate.KindToolResult
	case strings.HasSuffix(lower, ".meta.json"):
		return agentstate.KindSubagentMeta
	case strings.HasPrefix(lower, "subagents/") && strings.HasSuffix(lower, ".jsonl"):
		return agentstate.KindSubagentTranscript
	}
	return agentstate.KindCompanion
}

func chooseSourceCWD(scans map[string]agentstate.Scan, projectDir, sourceOS string) (string, error) {
	counts := map[string]int{}
	for _, scan := range scans {
		for cwd, n := range scan.CWDs {
			counts[cwd] += n
		}
	}
	best := ""
	bestCount := -1
	for cwd, n := range counts {
		encoded := EncodeProjectDir(cwd)
		matches := encoded == projectDir
		if sourceOS == "windows" {
			matches = strings.EqualFold(encoded, projectDir)
		}
		if !matches {
			continue
		}
		if n > bestCount || (n == bestCount && cwd < best) {
			best = cwd
			bestCount = n
		}
	}
	if best == "" {
		return "", fmt.Errorf("%w：没有记录的 cwd 编码为项目目录 %s", agentstate.ErrSessionMismatch, projectDir)
	}
	// Restore rewrites every top-level cwd, so any differing variant would make
	// the package unrestorable. Reject it here instead of after upload.
	for _, cwd := range slices.Sorted(maps.Keys(counts)) {
		if !agentstate.CwdEquivalent(cwd, best, sourceOS) {
			return "", fmt.Errorf("%w：记录中的 cwd %q 与源工作目录 %q 不一致", agentstate.ErrSessionMismatch, cwd, best)
		}
	}
	return best, nil
}
