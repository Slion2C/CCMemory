package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	agentstate "agentrepo/internal/agentstate"
	sessions "agentrepo/internal/sessions"
)

const KindHistoryBase = "history-base"

const codexPackageFormat = "codex-history/1"

const maxCodexChainFiles = 256

// ThreadID is the physical rollout ID, which may differ from session_meta.id
// after revert. Offsets always address the complete physical file, not a
// concatenation of the inherited history.
type CodexHistoryPosition struct {
	ThreadID      string `json:"thread_id"`
	EndOrdinal    uint64 `json:"end_ordinal_exclusive"`
	EndByteOffset uint64 `json:"end_byte_offset"`
}

type CodexChainNode struct {
	Path      string                `json:"path"`
	RolloutID string                `json:"rolloutId"`
	SessionID string                `json:"sessionId"`
	CWD       string                `json:"cwd"`
	CWDs      []string              `json:"recordedCwds,omitempty"`
	Version   string                `json:"version"`
	Base      *CodexHistoryPosition `json:"historyBase,omitempty"`
}

type codexPackage struct {
	Format string           `json:"format"`
	Main   string           `json:"main"`
	Nodes  []CodexChainNode `json:"nodes"` // deepest dependency first
}

type codexRewriteData struct {
	CWDs         []string              `json:"recordedCwds,omitempty"`
	ExpectedBase *CodexHistoryPosition `json:"expectedBase,omitempty"`
	TargetBase   *CodexHistoryPosition `json:"targetBase,omitempty"`
}

func codexPathIdentity(logical string) (sessionID, rolloutID, targetRel string, ok bool) {
	if agentstate.ValidateLogicalPath(logical) != nil {
		return
	}
	parts := strings.Split(logical, "/")
	if !((len(parts) == 5 && parts[0] == "sessions") || (len(parts) == 2 && parts[0] == "archived_sessions")) {
		return
	}
	base := parts[len(parts)-1]
	core, found := strings.CutPrefix(base, "rollout-")
	if !found {
		return
	}
	core, found = strings.CutSuffix(core, ".jsonl")
	if !found || len(core) < 20 || core[19] != '-' {
		return
	}
	stamp, err := time.Parse("2006-01-02T15-04-05", core[:19])
	if err != nil {
		return
	}
	ids := strings.Split(core[20:], "_")
	if len(ids) > 2 || !sessions.ValidSessionID(ids[0]) {
		return
	}
	sessionID, rolloutID = ids[0], ids[0]
	if len(ids) == 2 {
		if !sessions.ValidSessionID(ids[1]) {
			return "", "", "", false
		}
		rolloutID = ids[1]
	}
	date := stamp.Format("2006/01/02")
	if len(parts) == 5 && strings.Join(parts[1:4], "/") != date {
		return "", "", "", false
	}
	return sessionID, rolloutID, "sessions/" + date + "/" + base, true
}

func ParseCodexBase(raw json.RawMessage) (*CodexHistoryPosition, error) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	fields, err := jsonObjectSpans(raw)
	if err != nil || len(fields) != 3 {
		return nil, fmt.Errorf("%w：history_base 格式无效", ErrCodexDependency)
	}
	for _, k := range []string{"thread_id", "end_ordinal_exclusive", "end_byte_offset"} {
		if _, ok := fields[k]; !ok {
			return nil, fmt.Errorf("%w：history_base 缺少 %s", ErrCodexDependency, k)
		}
	}
	var p CodexHistoryPosition
	if json.Unmarshal(raw, &p) != nil || !sessions.ValidSessionID(p.ThreadID) || p.EndByteOffset > math.MaxInt64 {
		return nil, fmt.Errorf("%w：history_base 标识或偏移无效", ErrCodexDependency)
	}
	return &p, nil
}

func ReadCodexMeta(path string) (CodexMeta, error) {
	f, err := os.Open(path)
	if err != nil {
		return CodexMeta{}, err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 4096)
	for {
		line, err := agentstate.ReadLine(r)
		if err != nil {
			return CodexMeta{}, err
		}
		line = bytes.TrimPrefix(line, []byte{0xef, 0xbb, 0xbf})
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var e CodexEnvelope
		var m CodexMeta
		if json.Unmarshal(line, &e) != nil || e.Type != "session_meta" || json.Unmarshal(e.Payload, &m) != nil {
			return m, fmt.Errorf("%w：首条记录不是有效 session_meta", agentstate.ErrIncompleteTranscript)
		}
		return m, nil
	}
}

