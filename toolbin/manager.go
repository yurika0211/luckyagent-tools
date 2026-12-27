// Package toolbin manages allowlisted helper binaries in ~/.luckyagent/bin.
package toolbin

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

const (
	// MaxDownloadBytes caps a single managed tool download at 150 MiB.
	MaxDownloadBytes int64 = 150 * 1024 * 1024
	maxRedirects           = 10
)

// ArchiveFormat identifies how a downloaded artifact is unpacked.
type ArchiveFormat string

const (
	FormatZip   ArchiveFormat = "zip"
	FormatTarGz ArchiveFormat = "tar.gz"
	FormatRaw   ArchiveFormat = "raw"
)

// Target describes one OS/architecture artifact in the compiled allowlist.
type Target struct {
	URL           string        `json:"url"`
	SHA256        string        `json:"sha256,omitempty"`
	ArchiveFormat ArchiveFormat `json:"archive_format"`
	ArchiveMember string        `json:"archive_member,omitempty"`
	BinaryName    string        `json:"binary_name"`
}

// CatalogEntry describes a compiled-allowlist tool binary.
type CatalogEntry struct {
	Name        string            `json:"name"`
	DisplayName string            `json:"display_name"`
	Description string            `json:"description"`
	Version     string            `json:"version"`
	BinaryName  string            `json:"binary_name"`
	Targets     map[string]Target `json:"targets"`
}

// ManagedToolStatus reports catalog metadata and local installation state.
type ManagedToolStatus struct {
	Name         string     `json:"name"`
	DisplayName  string     `json:"display_name"`
	Description  string     `json:"description"`
	Version      string     `json:"version"`
	BinaryName   string     `json:"binary_name"`
	Installed    bool       `json:"installed"`
	Supported    bool       `json:"supported"`
	SHA256Pinned bool       `json:"sha256_pinned"`
	Path         string     `json:"path,omitempty"`
	URL          string     `json:"url,omitempty"`
	Size         int64      `json:"size,omitempty"`
	ModTime      *time.Time `json:"mod_time,omitempty"`
}

// Manager manages allowlisted binaries inside a target bin directory.
type Manager struct {
	binDir     string
	catalog    map[string]CatalogEntry
	httpClient *http.Client
}

// ManagedBinDir returns ~/.luckyagent/bin.
func ManagedBinDir() string {
	return filepath.Join(homeDir(), ".luckyagent", "bin")
}

