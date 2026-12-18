// Package sandbox builds the fixed macOS Seatbelt policy and the application
// path policy used by built-in file tools. Permission approval admits an
// operation; this package limits the resources that operation can reach.
package sandbox

import (
	"ccdp/internal/shellsyntax"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
)

const BackendPath = "/usr/bin/sandbox-exec"

// Sandbox permits host reads but confines writes to authorized roots. Snapshot returns a detached policy for
// one invocation so later grants or revocations cannot mutate its profile.
type Sandbox struct {
	Workspace string
	Revision  uint64
	// ExecutorID binds this policy to the trusted root-session controller.
	// It is runtime authority, never accepted from persisted configuration.
	ExecutorID      string `json:"-"`
	SingleUse       bool   `json:"-"`
	QuarantineStore string `json:"-"`

	AdditionalDirs          []string
	ReadOnlyDirs            []string
	DisallowedDirs          []string
	CredentialDirs          []string
	PrivateRoots            []string
	ArtifactRoots           []string
	RuntimeReadFiles        []string
	ProtectedDirs           []string
	ProtectedEntries        []string
	ScratchDirs             []string
	CacheDir                string
	Limits                  *Limits
	NetworkProxy            string
	AllowNetwork            bool
	LocalDevelopmentNetwork bool
	LocalServices           []LocalService
	executionGuard          *ExecutionGuard

	mu sync.RWMutex
}

// ExecutionGuard records that a model-reachable local process has run under
// this session's Seatbelt policy. Seatbelt follows descendants across fork and
// setsid, while the harness cannot prove that all such descendants have exited.
// A sticky record lets revoke/tighten operations fail closed instead of
// mistaking the leader's Wait result for proof that the old policy is gone.
type ExecutionGuard struct {
	mu                sync.Mutex
	externalExecution bool
	scopes            [][]string
}

func (g *ExecutionGuard) MarkExternalExecution(roots ...string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	if g.externalExecution {
		g.mu.Unlock()
		return
	}
	if len(roots) == 0 {
		g.externalExecution = true
	} else {
		// Keep connected authorization scopes together: a process launched in
		// one workspace may also retain a once-granted writable directory.
		merged := canonicalRoots(roots)
		for i := 0; i < len(g.scopes); {
			if scopesOverlap(merged, g.scopes[i]) {
				merged = canonicalRoots(append(merged, g.scopes[i]...))
				g.scopes = append(g.scopes[:i], g.scopes[i+1:]...)
				i = 0
			} else {
				i++
			}
		}
		g.scopes = append(g.scopes, merged)
		if len(g.scopes) > 1024 || len(merged) > 1024 {
			g.externalExecution = true
		}
	}
	g.mu.Unlock()
}

func scopesOverlap(left, right []string) bool {
	for _, a := range left {
		for _, b := range right {
			if a != "" && b != "" && (pathWithin(a, b) || pathWithin(b, a)) {
				return true
			}
		}
	}
	return false
}

// ExecutionRoots includes previously granted resources that a descendant may
// still hold, even after the originating once grant has left the invocation.
func (s *Sandbox) ExecutionRoots() []string {
	policy := s.Snapshot()
	roots := canonicalRoots(append([]string{policy.Workspace}, policy.AdditionalDirs...))
	g := policy.executionGuard
	if g == nil {
		return roots
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, scope := range g.scopes {
		if scopesOverlap(roots, scope) {
			roots = canonicalRoots(append(roots, scope...))
		}
	}
	return roots
}

func (g *ExecutionGuard) ExternalExecutionPossible(roots ...string) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.externalExecution {
		return true
	}
	if len(roots) == 0 {
		return len(g.scopes) > 0
	}
	for _, scope := range g.scopes {
		for _, a := range scope {
			for _, b := range roots {
				if pathWithin(a, canonicalRoot(b)) || pathWithin(canonicalRoot(b), a) {
					return true
				}
			}
		}
	}
	return false
}

// MarkExternalExecution records that an execution path launched an arbitrary
// model-reachable local process using this policy.
func (s *Sandbox) MarkExternalExecution() {
	if s == nil {
		return
	}
	s.mu.RLock()
	guard := s.executionGuard
	roots := append([]string{s.Workspace}, s.AdditionalDirs...)
	s.mu.RUnlock()
	guard.MarkExternalExecution(roots...)
}

// ExternalExecutionPossible reports whether a local process has run under this
// policy and may still have descendants retaining its Seatbelt authorization.
func (s *Sandbox) ExternalExecutionPossible() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	guard := s.executionGuard
	roots := append([]string{s.Workspace}, s.AdditionalDirs...)
	s.mu.RUnlock()
	return guard.ExternalExecutionPossible(roots...)
}

// ExecutionGuard returns the session-shared witness used when rebuilding
// policies or creating a child session.
func (s *Sandbox) ExecutionGuard() *ExecutionGuard {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	guard := s.executionGuard
	s.mu.RUnlock()
	return guard
}

// SetExecutionGuard attaches a session-shared witness. A nil guard is ignored
// so a sandbox can never silently lose its execution history.
func (s *Sandbox) SetExecutionGuard(guard *ExecutionGuard) {
	if s == nil || guard == nil {
		return
	}
	s.mu.Lock()
	s.executionGuard = guard
	s.mu.Unlock()
}

// ShareExecutionGuard makes independently rebuilt policies retain the same
// session-wide execution witness. Snapshots already share their guard.
func (s *Sandbox) ShareExecutionGuard(other *Sandbox) {
	if s == nil || other == nil || s == other {
		return
	}
	other.mu.RLock()
	guard := other.executionGuard
	other.mu.RUnlock()
	if guard == nil {
		guard = &ExecutionGuard{}
	}
	s.mu.Lock()
	s.executionGuard = guard
	s.mu.Unlock()
}

