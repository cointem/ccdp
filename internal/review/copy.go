// Package review prepares bounded, isolated before/after code review snapshots
// and diff manifests without accessing mutable Agent state.
package review

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"ccdp/internal/config"
	"ccdp/internal/execution"
	"ccdp/internal/fsops"
	"ccdp/internal/protocol"
	"ccdp/internal/sandbox"
)

// File describes one path entry in a before/after review tree.
type File struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
	Mode uint32 `json:"mode"`
	OID  string `json:"-"`
}

// Copy holds the materialized before/after snapshot directory and quota accounting.
type Copy struct {
	Limits             config.ReviewConfig
	Dir, Root          string
	Owner              *os.File
	BaseOID, TargetOID string
	Policy             *sandbox.Sandbox
	Total              int64
	Excluded           map[string]string
	Before, After      map[string]File
	Targets            map[string]bool
	Retained           map[string]bool
	ExcludedCount      int
	OmittedContext     int
}

// Admit checks whether path is safe and readable under the review policy.
func (r *Copy) Admit(path string) bool {
	if path == "" || filepath.IsAbs(path) || filepath.Clean(path) != path || path == ".." || strings.HasPrefix(path, "../") {
		r.Exclude(path, "unsafe path")
		return false
	}
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		if part == ".git" || part == ".ccdp" {
			r.Exclude(path, "runtime directory")
			return false
		}
	}
	if _, e := r.Policy.ResolveRead(filepath.Join(r.Root, path)); e != nil {
		r.Exclude(path, "read denied")
		return false
	}
	return true
}

// Exclude records an excluded target or omitted auxiliary context file.
func (r *Copy) Exclude(path, reason string) {
	if !r.Targets[path] {
		r.OmittedContext++
		return
	}
	r.ExcludedCount++
	if len(r.Excluded) < 256 {
		r.Excluded[path] = reason
	}
}

// BlobReader owns a single Git cat-file --batch process for a preparation job.
type BlobReader struct {
	process *execution.Process
	input   io.WriteCloser
	output  io.ReadCloser
	reader  *bufio.Reader
}

// NewBlobReader wraps an already-started git cat-file --batch process.
func NewBlobReader(p *execution.Process, in io.WriteCloser, out io.ReadCloser) *BlobReader {
	return &BlobReader{process: p, input: in, output: out, reader: bufio.NewReader(out)}
}

// Close terminates the underlying batch process and closes its pipes.
func (b *BlobReader) Close() {
	_ = b.input.Close()
	_ = b.output.Close()
	_ = b.process.Stop("cancelled")
}

// Read streams a single Git blob up to limit bytes.
func (b *BlobReader) Read(oid string, limit int64) ([]byte, string, error) {
	if _, err := fmt.Fprintln(b.input, oid); err != nil {
		return nil, "", err
	}
	header, err := b.reader.ReadString('\n')
	if err != nil {
		return nil, "", err
	}
	fields := strings.Fields(header)
	if len(fields) != 3 || fields[0] != oid || fields[1] != "blob" {
		return nil, "", fmt.Errorf("invalid Git blob response: %q", header)
	}
	size, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || size < 0 {
		return nil, "", fmt.Errorf("invalid Git blob size")
	}
	var data []byte
	reason := ""
	if size > limit {
		reason = fmt.Sprintf("file exceeds %d bytes", limit)
		_, err = io.CopyN(io.Discard, b.reader, size)
	} else {
		data = make([]byte, int(size))
		_, err = io.ReadFull(b.reader, data)
	}
	if err != nil {
		return nil, "", err
	}
	sep, err := b.reader.ReadByte()
	if err != nil {
		return nil, "", err
	}
	if sep != '\n' {
		return nil, "", fmt.Errorf("invalid Git blob framing")
	}
	return data, reason, nil
}

// Selected reports whether path matches any of selections (or all paths when empty).
func Selected(path string, selections []string) bool {
	if len(selections) == 0 {
		return true
	}
	for _, p := range selections {
		if path == p || strings.HasPrefix(path, strings.TrimSuffix(p, "/")+"/") {
			return true
		}
	}
	return false
}