func homeDir() string {
	if home := strings.TrimSpace(os.Getenv("HOME")); home != "" {
		return home
	}
	if home := strings.TrimSpace(os.Getenv("USERPROFILE")); home != "" {
		return home
	}
	if drive := strings.TrimSpace(os.Getenv("HOMEDRIVE")); drive != "" {
		if p := strings.TrimSpace(os.Getenv("HOMEPATH")); p != "" {
			return filepath.Clean(drive + p)
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return home
	}
	return "/root"
}

// DefaultCatalog returns a defensive copy of the compiled allowlist catalog.
func DefaultCatalog() map[string]CatalogEntry {
	src := compiledCatalog()
	out := make(map[string]CatalogEntry, len(src))
	for k, v := range src {
		targets := make(map[string]Target, len(v.Targets))
		for tk, tv := range v.Targets {
			targets[tk] = tv
		}
		v.Targets = targets
		out[k] = v
	}
	return out
}

// compiledCatalog returns the compiled tool allowlist. Every target pins an
// immutable release URL, a matching ArchiveFormat, and a SHA-256 digest; Install
// fails closed if a target lacks a valid 64-hex SHA-256 digest or mismatches.
func compiledCatalog() map[string]CatalogEntry {
	return map[string]CatalogEntry{
		"ripgrep": {
			Name:        "ripgrep",
			DisplayName: "ripgrep (rg)",
			Description: "Fast recursive line-oriented search binary.",
			Version:     "14.1.1",
			BinaryName:  "rg",
			Targets: map[string]Target{
				"linux/amd64": {
					URL:           "https://github.com/BurntSushi/ripgrep/releases/download/14.1.1/ripgrep-14.1.1-x86_64-unknown-linux-musl.tar.gz",
					SHA256:        "4cf9f2741e6c465ffdb7c26f38056a59e2a2544b51f7cc128ef28337eeae4d8e",
					ArchiveFormat: FormatTarGz,
					ArchiveMember: "rg",
					BinaryName:    "rg",
				},
				"linux/arm64": {
					URL:           "https://github.com/BurntSushi/ripgrep/releases/download/14.1.1/ripgrep-14.1.1-aarch64-unknown-linux-gnu.tar.gz",
					SHA256:        "c827481c4ff4ea10c9dc7a4022c8de5db34a5737cb74484d62eb94a95841ab2f",
					ArchiveFormat: FormatTarGz,
					ArchiveMember: "rg",
					BinaryName:    "rg",
				},
				"darwin/amd64": {
					URL:           "https://github.com/BurntSushi/ripgrep/releases/download/14.1.1/ripgrep-14.1.1-x86_64-apple-darwin.tar.gz",
					SHA256:        "fc87e78f7cb3fea12d69072e7ef3b21509754717b746368fd40d88963630e2b3",
					ArchiveFormat: FormatTarGz,
					ArchiveMember: "rg",
					BinaryName:    "rg",
				},
				"darwin/arm64": {
					URL:           "https://github.com/BurntSushi/ripgrep/releases/download/14.1.1/ripgrep-14.1.1-aarch64-apple-darwin.tar.gz",
					SHA256:        "24ad76777745fbff131c8fbc466742b011f925bfa4fffa2ded6def23b5b937be",
					ArchiveFormat: FormatTarGz,
					ArchiveMember: "rg",
					BinaryName:    "rg",
				},
				"windows/amd64": {
					URL:           "https://github.com/BurntSushi/ripgrep/releases/download/14.1.1/ripgrep-14.1.1-x86_64-pc-windows-msvc.zip",
					SHA256:        "d0f534024c42afd6cb4d38907c25cd2b249b79bbe6cc1dbee8e3e37c2b6e25a1",
					ArchiveFormat: FormatZip,
					ArchiveMember: "rg.exe",
					BinaryName:    "rg.exe",
				},
			},
		},
		"ffmpeg-static": {
			Name:        "ffmpeg-static",
			DisplayName: "FFmpeg (static)",
			Description: "Static FFmpeg media processing binary.",
			Version:     "6.1.1",
			BinaryName:  "ffmpeg",
			Targets: map[string]Target{
				"linux/amd64": {
					URL:           "https://github.com/eugeneware/ffmpeg-static/releases/download/b6.1.1/ffmpeg-linux-x64",
					SHA256:        "e7e7fb30477f717e6f55f9180a70386c62677ef8a4d4d1a5d948f4098aa3eb99",
					ArchiveFormat: FormatRaw,
					BinaryName:    "ffmpeg",
				},
				"linux/arm64": {
					URL:           "https://github.com/eugeneware/ffmpeg-static/releases/download/b6.1.1/ffmpeg-linux-arm64",
					SHA256:        "6bb182d0d75d23028db82e9e4f723ca69b853d055698486e6984ddb2c06fb8ce",
					ArchiveFormat: FormatRaw,
					BinaryName:    "ffmpeg",
				},
				"darwin/amd64": {
					URL:           "https://github.com/eugeneware/ffmpeg-static/releases/download/b6.1.1/ffmpeg-darwin-x64",
					SHA256:        "ebdddc936f61e14049a2d4b549a412b8a40deeff6540e58a9f2a2da9e6b18894",
					ArchiveFormat: FormatRaw,
					BinaryName:    "ffmpeg",
				},
				"darwin/arm64": {
					URL:           "https://github.com/eugeneware/ffmpeg-static/releases/download/b6.1.1/ffmpeg-darwin-arm64",
					SHA256:        "a90e3db6a3fd35f6074b013f948b1aa45b31c6375489d39e572bea3f18336584",
					ArchiveFormat: FormatRaw,
					BinaryName:    "ffmpeg",
				},
				"windows/amd64": {
					URL:           "https://github.com/eugeneware/ffmpeg-static/releases/download/b6.1.1/ffmpeg-win32-x64",
					SHA256:        "04e1307997530f9cf2fe35cba2ca7e8875ca91da02f89d6c7243df819c94ad00",
					ArchiveFormat: FormatRaw,
					BinaryName:    "ffmpeg.exe",
				},
			},
		},
		"uv": {
			Name:        "uv",
			DisplayName: "uv",
			Description: "Fast Python package and project manager.",
			Version:     "0.6.6",
			BinaryName:  "uv",
			Targets: map[string]Target{
				"linux/amd64": {
					URL:           "https://github.com/astral-sh/uv/releases/download/0.6.6/uv-x86_64-unknown-linux-gnu.tar.gz",
					SHA256:        "4c3426c4919d9f44633ab9884827fa1ad64ad8d993516d636eb955a3835c4a8c",
					ArchiveFormat: FormatTarGz,
					ArchiveMember: "uv",
					BinaryName:    "uv",
				},
				"linux/arm64": {
					URL:           "https://github.com/astral-sh/uv/releases/download/0.6.6/uv-aarch64-unknown-linux-gnu.tar.gz",
					SHA256:        "37a543598cdb7d8fc9b74e6b1fe1fdf8b9a279c6137c7ff8396a88f69ec7a43c",
					ArchiveFormat: FormatTarGz,
					ArchiveMember: "uv",
					BinaryName:    "uv",
				},
				"darwin/amd64": {
					URL:           "https://github.com/astral-sh/uv/releases/download/0.6.6/uv-x86_64-apple-darwin.tar.gz",
					SHA256:        "c584b85e81df8d8ae8142876b80ae977e41c6bba14c57cc1061b6a87f361ad2e",
					ArchiveFormat: FormatTarGz,
					ArchiveMember: "uv",
					BinaryName:    "uv",
				},
				"darwin/arm64": {
					URL:           "https://github.com/astral-sh/uv/releases/download/0.6.6/uv-aarch64-apple-darwin.tar.gz",
					SHA256:        "d0fb047593122746c7529960f8efd5d7d10d2cb230302f71158e9765ad37727b",
					ArchiveFormat: FormatTarGz,
					ArchiveMember: "uv",
					BinaryName:    "uv",
				},
				"windows/amd64": {
					URL:           "https://github.com/astral-sh/uv/releases/download/0.6.6/uv-x86_64-pc-windows-msvc.zip",
					SHA256:        "72d7866fac1a9f5e895ec632a0b8a98ea59627cb2c3b8e68af4fec899ee4b43b",
					ArchiveFormat: FormatZip,
					ArchiveMember: "uv.exe",
					BinaryName:    "uv.exe",
				},
			},
		},
	}
}

// NewManager creates a Manager rooted at binDir using the compiled allowlist.
func NewManager(binDir string) *Manager {
	if strings.TrimSpace(binDir) == "" {
		binDir = ManagedBinDir()
	}
	return &Manager{
		binDir:  filepath.Clean(binDir),
		catalog: DefaultCatalog(),
		httpClient: &http.Client{
			Timeout: 5 * time.Minute,
		},
	}
}

// newManagerWithOptions allows tests to supply a custom catalog and TLS client.
func newManagerWithOptions(binDir string, catalog map[string]CatalogEntry, client *http.Client) *Manager {
	if strings.TrimSpace(binDir) == "" {
		binDir = ManagedBinDir()
	}
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}
	return &Manager{
		binDir:     filepath.Clean(binDir),
		catalog:    catalog,
		httpClient: client,
	}
}

