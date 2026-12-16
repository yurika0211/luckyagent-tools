//go:build darwin

package computer

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

//go:embed darwin_helper.swift
var darwinHelperSource string

// swiftBridge owns one resident Swift helper process. The helper is compiled
// once from the embedded source with swiftc (Xcode command line tools), then
// kept alive so AXUIElement references and permission state persist between
// calls. The NDJSON protocol matches the Linux and Windows helpers.
type swiftBridge struct {
	gate   chan struct{}
	once   sync.Once
	bin    string
	binErr error
	cmd    *exec.Cmd
	in     io.WriteCloser
	out    *bufio.Scanner
	log    boundedBridgeLog
	closed bool
}

func newSwiftBridge() *swiftBridge { return &swiftBridge{gate: make(chan struct{}, 1)} }

// compile writes the embedded source to a per-source-hash cache path and builds
// it with swiftc if the binary is not already present. The content hash keeps a
// stale build from surviving a helper source change.
func (b *swiftBridge) compile() (string, error) {
	b.once.Do(func() {
		sum := sha256.Sum256([]byte(darwinHelperSource))
		dir := filepath.Join(os.TempDir(), "luckyagent-cu")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			b.binErr = err
			return
		}
		src := filepath.Join(dir, "darwin_helper_"+hex.EncodeToString(sum[:6])+".swift")
		bin := src[:len(src)-len(".swift")]
		if _, err := os.Stat(bin); err == nil {
			b.bin = bin
			return
		}
		if err := os.WriteFile(src, []byte(darwinHelperSource), 0o600); err != nil {
			b.binErr = err
			return
		}
		out, err := exec.Command("swiftc", "-O", "-o", bin, src).CombinedOutput()
		if err != nil {
			b.binErr = fmt.Errorf("computer: compile macOS helper (needs Xcode command line tools): %w (%s)", err, out)
			return
		}
		b.bin = bin
	})
	return b.bin, b.binErr
}

func (b *swiftBridge) start() error {
	if b.closed {
		return errors.New("computer: macOS helper is closed")
	}
	if b.cmd != nil {
		return nil
	}
	bin, err := b.compile()
	if err != nil {
		return err
	}
	cmd := exec.Command(bin)
	input, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		_ = input.Close()
		return err
	}
	cmd.Stderr = &b.log
	if err := cmd.Start(); err != nil {
		_ = input.Close()
		_ = output.Close()
		return fmt.Errorf("computer: start macOS helper: %w", err)
	}
	b.cmd, b.in = cmd, input
	b.out = bufio.NewScanner(output)
	b.out.Buffer(make([]byte, 4096), 16<<20)
	return nil
}

func (b *swiftBridge) stop() {
	if b.cmd != nil {
		_ = b.in.Close()
		_ = b.cmd.Process.Kill()
		_ = b.cmd.Wait()
		b.cmd, b.in, b.out = nil, nil, nil
	}
}

func (b *swiftBridge) call(ctx context.Context, request any, result any) error {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	select {
	case b.gate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-b.gate }()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.start(); err != nil {
		return err
	}
	requestData, err := json.Marshal(request)
	if err != nil {
		return err
	}
	if len(requestData) > 1<<20 {
		return errors.New("computer: helper request is too large")
	}
	done := make(chan error, 1)
	var response struct {
		Result json.RawMessage `json:"result"`
		Error  string          `json:"error"`
	}
	input, scanner := b.in, b.out
	go func() {
		if _, err := input.Write(append(requestData, '\n')); err != nil {
			done <- err
			return
		}
		if !scanner.Scan() {
			err := scanner.Err()
			if err == nil {
				err = io.EOF
			}
			done <- err
			return
		}
		done <- json.Unmarshal(bytes.Clone(scanner.Bytes()), &response)
	}()
	select {
	case <-ctx.Done():
		b.stop()
		<-done
		return ctx.Err()
	case err := <-done:
		if err != nil {
			b.stop()
			return fmt.Errorf("computer: macOS helper: %w (%s)", err, b.log.String())
		}
	}
	if response.Error != "" {
		return fmt.Errorf("computer: %s", response.Error)
	}
	if result != nil {
		return json.Unmarshal(response.Result, result)
	}
	return nil
}

func (b *swiftBridge) Close() error {
	b.gate <- struct{}{}
	defer func() { <-b.gate }()
	b.closed = true
	b.stop()
	return nil
}
