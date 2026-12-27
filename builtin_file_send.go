package tool

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const deliverablesIndexFileName = ".index.json"

var deliverablesMu sync.Mutex

// DeliverableEntry describes a staged deliverable inside workspace/deliverables.
type DeliverableEntry struct {
	ID        string    `json:"id"`
	FileName  string    `json:"file_name"`
	MimeType  string    `json:"mime_type"`
	FileSize  int64     `json:"file_size"`
	FilePath  string    `json:"file_path"`
	FileURL   string    `json:"file_url"`
	CreatedAt time.Time `json:"created_at"`
	SHA256    string    `json:"sha256,omitempty"`
}

type deliverablesIndexFile struct {
	Version int                `json:"version"`
	Entries []DeliverableEntry `json:"entries"`
}

// DeliverablesDir returns the directory where staged deliverables are stored.
func DeliverablesDir() string {
	return filepath.Join(filepath.Clean(sandboxWorkspaceDir()), "deliverables")
}

// FileSendTool copies an existing sandbox file into workspace/deliverables and
// returns the attachment JSON the websocket already parses.
func FileSendTool() *Tool {
	return &Tool{
		Name:         "file_send",
		Description:  "给用户看的文件必须调用 file_send。不要在回复里写 MEDIA: 行，不要只把路径贴在正文里。先 file_write / 生成文件，再 file_send。",
		Category:     CatBuiltin,
		Source:       "builtin",
		Permission:   PermApprove,
		ShellAware:   true,
		ParallelSafe: false,
		Parameters: map[string]Param{
			"path": {Type: "string", Description: "Existing regular file to deliver. Must stay inside the sandbox.", Required: true},
			"name": {Type: "string", Description: "Optional display name shown to the user. The stored file uses a unique name.", Required: false},
		},
		Handler: handleFileSend,
	}
}

type fileSendResult struct {
	FileName      string `json:"file_name"`
	MimeType      string `json:"mime_type"`
	FileSize      int64  `json:"file_size"`
	FilePath      string `json:"file_path"`
	FileURL       string `json:"file_url"`
	DeliverableID string `json:"deliverable_id,omitempty"`
	CreatedAt     string `json:"created_at,omitempty"`
}

func handleFileSend(args map[string]any) (string, error) {
	src, err := resolvePathArg(args, "path")
	if err != nil {
		return "", err
	}
	displayName := strings.TrimSpace(stringArg(args["name"]))
	entry, err := StageDeliverable(src, displayName)
	if err != nil {
		return "", err
	}
	payload := fileSendResult{
		FileName:      entry.FileName,
		MimeType:      entry.MimeType,
		FileSize:      entry.FileSize,
		FilePath:      entry.FilePath,
		FileURL:       entry.FileURL,
		DeliverableID: entry.ID,
		CreatedAt:     entry.CreatedAt.UTC().Format(time.RFC3339),
	}
	out, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("encode file_send result: %w", err)
	}
	return string(out), nil
}