// The index only reads filenames. Credential files and unrelated transcript
// bodies are not opened; links are never followed.
func codexSourceIndex(home string) (map[string][]string, error) {
	index := map[string][]string{}
	for _, root := range []string{"sessions", "archived_sessions"} {
		err := filepath.WalkDir(filepath.Join(home, root), func(path string, e fs.DirEntry, err error) error {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if e.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(home, path)
			if err != nil {
				return err
			}
			_, id, _, ok := codexPathIdentity(filepath.ToSlash(rel))
			if ok {
				index[id] = append(index[id], path)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return index, nil
}

func collectCodexChain(l agentstate.Layout) ([]agentstate.SourceFile, error) {
	index, err := codexSourceIndex(l.Home)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var files []agentstate.SourceFile
	var visit func(string, *CodexHistoryPosition) error
	visit = func(path string, needed *CodexHistoryPosition) error {
		if len(seen) >= maxCodexChainFiles {
			return fmt.Errorf("%w：历史基底链过长", ErrCodexDependency)
		}
		rel, err := filepath.Rel(l.Home, path)
		if err != nil {
			return err
		}
		logical := filepath.ToSlash(rel)
		sessionID, rolloutID, _, ok := codexPathIdentity(logical)
		if !ok {
			return fmt.Errorf("%w：原生 rollout 路径无效", agentstate.ErrUnsafePath)
		}
		if seen[rolloutID] {
			return fmt.Errorf("%w：历史基底链循环引用 %s", ErrCodexDependency, rolloutID)
		}
		seen[rolloutID] = true
		if _, err := (State{}).Layout(sessions.Session{Agent: CodexAgent, ID: sessionID, Home: l.Home, File: path}); err != nil {
			return err
		}
		meta, err := ReadCodexMeta(path)
		if err != nil {
			return err
		}
		if meta.ID != sessionID || (path == l.MainFile && meta.ID != l.SessionID) {
			return fmt.Errorf("%w：Codex session_meta.id 不匹配", agentstate.ErrSessionMismatch)
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		base, err := ParseCodexBase(meta.HistoryBase)
		if err != nil {
			return err
		}
		node := CodexChainNode{Path: logical, RolloutID: rolloutID, SessionID: meta.ID, CWD: meta.CWD, Version: meta.Version, Base: base}
		if base != nil {
			matches := index[base.ThreadID]
			if len(matches) != 1 {
				return fmt.Errorf("%w：基底 %s 匹配 %d 个文件（缺失或歧义）", ErrCodexDependency, base.ThreadID, len(matches))
			}
			if err := visit(matches[0], base); err != nil {
				return err
			}
		}
		scanOpts := agentstate.RewriteOptions{SessionID: meta.ID, SourceCWD: meta.CWD, SourceOS: runtime.GOOS}
		if l.AttachmentsEnabled {
			// The engine discovers and declares the attachment closure after
			// Collect; this validation pass must not block a declared shape.
			scanOpts.AttachmentMode = agentstate.AttachmentEngineManaged
		}
		_, cwds, err := scanCodexBoundary(context.Background(), path, node, scanOpts, needed)
		if err != nil {
			return err
		}
		node.CWDs = cwds
		raw, err := json.Marshal(node)
		if err != nil {
			return err
		}
		kind := KindHistoryBase
		if path == l.MainFile {
			kind = agentstate.KindTranscript
		}
		files = append(files, agentstate.SourceFile{NativePath: path, Logical: logical, Kind: kind, Size: info.Size(), ModTime: info.ModTime(), SessionID: meta.ID, AgentData: raw})
		return nil
	}
	if err := visit(l.MainFile, nil); err != nil {
		return nil, err
	}
	return files, nil
}

func encodeCodexPackage(l agentstate.Layout, files []agentstate.SourceFile) (json.RawMessage, error) {
	nodes := map[string]CodexChainNode{}
	main := ""
	for _, f := range files {
		var node CodexChainNode
		if json.Unmarshal(f.AgentData, &node) != nil {
			return nil, agentstate.ManifestError("Codex 文件缺少采集元数据")
		}
		nodes[node.RolloutID] = node
		if f.Kind == agentstate.KindTranscript {
			main = node.RolloutID
		}
	}
	pkg := codexPackage{Format: codexPackageFormat}
	for main != "" {
		node, ok := nodes[main]
		if !ok {
			return nil, agentstate.ManifestError("Codex 依赖未采集")
		}
		if pkg.Main == "" {
			pkg.Main = node.Path
		}
		pkg.Nodes = append(pkg.Nodes, node)
		delete(nodes, main)
		main = ""
		if node.Base != nil {
			main = node.Base.ThreadID
		}
	}
	for i, j := 0, len(pkg.Nodes)-1; i < j; i, j = i+1, j-1 {
		pkg.Nodes[i], pkg.Nodes[j] = pkg.Nodes[j], pkg.Nodes[i]
	}
	if len(nodes) != 0 {
		return nil, agentstate.ManifestError("Codex 采集包含不可达文件")
	}
	return json.Marshal(pkg)
}

func DecodeCodexPackage(raw json.RawMessage) (codexPackage, error) {
	var pkg codexPackage
	if len(raw) == 0 {
		return pkg, nil
	} // compatibility with independent packages
	if len(raw) > agentstate.MaxAgentDataBytes {
		return pkg, agentstate.ManifestError("Codex agentData 过大")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&pkg) != nil {
		return pkg, agentstate.ManifestError("Codex 依赖清单格式无效")
	}
	if pkg.Format != codexPackageFormat || len(pkg.Nodes) == 0 || len(pkg.Nodes) > maxCodexChainFiles {
		return pkg, agentstate.ManifestError("Codex 依赖清单版本或文件数无效")
	}
	seen := map[string]bool{}
	paths := map[string]bool{}
	for i, n := range pkg.Nodes {
		sessionID, id, _, ok := codexPathIdentity(n.Path)
		if !ok || id != n.RolloutID || sessionID != n.SessionID || n.CWD == "" || paths[n.Path] || seen[id] {
			return pkg, agentstate.ManifestError("Codex 依赖路径或身份重复/无效")
		}
		paths[n.Path] = true
		seen[id] = true
		v, ok := (State{}).ParseVersion(n.Version)
		if !ok || (!agentstate.VersionInRange(State{}, v) && !(State{}).AcceptWriterVersion(n.Version)) {
			return pkg, fmt.Errorf("%w：Codex %s", agentstate.ErrCLIVersionUnsupported, n.Version)
		}
		if i == 0 {
			if n.Base != nil {
				return pkg, agentstate.ManifestError("Codex 基底链缺少最深基底或存在循环")
			}
		} else if n.Base == nil || n.Base.ThreadID != pkg.Nodes[i-1].RolloutID || n.Base.EndByteOffset > math.MaxInt64 {
			return pkg, agentstate.ManifestError("Codex 基底链断裂或顺序无效")
		}
	}
	if pkg.Main != pkg.Nodes[len(pkg.Nodes)-1].Path {
		return pkg, agentstate.ManifestError("Codex 主记录不是依赖链末端")
	}
	return pkg, nil
}

func codexNativeFileCount(m agentstate.Manifest) int {
	count := 0
	for _, file := range m.Files {
		if file.Kind != agentstate.KindAttachment {
			count++
		}
	}
	return count
}

func codexManifestPackage(m agentstate.Manifest) (codexPackage, error) {
	pkg, err := DecodeCodexPackage(m.AgentData)
	if err != nil {
		return pkg, err
	}
	if len(pkg.Nodes) == 0 {
		if codexNativeFileCount(m) != 1 {
			return pkg, agentstate.ManifestError("旧 Codex 清单只能包含一个主记录")
		}
		main := ""
		for _, file := range m.Files {
			if file.Kind != agentstate.KindAttachment {
				main = file.Path
			}
		}
		sid, id, _, ok := codexPathIdentity(main)
		if !ok || sid != m.NativeSessionID {
			return pkg, agentstate.ManifestError("Codex 主记录路径无效")
		}
		pkg = codexPackage{Main: main, Nodes: []CodexChainNode{{Path: main, RolloutID: id, SessionID: m.NativeSessionID, CWD: m.SourceCWD, Version: m.CLIVersion}}}
	}
	return pkg, nil
}

func validateCodexManifest(m agentstate.Manifest) error {
	pkg, err := codexManifestPackage(m)
	if err != nil {
		return err
	}
	if codexNativeFileCount(m) != len(pkg.Nodes) {
		return agentstate.ManifestError("Codex 原生文件集合与依赖闭包不一致")
	}
	main := pkg.Nodes[len(pkg.Nodes)-1]
	if main.SessionID != m.NativeSessionID || main.CWD != m.SourceCWD {
		return agentstate.ManifestError("Codex 主记录身份或工作目录与清单不符")
	}
	var highest agentstate.Version
	for _, n := range pkg.Nodes {
		v, _ := (State{}).ParseVersion(n.Version)
		if v.Compare(highest) > 0 {
			highest = v
		}
	}
	if highest.String() != m.CLIVersion {
		return agentstate.ManifestError("Codex 清单写入版本与依赖文件不一致")
	}
	return nil
}

func validateCodexFile(m agentstate.Manifest, f agentstate.File) error {
	pkg, err := codexManifestPackage(m)
	if err != nil {
		return err
	}
	for _, n := range pkg.Nodes {
		if n.Path == f.Path {
			kind := KindHistoryBase
			if n.Path == pkg.Main {
				kind = agentstate.KindTranscript
			}
			if f.Kind != kind {
				return agentstate.ManifestError("Codex 原生文件类型不符")
			}
			return nil
		}
	}
	return agentstate.ManifestError("Codex 文件不在依赖闭包内：%s", f.Path)
}

func CodexTargetRel(m agentstate.Manifest, logical string) (string, error) {
	pkg, err := codexManifestPackage(m)
	if err != nil {
		return "", err
	}
	for _, n := range pkg.Nodes {
		if n.Path == logical {
			_, _, rel, ok := codexPathIdentity(logical)
			if ok {
				if n.Path != pkg.Main {
					rel = "archived_sessions/" + filepath.Base(filepath.FromSlash(logical))
				}
				return rel, nil
			}
		}
	}
	return "", agentstate.ManifestError("Codex 文件不在依赖闭包内：%s", logical)
}

func validateCodexTarget(m agentstate.Manifest, target agentstate.Target) error {
	pkg, err := codexManifestPackage(m)
	if err != nil {
		return err
	}
	wanted := map[string]bool{}
	sessions := map[string]bool{}
	rollouts := map[string]bool{}
	pathKey := func(s string) string {
		s = filepath.Clean(s)
		if runtime.GOOS == "windows" {
			s = strings.ToLower(s)
		}
		return s
	}
	for _, n := range pkg.Nodes {
		rel, err := CodexTargetRel(m, n.Path)
		if err != nil {
			return err
		}
		wanted[pathKey(filepath.Join(target.Home, filepath.FromSlash(rel)))] = true
		sessions[n.SessionID] = true
		rollouts[n.RolloutID] = true
	}
	for _, root := range []string{"sessions", "archived_sessions"} {
		err := filepath.WalkDir(filepath.Join(target.Home, root), func(path string, e fs.DirEntry, err error) error {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if e.Type()&os.ModeSymlink != 0 {
				return fmt.Errorf("%w：目标原生目录包含符号链接", agentstate.ErrUnsafePath)
			}
			if e.IsDir() || filepath.Ext(path) != ".jsonl" || wanted[pathKey(path)] {
				return nil
			}
			rel, _ := filepath.Rel(target.Home, path)
			sid, rid, _, ok := codexPathIdentity(filepath.ToSlash(rel))
			if ok && (sessions[sid] || rollouts[rid]) {
				return fmt.Errorf("%w：Codex 原生身份存在于另一文件", agentstate.ErrTargetCollision)
			}
			// Detect a renamed/reverted transcript whose filename differs.
			meta, readErr := ReadCodexMeta(path)
			if readErr == nil && sessions[meta.ID] {
				return fmt.Errorf("%w：Codex 会话身份存在于另一原生路径", agentstate.ErrTargetCollision)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (State) PrepareRestore(m agentstate.Manifest, staged agentstate.Staged, target agentstate.Target) (agentstate.RestorePreparation, error) {
	pkg, err := codexManifestPackage(m)
	if err != nil {
		return agentstate.RestorePreparation{}, err
	}
	targetRoot, err := (State{}).TargetRoot(target.Home, target.CWD)
	if err != nil {
		return agentstate.RestorePreparation{}, err
	}
	attachmentRewrites, err := agentstate.AttachmentRewritesFor(m, targetRoot)
	if err != nil {
		return agentstate.RestorePreparation{}, err
	}
	prepared := agentstate.RestorePreparation{Options: map[string]agentstate.RewriteOptions{}, TargetRoots: []string{filepath.Join(target.Home, "archived_sessions")}}
	var parentOffset uint64
	for i, n := range pkg.Nodes {
		version, _ := (State{}).ParseVersion(n.Version)
		opts := agentstate.RewriteOptions{
			SessionID:      n.SessionID,
			CLIVersion:     version.String(),
			SourceCWD:      n.CWD,
			SourceOS:       m.SourceOS,
			TargetCWD:      target.CWD,
			AttachmentMode: agentstate.AttachmentAllowDeclared,
			Attachments:    attachmentRewrites[n.Path],
		}
		data := codexRewriteData{ExpectedBase: n.Base, CWDs: n.CWDs}
		if n.Base != nil {
			p := *n.Base
			p.EndByteOffset = parentOffset
			data.TargetBase = &p
		}
		opts.AgentData, err = json.Marshal(data)
		if err != nil {
			return prepared, err
		}
		var needed *CodexHistoryPosition
		if i+1 < len(pkg.Nodes) {
			needed = pkg.Nodes[i+1].Base
		}
		offset, _, err := scanCodexBoundary(context.Background(), staged.Files[n.Path], n, opts, needed)
		if err != nil {
			return prepared, fmt.Errorf("%s：%w", n.Path, err)
		}
		parentOffset = offset
		prepared.Options[n.Path] = opts
		prepared.Order = append(prepared.Order, n.Path)
	}
	return prepared, nil
}

// scanCodexBoundary validates the entire file, including records beyond the
// inherited prefix, and measures one exact ordinal/byte boundary after rewrite.
func scanCodexBoundary(ctx context.Context, path string, n CodexChainNode, opts agentstate.RewriteOptions, needed *CodexHistoryPosition) (uint64, []string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, nil, err
	}
	defer f.Close()
	found := needed == nil
	var result uint64
	start := uint64(0)
	if n.Base != nil {
		start = n.Base.EndOrdinal
	}
	if needed != nil && needed.EndByteOffset == 0 {
		found = needed.EndOrdinal == start
	}
	cwds := map[string]bool{}
	meta, _, err := processCodexRolloutObserved(ctx, io.Discard, f, opts, func(sourceEnd, targetEnd int64, endOrdinal *uint64, cwd string) error {
		if cwd != "" {
			cwds[cwd] = true
		}
		if needed != nil && uint64(sourceEnd) == needed.EndByteOffset {
			if endOrdinal == nil || *endOrdinal != needed.EndOrdinal {
				return fmt.Errorf("%w：基底字节边界与 ordinal 不一致", ErrCodexDependency)
			}
			found = true
			result = uint64(targetEnd)
		}
		return nil
	})
	if err != nil {
		return 0, nil, err
	}
	base, err := ParseCodexBase(meta.HistoryBase)
	if err != nil {
		return 0, nil, err
	}
	if !sameCodexPosition(base, n.Base) {
		return 0, nil, fmt.Errorf("%w：history_base 与采集清单不一致", agentstate.ErrSessionMismatch)
	}
	if !found {
		return 0, nil, fmt.Errorf("%w：基底偏移越界、记录截断或未落在记录边界", ErrCodexDependency)
	}
	var recorded []string
	for cwd := range cwds {
		recorded = append(recorded, cwd)
	}
	sort.Strings(recorded)
	return result, recorded, nil
}

func sameCodexPosition(a, b *CodexHistoryPosition) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