// Inventory returns all allowlisted tools and whether their binaries exist in binDir.
func Inventory() ([]ManagedToolStatus, error) {
	return NewManager(ManagedBinDir()).Inventory()
}

// Install downloads, verifies, and atomically installs an allowlisted tool.
func Install(ctx context.Context, name string) (ManagedToolStatus, error) {
	return NewManager(ManagedBinDir()).Install(ctx, name)
}

// Clean removes an allowlisted tool binary and any partial temp files inside binDir.
func Clean(name string) error {
	return NewManager(ManagedBinDir()).Clean(name)
}

// Inventory returns status entries for every tool in the allowlist catalog.
func (m *Manager) Inventory() ([]ManagedToolStatus, error) {
	if m == nil {
		return nil, fmt.Errorf("toolbin manager is nil")
	}
	platformKey := runtime.GOOS + "/" + runtime.GOARCH
	names := make([]string, 0, len(m.catalog))
	for name := range m.catalog {
		names = append(names, name)
	}
	sort.Strings(names)

	resolvedBinDir, binErr := m.resolveExistingBinDir()
	statuses := make([]ManagedToolStatus, 0, len(names))
	for _, name := range names {
		entry := m.catalog[name]
		target, supported := entry.Targets[platformKey]
		binName := m.effectiveBinaryName(entry, target, supported)
		status := ManagedToolStatus{
			Name:         entry.Name,
			DisplayName:  entry.DisplayName,
			Description:  entry.Description,
			Version:      entry.Version,
			BinaryName:   binName,
			Supported:    supported,
			SHA256Pinned: strings.TrimSpace(target.SHA256) != "",
			URL:          target.URL,
		}
		if binErr == nil && binName != "" {
			if destPath, err := m.confineChildPath(resolvedBinDir, binName); err == nil {
				if linfo, lerr := os.Lstat(destPath); lerr == nil && linfo.Mode()&os.ModeSymlink == 0 && linfo.Mode().IsRegular() {
					status.Installed = true
					status.Path = destPath
					status.Size = linfo.Size()
					mod := linfo.ModTime().UTC()
					status.ModTime = &mod
				}
			}
		}
		statuses = append(statuses, status)
	}
	return statuses, nil
}

