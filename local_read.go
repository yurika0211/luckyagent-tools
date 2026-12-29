package tool

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/yurika0211/luckyagent-tools/multimodal"
	"github.com/yurika0211/luckyagent-tools/sandbox"
)

// Both lexical and resolved paths must stay inside a restricted task.
// A process-wide read root (including the system temp directory) cannot
// turn a symlink or a relative parent into another task's resource.
func checkReadRoot(path, root string) error {
	if root == "" {
		return nil
	}
	root = absoluteFilesystemPath(root)
	inside := func(root, path string) bool {
		rel, err := filepath.Rel(root, path)
		return err == nil && filepath.IsLocal(rel)
	}
	if !inside(root, path) || !inside(resolveFilesystemAncestors(root), resolveFilesystemAncestors(path)) {
		return errors.New("local read denied: outside task sandbox")
	}
	return nil
}

func resolveLocalRead(args map[string]any, policy FilesystemPolicy) (string, error) {
	path, err := resolveReadPathArg(args, "path", policy)
	if err != nil {
		return "", err
	}
	return path, checkReadRoot(path, policy.RestrictedRoot)
}

// Refuse directories and special files before opening them. Record identity
// from the opened handle, not a lazily resolved pathname.
func openLocalRead(path string) (*os.File, os.FileInfo, error) {
	before, err := os.Stat(path)
	if err != nil {
		return nil, nil, localReadError(err)
	}
	if !before.Mode().IsRegular() {
		return nil, nil, errors.New("local read expects a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, localReadError(err)
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(before, info) {
		f.Close()
		return nil, nil, errors.New("local resource changed before reading")
	}
	return f, info, nil
}

// Classify only after the caller's path checks. ReadAt keeps the reader at
// the start of the file, including when a text read continues on this handle.
func readHeader(f *os.File) ([]byte, string, error) {
	var buf [binarySniffBytes]byte
	n, err := f.ReadAt(buf[:], 0)
	if err != nil && err != io.EOF {
		return nil, "", localReadError(err)
	}
	b := buf[:n]
	if bytes.HasPrefix(b, []byte("%PDF-")) {
		return b, "application/pdf", nil
	}
	switch mime := http.DetectContentType(b); mime {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
		return b, mime, nil
	}
	if !textLooksBinary(b) {
		return b, "text/plain", nil
	}
	return b, "application/octet-stream", nil
}

func localReadError(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("not_found: %w. Verify the exact path or request the original attachment again. Do not guess filenames.", os.ErrNotExist)
	}
	if errors.Is(err, os.ErrPermission) {
		return fmt.Errorf("local resource denied: %w", os.ErrPermission)
	}
	return errors.New("local resource unavailable. Check the exact path and file type.")
}

// A handoff is a failed read, never an implicit image invocation. The host
// still applies its own vision policy, capability loading and action checks.
type imageHandoff struct {
	path, mime, ref string
	info            os.FileInfo
}

func (h *imageHandoff) Error() string {
	path := "the exact same path"
	if h.ref != "" {
		path = "path=" + h.ref
	}
	return "resource_type=" + h.mime + ". Use image with " + path + " and the permitted read or analyze action. No image inspected."
}

func imageRoute(path, mime string, info os.FileInfo) error {
	if err := validateImageAnalyzeBytesSize(info.Size(), mime); err != nil {
		return err
	}
	return &imageHandoff{path: path, mime: mime, info: info}
}

const imageRefPrefix = "@image-"

type imageRef struct {
	token, session, user, source, path string
	task                               *sandbox.Snapshot
	expires                            time.Time
	info                               os.FileInfo
}

func (ref imageRef) matches(exec ExecutionContext) bool {
	return ref.task == exec.Sandbox && ref.session == exec.SessionID && ref.user == exec.UserID && ref.source == exec.Source
}

func sameImageFile(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// Per-registry, short-lived references. Keep no file contents or open
// handles. A name alone never authorizes a read, even within the same task.
type imageRefs struct {
	mu    sync.Mutex
	items []imageRef
}

func (refs *imageRefs) bind(exec ExecutionContext, h *imageHandoff) {
	if exec.Sandbox == nil || strings.TrimSpace(exec.SessionID) == "" {
		return
	}
	refs.mu.Lock()
	defer refs.mu.Unlock()
	const maxRefs = 64
	now := time.Now()
	for len(refs.items) > 0 && !now.Before(refs.items[0].expires) {
		refs.items[0] = imageRef{}
		refs.items = refs.items[1:]
	}
	for _, ref := range refs.items {
		if ref.matches(exec) && ref.path == h.path && sameImageFile(ref.info, h.info) {
			h.ref = ref.token
			return
		}
	}
	if len(refs.items) == maxRefs {
		refs.items[0] = imageRef{}
		refs.items = refs.items[1:]
	}
	h.ref = imageRefPrefix + rand.Text()
	refs.items = append(refs.items, imageRef{token: h.ref, session: exec.SessionID, user: exec.UserID, source: exec.Source,
		task: exec.Sandbox, path: h.path, info: h.info, expires: now.Add(10 * time.Minute)})
}

var errStaleImageRef = errors.New("resource_ref_unavailable: use the exact current path or request the original attachment again")

func (refs *imageRefs) lookup(exec ExecutionContext, token string) (string, os.FileInfo, error) {
	if refs != nil {
		refs.mu.Lock()
		defer refs.mu.Unlock()
		for _, ref := range refs.items {
			if token == ref.token && ref.matches(exec) && time.Now().Before(ref.expires) {
				return ref.path, ref.info, nil
			}
		}
	}
	return "", nil, errStaleImageRef
}

func localImageInput(exec ExecutionContext, opts imageAnalyzeOptions) (*multimodal.Input, error) {
	path := opts.Path
	var expected os.FileInfo
	var err error
	if strings.HasPrefix(path, imageRefPrefix) {
		path, expected, err = exec.imageRefs.lookup(exec, path)
		if err != nil {
			return nil, err
		}
	}
	if containsInvalidPathChars(path) {
		return nil, errors.New("invalid local image path")
	}
	cwd := exec.readCwd
	if exec.Sandbox.Restricted() {
		if err := exec.Sandbox.ValidateToolArgs("image", map[string]any{"path": path}); err != nil {
			return nil, errors.New("image path denied by task sandbox")
		}
		cwd = exec.Sandbox.Root
	}
	// Keep the existing image path policy. In particular, a file tool's
	// extra read roots and caller-supplied _sandbox_mode cannot widen it.
	path, err = resolvePathForOperation(path, cwd, "", DefaultFilesystemPolicy())
	if err != nil {
		if errors.Is(err, sandbox.ErrStorage) {
			return nil, sandbox.ErrStorage
		}
		return nil, errors.New("image path denied by filesystem policy")
	}
	if exec.Sandbox.Restricted() {
		if err := checkReadRoot(path, cwd); err != nil {
			return nil, err
		}
	}
	f, info, err := openLocalRead(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if expected != nil && !sameImageFile(expected, info) {
		return nil, errStaleImageRef
	}
	_, mime, err := readHeader(f)
	if err != nil {
		return nil, err
	}
	if mime == "text/plain" {
		return nil, errors.New("resource_type=text/plain. Use file_read with the same path.")
	}
	if err := validateImageAnalyzeMIME(mime); err != nil {
		return nil, err
	}
	if requested := normalizeMediaMIME(opts.MIMEType); requested != "" && requested != mime {
		return nil, errors.New("image MIME hint conflicts with local file content")
	}
	if err := validateImageAnalyzeBytesSize(info.Size(), mime); err != nil {
		return nil, err
	}
	modality := inferImageAnalyzeModality("", mime)
	if expected != nil {
		// Do not let a later working-directory change or path replacement
		// make a provider reopen a different file for a scoped reference.
		if modality != multimodal.ModalityImage {
			return nil, errStaleImageRef
		}
		data := make([]byte, info.Size())
		if _, err := io.ReadFull(f, data); err != nil {
			return nil, errStaleImageRef
		}
		after, err := f.Stat()
		if err != nil || !sameImageFile(info, after) || http.DetectContentType(data) != mime {
			return nil, errStaleImageRef
		}
		return multimodal.NewInput(modality, mime, data), nil
	}
	input := multimodal.NewInputFromPath(modality, path)
	input.MimeType = mime
	input.Metadata = map[string]string{"file_path": path, "filename": filepath.Base(path)}
	return input, nil
}