// PolicyTightened reports whether next removes any path, network, or local
// service access granted by current. It is deliberately conservative around
// paths: if root containment cannot be established lexically, it reports a
// tightening and lets the execution guard decide whether the update can be
// confirmed safely.
func PolicyTightened(current, next *Sandbox) bool {
	if current == nil || next == nil {
		return current != next
	}
	old := current.Snapshot()
	newPolicy := next.Snapshot()
	if old.NetworkProxy != newPolicy.NetworkProxy || old.AllowNetwork && !newPolicy.AllowNetwork || old.LocalDevelopmentNetwork && !newPolicy.LocalDevelopmentNetwork {
		return true
	}
	oldWrite := append([]string{old.Workspace}, old.AdditionalDirs...)
	newWrite := append([]string{newPolicy.Workspace}, newPolicy.AdditionalDirs...)
	for _, root := range oldWrite {
		if !rootCovered(root, newWrite) {
			return true
		}
	}
	for _, denied := range newPolicy.DisallowedDirs {
		if !rootCovered(denied, old.DisallowedDirs) {
			return true
		}
	}
	for _, denied := range newPolicy.CredentialDirs {
		if !rootCovered(denied, old.CredentialDirs) {
			return true
		}
	}
	for _, root := range newPolicy.PrivateRoots {
		if !rootCovered(root, old.PrivateRoots) {
			return true
		}
	}
	for _, path := range old.RuntimeReadFiles {
		if !slices.Contains(newPolicy.RuntimeReadFiles, path) {
			return true
		}
	}
	for _, root := range old.ArtifactRoots {
		if !rootCovered(root, newPolicy.ArtifactRoots) {
			return true
		}
	}
	for _, protected := range newPolicy.ProtectedDirs {
		if !rootCovered(protected, old.ProtectedDirs) {
			return true
		}
	}
	for _, entry := range newPolicy.ProtectedEntries {
		found := false
		for _, previous := range old.ProtectedEntries {
			if entry == previous {
				found = true
				break
			}
		}
		if !found {
			return true
		}
	}
	for _, readOnly := range newPolicy.ReadOnlyDirs {
		if rootCovered(readOnly, old.ReadOnlyDirs) {
			continue
		}
		for _, writable := range oldWrite {
			if pathWithin(writable, readOnly) || pathWithin(readOnly, writable) {
				return true
			}
		}
	}
	for _, service := range old.LocalServices {
		found := false
		for _, candidate := range newPolicy.LocalServices {
			if service == candidate {
				found = true
				break
			}
		}
		if !found {
			return true
		}
	}
	return false
}

func rootCovered(root string, allowed []string) bool {
	root = filepath.Clean(root)
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	for _, candidate := range allowed {
		candidate = filepath.Clean(candidate)
		if abs, err := filepath.Abs(candidate); err == nil {
			candidate = abs
		}
		rel, err := filepath.Rel(candidate, root)
		if err == nil && (rel == "." || rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
			return true
		}
	}
	return false
}

// LocalService describes a localhost-only network operation. Seatbelt's host
// token is "localhost" and only accepts a port selector; it cannot enforce a
// literal 127.0.0.1 interface. Direction is "connect" or "listen" and
// Protocol is "tcp" or "udp".
type LocalService struct {
	Direction string
	Protocol  string
	Port      uint16
}

// Limits are per-process resource bounds applied as shell ulimit prefixes.
type Limits struct {
	CPUSeconds int `json:"cpu_seconds"`
	MemoryMB   int `json:"memory_mb"`
	FileSizeMB int `json:"file_size_mb"`
	MaxFiles   int `json:"max_files"`
	MaxCoreKB  int `json:"max_core_kb"`
	StackMB    int `json:"stack_mb"`
	MaxProcs   int `json:"max_procs"`
}

func New(workspace string) *Sandbox {
	abs, err := filepath.Abs(workspace)
	if err != nil {
		abs = workspace
	}
	abs = filepath.Clean(abs)
	abs = canonicalRoot(abs)
	return &Sandbox{Workspace: abs, executionGuard: &ExecutionGuard{}}
}

// Snapshot makes a detached copy of the current policy and its revision.
func (s *Sandbox) Snapshot() *Sandbox {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := &Sandbox{
		Workspace: s.Workspace, Revision: s.Revision,
		QuarantineStore: s.QuarantineStore,
		PrivateRoots:    append([]string(nil), s.PrivateRoots...), ArtifactRoots: append([]string(nil), s.ArtifactRoots...),
		RuntimeReadFiles:        append([]string(nil), s.RuntimeReadFiles...),
		SingleUse:               s.SingleUse,
		ExecutorID:              s.ExecutorID,
		LocalDevelopmentNetwork: s.LocalDevelopmentNetwork,
		executionGuard:          s.executionGuard,
		AdditionalDirs:          append([]string(nil), s.AdditionalDirs...), ReadOnlyDirs: append([]string(nil), s.ReadOnlyDirs...),
		DisallowedDirs: append([]string(nil), s.DisallowedDirs...), ProtectedDirs: append([]string(nil), s.ProtectedDirs...),
		CredentialDirs:   append([]string(nil), s.CredentialDirs...),
		ProtectedEntries: append([]string(nil), s.ProtectedEntries...),
		ScratchDirs:      append([]string(nil), s.ScratchDirs...), CacheDir: s.CacheDir,
		AllowNetwork: s.AllowNetwork, NetworkProxy: s.NetworkProxy,
		LocalServices: append([]LocalService(nil), s.LocalServices...),
	}
	if s.Limits != nil {
		limits := *s.Limits
		out.Limits = &limits
	}
	return out
}

func (s *Sandbox) SetAllowNetwork(allow bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.AllowNetwork != allow {
		s.AllowNetwork = allow
		s.Revision++
	}
	s.mu.Unlock()
}

func (s *Sandbox) NetworkAllowed() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.AllowNetwork
}