// Install downloads, verifies SHA-256, safely unpacks, and atomically installs
// an allowlisted tool binary.
func (m *Manager) Install(ctx context.Context, name string) (ManagedToolStatus, error) {
	if m == nil {
		return ManagedToolStatus{}, fmt.Errorf("toolbin manager is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	entry, ok := m.catalog[strings.TrimSpace(name)]
	if !ok {
		return ManagedToolStatus{}, fmt.Errorf("tool %q is not in the managed allowlist", name)
	}
	platformKey := runtime.GOOS + "/" + runtime.GOARCH
	target, supported := entry.Targets[platformKey]
	if !supported {
		return ManagedToolStatus{}, fmt.Errorf("tool %q has no target for platform %s", entry.Name, platformKey)
	}
	if err := validateHTTPSURL(target.URL); err != nil {
		return ManagedToolStatus{}, fmt.Errorf("invalid catalog url for %q: %w", entry.Name, err)
	}
	expectedSHA, err := normalizeSHA256Hex(target.SHA256)
	if err != nil {
		return ManagedToolStatus{}, fmt.Errorf("invalid sha256 digest for %q: %w", entry.Name, err)
	}

	binName := m.effectiveBinaryName(entry, target, true)
	if err := validateSingleFileName(binName); err != nil {
		return ManagedToolStatus{}, fmt.Errorf("invalid target binary name %q: %w", binName, err)
	}

	resolvedBinDir, err := m.ensureBinDir()
	if err != nil {
		return ManagedToolStatus{}, err
	}
	destPath, err := m.confineChildPath(resolvedBinDir, binName)
	if err != nil {
		return ManagedToolStatus{}, err
	}

	partFile, err := os.CreateTemp(resolvedBinDir, "."+binName+".*.part")
	if err != nil {
		return ManagedToolStatus{}, fmt.Errorf("create partial download file: %w", err)
	}
	partPath := partFile.Name()
	defer func() {
		_ = partFile.Close()
		_ = os.Remove(partPath)
	}()

	actualSHA, err := m.downloadToFile(ctx, target.URL, partFile)
	if err != nil {
		return ManagedToolStatus{}, err
	}
	if err := partFile.Close(); err != nil {
		return ManagedToolStatus{}, fmt.Errorf("close download file: %w", err)
	}
	if actualSHA != expectedSHA {
		return ManagedToolStatus{}, fmt.Errorf("sha256 mismatch for %s: got %s, expected %s", entry.Name, actualSHA, expectedSHA)
	}

	switch target.ArchiveFormat {
	case FormatRaw:
		if err := installRawAtomic(partPath, destPath); err != nil {
			return ManagedToolStatus{}, err
		}
	case FormatZip:
		member := target.ArchiveMember
		if member == "" {
			member = binName
		}
		if err := extractZipBinaryAtomic(partPath, member, resolvedBinDir, destPath, binName); err != nil {
			return ManagedToolStatus{}, err
		}
	case FormatTarGz:
		member := target.ArchiveMember
		if member == "" {
			member = binName
		}
		if err := extractTarGzBinaryAtomic(partPath, member, resolvedBinDir, destPath, binName); err != nil {
			return ManagedToolStatus{}, err
		}
	default:
		return ManagedToolStatus{}, fmt.Errorf("unsupported archive format %q", target.ArchiveFormat)
	}

	info, err := os.Stat(destPath)
	if err != nil {
		return ManagedToolStatus{}, fmt.Errorf("stat installed binary: %w", err)
	}
	mod := info.ModTime().UTC()
	return ManagedToolStatus{
		Name:         entry.Name,
		DisplayName:  entry.DisplayName,
		Description:  entry.Description,
		Version:      entry.Version,
		BinaryName:   binName,
		Installed:    true,
		Supported:    true,
		SHA256Pinned: true,
		Path:         destPath,
		URL:          target.URL,
		Size:         info.Size(),
		ModTime:      &mod,
	}, nil
}

// Clean removes the installed binary and any leftover .part/.tmp staging files
// for an allowlisted tool inside binDir.
func (m *Manager) Clean(name string) error {
	if m == nil {
		return fmt.Errorf("toolbin manager is nil")
	}
	entry, ok := m.catalog[strings.TrimSpace(name)]
	if !ok {
		return fmt.Errorf("tool %q is not in the managed allowlist", name)
	}
	resolvedBinDir, err := m.resolveExistingBinDir()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	platformKey := runtime.GOOS + "/" + runtime.GOARCH
	target, supported := entry.Targets[platformKey]
	binName := m.effectiveBinaryName(entry, target, supported)
	if err := validateSingleFileName(binName); err != nil {
		return err
	}

	if destPath, err := m.confineChildPath(resolvedBinDir, binName); err == nil {
		if linfo, lerr := os.Lstat(destPath); lerr == nil {
			if linfo.IsDir() {
				return fmt.Errorf("refusing to remove directory %s", destPath)
			}
			if remErr := os.Remove(destPath); remErr != nil && !errors.Is(remErr, os.ErrNotExist) {
				return fmt.Errorf("remove binary: %w", remErr)
			}
		} else if !errors.Is(lerr, os.ErrNotExist) {
			return fmt.Errorf("stat binary: %w", lerr)
		}
	}

	dirEntries, err := os.ReadDir(resolvedBinDir)
	if err != nil {
		return fmt.Errorf("read bin directory: %w", err)
	}
	for _, d := range dirEntries {
		if d.IsDir() {
			continue
		}
		fileName := d.Name()
		isToolTemp := strings.HasPrefix(fileName, "."+binName+".") && (strings.HasSuffix(fileName, ".part") || strings.Contains(fileName, ".tmp-"))
		isLegacyPart := fileName == binName+".part" || fileName == entry.Name+".part"
		if !isToolTemp && !isLegacyPart {
			continue
		}
		targetPath, cerr := m.confineChildPath(resolvedBinDir, fileName)
		if cerr != nil {
			continue
		}
		if remErr := os.Remove(targetPath); remErr != nil && !errors.Is(remErr, os.ErrNotExist) {
			return fmt.Errorf("remove partial file: %w", remErr)
		}
	}
	return nil
}

func (m *Manager) effectiveBinaryName(entry CatalogEntry, target Target, supported bool) string {
	if supported && strings.TrimSpace(target.BinaryName) != "" {
		return strings.TrimSpace(target.BinaryName)
	}
	base := strings.TrimSpace(entry.BinaryName)
	if base == "" {
		base = entry.Name
	}
	if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(base), ".exe") {
		base += ".exe"
	}
	return base
}

func (m *Manager) resolveExistingBinDir() (string, error) {
	info, err := os.Lstat(m.binDir)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("bin directory must not be a symlink: %s", m.binDir)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("bin path is not a directory: %s", m.binDir)
	}
	resolved, err := filepath.EvalSymlinks(m.binDir)
	if err != nil {
		return "", err
	}
	if abs, err := filepath.Abs(resolved); err == nil {
		return abs, nil
	}
	return resolved, nil
}

