package codecheckpoint

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// conversionAttrs are the attributes that can change a file's bytes on clean or smudge.
var conversionAttrs = []string{"filter", "text", "eol", "crlf", "working-tree-encoding", "ident"}

// attrSet maps an attribute name to git's check-attr answer: "set", "unset", "unspecified",
// or a value.
type attrSet map[string]string

func isUnspecified(v string) bool { return v == "" || v == "unspecified" }

// queryAttrs asks git for the conversion attributes of each path. check-attr reads
// attribute files and config only. It never runs a filter.
func queryAttrs(ctx context.Context, opt gitOptions, paths []string) (map[string]attrSet, error) {
	out := make(map[string]attrSet, len(paths))
	if len(paths) == 0 {
		return out, nil
	}
	var in bytes.Buffer
	for _, p := range paths {
		in.WriteString(p)
		in.WriteByte(0)
	}
	opt.Stdin = &in
	raw, err := runGit(ctx, opt, append([]string{"check-attr", "-z", "--stdin"}, conversionAttrs...)...)
	if err != nil {
		return nil, err
	}
	parts := splitNULKeepEmpty(raw)
	for i := 0; i+2 < len(parts); i += 3 {
		p, name, value := parts[i], parts[i+1], parts[i+2]
		if out[p] == nil {
			out[p] = attrSet{}
		}
		out[p][name] = value
	}
	return out, nil
}

// attrProblem reports attributes that change content in a way this package cannot reproduce.
// A custom filter, including Git LFS, is never executed. Its presence is a reason to refuse.
// It returns "" when no such attribute applies.
func attrProblem(a attrSet) string {
	if v := a["filter"]; !isUnspecified(v) && v != "unset" {
		if v == "lfs" {
			return "Git LFS content is not supported"
		}
		return fmt.Sprintf("filter driver %q applies; custom filters are never run", v)
	}
	if !isUnspecified(a["working-tree-encoding"]) {
		return "working-tree-encoding converts the content"
	}
	return ""
}

// needsContentCheck reports whether the file's bytes decide the outcome. The text, eol, crlf
// and ident attributes can rewrite bytes, but only for some content.
func needsContentCheck(a attrSet) bool {
	return a["ident"] == "set" || !isUnspecified(a["text"]) ||
		!isUnspecified(a["eol"]) || !isUnspecified(a["crlf"])
}

// contentProblem reports whether git's built-in text or ident conversion would change data.
// Such a file cannot round-trip as raw bytes, so the checkpoint refuses it instead of storing
// bytes that a later git status would show as dirty.
//
// The rules follow the built-in conversions. Clean turns CRLF into LF when text applies.
// With text=auto, binary content (one with NUL) is left alone. ident rewrites "$Id:" lines.
// LF-only content is unchanged by the text rules, so it is allowed even under eol=lf.
func contentProblem(a attrSet, data []byte) string {
	if a["ident"] == "set" && bytes.Contains(data, []byte("$Id:")) {
		return "ident keyword expansion would rewrite $Id: lines"
	}
	if textActive(a, data) && bytes.Contains(data, []byte("\r\n")) {
		return "text/eol conversion would rewrite CRLF line endings"
	}
	return ""
}

// textActive follows git's rules for whether the text conversion applies to data.
func textActive(a attrSet, data []byte) bool {
	switch a["text"] {
	case "set":
		return true
	case "unset":
		return false
	case "auto":
		return !bytes.Contains(data, []byte{0})
	}
	if a["eol"] == "lf" || a["eol"] == "crlf" {
		return true
	}
	return a["crlf"] == "set" || a["crlf"] == "input"
}

// classifyAttrs refuses custom filters and working-tree-encoding before capture.
// Built-in text and ident conversions are delegated to Git's temporary index.
func classifyAttrs(ctx context.Context, root string, files []plannedFile) error {
	paths := make([]string, 0, len(files))
	for _, f := range files {
		paths = append(paths, f.rel)
	}
	attrs, err := queryAttrs(ctx, sourceOpts(root, ""), paths)
	if err != nil {
		return err
	}
	for i := range files {
		a := attrs[files[i].rel]
		if problem := attrProblem(a); problem != "" {
			return fmt.Errorf("%w: %s: %s", ErrUnsupported, files[i].rel, problem)
		}
	}
	return nil
}

// captureFile reads raw source bytes for stability checks. Canonical Git blobs are
// selected by normalizeFiles using a disposable copy of the source index.
func captureFile(objects, root string, f *plannedFile) (blobDigest, error) {
	src, err := openPlanned(root, *f)
	if err != nil {
		return blobDigest{}, err
	}
	defer src.Close()
	return storeBlob(objects, src, f.size, false)
}