func (s *Sandbox) AddDir(dir string)           { s.addRoot(&s.AdditionalDirs, dir) }
func (s *Sandbox) AddReadOnlyDir(dir string)   { s.addRoot(&s.ReadOnlyDirs, dir) }
func (s *Sandbox) AddDisallowedDir(dir string) { s.addRoot(&s.DisallowedDirs, dir) }
func (s *Sandbox) AddCredentialDir(dir string) { s.addRoot(&s.CredentialDirs, dir) }
func (s *Sandbox) AddArtifactRoot(dir string)  { s.addRoot(&s.ArtifactRoots, dir) }
func (s *Sandbox) AddPrivateRoot(dir string) {
	if dir != "" {
		s.addRoot(&s.PrivateRoots, dir)
	}
}
func (s *Sandbox) AddRuntimeReadFile(path string) {
	if path != "" {
		s.addRoot(&s.RuntimeReadFiles, path)
	}
}

// ResolveConfigurationRead is for fixed, credential-filtering host adapters.
// Explicit user denials still apply; only the built-in credential exclusions
// can be read by this trusted path. It is never exposed as a model tool.
func (s *Sandbox) ResolveConfigurationRead(path string) (string, error) {
	copy := s.Snapshot()
	copy.CredentialDirs = nil
	return copy.ResolveRead(path)
}
func (s *Sandbox) AddScratchDir(dir string) { s.addRoot(&s.ScratchDirs, dir) }

func (s *Sandbox) SetCacheDir(dir string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.CacheDir != dir {
		s.CacheDir = dir
		s.Revision++
	}
}

func (s *Sandbox) privateWritableRootsLocked() []string {
	roots := append([]string(nil), s.ScratchDirs...)
	if s.CacheDir != "" {
		roots = append(roots, s.CacheDir)
	}
	return roots
}

// AddProtectedDir preserves the caller-visible entry as well as its resolved
// target. A symlink to a control file must not let a tool unlink the symlink
// itself, even though reads and writes resolve to the target inode.
func (s *Sandbox) AddProtectedDir(dir string) {
	if s == nil || dir == "" {
		return
	}
	logical, err := s.Resolve(dir)
	if err != nil {
		return
	}
	canonicalEntry := filepath.Join(canonicalRoot(filepath.Dir(logical)), filepath.Base(logical))
	resolved := canonicalRoot(logical)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, root := range []string{logical, canonicalEntry, resolved} {
		found := false
		for _, existing := range s.ProtectedDirs {
			if existing == root {
				found = true
				break
			}
		}
		if !found {
			s.ProtectedDirs = append(s.ProtectedDirs, root)
			s.Revision++
		}
	}
}

// AddProtectedEntry prevents replacement of a directory entry, such as a
// symlinked .git marker, without denying writes to its target directory.
func (s *Sandbox) AddProtectedEntry(path string) {
	if s == nil || path == "" {
		return
	}
	logical, err := s.Resolve(path)
	if err != nil {
		return
	}
	canonicalEntry := filepath.Join(canonicalRoot(filepath.Dir(logical)), filepath.Base(logical))
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, entry := range []string{logical, canonicalEntry} {
		found := false
		for _, existing := range s.ProtectedEntries {
			if existing == entry {
				found = true
				break
			}
		}
		if !found {
			s.ProtectedEntries = append(s.ProtectedEntries, entry)
			s.Revision++
		}
	}
}

