package tool

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-tools/multimodal"
	"github.com/yurika0211/luckyagent-tools/sandbox"
)

func localReadFixture(t *testing.T, dir, name, kind string) string {
	t.Helper()
	var b bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	var err error
	switch kind {
	case "png":
		err = png.Encode(&b, img)
	case "jpg":
		err = jpeg.Encode(&b, img, nil)
	default:
		b.WriteString(kind)
	}
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, b.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func localReadGateway(t *testing.T) (*Gateway, *ShellContext, ExecutionContext) {
	t.Helper()
	r := NewRegistry()
	RegisterRuntimeBuiltinTools(r)
	return NewGateway(r), &ShellContext{Cwd: t.TempDir()}, ExecutionContext{Context: context.Background(), Sandbox: authorizedDevSnapshot(t), SessionID: "synthetic"}
}

func TestLocalReadSessionImage(t *testing.T) {
	g, sc, exec := localReadGateway(t)
	p := localReadFixture(t, sc.Cwd, "session-only.jpg", "jpg")
	out, err := g.ExecuteWithShellExecutionContext("document_read", map[string]any{"path": "session-only.jpg"}, "", sc, exec)
	if err == nil || out == nil || out.Success || !strings.Contains(err.Error(), "image/jpeg") || !strings.Contains(err.Error(), "image") {
		t.Error("missing JPEG handoff")
	}
	out, err = g.ExecuteWithShellExecutionContext("image", map[string]any{"action": "read", "path": "session-only.jpg"}, "", sc, exec)
	if err != nil || !out.Success || len(out.Observations) != 1 || out.Observations[0].FilePath != p || out.Observations[0].MimeType != "image/jpeg" {
		t.Error("image did not use the same session file")
	}
}

func TestLocalReadMissing(t *testing.T) {
	g, sc, exec := localReadGateway(t)
	for _, dir := range []string{"a", "b"} {
		base := filepath.Join(sc.Cwd, dir)
		if err := os.Mkdir(base, 0700); err != nil {
			t.Fatal(err)
		}
		localReadFixture(t, base, "private-name.png", "png")
	}
	for _, name := range []string{"file_read", "document_read", "image"} {
		args := map[string]any{"path": "private-name.png"}
		if name == "image" {
			args["action"] = "read"
		}
		res, err := g.ExecuteWithShellExecutionContext(name, args, "", sc, exec)
		if err == nil || !strings.Contains(err.Error(), "not_found") || strings.Contains(err.Error(), "private-name") || len(err.Error()) > 200 || res.Success || len(res.Observations) > 0 {
			t.Errorf("%s: expected bounded not_found without basename or lookup", name)
		}
	}
}

func imageReference(t *testing.T, g *Gateway, sc *ShellContext, exec ExecutionContext, reader, path, mime string) string {
	t.Helper()
	res, err := g.ExecuteWithShellExecutionContext(reader, map[string]any{"path": path}, "", sc, exec)
	if err == nil || res == nil || res.Success || res.Output != "" || len(res.Observations) != 0 ||
		!strings.Contains(err.Error(), mime) || strings.Contains(err.Error(), path) || len(err.Error()) > 200 {
		t.Fatal("expected a bounded, unsuccessful image handoff without raw path or observations")
	}
	var h *imageHandoff
	if !errors.As(err, &h) || h.ref == "" || !strings.Contains(err.Error(), "path="+h.ref) {
		t.Fatal("no usable image reference")
	}
	return h.ref
}

func TestLocalReadHandoff(t *testing.T) {
	for _, tc := range []struct{ name, kind, mime, reader string }{
		{"photo.jpg", "jpg", "image/jpeg", "document_read"},
		{"picture", "png", "image/png", "file_read"},
		{"misnamed.pdf", "png", "image/png", "document_read"},
		{"misnamed.png", "jpg", "image/jpeg", "file_read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, sc, exec := localReadGateway(t)
			p := localReadFixture(t, sc.Cwd, tc.name, tc.kind)
			want, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			ref := imageReference(t, g, sc, exec, tc.reader, tc.name, tc.mime)
			sc.Cwd = t.TempDir()
			localReadFixture(t, sc.Cwd, tc.name, "other")
			out, err := g.ExecuteWithShellExecutionContext("image", map[string]any{"action": "read", "path": ref}, "", sc, exec)
			if err != nil || !out.Success || len(out.Observations) != 1 {
				t.Fatalf("read via reference: %v", err)
			}
			obs := out.Observations[0]
			if obs.FilePath != "" || obs.MimeType != tc.mime || !bytes.Equal(obs.ImageData, want) {
				t.Fatal("wrong resource after changing cwd")
			}
		})
	}
}

