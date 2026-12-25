package toolbin

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func buildTestZip(t *testing.T, entries map[string]string, symlinkName string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if symlinkName != "" {
		hdr := &zip.FileHeader{Name: symlinkName, Method: zip.Deflate}
		hdr.SetMode(os.ModeSymlink | 0o777)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("zip create symlink: %v", err)
		}
		if _, err := w.Write([]byte("/etc/passwd")); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func buildTestTarGz(t *testing.T, entries map[string]string, symlinkName string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for name, content := range entries {
		hdr := &tar.Header{
			Name:     name,
			Mode:     0o755,
			Size:     int64(len(content)),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if symlinkName != "" {
		if err := tw.WriteHeader(&tar.Header{
			Name:     symlinkName,
			Typeflag: tar.TypeSymlink,
			Linkname: "/etc/passwd",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sha256HexBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func testPlatformKey() string {
	return runtime.GOOS + "/" + runtime.GOARCH
}

func TestDefaultCatalogAndManagedBinDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	if got, want := ManagedBinDir(), filepath.Join(home, ".luckyagent", "bin"); got != want {
		t.Fatalf("ManagedBinDir = %q, want %q", got, want)
	}
	catalog := DefaultCatalog()
	for _, name := range []string{"ripgrep", "ffmpeg-static", "uv"} {
		entry, ok := catalog[name]
		if !ok {
			t.Fatalf("missing allowlisted catalog entry %q", name)
		}
		for plat, target := range entry.Targets {
			if !strings.HasPrefix(target.URL, "https://") {
				t.Fatalf("%s (%s) URL must be https: %q", name, plat, target.URL)
			}
			if _, err := normalizeSHA256Hex(target.SHA256); err != nil {
				t.Fatalf("%s (%s) SHA256 invalid: %v", name, plat, err)
			}
			switch target.ArchiveFormat {
			case FormatTarGz:
				if !strings.HasSuffix(target.URL, ".tar.gz") {
					t.Fatalf("%s (%s) FormatTarGz mismatches URL %q", name, plat, target.URL)
				}
			case FormatZip:
				if !strings.HasSuffix(target.URL, ".zip") {
					t.Fatalf("%s (%s) FormatZip mismatches URL %q", name, plat, target.URL)
				}
			case FormatRaw:
				if strings.HasSuffix(target.URL, ".tar.gz") || strings.HasSuffix(target.URL, ".tar.xz") || strings.HasSuffix(target.URL, ".zip") {
					t.Fatalf("%s (%s) FormatRaw points to archive URL %q", name, plat, target.URL)
				}
			default:
				t.Fatalf("%s (%s) unknown ArchiveFormat %q", name, plat, target.ArchiveFormat)
			}
		}
	}
}

func TestManagerInstallVerifyCleanAndInventory(t *testing.T) {
	binDir := filepath.Join(t.TempDir(), "bin")
	binName := "rg"
	if runtime.GOOS == "windows" {
		binName = "rg.exe"
	}
	zipBytes := buildTestZip(t, map[string]string{
		"ripgrep-14.1.1/" + binName: "#!/bin/sh\necho rg\n",
	}, "")
	zipHash := sha256HexBytes(zipBytes)

	tarBytes := buildTestTarGz(t, map[string]string{
		"uv-dist/uv": "uv-binary-bytes",
	}, "")
	tarHash := sha256HexBytes(tarBytes)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rg.zip":
			_, _ = w.Write(zipBytes)
		case "/uv.tar.gz":
			_, _ = w.Write(tarBytes)
		case "/downgrade":
			http.Redirect(w, r, "http://127.0.0.1:9999/evil.zip", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	catalog := map[string]CatalogEntry{
		"ripgrep": {
			Name:       "ripgrep",
			Version:    "14.1.1",
			BinaryName: "rg",
			Targets: map[string]Target{
				testPlatformKey(): {
					URL:           srv.URL + "/rg.zip",
					SHA256:        zipHash,
					ArchiveFormat: FormatZip,
					ArchiveMember: binName,
					BinaryName:    binName,
				},
			},
		},
		"uv": {
			Name:       "uv",
			Version:    "0.6.6",
			BinaryName: "uv",
			Targets: map[string]Target{
				testPlatformKey(): {
					URL:           srv.URL + "/uv.tar.gz",
					SHA256:        tarHash,
					ArchiveFormat: FormatTarGz,
					ArchiveMember: "uv",
					BinaryName:    "uv",
				},
			},
		},
	}

	mgr := newManagerWithOptions(binDir, catalog, srv.Client())

	// Allowlist rejection.
	if _, err := mgr.Install(context.Background(), "not-allowed"); err == nil || !strings.Contains(err.Error(), "allowlist") {
		t.Fatalf("expected allowlist error, got %v", err)
	}
	if err := mgr.Clean("not-allowed"); err == nil || !strings.Contains(err.Error(), "allowlist") {
		t.Fatalf("expected clean allowlist error, got %v", err)
	}

	// Initial inventory shows uninstalled.
	inv, err := mgr.Inventory()
	if err != nil || len(inv) != 2 || inv[0].Installed || inv[1].Installed {
		t.Fatalf("unexpected initial inventory: %+v err=%v", inv, err)
	}

	// Install ripgrep from zip.
	status, err := mgr.Install(context.Background(), "ripgrep")
	if err != nil {
		t.Fatalf("Install ripgrep: %v", err)
	}
	if !status.Installed || status.Path == "" {
		t.Fatalf("expected installed status, got %+v", status)
	}
	data, err := os.ReadFile(status.Path)
	if err != nil || string(data) != "#!/bin/sh\necho rg\n" {
		t.Fatalf("installed binary content mismatch: %q err=%v", string(data), err)
	}

	// Install uv from tar.gz.
	uvStatus, err := mgr.Install(context.Background(), "uv")
	if err != nil {
		t.Fatalf("Install uv: %v", err)
	}
	if !uvStatus.Installed {
		t.Fatalf("expected uv installed, got %+v", uvStatus)
	}

	// Clean removes binary and leftover .part files inside binDir.
	partFile := filepath.Join(binDir, "."+binName+".stale.part")
	if err := os.WriteFile(partFile, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Clean("ripgrep"); err != nil {
		t.Fatalf("Clean ripgrep: %v", err)
	}
	if _, err := os.Stat(status.Path); !os.IsNotExist(err) {
		t.Fatalf("expected binary removed after Clean, got %v", err)
	}
	if _, err := os.Stat(partFile); !os.IsNotExist(err) {
		t.Fatalf("expected .part file removed after Clean, got %v", err)
	}
}

func TestManagerRejectsBadSHA256ZipSlipSymlinksAndHTTP(t *testing.T) {
	binDir := filepath.Join(t.TempDir(), "bin")

	zipSlipBytes := buildTestZip(t, map[string]string{
		"../../evil.sh": "bad",
		"rg":            "good",
	}, "")
	zipSymlinkBytes := buildTestZip(t, map[string]string{
		"rg": "good",
	}, "badlink")
	tarSlipBytes := buildTestTarGz(t, map[string]string{
		"../evil": "bad",
		"rg":      "good",
	}, "")
	tarSymlinkBytes := buildTestTarGz(t, map[string]string{
		"rg": "good",
	}, "badlink")

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/zipslip.zip":
			_, _ = w.Write(zipSlipBytes)
		case "/zipsymlink.zip":
			_, _ = w.Write(zipSymlinkBytes)
		case "/tarslip.tar.gz":
			_, _ = w.Write(tarSlipBytes)
		case "/tarsymlink.tar.gz":
			_, _ = w.Write(tarSymlinkBytes)
		case "/downgrade":
			http.Redirect(w, r, "http://127.0.0.1:1/evil.zip", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	catalog := map[string]CatalogEntry{
		"bad-sha": {
			Name:       "bad-sha",
			BinaryName: "rg",
			Targets: map[string]Target{
				testPlatformKey(): {
					URL:           srv.URL + "/zipslip.zip",
					SHA256:        strings.Repeat("0", 64),
					ArchiveFormat: FormatZip,
					ArchiveMember: "rg",
					BinaryName:    "rg",
				},
			},
		},
		"zip-slip": {
			Name:       "zip-slip",
			BinaryName: "rg",
			Targets: map[string]Target{
				testPlatformKey(): {
					URL:           srv.URL + "/zipslip.zip",
					SHA256:        sha256HexBytes(zipSlipBytes),
					ArchiveFormat: FormatZip,
					ArchiveMember: "rg",
					BinaryName:    "rg",
				},
			},
		},
		"zip-symlink": {
			Name:       "zip-symlink",
			BinaryName: "rg",
			Targets: map[string]Target{
				testPlatformKey(): {
					URL:           srv.URL + "/zipsymlink.zip",
					SHA256:        sha256HexBytes(zipSymlinkBytes),
					ArchiveFormat: FormatZip,
					ArchiveMember: "rg",
					BinaryName:    "rg",
				},
			},
		},
		"tar-slip": {
			Name:       "tar-slip",
			BinaryName: "rg",
			Targets: map[string]Target{
				testPlatformKey(): {
					URL:           srv.URL + "/tarslip.tar.gz",
					SHA256:        sha256HexBytes(tarSlipBytes),
					ArchiveFormat: FormatTarGz,
					ArchiveMember: "rg",
					BinaryName:    "rg",
				},
			},
		},
		"tar-symlink": {
			Name:       "tar-symlink",
			BinaryName: "rg",
			Targets: map[string]Target{
				testPlatformKey(): {
					URL:           srv.URL + "/tarsymlink.tar.gz",
					SHA256:        sha256HexBytes(tarSymlinkBytes),
					ArchiveFormat: FormatTarGz,
					ArchiveMember: "rg",
					BinaryName:    "rg",
				},
			},
		},
		"http-url": {
			Name:       "http-url",
			BinaryName: "rg",
			Targets: map[string]Target{
				testPlatformKey(): {
					URL:           "http://example.com/rg.zip",
					SHA256:        strings.Repeat("a", 64),
					ArchiveFormat: FormatZip,
					ArchiveMember: "rg",
					BinaryName:    "rg",
				},
			},
		},
		"http-redirect": {
			Name:       "http-redirect",
			BinaryName: "rg",
			Targets: map[string]Target{
				testPlatformKey(): {
					URL:           srv.URL + "/downgrade",
					SHA256:        strings.Repeat("a", 64),
					ArchiveFormat: FormatZip,
					ArchiveMember: "rg",
					BinaryName:    "rg",
				},
			},
		},
	}

	mgr := newManagerWithOptions(binDir, catalog, srv.Client())

	cases := []struct {
		name string
		want string
	}{
		{"bad-sha", "sha256 mismatch"},
		{"zip-slip", "path traversal"},
		{"zip-symlink", "symlink"},
		{"tar-slip", "path traversal"},
		{"tar-symlink", "symlink"},
		{"http-url", "https"},
		{"http-redirect", "redirect"},
	}
	for _, tc := range cases {
		_, err := mgr.Install(context.Background(), tc.name)
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), tc.want) {
			t.Fatalf("%s: expected error containing %q, got %v", tc.name, tc.want, err)
		}
	}

	if _, err := os.Stat(filepath.Join(binDir, "rg")); !os.IsNotExist(err) {
		t.Fatalf("expected no binary installed on failures, got %v", err)
	}
}

func TestManagerAllowsDotSlashDirectoryEntries(t *testing.T) {
	binDir := filepath.Join(t.TempDir(), "bin")

	// Build a tar.gz containing a "./" root directory entry and "./uv" file entry.
	var tarBuf bytes.Buffer
	gw := gzip.NewWriter(&tarBuf)
	tw := tar.NewWriter(gw)
	if err := tw.WriteHeader(&tar.Header{
		Name:     "./",
		Mode:     0o755,
		Typeflag: tar.TypeDir,
	}); err != nil {
		t.Fatal(err)
	}
	uvContent := []byte("uv-dotslash-tar")
	if err := tw.WriteHeader(&tar.Header{
		Name:     "./uv",
		Mode:     0o755,
		Size:     int64(len(uvContent)),
		Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(uvContent); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	tarBytes := tarBuf.Bytes()

	// Build a zip containing a "./" directory entry and "./rg" file entry.
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	dirHdr := &zip.FileHeader{Name: "./", Method: zip.Store}
	dirHdr.SetMode(os.ModeDir | 0o755)
	if _, err := zw.CreateHeader(dirHdr); err != nil {
		t.Fatal(err)
	}
	w, err := zw.Create("./rg")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("rg-dotslash-zip")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	zipBytes := zipBuf.Bytes()

	// Regular file entry named "./" must still be rejected.
	if _, err := validateArchiveEntryPath("./", false); err == nil {
		t.Fatal("expected regular file named './' to be rejected")
	}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/uv.tar.gz":
			_, _ = w.Write(tarBytes)
		case "/rg.zip":
			_, _ = w.Write(zipBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	catalog := map[string]CatalogEntry{
		"uv": {
			Name:       "uv",
			BinaryName: "uv",
			Targets: map[string]Target{
				testPlatformKey(): {
					URL:           srv.URL + "/uv.tar.gz",
					SHA256:        sha256HexBytes(tarBytes),
					ArchiveFormat: FormatTarGz,
					ArchiveMember: "uv",
					BinaryName:    "uv",
				},
			},
		},
		"ripgrep": {
			Name:       "ripgrep",
			BinaryName: "rg",
			Targets: map[string]Target{
				testPlatformKey(): {
					URL:           srv.URL + "/rg.zip",
					SHA256:        sha256HexBytes(zipBytes),
					ArchiveFormat: FormatZip,
					ArchiveMember: "rg",
					BinaryName:    "rg",
				},
			},
		},
	}

	mgr := newManagerWithOptions(binDir, catalog, srv.Client())
	uvStatus, err := mgr.Install(context.Background(), "uv")
	if err != nil {
		t.Fatalf("Install tar.gz with ./ entry: %v", err)
	}
	if got, err := os.ReadFile(uvStatus.Path); err != nil || string(got) != string(uvContent) {
		t.Fatalf("uv content = %q err=%v", string(got), err)
	}
	rgStatus, err := mgr.Install(context.Background(), "ripgrep")
	if err != nil {
		t.Fatalf("Install zip with ./ entry: %v", err)
	}
	if got, err := os.ReadFile(rgStatus.Path); err != nil || string(got) != "rg-dotslash-zip" {
		t.Fatalf("rg content = %q err=%v", string(got), err)
	}
}
