package codecheckpoint

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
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

// classifyAttrs sets each planned file's attribute record. It refuses custom filters and
// working-tree-encoding now, before any file is read. It marks the files whose content must
// be checked when the first pass reads them.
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
		files[i].attrs = a
		files[i].check = needsContentCheck(a)
	}
	return nil
}

// captureFile stores one planned file in the first pass. A file marked for a content check is
// read into memory once, the rule runs on those bytes, and the same bytes are stored.
func captureFile(objects, root string, f *plannedFile) (blobDigest, error) {
	src, err := openPlanned(root, *f)
	if err != nil {
		return blobDigest{}, err
	}
	defer src.Close()
	if !f.check {
		d, err := storeBlob(objects, src, f.size, true)
		if err != nil {
			return blobDigest{}, fmt.Errorf("capture %s: %w", f.rel, err)
		}
		return d, nil
	}
	data, err := io.ReadAll(io.LimitReader(src, f.size+1))
	if err != nil {
		return blobDigest{}, err
	}
	if int64(len(data)) != f.size {
		return blobDigest{}, fmt.Errorf("%w: %s changed size during capture", ErrSourceChanged, f.rel)
	}
	if problem := contentProblem(f.attrs, data); problem != "" {
		return blobDigest{}, fmt.Errorf("%w: %s: %s", ErrUnsupported, f.rel, problem)
	}
	d, err := storeBlob(objects, bytes.NewReader(data), f.size, true)
	if err != nil {
		return blobDigest{}, fmt.Errorf("capture %s: %w", f.rel, err)
	}
	return d, nil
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