func TestLocalReadRefBoundaries(t *testing.T) {
	g, sc, exec := localReadGateway(t)
	p := localReadFixture(t, sc.Cwd, "test.jpg", "jpg")
	ref := imageReference(t, g, sc, exec, "file_read", "test.jpg", "image/jpeg")
	if other := imageReference(t, g, sc, exec, "document_read", "test.jpg", "image/jpeg"); other != ref {
		t.Fatal("same caller and file must yield the same reference")
	}
	anonymous := exec
	anonymous.SessionID = ""
	_, err := g.ExecuteWithShellExecutionContext("file_read", map[string]any{"path": "test.jpg"}, "", sc, anonymous)
	if err == nil || strings.Contains(err.Error(), imageRefPrefix) {
		t.Fatal("anonymous read received a reference")
	}
	deny := func(host *Gateway, ctx ExecutionContext) {
		t.Helper()
		res, err := host.ExecuteWithShellExecutionContext("image", map[string]any{"action": "read", "path": ref}, "", sc, ctx)
		if err == nil || (res != nil && (res.Success || len(res.Observations) > 0)) {
			t.Fatal("unexpected image access")
		}
	}
	for _, change := range []func(*ExecutionContext){
		func(e *ExecutionContext) { e.SessionID = "other" }, func(e *ExecutionContext) { e.Source = "other" },
		func(e *ExecutionContext) { e.UserID = "other" }, func(e *ExecutionContext) { e.Sandbox = authorizedDevSnapshot(t) },
	} {
		ctx := exec
		change(&ctx)
		deny(g, ctx)
	}
	other, _, _ := localReadGateway(t)
	deny(other, exec)
	if err := g.registry.SetPermissionOverride("image", PermDeny); err != nil {
		t.Fatal(err)
	}
	deny(g, exec)
	if err := g.registry.SetPermissionOverride("image", PermAuto); err != nil {
		t.Fatal(err)
	}
	replacement := localReadFixture(t, sc.Cwd, "replacement.jpg", "jpg")
	if err := os.Rename(replacement, p); err != nil {
		t.Fatal(err)
	}
	deny(g, exec)
	ref = imageReference(t, g, sc, exec, "document_read", "test.jpg", "image/jpeg")
	refs := &g.registry.imageRefs
	refs.items[len(refs.items)-1].expires = time.Time{}
	deny(g, exec)
}

func TestLocalReadSandbox(t *testing.T) {
	g, sc, exec := localReadGateway(t)
	root := t.TempDir()
	exec.Sandbox = &sandbox.Snapshot{Mode: sandbox.ModeWorkspaceWrite, Root: root, OriginalRoot: root}
	outside := localReadFixture(t, sc.Cwd, "outside.png", "png")
	localReadFixture(t, root, "inside.png", "png")
	if out, err := g.ExecuteWithShellExecutionContext("image", map[string]any{"action": "read", "path": "inside.png", "_cwd": sc.Cwd}, "", sc, exec); err != nil || len(out.Observations) != 1 || out.Observations[0].FilePath != filepath.Join(root, "inside.png") {
		t.Fatal("snapshot should override shell and caller cwd")
	}
	paths := []string{outside}
	if err := os.Symlink(outside, filepath.Join(root, "link.png")); err == nil {
		paths = append(paths, "link.png")
	}
	for _, name := range []string{"image", "file_read", "document_read"} {
		for _, path := range paths {
			args := map[string]any{"path": path, "_sandbox_mode": "dev"}
			if name == "image" {
				args["action"] = "read"
			}
			res, err := g.ExecuteWithShellExecutionContext(name, args, "", sc, exec)
			if err == nil || strings.Contains(err.Error(), imageRefPrefix) || res != nil && (res.Success || len(res.Observations) > 0) {
				t.Fatalf("%s escaped read scope", name)
			}
		}
	}
}

