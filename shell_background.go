package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yurika0211/luckyagent-tools/sandbox"
)

const (
	shellBackgroundOutputLimit        = 10000
	shellBackgroundMaxRetainedBytes   = 1 << 20
	shellBackgroundMaxReadChunkLimit  = 256 * 1024
	shellBackgroundMaxStdinWriteBytes = 64 * 1024
	maxShellBackgroundTasks           = 10
	shellHistoryCount                 = 32
	shellHistoryBytes                 = 48 << 20
	shellHistoryTTL                   = time.Hour
	shellBackgroundIDPrefix           = "shell-"
)

// ShellBackgroundTaskSummary describes a background terminal task for host UIs
// and the terminal_list tool.
type ShellBackgroundTaskSummary struct {
	TaskID              string     `json:"task_id"`
	Command             string     `json:"command"`
	Workdir             string     `json:"workdir,omitempty"`
	State               string     `json:"state"`
	StartedAt           time.Time  `json:"started_at"`
	FinishedAt          *time.Time `json:"finished_at,omitempty"`
	ExitCode            *int       `json:"exit_code,omitempty"`
	TotalBytes          int64      `json:"total_bytes"`
	RetainedStartOffset int64      `json:"retained_start_offset"`
}

// ShellBackgroundOutputChunk represents an incremental slice of combined
// stdout/stderr output from a background terminal task.
type ShellBackgroundOutputChunk struct {
	TaskID     string `json:"task_id"`
	Chunk      string `json:"chunk"`
	Offset     int64  `json:"offset"`
	NextOffset int64  `json:"next_offset"`
	Truncated  bool   `json:"truncated"`
	State      string `json:"state"`
	ExitCode   *int   `json:"exit_code,omitempty"`
}

// shellBackgroundTask is one command that returned before it finished.
// Timeout does not kill it. Output is snapshotted and retained in a bounded
// combined stream so incremental consumers can poll from an offset.
type shellBackgroundTask struct {
	id          string
	seq         int
	command     string
	workdir     string
	cmd         *exec.Cmd
	startedAt   time.Time
	done        chan struct{}
	waitErr     error
	finishedAt  time.Time
	exitCode    int
	hasExitCode bool
	killed      bool

	stdinMu     sync.Mutex
	stdin       io.WriteCloser
	stdinClosed bool

	mu                  sync.Mutex
	stdout              bytes.Buffer
	stderr              bytes.Buffer
	combined            []byte
	combinedHead        int
	totalBytes          int64
	retainedStartOffset int64
	maxRetainedBytes    int
}

type shellBackgroundRegistry struct {
	mu    sync.Mutex
	seq   int
	tasks map[string]*shellBackgroundTask
}

var shellBackground = &shellBackgroundRegistry{tasks: map[string]*shellBackgroundTask{}}

func (t *shellBackgroundTask) running() bool {
	select {
	case <-t.done:
		return false
	default:
		return true
	}
}

func (t *shellBackgroundTask) stateLocked(running bool) string {
	if running {
		return "running"
	}
	if t.killed {
		return "killed"
	}
	return "exited"
}

func (t *shellBackgroundTask) appendCombinedLocked(p []byte) {
	if len(p) == 0 {
		return
	}
	limit := t.maxRetainedBytes
	if limit <= 0 {
		limit = shellBackgroundMaxRetainedBytes
	}
	t.totalBytes += int64(len(p))
	if len(p) >= limit {
		t.combined = append(t.combined[:0], p[len(p)-limit:]...)
		t.combinedHead = 0
	} else {
		// Grow only until the window is full. Thereafter overwrite the oldest
		// bytes, moving the head instead of shifting up to 1 MiB per write.
		if len(t.combined) == 0 {
			t.combinedHead = 0
		}
		n := min(len(p), limit-len(t.combined))
		t.combined = append(t.combined, p[:n]...)
		p = p[n:]
		if len(p) > 0 {
			copied := copy(t.combined[t.combinedHead:], p)
			copy(t.combined, p[copied:])
			t.combinedHead = (t.combinedHead + len(p)) % limit
		}
	}
	t.retainedStartOffset = t.totalBytes - int64(len(t.combined))
}