func (m *Manager) ensureBinDir() (string, error) {
	if err := os.MkdirAll(m.binDir, 0o755); err != nil {
		return "", fmt.Errorf("create managed bin dir: %w", err)
	}
	return m.resolveExistingBinDir()
}

func (m *Manager) confineChildPath(resolvedBinDir, fileName string) (string, error) {
	if err := validateSingleFileName(fileName); err != nil {
		return "", err
	}
	joined := filepath.Join(resolvedBinDir, fileName)
	if filepath.Dir(joined) != resolvedBinDir {
		return "", fmt.Errorf("path escapes bin directory: %s", fileName)
	}
	if linfo, err := os.Lstat(joined); err == nil {
		if linfo.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("symlink not allowed in bin directory: %s", fileName)
		}
	}
	return joined, nil
}

func (m *Manager) downloadToFile(ctx context.Context, rawURL string, out *os.File) (string, error) {
	baseClient := m.httpClient
	if baseClient == nil {
		baseClient = &http.Client{Timeout: 5 * time.Minute}
	}
	client := &http.Client{
		Transport: baseClient.Transport,
		Timeout:   baseClient.Timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("stopped after %d redirects", maxRedirects)
			}
			if err := validateHTTPSURL(req.URL.String()); err != nil {
				return fmt.Errorf("blocked unsafe redirect: %w", err)
			}
			if baseClient.CheckRedirect != nil {
				return baseClient.CheckRedirect(req, via)
			}
			return nil
		},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", fmt.Errorf("build download request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("download %s: %w", rawURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download %s: unexpected HTTP status %d", rawURL, resp.StatusCode)
	}
	if resp.ContentLength > MaxDownloadBytes {
		return "", fmt.Errorf("download exceeds max size (%d bytes > %d)", resp.ContentLength, MaxDownloadBytes)
	}

	hasher := sha256.New()
	limited := io.LimitReader(resp.Body, MaxDownloadBytes+1)
	written, err := io.Copy(io.MultiWriter(out, hasher), limited)
	if err != nil {
		return "", fmt.Errorf("read download stream: %w", err)
	}
	if written > MaxDownloadBytes {
		return "", fmt.Errorf("download exceeds max size (%d bytes limit)", MaxDownloadBytes)
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func validateHTTPSURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return err
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("only https URLs are permitted, got %q", u.Scheme)
	}
	if strings.TrimSpace(u.Hostname()) == "" {
		return fmt.Errorf("missing URL hostname")
	}
	return nil
}