func TestLocalReadTextPDFAndConflicts(t *testing.T) {
	g, sc, exec := localReadGateway(t)
	localReadFixture(t, sc.Cwd, "notes.jpg", "one\ntwo\nthree")
	res, err := g.ExecuteWithShellExecutionContext("file_read", map[string]any{"path": "notes.jpg", "offset": 2, "limit": 1}, "", sc, exec)
	if err != nil || !strings.Contains(res.Output, "2| two") || strings.Contains(res.Output, "3| three") {
		t.Fatal("lost text range")
	}
	pdf := localReadFixture(t, sc.Cwd, "book.png", "%PDF-1.4\n%%EOF")
	if format, err := detectDocumentFormat(pdf); err != nil || format != "pdf" {
		t.Fatalf("pdf detection: %s %v", format, err)
	}
	localReadFixture(t, sc.Cwd, "pic.png", "png")
	for _, tc := range []struct{ name, path, hint, why string }{
		{"document_read", "notes.jpg", "", "file_read"},
		{"image", "notes.jpg", "image/jpeg", "file_read"},
		{"file_read", "book.png", "", "document_read"},
		{"image", "book.png", "", "document_read"},
		{"image", "pic.png", "image/jpeg", "conflicts"},
	} {
		args := map[string]any{"path": tc.path}
		if tc.name == "image" {
			args["action"] = "read"
			args["mime_type"] = tc.hint
		}
		out, err := g.ExecuteWithShellExecutionContext(tc.name, args, "", sc, exec)
		if err == nil || !strings.Contains(err.Error(), tc.why) || out.Success || len(out.Observations) > 0 {
			t.Errorf("%s %s should give %q", tc.name, tc.path, tc.why)
		}
	}
	if _, err := g.ExecuteWithShellExecutionContext("image", map[string]any{"action": "read", "path": "pic.png", "base64_data": "aGk="}, "", sc, exec); err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatal("ambiguous input accepted")
	}
}

func TestLocalReadBoundedImage(t *testing.T) {
	g, sc, exec := localReadGateway(t)
	path := localReadFixture(t, sc.Cwd, "large.jpg", "jpg")
	if err := os.Truncate(path, maxImageAnalyzeImageBytes+1); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"document_read", "file_read", "image"} {
		args := map[string]any{"path": "large.jpg"}
		if name == "image" {
			args["action"] = "read"
		}
		out, err := g.ExecuteWithShellExecutionContext(name, args, "", sc, exec)
		if err == nil || !strings.Contains(err.Error(), "limit") || strings.Contains(err.Error(), imageRefPrefix) || len(out.Observations) > 0 {
			t.Fatal("oversize input accepted")
		}
	}
}

func TestLocalReadExplicitAnalysisOnly(t *testing.T) {
	g, sc, exec := localReadGateway(t)
	processor := multimodal.NewProcessor()
	provider := multimodal.NewLocalProvider(multimodal.ModalityImage)
	if err := processor.RegisterProvider(provider, true); err != nil {
		t.Fatal(err)
	}
	g.registry.Register(ImageTool(processor, "", nil, ImageGenerationDefaults{}))
	localReadFixture(t, sc.Cwd, "picture.jpg", "png")
	ref := imageReference(t, g, sc, exec, "document_read", "picture.jpg", "image/png")
	if _, err := g.ExecuteWithShellExecutionContext("image", map[string]any{"action": "read", "path": ref}, "", sc, exec); err != nil {
		t.Fatal(err)
	}
	if provider.AnalyzedCount() != 0 {
		t.Fatal("image analysis without explicit selection")
	}
	if _, err := g.ExecuteWithShellExecutionContext("image", map[string]any{"action": "analyze", "path": ref}, "", sc, exec); err != nil {
		t.Fatal(err)
	}
	if provider.AnalyzedCount() != 1 {
		t.Fatal("expected exactly one explicit analysis")
	}
}

func TestLocalReadPDFExtractorBoundary(t *testing.T) {
	g, sc, exec := localReadGateway(t)
	localReadFixture(t, sc.Cwd, "book.jpg", "%PDF-1.4\n%%EOF")
	localReadFixture(t, sc.Cwd, "photo.pdf", "jpg")
	// Simulate a host without Poppler. Only a PDF on the authorized
	// document route should reach the dependency check.
	t.Setenv("PATH", t.TempDir())
	imageReference(t, g, sc, exec, "document_read", "photo.pdf", "image/jpeg")
	_, err := g.ExecuteWithShellExecutionContext("document_read", map[string]any{"path": "book.jpg"}, "", sc, exec)
	if err == nil || !strings.Contains(err.Error(), "requires pdftotext") {
		t.Fatal("PDF did not reach extractor dependency check")
	}
}
