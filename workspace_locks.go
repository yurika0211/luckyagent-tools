package tool

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	maxWorkspaceListLimit    = 1000
	defaultWorkspaceListLimit = 200
	maxWorkspacePreviewLines = 500
	maxWorkspacePreviewBytes = 131072
)

// WorkspaceLock marks a file or directory inside the workspace as protected
// against agent file mutations.
type WorkspaceLock struct {
	Path     string    `json:"path"`
	Reason   string    `json:"reason,omitempty"`
	LockedBy string    `json:"locked_by,omitempty"`
	LockedAt time.Time `json:"locked_at"`
}

// WorkspaceEntry describes a file or directory inside the workspace browser.
type WorkspaceEntry struct {
	Name       string    `json:"name"`
	Path       string    `json:"path"`
	IsDir      bool      `json:"is_dir"`
	Size       int64     `json:"size"`
	ModTime    time.Time `json:"mod_time"`
	IsSymlink  bool      `json:"is_symlink,omitempty"`
	Locked     bool      `json:"locked"`
	LockReason string    `json:"lock_reason,omitempty"`
}

// WorkspaceFilePreview holds a bounded text preview or binary indicator for a
// workspace file.
type WorkspaceFilePreview struct {
	Path       string `json:"path"`
	Size       int64  `json:"size"`
	StartLine  int    `json:"start_line"`
	EndLine    int    `json:"end_line"`
	TotalLines int    `json:"total_lines,omitempty"`
	Content    string `json:"content"`
	Truncated  bool   `json:"truncated"`
	Binary     bool   `json:"binary"`
	Locked     bool   `json:"locked"`
	LockReason string `json:"lock_reason,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
}

type workspaceLocksFile struct {
	Version int             `json:"version"`
	Locks   []WorkspaceLock `json:"locks"`
}

// WorkspaceLockStore persists workspace path locks to ~/.luckyagent/workspace_locks.json.
type WorkspaceLockStore struct {
	mu       sync.RWMutex
	path     string
	override bool
}

var defaultWorkspaceLockStore = &WorkspaceLockStore{}

// NewWorkspaceLockStore creates a store backed by a specific JSON file path.
func NewWorkspaceLockStore(path string) *WorkspaceLockStore {
	return &WorkspaceLockStore{path: strings.TrimSpace(path), override: strings.TrimSpace(path) != ""}
}

// SetWorkspaceLocksPathForTest overrides the default workspace locks file path
// for tests. Passing an empty string restores the default ~/.luckyagent path.
func SetWorkspaceLocksPathForTest(path string) {
	defaultWorkspaceLockStore.mu.Lock()
	defer defaultWorkspaceLockStore.mu.Unlock()
	trimmed := strings.TrimSpace(path)
	defaultWorkspaceLockStore.path = trimmed
	defaultWorkspaceLockStore.override = trimmed != ""
}

func (s *WorkspaceLockStore) storePath() string {
	if s.override && s.path != "" {
		return s.path
	}
	return filepath.Join(sandboxHomeDir(), ".luckyagent", "workspace_locks.json")
}

func (s *WorkspaceLockStore) loadLocked() ([]WorkspaceLock, error) {
	p := s.storePath()
	data, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read workspace locks: %w", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	var file workspaceLocksFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("parse workspace locks: %w", err)
	}
	out := make([]WorkspaceLock, 0, len(file.Locks))
	for _, lock := range file.Locks {
		if strings.TrimSpace(lock.Path) == "" {
			continue
		}
		out = append(out, lock)
	}
	sortWorkspaceLocks(out)
	return out, nil
}

func (s *WorkspaceLockStore) saveLocked(locks []WorkspaceLock) error {
	p := s.storePath()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return fmt.Errorf("create workspace locks directory: %w", err)
	}
	sortWorkspaceLocks(locks)
	payload := workspaceLocksFile{
		Version: 1,
		Locks:   locks,
	}
	if payload.Locks == nil {
		payload.Locks = []WorkspaceLock{}
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("encode workspace locks: %w", err)
	}
	return writeFileAtomic(p, data, 0o600)
}

func sortWorkspaceLocks(locks []WorkspaceLock) {
	sort.Slice(locks, func(i, j int) bool {
		return locks[i].Path < locks[j].Path
	})
}

func workspaceLockKey(relSlash string) string {
	clean := path.Clean(filepath.ToSlash(strings.TrimSpace(relSlash)))
	if runtime.GOOS == "windows" {
		return strings.ToLower(clean)
	}
	return clean
}

// List returns all configured workspace locks.
func (s *WorkspaceLockStore) List() ([]WorkspaceLock, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	locks, err := s.loadLocked()
	if err != nil {
		return nil, err
	}
	if locks == nil {
		return []WorkspaceLock{}, nil
	}
	return locks, nil
}

// Add creates or updates a workspace lock for a target path inside the workspace.
func (s *WorkspaceLockStore) Add(rawPath, reason, lockedBy string) (WorkspaceLock, error) {
	rel, err := canonicalWorkspaceTarget(rawPath)
	if err != nil {
		return WorkspaceLock{}, err
	}
	lock := WorkspaceLock{
		Path:     rel,
		Reason:   strings.TrimSpace(reason),
		LockedBy: strings.TrimSpace(lockedBy),
		LockedAt: time.Now().UTC(),
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	locks, err := s.loadLocked()
	if err != nil {
		return WorkspaceLock{}, err
	}
	key := workspaceLockKey(rel)
	updated := false
	for i := range locks {
		if workspaceLockKey(locks[i].Path) == key {
			locks[i] = lock
			updated = true
			break
		}
	}
	if !updated {
		locks = append(locks, lock)
	}
	if err := s.saveLocked(locks); err != nil {
		return WorkspaceLock{}, err
	}
	return lock, nil
}

// Remove deletes a workspace lock if present.
func (s *WorkspaceLockStore) Remove(rawPath string) error {
	rel, err := canonicalWorkspaceTarget(rawPath)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	locks, err := s.loadLocked()
	if err != nil {
		return err
	}
	key := workspaceLockKey(rel)
	filtered := make([]WorkspaceLock, 0, len(locks))
	changed := false
	for _, lock := range locks {
		if workspaceLockKey(lock.Path) == key {
			changed = true
			continue
		}
		filtered = append(filtered, lock)
	}
	if !changed {
		return nil
	}
	return s.saveLocked(filtered)
}

// IsLocked reports whether absOrRelPath (or any ancestor directory inside the
// workspace) is locked. Paths outside the workspace return ("", false).
func (s *WorkspaceLockStore) IsLocked(absOrRelPath string) (string, bool) {
	rel, _, err := canonicalWorkspaceTargetFull(absOrRelPath)
	if err != nil {
		return "", false
	}
	s.mu.RLock()
	locks, loadErr := s.loadLocked()
	s.mu.RUnlock()
	if loadErr != nil || len(locks) == 0 {
		return "", false
	}
	return matchWorkspaceLock(locks, rel)
}

// hasLockedDescendant reports whether any locked path lies underneath dirPath.
func (s *WorkspaceLockStore) hasLockedDescendant(absOrRelDir string) (string, bool) {
	rel, _, err := canonicalWorkspaceTargetFull(absOrRelDir)
	if err != nil {
		return "", false
	}
	s.mu.RLock()
	locks, loadErr := s.loadLocked()
	s.mu.RUnlock()
	if loadErr != nil || len(locks) == 0 {
		return "", false
	}
	dirKey := workspaceLockKey(rel)
	for _, lock := range locks {
		lockKey := workspaceLockKey(lock.Path)
		if dirKey == "." || lockKey == dirKey || strings.HasPrefix(lockKey, dirKey+"/") {
			return lockReasonOrDefault(lock), true
		}
	}
	return "", false
}

func matchWorkspaceLock(locks []WorkspaceLock, relSlash string) (string, bool) {
	if len(locks) == 0 {
		return "", false
	}
	byKey := make(map[string]WorkspaceLock, len(locks))
	for _, lock := range locks {
		byKey[workspaceLockKey(lock.Path)] = lock
	}
	cur := path.Clean(filepath.ToSlash(relSlash))
	for {
		if lock, ok := byKey[workspaceLockKey(cur)]; ok {
			return lockReasonOrDefault(lock), true
		}
		if cur == "." || cur == "/" || cur == "" {
			break
		}
		parent := path.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return "", false
}

func lockReasonOrDefault(lock WorkspaceLock) string {
	if strings.TrimSpace(lock.Reason) != "" {
		return strings.TrimSpace(lock.Reason)
	}
	return fmt.Sprintf("workspace path %q is locked", lock.Path)
}

// ListWorkspaceLocks lists all workspace locks from the default store.
func ListWorkspaceLocks() ([]WorkspaceLock, error) {
	return defaultWorkspaceLockStore.List()
}

// AddWorkspaceLock locks a path (file or directory) inside ~/.luckyagent/workspace.
func AddWorkspaceLock(path, reason, lockedBy string) (WorkspaceLock, error) {
	return defaultWorkspaceLockStore.Add(path, reason, lockedBy)
}

// RemoveWorkspaceLock unlocks a path inside ~/.luckyagent/workspace.
func RemoveWorkspaceLock(path string) error {
	return defaultWorkspaceLockStore.Remove(path)
}

// IsWorkspacePathLocked checks whether absOrRelPath or any of its ancestor
// directories inside the workspace is locked.
func IsWorkspacePathLocked(absOrRelPath string) (string, bool) {
	return defaultWorkspaceLockStore.IsLocked(absOrRelPath)
}

func hasLockedWorkspaceDescendant(absOrRelPath string) (string, bool) {
	return defaultWorkspaceLockStore.hasLockedDescendant(absOrRelPath)
}

func workspacePathLockError(path, reason string) error {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return fmt.Errorf("workspace path is locked: %s", path)
	}
	return fmt.Errorf("workspace path is locked (%s): %s", reason, path)
}

func resolveWorkspaceRootForBoundary(workspaceRaw string) string {
	clean := filepath.Clean(workspaceRaw)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		if abs, absErr := filepath.Abs(resolved); absErr == nil {
			return abs
		}
		return resolved
	}
	resolved := resolveFilesystemAncestors(clean)
	if abs, absErr := filepath.Abs(resolved); absErr == nil {
		return abs
	}
	return resolved
}

func canonicalWorkspaceTarget(rawPath string) (string, error) {
	rel, _, err := canonicalWorkspaceTargetFull(rawPath)
	return rel, err
}

func canonicalWorkspaceTargetFull(rawPath string) (string, string, error) {
	if strings.ContainsRune(rawPath, 0) {
		return "", "", fmt.Errorf("invalid workspace path: contains NUL byte")
	}
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return "", "", fmt.Errorf("workspace path is required")
	}

	workspaceRaw := filepath.Clean(sandboxWorkspaceDir())
	resolvedWorkspace := resolveWorkspaceRootForBoundary(workspaceRaw)

	expanded := expandSandboxPath(trimmed)
	clean := filepath.Clean(expanded)
	if !filepath.IsAbs(clean) {
		clean = filepath.Join(workspaceRaw, clean)
	}
	clean = filepath.Clean(clean)

	var resolvedTarget string
	if evaled, err := filepath.EvalSymlinks(clean); err == nil {
		resolvedTarget = evaled
	} else if errors.Is(err, os.ErrNotExist) {
		resolvedTarget = resolveFilesystemAncestors(clean)
	} else {
		return "", "", fmt.Errorf("resolve workspace path: %w", err)
	}
	if abs, err := filepath.Abs(resolvedTarget); err == nil {
		resolvedTarget = abs
	}

	if !pathMatchesPrefix(normalizeSandboxPath(resolvedTarget), normalizeSandboxPath(resolvedWorkspace)) {
		return "", "", fmt.Errorf("access denied: path is outside workspace (allowed: ~/.luckyagent/workspace/). Requested: %s", rawPath)
	}
	rel, err := filepath.Rel(resolvedWorkspace, resolvedTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("access denied: path is outside workspace (allowed: ~/.luckyagent/workspace/). Requested: %s", rawPath)
	}
	return filepath.ToSlash(rel), resolvedTarget, nil
}

func isWorkspaceGitInternalPath(relSlash string) bool {
	clean := path.Clean(filepath.ToSlash(strings.TrimSpace(relSlash)))
	for _, seg := range strings.Split(clean, "/") {
		if seg == ".git" || (runtime.GOOS == "windows" && strings.EqualFold(seg, ".git")) {
			return true
		}
	}
	return false
}

// ListWorkspaceEntries lists files and directories inside relDir within the
// workspace. Symlink escapes and .git internals are omitted by default, and
// limit is capped at 1000.
func ListWorkspaceEntries(relDir string, recursive bool, limit int) ([]WorkspaceEntry, bool, error) {
	if strings.TrimSpace(relDir) == "" {
		relDir = "."
	}
	if limit <= 0 {
		limit = defaultWorkspaceListLimit
	}
	if limit > maxWorkspaceListLimit {
		limit = maxWorkspaceListLimit
	}

	relRoot, absRoot, err := canonicalWorkspaceTargetFull(relDir)
	if err != nil {
		return nil, false, err
	}
	if isWorkspaceGitInternalPath(relRoot) {
		return []WorkspaceEntry{}, false, nil
	}
	resolvedWorkspace := resolveWorkspaceRootForBoundary(sandboxWorkspaceDir())

	info, err := os.Stat(absRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && relRoot == "." {
			return []WorkspaceEntry{}, false, nil
		}
		return nil, false, filesystemPathError("stat workspace directory", relDir, err)
	}
	if !info.IsDir() {
		return nil, false, fmt.Errorf("workspace path is not a directory: %s", relDir)
	}

	locks, _ := ListWorkspaceLocks()
	entries := make([]WorkspaceEntry, 0)
	truncated := false

	isConfinedSymlink := func(fullPath string) (os.FileInfo, bool) {
		evaled, evalErr := filepath.EvalSymlinks(fullPath)
		if evalErr != nil {
			return nil, false
		}
		if abs, absErr := filepath.Abs(evaled); absErr == nil {
			evaled = abs
		}
		if !pathMatchesPrefix(normalizeSandboxPath(evaled), normalizeSandboxPath(resolvedWorkspace)) {
			return nil, false
		}
		targetInfo, statErr := os.Stat(evaled)
		if statErr != nil {
			return nil, false
		}
		return targetInfo, true
	}

	buildEntry := func(name, entryRel string, isSymlink bool, entryInfo os.FileInfo) WorkspaceEntry {
		reason, locked := matchWorkspaceLock(locks, entryRel)
		size := entryInfo.Size()
		if entryInfo.IsDir() {
			size = 0
		}
		return WorkspaceEntry{
			Name:       name,
			Path:       entryRel,
			IsDir:      entryInfo.IsDir(),
			Size:       size,
			ModTime:    entryInfo.ModTime().UTC(),
			IsSymlink:  isSymlink,
			Locked:     locked,
			LockReason: reason,
		}
	}

	if !recursive {
		dirEntries, err := os.ReadDir(absRoot)
		if err != nil {
			return nil, false, filesystemPathError("read workspace directory", relDir, err)
		}
		for _, d := range dirEntries {
			name := d.Name()
			if name == ".git" {
				continue
			}
			fullPath := filepath.Join(absRoot, name)
			isSymlink := d.Type()&os.ModeSymlink != 0
			var entryInfo os.FileInfo
			if isSymlink {
				var ok bool
				entryInfo, ok = isConfinedSymlink(fullPath)
				if !ok {
					continue
				}
			} else {
				entryInfo, err = d.Info()
				if err != nil {
					continue
				}
			}
			if len(entries) >= limit {
				truncated = true
				break
			}
			entryRel := name
			if relRoot != "." {
				entryRel = path.Join(relRoot, name)
			}
			entries = append(entries, buildEntry(name, entryRel, isSymlink, entryInfo))
		}
		return entries, truncated, nil
	}

	stopWalk := errors.New("workspace list limit reached")
	err = filepath.WalkDir(absRoot, func(walkPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if walkPath == absRoot {
			return nil
		}
		name := d.Name()
		if name == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		isSymlink := d.Type()&os.ModeSymlink != 0
		var entryInfo os.FileInfo
		if isSymlink {
			var ok bool
			entryInfo, ok = isConfinedSymlink(walkPath)
			if !ok {
				return nil
			}
		} else {
			var infoErr error
			entryInfo, infoErr = d.Info()
			if infoErr != nil {
				return nil
			}
		}
		if len(entries) >= limit {
			truncated = true
			return stopWalk
		}
		rel, relErr := filepath.Rel(resolvedWorkspace, walkPath)
		if relErr != nil {
			return nil
		}
		entryRel := filepath.ToSlash(rel)
		entries = append(entries, buildEntry(name, entryRel, isSymlink, entryInfo))
		return nil
	})
	if err != nil && !errors.Is(err, stopWalk) {
		return nil, false, filesystemPathError("walk workspace directory", relDir, err)
	}
	return entries, truncated, nil
}

// ReadWorkspaceFilePreview returns a bounded UTF-8 text preview (or binary
// indicator) for a file confined inside the workspace.
func ReadWorkspaceFilePreview(relPath string, startLine, maxLines, maxBytes int) (WorkspaceFilePreview, error) {
	rel, absPath, err := canonicalWorkspaceTargetFull(relPath)
	if err != nil {
		return WorkspaceFilePreview{}, err
	}
	if startLine <= 0 {
		startLine = 1
	}
	if maxLines <= 0 {
		maxLines = maxWorkspacePreviewLines
	}
	if maxLines > maxWorkspacePreviewLines {
		maxLines = maxWorkspacePreviewLines
	}
	if maxBytes <= 0 {
		maxBytes = maxWorkspacePreviewBytes
	}
	if maxBytes > maxWorkspacePreviewBytes {
		maxBytes = maxWorkspacePreviewBytes
	}

	linfo, err := os.Lstat(absPath)
	if err != nil {
		return WorkspaceFilePreview{}, filesystemPathError("stat workspace file", relPath, err)
	}
	targetInfo := linfo
	if linfo.Mode()&os.ModeSymlink != 0 {
		// canonicalWorkspaceTargetFull already resolved symlinks inside workspace;
		// ensure the link target itself exists and is regular before opening.
		resolvedWorkspace := resolveWorkspaceRootForBoundary(sandboxWorkspaceDir())
		evaled, evalErr := filepath.EvalSymlinks(absPath)
		if evalErr != nil {
			return WorkspaceFilePreview{}, filesystemPathError("resolve workspace symlink", relPath, evalErr)
		}
		if abs, absErr := filepath.Abs(evaled); absErr == nil {
			evaled = abs
		}
		if !pathMatchesPrefix(normalizeSandboxPath(evaled), normalizeSandboxPath(resolvedWorkspace)) {
			return WorkspaceFilePreview{}, fmt.Errorf("access denied: symlink target is outside workspace: %s", relPath)
		}
		targetInfo, err = os.Stat(evaled)
		if err != nil {
			return WorkspaceFilePreview{}, filesystemPathError("stat workspace file", relPath, err)
		}
	}
	if targetInfo.IsDir() {
		return WorkspaceFilePreview{}, fmt.Errorf("workspace path is a directory: %s", relPath)
	}
	if !targetInfo.Mode().IsRegular() {
		return WorkspaceFilePreview{}, fmt.Errorf("workspace path is not a regular file: %s", relPath)
	}

	file, err := os.Open(absPath)
	if err != nil {
		return WorkspaceFilePreview{}, filesystemPathError("open workspace file", relPath, err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return WorkspaceFilePreview{}, filesystemPathError("stat workspace file", relPath, err)
	}
	if info.IsDir() {
		return WorkspaceFilePreview{}, fmt.Errorf("workspace path is a directory: %s", relPath)
	}
	if !info.Mode().IsRegular() {
		return WorkspaceFilePreview{}, fmt.Errorf("workspace path is not a regular file: %s", relPath)
	}

	lockReason, locked := IsWorkspacePathLocked(rel)
	preview := WorkspaceFilePreview{
		Path:       rel,
		Size:       info.Size(),
		StartLine:  startLine,
		EndLine:    startLine - 1,
		Locked:     locked,
		LockReason: lockReason,
	}

	binary, err := sniffWorkspaceFileBinary(file, info.Size())
	if err != nil {
		return WorkspaceFilePreview{}, err
	}
	if binary {
		preview.Binary = true
		return preview, nil
	}

	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return WorkspaceFilePreview{}, fmt.Errorf("seek workspace file: %w", err)
	}

	hasher := sha256.New()
	reader := bufio.NewReader(io.TeeReader(file, hasher))
	var out strings.Builder
	lineNo := 0
	linesShown := 0
	truncated := false
	stoppedEarly := false

	for {
		line, readErr := reader.ReadString('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return WorkspaceFilePreview{}, fmt.Errorf("read workspace file: %w", readErr)
		}
		if line == "" && errors.Is(readErr, io.EOF) {
			break
		}
		lineNo++
		if lineNo >= startLine {
			if linesShown >= maxLines || out.Len() >= maxBytes {
				truncated = true
				stoppedEarly = true
				break
			}
			remain := maxBytes - out.Len()
			if len(line) > remain {
				part := truncateValidUTF8(line, remain)
				out.WriteString(part)
				linesShown++
				preview.EndLine = lineNo
				truncated = true
				stoppedEarly = true
				break
			}
			out.WriteString(line)
			linesShown++
			preview.EndLine = lineNo
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
	}

	if !stoppedEarly {
		preview.TotalLines = lineNo
		preview.SHA256 = fmt.Sprintf("%x", hasher.Sum(nil))
	}
	if info.Size() == 0 {
		preview.EndLine = 0
		preview.TotalLines = 0
	}
	preview.Content = out.String()
	preview.Truncated = truncated
	return preview, nil
}

func sniffWorkspaceFileBinary(file *os.File, fileSize int64) (bool, error) {
	buf := make([]byte, binarySniffBytes)
	n, err := file.Read(buf)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("read workspace file header: %w", err)
	}
	buf = buf[:n]
	if len(buf) == 0 {
		return false, nil
	}
	if bytes.IndexByte(buf, 0) >= 0 {
		return true, nil
	}
	// If the sniff buffer stopped mid-rune on a larger file, trim incomplete trailing bytes.
	if int64(n) < fileSize {
		for trim := 0; trim < 3 && len(buf) > 0; trim++ {
			r, size := utf8.DecodeLastRune(buf)
			if r != utf8.RuneError || size != 1 {
				break
			}
			buf = buf[:len(buf)-1]
		}
	}
	return !utf8.Valid(buf), nil
}

func truncateValidUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	if cut == 0 {
		return ""
	}
	return s[:cut]
}