func (t *shellBackgroundTask) combinedSliceLocked(start, n int) string {
	if n == 0 {
		return ""
	}
	at := (t.combinedHead + start) % len(t.combined)
	if at+n <= len(t.combined) {
		return string(t.combined[at : at+n])
	}
	var b strings.Builder
	b.Grow(n)
	b.Write(t.combined[at:])
	b.Write(t.combined[:n-(len(t.combined)-at)])
	return b.String()
}

func (t *shellBackgroundTask) snapshot() (output string, running bool, exitErr error) {
	t.mu.Lock()
	running = t.running()
	output = formatShellOutput(t.stdout.String(), t.stderr.String(), nil)
	if !running {
		exitErr = t.waitErr
		if exitErr != nil {
			output += fmt.Sprintf("\n[exit code: %v]", exitErr)
		}
	}
	t.mu.Unlock()
	if len(output) > shellBackgroundOutputLimit {
		output = output[:shellBackgroundOutputLimit] + "\n... (truncated)"
	}
	return output, running, exitErr
}

func (t *shellBackgroundTask) summary() ShellBackgroundTaskSummary {
	t.mu.Lock()
	defer t.mu.Unlock()
	running := t.running()
	s := ShellBackgroundTaskSummary{
		TaskID:              t.id,
		Command:             t.command,
		Workdir:             t.workdir,
		State:               t.stateLocked(running),
		StartedAt:           t.startedAt,
		TotalBytes:          t.totalBytes,
		RetainedStartOffset: t.retainedStartOffset,
	}
	if !running {
		if !t.finishedAt.IsZero() {
			finished := t.finishedAt
			s.FinishedAt = &finished
		}
		if t.hasExitCode {
			code := t.exitCode
			s.ExitCode = &code
		}
	}
	return s
}

func (t *shellBackgroundTask) readFromOffset(offset int64, limit int) ShellBackgroundOutputChunk {
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = shellBackgroundOutputLimit
	}
	if limit > shellBackgroundMaxReadChunkLimit {
		limit = shellBackgroundMaxReadChunkLimit
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	running := t.running()
	state := t.stateLocked(running)
	var exitCode *int
	if !running && t.hasExitCode {
		code := t.exitCode
		exitCode = &code
	}

	headTruncated := false
	effectiveOffset := offset
	if effectiveOffset < t.retainedStartOffset {
		effectiveOffset = t.retainedStartOffset
		headTruncated = true
	}
	if effectiveOffset > t.totalBytes {
		effectiveOffset = t.totalBytes
	}

	startIdx := int(effectiveOffset - t.retainedStartOffset)
	available := len(t.combined) - startIdx
	n := min(available, limit)
	chunk := t.combinedSliceLocked(startIdx, n)
	tailTruncated := n < available
	nextOffset := effectiveOffset + int64(n)
	return ShellBackgroundOutputChunk{
		TaskID:     t.id,
		Chunk:      chunk,
		Offset:     effectiveOffset,
		NextOffset: nextOffset,
		Truncated:  headTruncated || tailTruncated,
		State:      state,
		ExitCode:   exitCode,
	}
}

func (t *shellBackgroundTask) closeStdin() {
	t.stdinMu.Lock()
	defer t.stdinMu.Unlock()
	if t.stdin != nil && !t.stdinClosed {
		_ = t.stdin.Close()
		t.stdinClosed = true
	}
}

func (t *shellBackgroundTask) writeStdin(input string, eof bool) (int, error) {
	if len(input) > shellBackgroundMaxStdinWriteBytes {
		return 0, fmt.Errorf("input exceeds maximum write size (%d bytes)", shellBackgroundMaxStdinWriteBytes)
	}
	if !t.running() {
		return 0, fmt.Errorf("background terminal task %s is not running", t.id)
	}
	t.stdinMu.Lock()
	defer t.stdinMu.Unlock()
	if !t.running() {
		return 0, fmt.Errorf("background terminal task %s is not running", t.id)
	}
	if t.stdin == nil || t.stdinClosed {
		return 0, fmt.Errorf("stdin for background terminal task %s is closed", t.id)
	}
	written := 0
	if len(input) > 0 {
		n, err := io.WriteString(t.stdin, input)
		written = n
		if err != nil {
			return written, fmt.Errorf("write stdin: %w", err)
		}
	}
	if eof {
		err := t.stdin.Close()
		t.stdinClosed = true
		if err != nil && !errors.Is(err, os.ErrClosed) {
			return written, fmt.Errorf("close stdin: %w", err)
		}
	}
	return written, nil
}