func normalizeSHA256Hex(raw string) (string, error) {
	clean := strings.ToLower(strings.TrimSpace(raw))
	if len(clean) != 64 {
		return "", fmt.Errorf("expected 64 hex characters, got %d", len(clean))
	}
	if _, err := hex.DecodeString(clean); err != nil {
		return "", fmt.Errorf("invalid hex sha256: %w", err)
	}
	return clean, nil
}

func validateSingleFileName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, 0) || strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("invalid filename %q", name)
	}
	return nil
}

func validateArchiveEntryPath(name string, isDir bool) (string, error) {
	if strings.ContainsRune(name, 0) {
		return "", fmt.Errorf("archive entry %q contains NUL byte", name)
	}
	if strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("archive entry %q has empty path", name)
	}
	normalized := strings.ReplaceAll(name, "\\", "/")
	if path.IsAbs(normalized) {
		return "", fmt.Errorf("archive entry %q uses an absolute path", name)
	}
	if len(normalized) >= 2 && normalized[1] == ':' {
		return "", fmt.Errorf("archive entry %q uses a drive-letter path", name)
	}
	clean := path.Clean(normalized)
	if clean == "/" || (clean == "." && !isDir) {
		return "", fmt.Errorf("archive entry %q has empty path", name)
	}
	for _, seg := range strings.Split(clean, "/") {
		if seg == ".." {
			return "", fmt.Errorf("archive entry %q attempts path traversal", name)
		}
	}
	return clean, nil
}