// ReadSource safely opens and reads a regular file within root without following
// symlinks or blocking on FIFOs.
func ReadSource(root *os.Root, path string, expected os.FileInfo, limit int64) ([]byte, error) {
	f, err := fsops.OpenRegularAt(root, path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(expected, opened) {
		return nil, fmt.Errorf("review source changed while opening %s", path)
	}
	return io.ReadAll(io.LimitReader(f, limit+1))
}

// Job owns a fixed preparation scope, snapshot copy, and narrow Git callbacks.
// It has no access to mutable Agent configuration, process registry, or UI state.
type Job struct {
	Copy      *Copy
	Workflow  protocol.WorkflowCommand
	Git       func(context.Context, ...string) ([]byte, error)
	OpenBlobs func(context.Context) (*BlobReader, error)
}

// Prepare materializes target changes first and fills remaining quota with
// prioritized auxiliary context files.
func (j *Job) Prepare(ctx context.Context) error {
	r := j.Copy
	r.Targets, r.Retained = map[string]bool{}, map[string]bool{}
	all := map[string]bool{}
	for p := range r.Before {
		all[p] = true
	}
	for p := range r.After {
		all[p] = true
	}
	changed := map[string]bool{}
	if j.Workflow.Scope == "uncommitted" && r.BaseOID != "" {
		data, err := j.Git(ctx, "diff", "--relative", "--name-only", "-z", "--no-renames", "--no-ext-diff", "--no-textconv", r.BaseOID, "--")
		if err != nil {
			return err
		}
		for _, p := range strings.Split(string(data), "\x00") {
			if p != "" {
				changed[p] = true
			}
		}
	}
	var targets, contextPaths []string
	for p := range all {
		before, bok := r.Before[p]
		after, aok := r.After[p]
		different := !bok || !aok || before.Mode != after.Mode || before.Kind != after.Kind
		if j.Workflow.Scope == "uncommitted" {
			different = different || changed[p]
		} else {
			different = different || before.OID != after.OID
		}
		if different && Selected(p, j.Workflow.Paths) {
			r.Targets[p] = true
			targets = append(targets, p)
		} else {
			contextPaths = append(contextPaths, p)
		}
	}
	if len(targets) == 0 {
		return nil
	}
	sort.Strings(targets)
	dirs := map[string]bool{}
	ancestors := map[string]bool{}
	for _, p := range targets {
		d := filepath.Dir(p)
		dirs[d] = true
		for {
			ancestors[d] = true
			if d == "." {
				break
			}
			d = filepath.Dir(d)
		}
	}
	priority := func(p string) int {
		if dirs[filepath.Dir(p)] {
			return 0
		}
		if ancestors[filepath.Dir(p)] {
			switch filepath.Base(p) {
			case "go.mod", "package.json", "Cargo.toml", "Makefile", "tsconfig.json", "pyproject.toml":
				return 1
			}
		}
		return 2
	}
	sort.Slice(contextPaths, func(i, j int) bool {
		a, b := priority(contextPaths[i]), priority(contextPaths[j])
		if a != b {
			return a < b
		}
		return contextPaths[i] < contextPaths[j]
	})
	blobs, err := j.OpenBlobs(ctx)
	if err != nil {
		return err
	}
	defer blobs.Close()
	source, err := os.OpenRoot(r.Root)
	if err != nil {
		return err
	}
	defer source.Close()
	read := func(v File) ([]byte, string, error) {
		if v.Kind == "" {
			return nil, "", nil
		}
		if v.Kind != "regular" {
			return nil, v.Kind + " is not reviewed", nil
		}
		if v.OID != "" {
			return blobs.Read(v.OID, r.Limits.FileBytes)
		}
		info, e := source.Lstat(v.Path)
		if e != nil {
			return nil, "", e
		}
		if info.Size() > r.Limits.FileBytes {
			return nil, fmt.Sprintf("file exceeds %d bytes", r.Limits.FileBytes), nil
		}
		data, e := ReadSource(source, v.Path, info, r.Limits.FileBytes)
		if int64(len(data)) > r.Limits.FileBytes {
			return nil, "file grew beyond preparation limit", nil
		}
		return data, "", e
	}
	paths := append(targets, contextPaths...)
	workingTree := j.Workflow.Scope == "uncommitted"
	autocrlf := false
	if workingTree {
		config, _ := j.Git(ctx, "config", "--get", "core.autocrlf")
		value := strings.TrimSpace(string(config))
		autocrlf = value == "true" || value == "input"
	}
	var rules map[string]textRule
	for index, p := range paths {
		if err = ctx.Err(); err != nil {
			return err
		}
		if len(r.Retained) >= r.Limits.MaxPaths {
			r.Exclude(p, "path quota exhausted")
			continue
		}
		if r.Total >= r.Limits.TotalBytes {
			r.Exclude(p, "byte quota exhausted")
			continue
		}
		if !r.Admit(p) {
			continue
		}
		if workingTree {
			if _, loaded := rules[p]; !loaded {
				rules, err = j.textRules(ctx, paths[index:min(index+100, len(paths))], autocrlf)
				if err != nil {
					return err
				}
			}
			if rules[p].exclude != "" {
				r.Exclude(p, rules[p].exclude)
				continue
			}
		}
		pair := []File{r.Before[p], r.After[p]}
		var content [2][]byte
		reason := ""
		var size int64
		for i, v := range pair {
			content[i], reason, err = read(v)
			if err != nil {
				return err
			}
			if reason != "" {
				break
			}
			if !utf8.Valid(content[i]) || bytes.IndexByte(content[i], 0) >= 0 || bytes.HasPrefix(content[i], []byte("version https://git-lfs.github.com/spec/v1")) {
				reason = "binary/LFS content is not reviewed"
				break
			}
			if i == 1 && rules[p].normalize {
				content[i] = bytes.ReplaceAll(content[i], []byte("\r\n"), []byte("\n"))
			}
			size += int64(len(content[i]))
		}
		if reason == "" && r.Total+size > r.Limits.TotalBytes {
			reason = "byte quota exhausted"
		}
		if reason != "" {
			r.Exclude(p, reason)
			continue
		}
		for i, side := range []string{"before", "after"} {
			if pair[i].Kind == "" {
				continue
			}
			path := filepath.Join(r.Dir, side, p)
			if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				return err
			}
			if err = os.WriteFile(path, content[i], os.FileMode(pair[i].Mode)&0777); err != nil {
				return err
			}
		}
		r.Total += size
		r.Retained[p] = true
	}
	return nil
}