// pruneLocked bounds finished history independently of the live process
// limit. A closed done channel publishes the completion time.
// Readers already holding a task pointer may finish their operation.
func (r *shellBackgroundRegistry) pruneLocked(now time.Time) {
	var finished []*shellBackgroundTask
	for _, t := range r.tasks {
		if t.running() {
			continue
		}
		if now.Sub(t.finishedAt) > shellHistoryTTL {
			delete(r.tasks, t.id)
			continue
		}
		finished = append(finished, t)
	}
	sort.Slice(finished, func(i, j int) bool {
		if finished[i].finishedAt.Equal(finished[j].finishedAt) {
			return finished[i].seq > finished[j].seq
		}
		return finished[i].finishedAt.After(finished[j].finishedAt)
	})
	used := 0
	for i, t := range finished {
		// Account for backing array capacity, not just bytes currently visible.
		t.mu.Lock()
		used += t.stdout.Cap() + t.stderr.Cap() + cap(t.combined)
		t.mu.Unlock()
		if i >= shellHistoryCount || used > shellHistoryBytes {
			delete(r.tasks, t.id)
		}
	}
}

func (r *shellBackgroundRegistry) start(cmd *exec.Cmd, command, workdir string) (*shellBackgroundTask, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked(time.Now())
	running := 0
	for _, task := range r.tasks {
		if task.running() {
			running++
		}
	}
	if running >= maxShellBackgroundTasks {
		return nil, fmt.Errorf("too many background terminal tasks (max %d)", maxShellBackgroundTasks)
	}
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("attach stdin pipe: %w", err)
	}
	r.seq++
	task := &shellBackgroundTask{
		id:               shellBackgroundIDPrefix + strconv.Itoa(r.seq),
		seq:              r.seq,
		command:          command,
		workdir:          workdir,
		cmd:              cmd,
		startedAt:        time.Now(),
		done:             make(chan struct{}),
		stdin:            stdinPipe,
		maxRetainedBytes: shellBackgroundMaxRetainedBytes,
	}
	stdout := &lockedBuffer{task: task, buf: &task.stdout, mu: &task.mu}
	stderr := &lockedBuffer{task: task, buf: &task.stderr, mu: &task.mu}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	configureShellProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		return nil, err
	}
	r.tasks[task.id] = task
	go func() {
		err := cmd.Wait()
		task.closeStdin()
		task.mu.Lock()
		task.waitErr = err
		task.finishedAt = time.Now()
		if err == nil {
			task.hasExitCode = true
			task.exitCode = 0
		} else {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				task.hasExitCode = true
				task.exitCode = exitErr.ExitCode()
			} else if cmd.ProcessState != nil {
				task.hasExitCode = true
				task.exitCode = cmd.ProcessState.ExitCode()
			}
		}
		task.mu.Unlock()
		close(task.done)
		r.mu.Lock()
		r.pruneLocked(time.Now())
		r.mu.Unlock()
	}()
	return task, nil
}

func (r *shellBackgroundRegistry) get(id string) (*shellBackgroundTask, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked(time.Now())
	task := r.tasks[strings.TrimSpace(id)]
	if task == nil {
		return nil, fmt.Errorf("unknown background terminal task %q (unknown or expired)", id)
	}
	return task, nil
}

func (r *shellBackgroundRegistry) list() []ShellBackgroundTaskSummary {
	r.mu.Lock()
	r.pruneLocked(time.Now())
	tasks := make([]*shellBackgroundTask, 0, len(r.tasks))
	for _, task := range r.tasks {
		tasks = append(tasks, task)
	}
	r.mu.Unlock()

	sort.Slice(tasks, func(i, j int) bool {
		return tasks[i].seq < tasks[j].seq
	})
	summaries := make([]ShellBackgroundTaskSummary, 0, len(tasks))
	for _, task := range tasks {
		summaries = append(summaries, task.summary())
	}
	return summaries
}