func (s *Sandbox) AddLocalService(service LocalService) error {
	if s == nil {
		return fmt.Errorf("sandbox: policy is unavailable")
	}
	if service.Direction != "connect" && service.Direction != "listen" {
		return fmt.Errorf("sandbox: local service direction must be connect or listen")
	}
	if service.Protocol != "tcp" && service.Protocol != "udp" {
		return fmt.Errorf("sandbox: local service protocol must be tcp or udp")
	}
	if service.Port == 0 {
		return fmt.Errorf("sandbox: local service requires an explicit port")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.LocalServices {
		if existing == service {
			return nil
		}
	}
	s.LocalServices = append(s.LocalServices, service)
	s.Revision++
	return nil
}

func (s *Sandbox) addRoot(target *[]string, dir string) {
	if s == nil {
		return
	}
	abs := s.absDir(dir)
	if abs == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range *target {
		if existing == abs {
			return
		}
	}
	*target = append(*target, abs)
	s.Revision++
}

func (s *Sandbox) SetScratchDir(dir string) {
	if s == nil {
		return
	}
	abs := s.absDir(dir)
	s.mu.Lock()
	defer s.mu.Unlock()
	if abs == "" {
		s.ScratchDirs = nil
	} else {
		s.ScratchDirs = []string{abs}
	}
	s.Revision++
}

func (s *Sandbox) absDir(dir string) string {
	if dir == "" {
		return ""
	}
	abs := dir
	if !filepath.IsAbs(abs) {
		base := s.Workspace
		if base == "" {
			base, _ = os.Getwd()
		}
		abs = filepath.Join(base, abs)
	}
	abs, err := filepath.Abs(abs)
	if err != nil {
		return ""
	}
	abs = filepath.Clean(abs)
	return canonicalRoot(abs)
}

// Resolve returns a cleaned absolute path without deciding whether it is
// authorized. Call ResolveRead or ResolveWrite before file access.
func (s *Sandbox) Resolve(path string) (string, error) {
	if s == nil {
		return "", fmt.Errorf("sandbox: policy is unavailable")
	}
	if path == "" {
		return "", fmt.Errorf("sandbox: empty path")
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(s.Workspace, path)
	}
	return filepath.Clean(path), nil
}

func (s *Sandbox) ResolveRead(path string) (string, error) {
	abs, err := s.Resolve(path)
	if err != nil {
		return "", err
	}
	if !s.InReadScope(abs) {
		return "", fmt.Errorf("sandbox: read of %s is denied by policy", path)
	}
	return abs, nil
}

func (s *Sandbox) ResolveWrite(path string) (string, error) {
	abs, err := s.Resolve(path)
	if err != nil {
		return "", err
	}
	if s.isProtected(abs) {
		return "", fmt.Errorf("sandbox: write to protected runtime location %s", path)
	}
	if s.isReadOnly(abs) {
		return "", fmt.Errorf("sandbox: write to read-only location %s", path)
	}
	if !s.InWorkspace(abs) {
		return "", fmt.Errorf("sandbox: write to %s is outside the workspace or an authorized writable directory", path)
	}
	return abs, nil
}

// ResolveWriteEntry authorizes replacing the directory entry itself. Unlike a
// content write it must not follow the final symlink into its target.
func (s *Sandbox) ResolveWriteEntry(path string) (string, error) {
	abs, err := s.Resolve(path)
	if err != nil {
		return "", err
	}
	parent, err := s.ResolveWrite(filepath.Dir(abs))
	if err != nil {
		return "", err
	}
	parent, err = resolveExisting(parent)
	if err != nil {
		return "", err
	}
	entry := filepath.Join(parent, filepath.Base(abs))
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, roots := range [][]string{s.DisallowedDirs, s.ReadOnlyDirs, s.ProtectedDirs} {
		for _, root := range roots {
			if pathWithin(root, abs) || pathWithin(root, entry) {
				return "", fmt.Errorf("sandbox: directory entry %s is protected", path)
			}
		}
	}
	for _, protected := range s.ProtectedEntries {
		if abs == protected || entry == protected {
			return "", fmt.Errorf("sandbox: directory entry %s is protected", path)
		}
	}
	return entry, nil
}

func (s *Sandbox) InWorkspace(path string) bool {
	if s == nil || s.blockedByDisallowed(path) {
		return false
	}
	resolved, err := resolveExisting(path)
	if err != nil {
		resolved = path
	}
	if s.blockedByDisallowed(resolved) {
		return false
	}
	s.mu.RLock()
	privateWritable := s.privateWritableRootsLocked()
	for _, root := range s.PrivateRoots {
		if pathWithin(root, resolved) && !rootCovered(resolved, privateWritable) {
			s.mu.RUnlock()
			return false
		}
	}
	roots := append([]string{s.Workspace}, s.AdditionalDirs...)
	roots = append(roots, privateWritable...)
	s.mu.RUnlock()
	for _, root := range roots {
		if pathWithin(root, resolved) {
			return true
		}
	}
	return false
}

func (s *Sandbox) InReadScope(path string) bool {
	if s == nil || s.blockedByDisallowed(path) {
		return false
	}
	resolved, err := resolveExisting(path)
	if err != nil {
		resolved = path
	}
	// A hard link outside a disallowed tree can name the same inode as a file
	// inside it. The application file tools cannot reverse-map the inode
	// safely, so reject multiply-linked regular files when sensitive roots are
	// present rather than treating the alias pathname as sufficient authority.
	s.mu.RLock()
	disallowed := append([]string(nil), s.DisallowedDirs...)
	s.mu.RUnlock()
	if (isMultiplyLinkedRegularFile(path) || isMultiplyLinkedRegularFile(resolved)) && hasExistingProtectedRoot(disallowed) {
		return false
	}
	return !s.blockedByDisallowed(resolved)
}

func (s *Sandbox) isProtected(path string) bool {
	if s == nil {
		return true
	}
	s.mu.RLock()
	roots := append([]string(nil), s.ProtectedDirs...)
	s.mu.RUnlock()
	resolved, err := resolveExisting(path)
	if err != nil {
		resolved = path
	}
	for _, root := range roots {
		if pathWithin(root, path) || pathWithin(root, resolved) {
			return true
		}
	}
	return isMultiplyLinkedRegularFile(path) && hasExistingProtectedRoot(roots)
}

func (s *Sandbox) isReadOnly(path string) bool {
	if s == nil {
		return true
	}
	s.mu.RLock()
	roots := append([]string(nil), s.ReadOnlyDirs...)
	s.mu.RUnlock()
	resolved, err := resolveExisting(path)
	if err != nil {
		resolved = path
	}
	for _, root := range roots {
		if pathWithin(root, path) || pathWithin(root, resolved) {
			return true
		}
	}
	return isMultiplyLinkedRegularFile(path) && hasExistingProtectedRoot(roots)
}

func hasExistingProtectedRoot(roots []string) bool {
	for _, root := range roots {
		if _, err := os.Lstat(root); err == nil {
			return true
		}
	}
	return false
}

func isMultiplyLinkedRegularFile(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink > 1
}

func (s *Sandbox) blockedByDisallowed(path string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.DisallowedDirs) == 0 && len(s.CredentialDirs) == 0 && len(s.PrivateRoots) == 0 {
		return false
	}
	// Normalize directory aliases without following the leaf: a symlink
	// inside a denied directory is still denied when its target is readable.
	canonicalEntry := filepath.Join(canonicalRoot(filepath.Dir(path)), filepath.Base(path))
	for _, privateRoot := range s.PrivateRoots {
		if pathWithin(canonicalRoot(privateRoot), canonicalEntry) || pathWithin(privateRoot, path) {
			artifact := false
			for _, root := range append(append([]string(nil), s.ArtifactRoots...), s.privateWritableRootsLocked()...) {
				if pathWithin(canonicalRoot(root), canonicalEntry) {
					artifact = true
					break
				}
			}
			for _, file := range s.RuntimeReadFiles {
				artifact = artifact || canonicalEntry == canonicalRoot(file)
			}
			if !artifact {
				return true
			}
		}
	}
	for _, root := range append(append([]string(nil), s.DisallowedDirs...), s.CredentialDirs...) {
		if pathWithin(root, path) || pathWithin(root, canonicalEntry) {
			return true
		}
	}
	return false
}