func installRawAtomic(partPath, destPath string) error {
	tmp, err := os.CreateTemp(filepath.Dir(destPath), "."+filepath.Base(destPath)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create staging file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		_ = tmp.Close()
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	src, err := os.Open(partPath)
	if err != nil {
		return fmt.Errorf("open downloaded binary: %w", err)
	}
	defer src.Close()
	if _, err := io.Copy(tmp, io.LimitReader(src, MaxDownloadBytes)); err != nil {
		return fmt.Errorf("copy binary: %w", err)
	}
	if err := tmp.Chmod(0o755); err != nil {
		return fmt.Errorf("chmod binary: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync binary: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close binary: %w", err)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return fmt.Errorf("install binary atomically: %w", err)
	}
	cleanup = false
	return nil
}

func extractZipBinaryAtomic(archivePath, memberName, binDir, destPath, binName string) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return fmt.Errorf("open zip archive: %w", err)
	}
	defer zr.Close()

	var stagedPath string
	cleanup := true
	defer func() {
		if cleanup && stagedPath != "" {
			_ = os.Remove(stagedPath)
		}
	}()

	// Inspect every entry so any zip-slip or symlink anywhere in the archive aborts installation.
	for _, entry := range zr.File {
		mode := entry.Mode()
		if mode&os.ModeSymlink != 0 {
			return fmt.Errorf("archive entry %q is a symlink (rejected)", entry.Name)
		}
		if mode&os.ModeType != 0 && !mode.IsDir() {
			return fmt.Errorf("archive entry %q is a special file (rejected)", entry.Name)
		}
		if mode&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
			return fmt.Errorf("archive entry %q has setuid/setgid/sticky bits (rejected)", entry.Name)
		}
		isDir := entry.FileInfo().IsDir()
		cleanName, err := validateArchiveEntryPath(entry.Name, isDir)
		if err != nil {
			return err
		}
		if isDir {
			continue
		}
		if entry.UncompressedSize64 > uint64(MaxDownloadBytes) {
			return fmt.Errorf("archive entry %q exceeds max size", entry.Name)
		}
		if stagedPath == "" && matchesArchiveMember(cleanName, memberName) {
			rc, err := entry.Open()
			if err != nil {
				return fmt.Errorf("open zip member %q: %w", entry.Name, err)
			}
			stagedPath, err = writeLimitedTempExecutable(binDir, binName, rc)
			_ = rc.Close()
			if err != nil {
				return err
			}
		}
	}
	if stagedPath == "" {
		return fmt.Errorf("binary %q not found in zip archive", memberName)
	}
	if err := os.Rename(stagedPath, destPath); err != nil {
		return fmt.Errorf("install binary atomically: %w", err)
	}
	cleanup = false
	return nil
}

func extractTarGzBinaryAtomic(archivePath, memberName, binDir, destPath, binName string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("open tar.gz archive: %w", err)
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("open gzip reader: %w", err)
	}
	defer gz.Close()

	var stagedPath string
	cleanup := true
	defer func() {
		if cleanup && stagedPath != "" {
			_ = os.Remove(stagedPath)
		}
	}()

	tr := tar.NewReader(gz)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar entry: %w", err)
		}
		switch header.Typeflag {
		case tar.TypeSymlink, tar.TypeLink:
			return fmt.Errorf("archive entry %q is a symlink/hardlink (rejected)", header.Name)
		case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			return fmt.Errorf("archive entry %q is a device/FIFO (rejected)", header.Name)
		case tar.TypeDir, tar.TypeReg:
		default:
			return fmt.Errorf("archive entry %q has unsupported type %q", header.Name, header.Typeflag)
		}
		if os.FileMode(header.Mode)&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
			return fmt.Errorf("archive entry %q has setuid/setgid/sticky bits (rejected)", header.Name)
		}
		cleanName, err := validateArchiveEntryPath(header.Name, header.Typeflag == tar.TypeDir)
		if err != nil {
			return err
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		if header.Size > MaxDownloadBytes {
			return fmt.Errorf("archive entry %q exceeds max size", header.Name)
		}
		if stagedPath == "" && matchesArchiveMember(cleanName, memberName) {
			stagedPath, err = writeLimitedTempExecutable(binDir, binName, tr)
			if err != nil {
				return err
			}
		}
	}
	if stagedPath == "" {
		return fmt.Errorf("binary %q not found in tar.gz archive", memberName)
	}
	if err := os.Rename(stagedPath, destPath); err != nil {
		return fmt.Errorf("install binary atomically: %w", err)
	}
	cleanup = false
	return nil
}

func matchesArchiveMember(cleanName, memberName string) bool {
	if cleanName == memberName {
		return true
	}
	return path.Base(cleanName) == path.Base(memberName)
}

func writeLimitedTempExecutable(binDir, binName string, r io.Reader) (string, error) {
	tmp, err := os.CreateTemp(binDir, "."+binName+".tmp-*")
	if err != nil {
		return "", fmt.Errorf("create staging executable: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		_ = tmp.Close()
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	written, err := io.Copy(tmp, io.LimitReader(r, MaxDownloadBytes+1))
	if err != nil {
		return "", fmt.Errorf("extract binary: %w", err)
	}
	if written > MaxDownloadBytes {
		return "", fmt.Errorf("extracted binary exceeds max size (%d bytes)", MaxDownloadBytes)
	}
	if err := tmp.Chmod(0o755); err != nil {
		return "", fmt.Errorf("chmod binary: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return "", fmt.Errorf("sync binary: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close binary: %w", err)
	}
	cleanup = false
	return tmpPath, nil
}