// lockedBuffer serializes writes from the process with snapshot and offset reads.
type lockedBuffer struct {
	task *shellBackgroundTask
	mu   *sync.Mutex
	buf  *bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.task != nil {
		b.task.appendCombinedLocked(p)
		maxRetained := b.task.maxRetainedBytes
		if maxRetained <= 0 {
			maxRetained = shellBackgroundMaxRetainedBytes
		}
		if b.buf.Len() < maxRetained {
			remain := maxRetained - b.buf.Len()
			if len(p) > remain {
				_, _ = b.buf.Write(p[:remain])
			} else {
				_, _ = b.buf.Write(p)
			}
		}
		return len(p), nil
	}
	return b.buf.Write(p)
}

func formatShellOutput(stdout, stderr string, waitErr error) string {
	output := stdout
	if stderr != "" {
		output += "\n[stderr]\n" + stderr
	}
	if waitErr != nil {
		output += fmt.Sprintf("\n[exit code: %v]", waitErr)
	}
	return output
}

func shellBoolArg(args map[string]any, key string) bool {
	switch v := args[key].(type) {
	case bool:
		return v
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "1", "true", "yes":
			return true
		}
	case float64:
		return v != 0
	}
	return false
}

func shellInt64Arg(args map[string]any, key string) (int64, bool) {
	if args == nil {
		return 0, false
	}
	raw, ok := args[key]
	if !ok || raw == nil {
		return 0, false
	}
	switch v := raw.(type) {
	case float64:
		return int64(v), true
	case int:
		return int64(v), true
	case int64:
		return v, true
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n, true
		}
	}
	return 0, false
}

func shellBackgroundStart(ctx context.Context, snapshot *sandbox.Snapshot, args map[string]any, command, fullCommand, workdir string, env map[string]string) (string, error) {
	var cmd *exec.Cmd
	var err error
	if !sandboxModeCanStartProcess(snapshot) {
		return "", fmt.Errorf("%w: terminal needs an authorized sandbox snapshot", sandbox.ErrModeNotAuthorized)
	}
	cmd, err = snapshot.Command(fullCommand, workdir, env)
	if err != nil {
		return "", err
	}
	scope, _ := ctx.Value(delegateShellKey{}).(*delegateShellScope)
	if scope != nil {
		scope.mu.Lock()
		defer scope.mu.Unlock()
		if scope.closed || scope.ctx.Err() != nil {
			return "", context.Canceled
		}
	}
	task, err := shellBackground.start(cmd, command, workdir)
	if err != nil {
		return "", err
	}
	if scope != nil {
		scope.trackLocked(task)
	}
	return fmt.Sprintf("task_id=%s\nbackground terminal started\ncommand: %s", task.id, command), nil
}

// shellBackgroundWait snapshots one task. waitSeconds 0 returns immediately.
// A positive wait returns when the process exits or the wait elapses. It does
// not kill a task that is still running.
func shellBackgroundWait(id string, waitSeconds int) (string, error) {
	task, err := shellBackground.get(id)
	if err != nil {
		return "", err
	}
	if waitSeconds > 0 {
		timer := time.NewTimer(time.Duration(waitSeconds) * time.Second)
		defer timer.Stop()
		select {
		case <-task.done:
		case <-timer.C:
		}
	}
	output, running, _ := task.snapshot()
	state := "exited"
	if running {
		state = "running"
	}
	return fmt.Sprintf("task_id=%s\nstate=%s\n%s", task.id, state, output), nil
}

func killTaskInternal(task *shellBackgroundTask) (wasRunning bool) {
	if !task.running() {
		task.closeStdin()
		return false
	}
	task.mu.Lock()
	task.killed = true
	task.mu.Unlock()
	// Signal/kill the child before closing stdin: if writeStdin is blocked in
	// io.WriteString holding stdinMu on a full pipe, killing the process closes
	// the read end and unblocks the writer so closeStdin will not deadlock.
	signalShellTerm(task.cmd)
	select {
	case <-task.done:
	case <-time.After(time.Second):
		killShellProcessGroup(task.cmd)
		<-task.done
	}
	task.closeStdin()
	return true
}

func shellBackgroundKill(id string) (string, error) {
	task, err := shellBackground.get(id)
	if err != nil {
		return "", err
	}
	wasRunning := killTaskInternal(task)
	output, _, _ := task.snapshot()
	if !wasRunning {
		return fmt.Sprintf("task_id=%s\nstate=exited\n%s", task.id, output), nil
	}
	return fmt.Sprintf("task_id=%s\nstate=killed\n%s", task.id, output), nil
}