// StageDeliverable validates srcPath inside the workspace, copies it exclusively
// into DeliverablesDir(), records metadata, and returns the staged entry.
func StageDeliverable(srcPath, displayName string) (DeliverableEntry, error) {
	trimmed := strings.TrimSpace(srcPath)
	if trimmed == "" {
		return DeliverableEntry{}, fmt.Errorf("path is required")
	}
	workspace := filepath.Clean(sandboxWorkspaceDir())
	src := filepath.Clean(expandSandboxPath(trimmed))
	if !filepath.IsAbs(src) {
		src = filepath.Join(workspace, src)
	}
	src = filepath.Clean(src)

	info, err := os.Lstat(src)
	if err != nil {
		return DeliverableEntry{}, fmt.Errorf("stat file: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return DeliverableEntry{}, fmt.Errorf("symlink is not allowed: %s", src)
	}
	if info.IsDir() {
		return DeliverableEntry{}, fmt.Errorf("path is a directory: %s", src)
	}
	if !info.Mode().IsRegular() {
		return DeliverableEntry{}, fmt.Errorf("path is not a regular file: %s", src)
	}
	resolved, err := filepath.EvalSymlinks(src)
	if err != nil {
		return DeliverableEntry{}, fmt.Errorf("resolve file: %w", err)
	}
	if err := validatePath(resolved); err != nil {
		return DeliverableEntry{}, err
	}
	resolvedWorkspace := resolveWorkspaceRootForBoundary(workspace)
	if !pathMatchesPrefix(normalizeSandboxPath(resolved), normalizeSandboxPath(resolvedWorkspace)) {
		return DeliverableEntry{}, fmt.Errorf("access denied: path is outside workspace (allowed: ~/.luckyagent/workspace/). Requested: %s", srcPath)
	}
	if info.Size() > maxFileSendBytes {
		return DeliverableEntry{}, fmt.Errorf("file is too large (%d bytes, max %d)", info.Size(), maxFileSendBytes)
	}

	cleanName := strings.TrimSpace(displayName)
	if cleanName == "" {
		cleanName = filepath.Base(resolved)
	}
	cleanName = filepath.Base(cleanName)
	if cleanName == "" || cleanName == "." || cleanName == ".." || cleanName == string(filepath.Separator) {
		return DeliverableEntry{}, fmt.Errorf("name is invalid")
	}

	_, resolvedDir, err := resolveConfinedDeliverablesDir(true)
	if err != nil {
		return DeliverableEntry{}, err
	}
	ext := filepath.Ext(cleanName)
	id, storedName, err := uniqueDeliverableName(resolvedDir, ext)
	if err != nil {
		return DeliverableEntry{}, err
	}
	dest := filepath.Join(resolvedDir, storedName)
	if _, err := os.Lstat(dest); err == nil {
		return DeliverableEntry{}, fmt.Errorf("destination already exists: %s", dest)
	} else if !errors.Is(err, os.ErrNotExist) {
		return DeliverableEntry{}, fmt.Errorf("stat destination: %w", err)
	}
	written, sumHex, err := copyFileExclusiveAndHash(resolved, dest, 0o600)
	if err != nil {
		return DeliverableEntry{}, err
	}
	if written > maxFileSendBytes {
		_ = os.Remove(dest)
		return DeliverableEntry{}, fmt.Errorf("file is too large (%d bytes, max %d)", written, maxFileSendBytes)
	}

	mimeType := mime.TypeByExtension(ext)
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	rel := "workspace/deliverables/" + storedName
	entry := DeliverableEntry{
		ID:        id,
		FileName:  cleanName,
		MimeType:  mimeType,
		FileSize:  written,
		FilePath:  dest,
		FileURL:   "/api/v1/artifacts?path=" + url.QueryEscape(rel),
		CreatedAt: time.Now().UTC(),
		SHA256:    sumHex,
	}

	deliverablesMu.Lock()
	_ = upsertDeliverableIndexLocked(resolvedDir, entry)
	deliverablesMu.Unlock()

	return entry, nil
}

// ListDeliverables returns staged deliverables inside DeliverablesDir(), sorted
// newest first.
func ListDeliverables(limit int) ([]DeliverableEntry, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}

	destDir, resolvedDir, err := resolveConfinedDeliverablesDir(false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []DeliverableEntry{}, nil
		}
		return nil, filesystemPathError("stat deliverables", destDir, err)
	}

	deliverablesMu.Lock()
	indexed := loadDeliverableIndexLocked(resolvedDir)
	deliverablesMu.Unlock()

	byStored := make(map[string]DeliverableEntry, len(indexed))
	for _, entry := range indexed {
		byStored[filepath.Base(entry.FilePath)] = entry
	}

	dirEntries, err := os.ReadDir(resolvedDir)
	if err != nil {
		return nil, fmt.Errorf("read deliverables: %w", err)
	}

	results := make([]DeliverableEntry, 0, len(dirEntries))
	for _, d := range dirEntries {
		name := d.Name()
		if strings.HasPrefix(name, ".") || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			continue
		}
		candidate := filepath.Join(resolvedDir, name)
		confined, entryInfo, err := confineDeliverablePath(candidate, resolvedDir)
		if err != nil {
			continue
		}
		results = append(results, deliverableEntryFromDisk(name, entryInfo, confined, byStored))
	}

	sort.Slice(results, func(i, j int) bool {
		if !results[i].CreatedAt.Equal(results[j].CreatedAt) {
			return results[i].CreatedAt.After(results[j].CreatedAt)
		}
		return results[i].ID < results[j].ID
	})
	if len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}