func pathWithin(root, child string) bool {
	root = filepath.Clean(root)
	rel, err := filepath.Rel(root, child)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func resolveExisting(path string) (string, error) {
	existing, suffix := path, ""
	for {
		resolved, err := filepath.EvalSymlinks(existing)
		if err == nil {
			return filepath.Join(resolved, suffix), nil
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return "", fmt.Errorf("no existing ancestor to resolve")
		}
		suffix = filepath.Join(filepath.Base(existing), suffix)
		existing = parent
	}
}

func (s *Sandbox) Prefix() string {
	if s == nil || s.Limits == nil {
		return ""
	}
	l := s.Limits
	var parts []string
	if l.CPUSeconds > 0 {
		parts = append(parts, fmt.Sprintf("ulimit -t %d", l.CPUSeconds))
	}
	if l.MemoryMB > 0 {
		parts = append(parts, fmt.Sprintf("ulimit -v %d", l.MemoryMB*1024))
	}
	if l.FileSizeMB > 0 {
		parts = append(parts, fmt.Sprintf("ulimit -f %d", l.FileSizeMB*1024))
	}
	if l.MaxFiles > 0 {
		parts = append(parts, fmt.Sprintf("ulimit -n %d", l.MaxFiles))
	}
	if l.MaxCoreKB > 0 {
		parts = append(parts, fmt.Sprintf("ulimit -c %d", l.MaxCoreKB))
	}
	if l.StackMB > 0 {
		parts = append(parts, fmt.Sprintf("ulimit -s %d", l.StackMB*1024))
	}
	if l.MaxProcs > 0 {
		parts = append(parts, fmt.Sprintf("ulimit -u %d", l.MaxProcs))
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " && ") + " &&"
}

func (s *Sandbox) BackendError() error {
	if s == nil {
		return fmt.Errorf("sandbox: policy is unavailable")
	}
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("sandbox: local execution requires the macOS Seatbelt backend (running on %s)", runtime.GOOS)
	}
	info, err := os.Stat(BackendPath)
	if err != nil || info.Mode()&0111 == 0 {
		if err == nil {
			err = fmt.Errorf("not executable")
		}
		return fmt.Errorf("sandbox: required backend %s is unavailable: %w", BackendPath, err)
	}
	return nil
}

type profileOptions struct {
	fixedExecutable string
	readOnly        bool
	forbidFork      bool
	forbidNetwork   bool
}

func (s *Sandbox) Profile() (string, error) {
	return s.buildProfile(profileOptions{})
}

// ReadOnlyCommandProfile permits only the selected executable, host reads and
// invocation scratch writes. Repository helpers cannot inherit workspace writes
// or network access from the session that admitted the query.
func (s *Sandbox) ReadOnlyCommandProfile(executable string) (string, error) {
	if !filepath.IsAbs(executable) {
		return "", fmt.Errorf("sandbox: read-only executable must be absolute")
	}
	return s.buildProfile(profileOptions{
		fixedExecutable: canonicalRoot(executable),
		readOnly:        true,
		forbidNetwork:   true,
	})
}

// ReadOnlyCommandProfileWithin adds an OS-enforced snapshot data boundary.
// Runtime library reads remain possible, but workspace/sibling paths and
// symlinks escaping the snapshot cannot be read by the query executable.
func (s *Sandbox) ReadOnlyCommandProfileWithin(executable, root string) (string, error) {
	profile, err := s.ReadOnlyCommandProfile(executable)
	if err != nil {
		return "", err
	}
	return appendWithinRootRestriction(profile, executable, root)
}

// FileWorkerProfile permits only the fixed Go file worker binary. It preserves
// workspace and authorized directory write rules while forbidding process-fork,
// arbitrary process-exec, shell/PTY helpers, and all network access.
func (s *Sandbox) FileWorkerProfile(executable string) (string, error) {
	if !filepath.IsAbs(executable) {
		return "", fmt.Errorf("sandbox: file worker executable must be absolute")
	}
	return s.buildProfile(profileOptions{
		fixedExecutable: canonicalRoot(executable),
		readOnly:        false,
		forbidFork:      true,
		forbidNetwork:   true,
	})
}

// FileWorkerProfileWithin builds a read-only file worker profile restricted to
// a snapshot root, forbidding fork, arbitrary exec, and network access.
func (s *Sandbox) FileWorkerProfileWithin(executable, root string) (string, error) {
	if !filepath.IsAbs(executable) {
		return "", fmt.Errorf("sandbox: file worker executable must be absolute")
	}
	profile, err := s.buildProfile(profileOptions{
		fixedExecutable: canonicalRoot(executable),
		readOnly:        true,
		forbidFork:      true,
		forbidNetwork:   true,
	})
	if err != nil {
		return "", err
	}
	return appendWithinRootRestriction(profile, executable, root)
}

// CodeWorkerProfile returns the deny-by-default Seatbelt profile for the
// isolated Code Mode worker. It never inherits workspace read/write rules,
// network access, or process-fork permission.
func CodeWorkerProfile(executable string) (string, error) {
	if runtime.GOOS != "darwin" {
		return "", fmt.Errorf("Code Mode requires the Darwin Seatbelt backend")
	}
	path, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("worker executable must be absolute")
	}
	q := sbplQuote(path)
	return `(version 1)
(deny default)
(import "dyld-support.sb")
; Go needs BSD and Mach calls for threads, VM, signals and pipe I/O.
; This permits syscall entry, not the separately checked file/network/process
; operations: process-fork stays denied and process-exec is limited below.
(allow syscall*)
(allow mach-bootstrap)
(allow process-exec (literal ` + q + `))
(allow file-read* (literal ` + q + `))
(allow file-map-executable (literal ` + q + `) (subpath "/usr/lib") (subpath "/System/Library"))
(allow file-read-metadata file-test-existence (path-ancestors ` + q + `))
(allow file-read* (subpath "/usr/lib") (subpath "/System/Library"))
(allow file-read-metadata (literal "/") (literal "/dev") (literal "/private"))
(allow file-read* file-write* (literal "/dev/null"))
(allow sysctl-read)
(allow mach-lookup (global-name "com.apple.system.logger"))
(allow signal (target self))
`, nil
}