// ShellBackgroundList returns summaries of all tracked background terminal tasks.
func ShellBackgroundList() []ShellBackgroundTaskSummary {
	return shellBackground.list()
}

// ShellBackgroundOutput reads an incremental chunk from a background terminal task.
func ShellBackgroundOutput(taskID string, offset int64, limit int) (ShellBackgroundOutputChunk, error) {
	task, err := shellBackground.get(taskID)
	if err != nil {
		return ShellBackgroundOutputChunk{}, err
	}
	return task.readFromOffset(offset, limit), nil
}

// ShellBackgroundWriteInput writes input (and optional EOF) to a running task's stdin.
func ShellBackgroundWriteInput(taskID string, input string, eof bool) (int, error) {
	task, err := shellBackground.get(taskID)
	if err != nil {
		return 0, err
	}
	return task.writeStdin(input, eof)
}

// ShellBackgroundKill stops a running background terminal task.
func ShellBackgroundKill(taskID string) error {
	task, err := shellBackground.get(taskID)
	if err != nil {
		return err
	}
	killTaskInternal(task)
	return nil
}

func handleShellOutput(args map[string]any) (string, error) {
	id, _ := args["task_id"].(string)
	if strings.TrimSpace(id) == "" {
		return "", fmt.Errorf("task_id is required")
	}
	offset, hasOffset := shellInt64Arg(args, "offset")
	limitVal, hasLimit := shellInt64Arg(args, "limit")
	if !hasOffset && !hasLimit {
		return shellBackgroundWait(id, shellOutputWaitArg(args))
	}
	task, err := shellBackground.get(id)
	if err != nil {
		return "", err
	}
	if waitSeconds := shellOutputWaitArg(args); waitSeconds > 0 {
		timer := time.NewTimer(time.Duration(waitSeconds) * time.Second)
		defer timer.Stop()
		select {
		case <-task.done:
		case <-timer.C:
		}
	}
	if limitVal < 0 {
		limitVal = 0
	}
	if limitVal > shellBackgroundMaxReadChunkLimit {
		limitVal = shellBackgroundMaxReadChunkLimit
	}
	chunk := task.readFromOffset(offset, int(limitVal))
	return prettyStructuredValue(chunk)
}

func handleShellInput(args map[string]any) (string, error) {
	id, _ := args["task_id"].(string)
	if strings.TrimSpace(id) == "" {
		return "", fmt.Errorf("task_id is required")
	}
	input, _ := args["input"].(string)
	eof := shellBoolArg(args, "eof")
	if input == "" && !eof {
		return "", fmt.Errorf("input or eof=true is required")
	}
	written, err := ShellBackgroundWriteInput(id, input, eof)
	if err != nil {
		return "", err
	}
	return prettyStructuredValue(map[string]any{
		"task_id":       strings.TrimSpace(id),
		"bytes_written": written,
		"eof":           eof,
	})
}

func handleShellList(args map[string]any) (string, error) {
	return prettyStructuredValue(ShellBackgroundList())
}

func handleShellKill(args map[string]any) (string, error) {
	id, _ := args["task_id"].(string)
	if strings.TrimSpace(id) == "" {
		return "", fmt.Errorf("task_id is required")
	}
	return shellBackgroundKill(id)
}

// resetShellBackgroundTasks drops finished bookkeeping between tests. Live
// processes are killed so a test cannot leak a sleep into the next one.
func resetShellBackgroundTasks() {
	shellBackground.mu.Lock()
	tasks := shellBackground.tasks
	shellBackground.tasks = map[string]*shellBackgroundTask{}
	shellBackground.seq = 0
	shellBackground.mu.Unlock()
	for _, task := range tasks {
		if task.running() {
			killShellProcessGroup(task.cmd)
			select {
			case <-task.done:
			case <-time.After(2 * time.Second):
			}
		}
		if !task.running() {
			task.closeStdin()
		}
	}
}

func shellTaskAlive(cmd *exec.Cmd) bool {
	if cmd == nil || cmd.Process == nil {
		return false
	}
	return shellProcessAlive(cmd.Process.Pid)
}