// ResolveDeliverablePath locates a staged deliverable by ID, stored filename, or
// display filename and verifies it stays confined inside DeliverablesDir().
func ResolveDeliverablePath(nameOrID string) (string, DeliverableEntry, error) {
	key := strings.TrimSpace(nameOrID)
	if key == "" || strings.ContainsRune(key, 0) {
		return "", DeliverableEntry{}, fmt.Errorf("deliverable identifier is required")
	}
	if key == "." || key == ".." || strings.ContainsAny(key, `/\`) {
		return "", DeliverableEntry{}, fmt.Errorf("invalid deliverable identifier: %s", nameOrID)
	}

	destDir, resolvedDir, err := resolveConfinedDeliverablesDir(false)
	if err != nil {
		return "", DeliverableEntry{}, filesystemPathError("resolve deliverables dir", destDir, err)
	}

	deliverablesMu.Lock()
	indexed := loadDeliverableIndexLocked(resolvedDir)
	deliverablesMu.Unlock()

	byStored := make(map[string]DeliverableEntry, len(indexed))
	for _, entry := range indexed {
		byStored[filepath.Base(entry.FilePath)] = entry
	}

	// 1. Direct lookup by sanitized stored filename inside DeliverablesDir() (uncapped).
	if !strings.HasPrefix(key, ".") {
		candidate := filepath.Join(resolvedDir, key)
		if confined, entryInfo, cerr := confineDeliverablePath(candidate, resolvedDir); cerr == nil {
			return confined, deliverableEntryFromDisk(key, entryInfo, confined, byStored), nil
		} else if !errors.Is(cerr, os.ErrNotExist) {
			return "", DeliverableEntry{}, cerr
		}
	}

	// 2. Lookup across all indexed entries by ID, stored filename, or display name (newest first).
	sort.SliceStable(indexed, func(i, j int) bool {
		if !indexed[i].CreatedAt.Equal(indexed[j].CreatedAt) {
			return indexed[i].CreatedAt.After(indexed[j].CreatedAt)
		}
		return indexed[i].ID < indexed[j].ID
	})
	for _, entry := range indexed {
		storedName := filepath.Base(entry.FilePath)
		if strings.HasPrefix(storedName, ".") {
			continue
		}
		if entry.ID == key || storedName == key || entry.FileName == key {
			candidate := filepath.Join(resolvedDir, storedName)
			confined, entryInfo, cerr := confineDeliverablePath(candidate, resolvedDir)
			if cerr != nil {
				if errors.Is(cerr, os.ErrNotExist) {
					continue
				}
				return "", DeliverableEntry{}, cerr
			}
			entry.FilePath = confined
			entry.FileSize = entryInfo.Size()
			return confined, entry, nil
		}
	}

	// 3. Fallback scan of DeliverablesDir() for unindexed files matched by stem ID (uncapped).
	dirEntries, err := os.ReadDir(resolvedDir)
	if err != nil {
		return "", DeliverableEntry{}, fmt.Errorf("read deliverables: %w", err)
	}
	for _, d := range dirEntries {
		name := d.Name()
		if strings.HasPrefix(name, ".") || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			continue
		}
		if name != key && strings.TrimSuffix(name, filepath.Ext(name)) != key {
			continue
		}
		candidate := filepath.Join(resolvedDir, name)
		confined, entryInfo, cerr := confineDeliverablePath(candidate, resolvedDir)
		if cerr != nil {
			continue
		}
		return confined, deliverableEntryFromDisk(name, entryInfo, confined, byStored), nil
	}

	return "", DeliverableEntry{}, fmt.Errorf("not_found: deliverable %q not found", nameOrID)
}

func resolveConfinedDeliverablesDir(create bool) (string, string, error) {
	workspace := filepath.Clean(sandboxWorkspaceDir())
	resolvedWorkspace := resolveWorkspaceRootForBoundary(workspace)
	destDir := DeliverablesDir()

	linfo, err := os.Lstat(destDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) || !create {
			return destDir, "", err
		}
		if mkErr := os.MkdirAll(destDir, 0o700); mkErr != nil {
			return destDir, "", fmt.Errorf("create deliverables: %w", mkErr)
		}
		linfo, err = os.Lstat(destDir)
		if err != nil {
			return destDir, "", fmt.Errorf("stat deliverables: %w", err)
		}
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return destDir, "", fmt.Errorf("access denied: deliverables directory must not be a symlink: %s", destDir)
	}
	if !linfo.IsDir() {
		return destDir, "", fmt.Errorf("deliverables path is not a directory: %s", destDir)
	}

	resolvedDir, err := filepath.EvalSymlinks(destDir)
	if err != nil {
		return destDir, "", fmt.Errorf("resolve deliverables dir: %w", err)
	}
	if abs, absErr := filepath.Abs(resolvedDir); absErr == nil {
		resolvedDir = abs
	}
	normWorkspace := normalizeSandboxPath(resolvedWorkspace)
	normDir := normalizeSandboxPath(resolvedDir)
	if normDir == normWorkspace || !pathMatchesPrefix(normDir, normWorkspace) {
		return destDir, "", fmt.Errorf("access denied: deliverables directory escapes workspace: %s", destDir)
	}
	return destDir, resolvedDir, nil
}

func deliverableEntryFromDisk(name string, entryInfo os.FileInfo, confined string, byStored map[string]DeliverableEntry) DeliverableEntry {
	if entry, ok := byStored[name]; ok {
		entry.FilePath = confined
		entry.FileSize = entryInfo.Size()
		return entry
	}
	ext := filepath.Ext(name)
	mimeType := mime.TypeByExtension(ext)
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	rel := "workspace/deliverables/" + name
	return DeliverableEntry{
		ID:        strings.TrimSuffix(name, ext),
		FileName:  name,
		MimeType:  mimeType,
		FileSize:  entryInfo.Size(),
		FilePath:  confined,
		FileURL:   "/api/v1/artifacts?path=" + url.QueryEscape(rel),
		CreatedAt: entryInfo.ModTime().UTC(),
	}
}

func confineDeliverablePath(candidate, resolvedDir string) (string, os.FileInfo, error) {
	linfo, err := os.Lstat(candidate)
	if err != nil {
		return "", nil, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return "", nil, fmt.Errorf("access denied: symlink deliverable is not allowed: %s", candidate)
	}
	if !linfo.Mode().IsRegular() {
		return "", nil, fmt.Errorf("deliverable is not a regular file: %s", candidate)
	}
	resolvedFile, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", nil, err
	}
	if abs, absErr := filepath.Abs(resolvedFile); absErr == nil {
		resolvedFile = abs
	}
	normDir := normalizeSandboxPath(resolvedDir)
	normFile := normalizeSandboxPath(resolvedFile)
	if normFile == normDir || !pathMatchesPrefix(normFile, normDir) {
		return "", nil, fmt.Errorf("access denied: deliverable escapes deliverables directory: %s", candidate)
	}
	return resolvedFile, linfo, nil
}

func loadDeliverableIndexLocked(destDir string) []DeliverableEntry {
	data, err := os.ReadFile(filepath.Join(destDir, deliverablesIndexFileName))
	if err != nil {
		return nil
	}
	var idx deliverablesIndexFile
	if err := json.Unmarshal(data, &idx); err != nil {
		return nil
	}
	return idx.Entries
}

func upsertDeliverableIndexLocked(destDir string, entry DeliverableEntry) error {
	entries := loadDeliverableIndexLocked(destDir)
	entries = append(entries, entry)
	payload := deliverablesIndexFile{
		Version: 1,
		Entries: entries,
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(destDir, deliverablesIndexFileName), data, 0o600)
}

func uniqueDeliverableName(dir, ext string) (string, string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", "", fmt.Errorf("name deliverable: %w", err)
	}
	id := hex.EncodeToString(buf[:])
	name := id + ext
	if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
		return "", "", fmt.Errorf("destination already exists")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", "", fmt.Errorf("stat destination: %w", err)
	}
	return id, name, nil
}

func copyFileExclusiveAndHash(src, dest string, mode os.FileMode) (int64, string, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, "", fmt.Errorf("open file: %w", err)
	}
	defer in.Close()
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return 0, "", fmt.Errorf("create deliverable: %w", err)
	}
	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(out, hasher), in)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(dest)
		return 0, "", fmt.Errorf("copy file: %w", copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(dest)
		return 0, "", fmt.Errorf("close deliverable: %w", closeErr)
	}
	return written, hex.EncodeToString(hasher.Sum(nil)), nil
}
