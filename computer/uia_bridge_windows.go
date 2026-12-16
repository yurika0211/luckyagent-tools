//go:build windows

package computer

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"time"
	"unicode/utf16"
)

//go:embed uia_helper.ps1
var uiaHelper string

// uiaBridge owns one resident PowerShell process running the UI Automation
// helper. Keeping it alive preserves the RuntimeId->AutomationElement map that an
// act call needs after an observe, exactly as the Linux AT-SPI helper caches its
// object references. The NDJSON protocol is identical to desktopBridge.
type uiaBridge struct {
	gate   chan struct{}
	cmd    *exec.Cmd
	in     io.WriteCloser
	out    *bufio.Scanner
	log    boundedBridgeLog
	closed bool
}

func newUIABridge() *uiaBridge { return &uiaBridge{gate: make(chan struct{}, 1)} }

// encodePowerShell renders the script as a -EncodedCommand payload: base64 of
// UTF-16LE. This avoids any shell quoting of the multi-KB script body.
func encodePowerShell(script string) string {
	units := utf16.Encode([]rune(script))
	buf := make([]byte, len(units)*2)
	for i, u := range units {
		binary.LittleEndian.PutUint16(buf[i*2:], u)
	}
	return base64.StdEncoding.EncodeToString(buf)
}

func (b *uiaBridge) start() error {
	if b.closed {
		return errors.New("computer: uia helper is closed")
	}
	if b.cmd != nil {
		return nil
	}
	cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive",
		"-ExecutionPolicy", "Bypass", "-EncodedCommand", encodePowerShell(uiaHelper))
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
		return fmt.Errorf("computer: start uia helper (requires Windows PowerShell): %w", err)
	}
	b.cmd, b.in = cmd, input
	b.out = bufio.NewScanner(output)
	b.out.Buffer(make([]byte, 4096), 8<<20)
	return nil
}

func (b *uiaBridge) stop() {
	if b.cmd != nil {
		_ = b.in.Close()
		_ = b.cmd.Process.Kill()
		_ = b.cmd.Wait()
		b.cmd, b.in, b.out = nil, nil, nil
	}
}

func (b *uiaBridge) call(ctx context.Context, request any, result any) error {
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
			return fmt.Errorf("computer: uia helper: %w (%s)", err, b.log.String())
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

func (b *uiaBridge) Close() error {
	b.gate <- struct{}{}
	defer func() { <-b.gate }()
	b.closed = true
	b.stop()
	return nil
}