// normalizeFiles follows git add, including its index-aware CRLF handling. Merely
// hashing with --path is insufficient: it can renormalize already-committed CRLF
// files that git add intentionally leaves alone. Neither the source index nor its
// object store is written; only the selected files enter the final bundle.
func normalizeFiles(ctx context.Context, root, objects, index string, files []plannedFile) error {
	if len(files) == 0 {
		return nil
	}
	sourceObjects, err := gitPathOf(ctx, root, "objects")
	if err != nil {
		return err
	}
	opt := sourceOpts(root, "")
	opt.InheritTextConfig = true
	// Keep even split-index auxiliary files out of the source Git directory.
	opt.Config = append(opt.Config, "core.splitIndex=false")
	// Attribute files can change while sampling. Even in that race, do not run
	// an external filter before the final source checks reject the capture.
	keys, err := runGit(ctx, opt, "config", "--null", "--name-only", "--get-regexp", `^filter\..*\.(clean|smudge|process|required)$`)
	if err != nil && exitCode(err) != 1 {
		return err
	}
	for _, key := range splitNUL(keys) {
		value := ""
		if strings.HasSuffix(strings.ToLower(key), ".required") {
			value = "false"
		}
		opt.Config = append(opt.Config, key+"="+value)
	}
	stage, err := runGit(ctx, opt, "ls-files", "--stage", "-z")
	if err != nil {
		return err
	}
	opt.IndexFile = index
	opt.Env = []string{
		"GIT_OBJECT_DIRECTORY=" + objects,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + strconv.Quote(filepath.ToSlash(sourceObjects)),
		"GIT_LITERAL_PATHSPECS=1",
	}
	opt.Stdin = bytes.NewReader(stage)
	if _, err := runGit(ctx, opt, "update-index", "-z", "--index-info"); err != nil {
		return err
	}
	var paths bytes.Buffer
	for _, f := range files {
		paths.WriteString(f.rel)
		paths.WriteByte(0)
	}
	opt.Stdin = &paths
	if _, err := runGit(ctx, opt, "-c", "core.splitIndex=false", "add", "-A", "--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
		return err
	}
	opt.Stdin = nil
	entries, err := runGit(ctx, opt, "ls-files", "--stage", "-z")
	if err != nil {
		return err
	}
	blobs := map[string]string{}
	for _, entry := range splitNUL(entries) {
		meta, path, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 || fields[2] != "0" {
			return fmt.Errorf("%w: invalid normalized index", ErrSourceChanged)
		}
		blobs[path] = fields[1]
	}
	for i := range files {
		blob, ok := blobs[files[i].rel]
		if !ok {
			return fmt.Errorf("%w: missing normalized file %s", ErrSourceChanged, files[i].rel)
		}
		files[i].blob = blob
	}
	return nil
}

// verifyRestoredClean checks a restored worktree before it is reported as clean. The worktree
// has its files written as raw bytes. The check makes sure no attribute or repository setting
// would change them, and that a plain git status finds nothing to change. A failure leaves the
// worktree in place and returns an error, so the caller can inspect it.
func verifyRestoredClean(ctx context.Context, wt string, m Manifest) error {
	paths := make([]string, 0, len(m.Files))
	for _, f := range m.Files {
		paths = append(paths, f.Path)
	}
	attrs, err := queryAttrs(ctx, gitOptions{Dir: wt}, paths)
	if err != nil {
		return err
	}
	for _, f := range m.Files {
		a := attrs[f.Path]
		if problem := attrProblem(a); problem != "" {
			return fmt.Errorf("%w: restored %s: %s", ErrUnsupported, f.Path, problem)
		}
		if !needsContentCheck(a) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(wt, filepath.FromSlash(f.Path)))
		if err != nil {
			return err
		}
		if problem := contentProblem(a, data); problem != "" {
			return fmt.Errorf("%w: restored %s: %s", ErrUnsupported, f.Path, problem)
		}
	}
	// InheritTextConfig keeps the repository's own line-ending config in force, so a target
	// that would rewrite the files is reported here.
	out, err := runGit(ctx, gitOptions{Dir: wt, InheritTextConfig: true},
		"status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=none")
	if err != nil {
		return err
	}
	if len(out) != 0 {
		return fmt.Errorf("%w: restored worktree is not clean under the target's attributes or config", ErrVerify)
	}
	return nil
}