func appendWithinRootRestriction(profile, executable, root string) (string, error) {
	if !filepath.IsAbs(root) {
		return "", fmt.Errorf("sandbox: snapshot root must be absolute")
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(profile)
	b.WriteString("(deny file-read-data (require-all")
	for _, dir := range []string{root, "/usr/lib", "/System/Library", "/System/Volumes/Preboot/Cryptexes/OS/System/Library", "/System/Volumes/Preboot/Cryptexes/OS/usr/lib"} {
		fmt.Fprintf(&b, " (require-not (subpath %s))", sbplQuote(canonicalRoot(dir)))
	}
	// dyld opens exactly / as a directory descriptor for runtime lookup.
	// This does not grant reads to any descendants of /.
	for _, file := range []string{executable, "/", "/dev/null", "/dev/random", "/dev/urandom", "/private/etc/localtime"} {
		fmt.Fprintf(&b, " (require-not (literal %s))", sbplQuote(canonicalRoot(file)))
	}
	// Homebrew's optional PCRE2 and other native dependencies are runtime
	// libraries, not general read grants to the package manager prefix.
	b.WriteString(` (require-not (regex #"^/(opt/homebrew|usr/local)/(Cellar|opt|lib)/.*\.dylib$"))))` + "\n")
	return b.String(), nil
}

func (s *Sandbox) buildProfile(opts profileOptions) (string, error) {
	if err := s.BackendError(); err != nil {
		return "", err
	}
	s.mu.RLock()
	workspace := s.Workspace
	additional := append([]string(nil), s.AdditionalDirs...)
	readOnly := append([]string(nil), s.ReadOnlyDirs...)
	disallowed := append(append([]string(nil), s.DisallowedDirs...), s.CredentialDirs...)
	privateRoots, artifactRoots := append([]string(nil), s.PrivateRoots...), append([]string(nil), s.ArtifactRoots...)
	runtimeFiles := append([]string(nil), s.RuntimeReadFiles...)
	protected := append([]string(nil), s.ProtectedDirs...)
	protectedEntries := append([]string(nil), s.ProtectedEntries...)
	scratch := s.privateWritableRootsLocked()
	allowNetwork := s.AllowNetwork
	localDevelopment := s.LocalDevelopmentNetwork
	localServices := append([]LocalService(nil), s.LocalServices...)
	s.mu.RUnlock()
	if opts.forbidNetwork {
		allowNetwork, localServices = false, nil
		localDevelopment = false
	}
	if workspace == "" {
		return "", fmt.Errorf("sandbox: profile has no workspace root")
	}
	workspace = canonicalRoot(workspace)
	additional = canonicalRoots(additional)
	readOnly = canonicalRoots(readOnly)
	disallowed = canonicalRoots(disallowed)
	protected = cleanRoots(protected)
	protectedEntries = cleanRoots(protectedEntries)
	scratch = canonicalRoots(scratch)
	artifactRoots = canonicalRoots(artifactRoots)

	var b strings.Builder
	b.WriteString("(version 1)\n(deny default)\n(import \"system.sb\")\n")
	// Like Codex workspace-write, commands may inspect host files unless an
	// explicit deny applies. Write access remains limited to authorized roots.
	b.WriteString("(allow file-read*)\n")
	for _, root := range disallowed {
		fmt.Fprintf(&b, "(deny file-read* file-write* (subpath %s))\n", sbplQuote(root))
	}
	for _, root := range protected {
		fmt.Fprintf(&b, "(deny file-write* (subpath %s))\n", sbplQuote(root))
		fmt.Fprintf(&b, "(deny file-write-unlink (regex #\"^%s$\"))\n", sbplRegexEscape(root))
	}
	for _, entry := range protectedEntries {
		fmt.Fprintf(&b, "(deny file-write-unlink (regex #\"^%s$\"))\n", sbplRegexEscape(entry))
	}
	for _, root := range readOnly {
		fmt.Fprintf(&b, "(deny file-write* (subpath %s))\n", sbplQuote(root))
	}
	writeDenied := append(append(append([]string(nil), disallowed...), protected...), readOnly...)
	writableRoots := append(append([]string{workspace}, additional...), scratch...)
	if !opts.readOnly {
		for _, root := range append([]string{workspace}, additional...) {
			fmt.Fprintf(&b, "(allow file-write* (require-all (subpath %s)%s))\n", sbplQuote(root), sbplDenyPredicates(writeDenied))
		}
	}
	for _, root := range scratch {
		fmt.Fprintf(&b, "(allow file-write* (require-all (subpath %s)%s))\n", sbplQuote(root), sbplDenyPredicates(writeDenied))
	}
	if opts.forbidFork {
		b.WriteString("(deny process-fork)\n")
	} else {
		b.WriteString("(allow process-fork)\n")
	}
	// Child daemons and timeout wrappers must be able to probe and signal one
	// another, including after setsid. Keep the host/runtime outside this scope.
	b.WriteString("(allow signal (target same-sandbox))\n")
	if opts.fixedExecutable == "" {
		b.WriteString("(allow process-exec)\n")
		b.WriteString("(allow process-info* (target same-sandbox))\n")
		// Node's fs.watch uses the OS event service even for workspace paths.
		b.WriteString("(allow mach-lookup (global-name \"com.apple.FSEvents\"))\n")
		// Python's spawn-based pools use randomly named POSIX semaphores.
		b.WriteString("(allow ipc-posix-sem (ipc-posix-name-regex #\"^/mp-[A-Za-z0-9_]+$\"))\n")
		b.WriteString("(allow pseudo-tty)\n")
		b.WriteString("(allow file-read* file-write* file-ioctl (literal \"/dev/ptmx\"))\n")
		b.WriteString("(allow file-read* file-write* file-ioctl (require-all (regex #\"^/dev/ttys[0-9]+$\") (extension \"com.apple.sandbox.pty\")))\n")
		// Local IPC follows writable filesystem authority, independently of
		// internet access. Private runtime exclusions are applied below too.
		if !opts.forbidNetwork {
			for _, root := range canonicalRoots(writableRoots) {
				writeUnixSocketRules(&b, "allow", root, nil)
			}
		}
	} else {
		fmt.Fprintf(&b, "(allow process-exec (literal %s))\n", sbplQuote(opts.fixedExecutable))
		fmt.Fprintf(&b, "(deny process-exec (require-not (literal %s)))\n", sbplQuote(opts.fixedExecutable))
	}
	if opts.forbidNetwork {
		b.WriteString("(deny network*)\n")
	}
	if allowNetwork {
		// Internet access does not grant host-local TCP/UDP or Unix sockets.
		b.WriteString("(allow network-outbound (require-all (remote tcp) (require-not (remote ip \"localhost:*\"))))\n")
		b.WriteString("(allow network-outbound (require-all (remote udp) (require-not (remote ip \"localhost:*\"))))\n")
	}
	if localDevelopment {
		for _, protocol := range []string{"tcp", "udp"} {
			fmt.Fprintf(&b, "(allow network-outbound (remote %s \"localhost:*\"))\n", protocol)
			fmt.Fprintf(&b, "(allow network-bind (require-all (local %s) (local ip \"localhost:*\")))\n", protocol)
			fmt.Fprintf(&b, "(allow network-inbound (local %s \"localhost:*\"))\n", protocol)
		}
	}
	for _, service := range localServices {
		selector := fmt.Sprintf("localhost:%d", service.Port)
		if service.Direction == "connect" {
			// Seatbelt's protocol+host selector is a single conjunctive token.
			// Combining separate (remote tcp) and (remote ip ...) predicates
			// with require-all looks precise but the kernel rejects the rule for
			// real local connections.
			fmt.Fprintf(&b, "(allow network-outbound (remote %s %s))\n", service.Protocol, sbplQuote(selector))
			continue
		}
		fmt.Fprintf(&b, "(allow network-bind (require-all (local %s) (local ip %s)))\n", service.Protocol, sbplQuote(selector))
		fmt.Fprintf(&b, "(allow network-inbound (local %s %s))\n", service.Protocol, sbplQuote(selector))
	}
	for _, root := range writeDenied {
		writeUnixSocketRules(&b, "deny", root, nil)
	}
	// A writable root is an authority boundary for this invocation. Its
	// contents remain writable, but the directory entry itself must not be
	// renamed or removed, even when its parent is another writable root.
	for _, root := range canonicalRoots(writableRoots) {
		fmt.Fprintf(&b, "(deny file-write-unlink (require-all (literal %s) (vnode-type DIRECTORY)))\n", sbplQuote(root))
	}
	// Seatbelt rules are ordered. Private restrictions must also constrain
	// default reads and workspace writes above, including future sibling owners.
	for _, privateRoot := range privateRoots {
		privateRoot = canonicalRoot(privateRoot)
		writeUnixSocketRules(&b, "deny", privateRoot, scratch)
		allowedRoots := append(append([]string(nil), artifactRoots...), scratch...)
		var artifactParents []string
		for _, parent := range exactAncestors(append(append([]string(nil), allowedRoots...), runtimeFiles...)) {
			if pathWithin(privateRoot, parent) && !rootCovered(parent, allowedRoots) {
				artifactParents = append(artifactParents, parent)
			}
		}
		fmt.Fprintf(&b, "(deny file-write* (require-all (subpath %s)", sbplQuote(privateRoot))
		for _, root := range scratch {
			fmt.Fprintf(&b, " (require-not (subpath %s))", sbplQuote(root))
		}
		b.WriteString("))\n")
		fmt.Fprintf(&b, "(deny file-read* (require-all (subpath %s)", sbplQuote(privateRoot))
		for _, root := range allowedRoots {
			fmt.Fprintf(&b, " (require-not (subpath %s))", sbplQuote(root))
		}
		for _, file := range runtimeFiles {
			fmt.Fprintf(&b, " (require-not (literal %s))", sbplQuote(canonicalRoot(file)))
		}
		// Authorized output reads must lstat/open their exact ancestors. Permit
		// that metadata traversal without exposing directory listings, xattrs,
		// session journals or another owner's outputs.
		for _, parent := range artifactParents {
			fmt.Fprintf(&b, " (require-not (literal %s))", sbplQuote(parent))
		}
		b.WriteString("))\n")
		for _, parent := range artifactParents {
			fmt.Fprintf(&b, "(deny file-read-data file-read-xattr (literal %s))\n", sbplQuote(parent))
		}
	}
	for _, ancestor := range protectedWritableAncestors(writableRoots, append(append([]string(nil), writeDenied...), privateRoots...)) {
		fmt.Fprintf(&b, "(deny file-write-unlink (require-all (literal %s) (vnode-type DIRECTORY)))\n", sbplQuote(ancestor))
	}
	return b.String(), nil
}

func writeUnixSocketRules(b *strings.Builder, action, root string, excluded []string) {
	for _, endpoint := range []struct{ operation, side string }{{"network-bind", "local"}, {"network-outbound", "remote"}} {
		if len(excluded) == 0 {
			fmt.Fprintf(b, "(%s %s (%s unix-socket (subpath %s)))\n", action, endpoint.operation, endpoint.side, sbplQuote(root))
			continue
		}
		// Keep an explicit socket-family guard: negated path/endpoint filters
		// alone can also match IP traffic in Seatbelt.
		fmt.Fprintf(b, "(%s %s (require-all (%s unix-socket) (%s unix-socket (subpath %s))", action, endpoint.operation, endpoint.side, endpoint.side, sbplQuote(root))
		for _, path := range excluded {
			fmt.Fprintf(b, " (require-not (%s unix-socket (subpath %s)))", endpoint.side, sbplQuote(path))
		}
		b.WriteString("))\n")
	}
}

func exactAncestors(roots []string) []string {
	seen := map[string]bool{}
	var parents []string
	for _, root := range roots {
		for parent := filepath.Dir(filepath.Clean(root)); parent != "."; parent = filepath.Dir(parent) {
			if !seen[parent] {
				seen[parent] = true
				parents = append(parents, parent)
			}
			if parent == string(filepath.Separator) {
				break
			}
		}
	}
	return parents
}

// An excluded path can be moved out of its exclusion by renaming any writable
// ancestor. Deny unlinking those directory entries while leaving writes inside
// the directories available.
func protectedWritableAncestors(writableRoots, excludedRoots []string) []string {
	seen := map[string]bool{}
	var ancestors []string
	for _, writable := range writableRoots {
		for _, excluded := range excludedRoots {
			if !pathWithin(writable, excluded) || writable == excluded {
				continue
			}
			for parent := filepath.Dir(excluded); pathWithin(writable, parent); parent = filepath.Dir(parent) {
				if !seen[parent] {
					seen[parent] = true
					ancestors = append(ancestors, parent)
				}
				if parent == writable {
					break
				}
			}
		}
	}
	sort.Strings(ancestors)
	return ancestors
}

func canonicalRoot(path string) string {
	path = filepath.Clean(path)
	// A protected path may not exist yet. Resolve its nearest existing parent
	// too, so aliases such as /tmp -> /private/tmp cannot bypass Seatbelt.
	if resolved, err := resolveExisting(path); err == nil {
		return resolved
	}
	return path
}

func canonicalRoots(paths []string) []string {
	out := make([]string, 0, len(paths))
	seen := map[string]bool{}
	for _, path := range paths {
		path = canonicalRoot(path)
		if path != "" && !seen[path] {
			seen[path] = true
			out = append(out, path)
		}
	}
	return out
}

func cleanRoots(paths []string) []string {
	out := make([]string, 0, len(paths))
	seen := map[string]bool{}
	for _, path := range paths {
		path = filepath.Clean(path)
		if path != "." && !seen[path] {
			seen[path] = true
			out = append(out, path)
		}
	}
	return out
}

func sbplQuote(path string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(path, `\`, `\\`), `"`, `\"`) + `"`
}

func sbplRegexEscape(path string) string {
	return strings.ReplaceAll(regexp.QuoteMeta(path), `"`, `\"`)
}

func sbplDenyPredicates(roots []string) string {
	var b strings.Builder
	for _, root := range roots {
		fmt.Fprintf(&b, " (require-not (literal %s))", sbplQuote(root))
		fmt.Fprintf(&b, " (require-not (subpath %s))", sbplQuote(root))
	}
	return b.String()
}

func PrepareCommandContext(ctx context.Context, s *Sandbox, command string) (string, error) {
	if s == nil {
		return "", fmt.Errorf("sandbox: policy is unavailable")
	}
	if err := CheckInteractive(command); err != nil {
		return "", err
	}
	if prefix := s.Prefix(); prefix != "" {
		command = prefix + " " + command
	}
	profile, err := s.Profile()
	if err != nil {
		return "", err
	}
	if err := VerifyProfile(ctx, profile, "/bin/sh", "-c", "true"); err != nil {
		return "", err
	}
	return command, nil
}

var interactivePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(vim|vimdiff|nvim|vi|nano|emacs|pico|less)\b`),
	regexp.MustCompile(`(?i)(^|[\s;&|])read(?:[\s;&|]|$)`),
	regexp.MustCompile(`(?i)\b(top|htop|btop)\b`),
	regexp.MustCompile(`git\s+(rebase\s+-i|add\s+-p|commit\s+--amend\s+-i|clean\s+-i)`),
	regexp.MustCompile(`(?i)\b(ssh)\b\s.*-t\b`),
}

func CheckInteractive(command string) error {
	command = strings.TrimSpace(command)
	if segments, ok := shellsyntax.Analyze(command); ok {
		for _, segment := range segments {
			if err := CheckInteractiveArgv(segment.Words); err != nil {
				return err
			}
		}
		return nil
	}
	return checkInteractivePatterns(command)
}

func checkInteractivePatterns(command string) error {
	for _, pattern := range interactivePatterns {
		if pattern.MatchString(command) {
			return fmt.Errorf("sandbox: command %q needs an interactive terminal; run it yourself instead", command)
		}
	}
	return nil
}

// CheckInteractiveArgv classifies executable and supported interactive flags,
// keeping search patterns and file paths as data rather than shell programs.
func CheckInteractiveArgv(argv []string) error {
	return checkInteractiveArgv(argv, 0)
}

func checkInteractiveArgv(argv []string, depth int) error {
	words, supported := shellsyntax.Executable(argv)
	if !supported || depth >= 8 {
		return checkInteractivePatterns(strings.Join(argv, " "))
	}
	if len(words) == 0 {
		return nil
	}
	if nested, shell := shellsyntax.ShellProgram(words); shell {
		if segments, ok := shellsyntax.Analyze(nested); ok {
			for _, segment := range segments {
				if err := checkInteractiveArgv(segment.Words, depth+1); err != nil {
					return err
				}
			}
			return nil
		}
		return checkInteractivePatterns(nested)
	}
	interactive := false
	switch strings.ToLower(filepath.Base(words[0])) {
	case "vim", "vimdiff", "nvim", "vi", "nano", "emacs", "pico", "less", "read", "top", "htop", "btop":
		interactive = true
	case "git":
		if len(words) > 2 {
			amend := false
			for _, arg := range words[2:] {
				if arg == "--" {
					break
				}
				amend = amend || arg == "--amend"
			}
			for _, arg := range words[2:] {
				if arg == "--" {
					break
				}
				if words[1] == "rebase" && (arg == "-i" || arg == "--interactive") || words[1] == "add" && (arg == "-p" || arg == "--patch" || arg == "-i" || arg == "--interactive") || words[1] == "clean" && (arg == "-i" || arg == "--interactive") || words[1] == "commit" && amend && arg == "-i" {
					interactive = true
				}
			}
		}
	case "ssh":
		for _, arg := range words[1:] {
			if arg == "--" {
				break
			}
			if arg == "-t" || arg == "-tt" {
				interactive = true
			}
		}
	}
	if interactive {
		return fmt.Errorf("sandbox: command %q needs an interactive terminal; run it yourself instead", strings.Join(argv, " "))
	}
	return nil
}
