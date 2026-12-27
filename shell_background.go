package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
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
	TotalBytes int64  `json:"total_bytes"`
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
	session     TerminalSession
	id          string
	seq         int
	command     string
	workdir     string
	cmd         *exec.Cmd
	startedAt   time.Time
	done        chan struct{}
	finishedAt  time.Time
	exitCode    int
	hasExitCode bool
	killed      bool

	stdinMu     sync.Mutex
	stdin       io.WriteCloser
	stdinClosed bool

	mu sync.Mutex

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
	// Copy only the requested window and enough lookahead to finish a rune,
	// including when the rune wraps around the circular buffer.
	available := len(t.combined) - startIdx
	avail := t.combinedSliceLocked(startIdx, min(available, limit+utf8.UTFMax-1))
	// Keep partial UTF-8 at the writer tail until more bytes arrive. Allow
	// one complete rune when a tiny limit cannot represent even one.
	end := 0
	for end < len(avail) && end < limit {
		if running && !utf8.FullRuneInString(avail[end:]) {
			break
		}
		_, size := utf8.DecodeRuneInString(avail[end:])
		if end > 0 && end+size > limit {
			break
		}
		end += size
	}
	tailTruncated := end < available
	avail = avail[:end]
	nextOffset := effectiveOffset + int64(len(avail))

	return ShellBackgroundOutputChunk{
		TaskID:     t.id,
		TotalBytes: t.totalBytes,
		Chunk:      avail,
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
		used += cap(t.combined)
		t.mu.Unlock()
		if i >= shellHistoryCount || used > shellHistoryBytes {
			delete(r.tasks, t.id)
		}
	}
}

func (r *shellBackgroundRegistry) start(cmd *exec.Cmd, command, workdir string) (*shellBackgroundTask, error) {
	return r.startIn("", cmd, command, workdir)
}

func (r *shellBackgroundRegistry) startIn(session TerminalSession, cmd *exec.Cmd, command, workdir string) (*shellBackgroundTask, error) {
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
		id:               shellBackgroundIDPrefix + uuid.NewString(),
		session:          session,
		seq:              r.seq,
		command:          command,
		workdir:          workdir,
		cmd:              cmd,
		startedAt:        time.Now(),
		done:             make(chan struct{}),
		stdin:            stdinPipe,
		maxRetainedBytes: shellBackgroundMaxRetainedBytes,
	}
	cmd.Stdout = task
	cmd.Stderr = task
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
		close(task.done)
		task.mu.Unlock()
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

func (session TerminalSession) List() []ShellBackgroundTaskSummary {
	r := shellBackground
	r.mu.Lock()
	r.pruneLocked(time.Now())
	tasks := make([]*shellBackgroundTask, 0, len(r.tasks))
	for _, task := range r.tasks {
		if task.session == session {
			tasks = append(tasks, task)
		}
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

// Write serializes stdout and stderr with cursor reads.
func (t *shellBackgroundTask) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.appendCombinedLocked(p)
	return len(p), nil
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

func shellBackgroundStart(ctx context.Context, snapshot *sandbox.Snapshot, session TerminalSession, command, fullCommand, workdir string, env map[string]string) (string, error) {
	var cmd *exec.Cmd
	var err error
	if !sandboxModeCanStartProcess(snapshot) {
		return "", fmt.Errorf("%w: terminal needs an authorized sandbox snapshot", sandbox.ErrModeNotAuthorized)
	}
	release, err := snapshot.RetainProcess()
	if err != nil {
		return "", err
	}
	cmd, err = snapshot.Command(fullCommand, workdir, env)
	if err != nil {
		release()
		return "", err
	}
	scope, _ := ctx.Value(delegateShellKey{}).(*delegateShellScope)
	if scope != nil {
		scope.mu.Lock()
		defer scope.mu.Unlock()
		if scope.closed || scope.ctx.Err() != nil {
			release()
			return "", context.Canceled
		}
	}
	task, err := shellBackground.startIn(session, cmd, command, workdir)
	if err != nil {
		release()
		return "", err
	}
	if scope != nil {
		scope.trackLocked(task)
	}
	if snapshot.Isolated() {
		go func() { <-task.done; release() }()
	}
	return fmt.Sprintf("task_id=%s\nbackground terminal started", task.id), nil
}

// TerminalSession is supplied by the authenticated host or tool execution
// context, never by model arguments. The empty value selects only legacy,
// sessionless tasks, never all sessions.
type TerminalSession string

func (session TerminalSession) task(id string) (*shellBackgroundTask, error) {
	task, err := shellBackground.get(id)
	if err != nil || task.session != session {
		return nil, fmt.Errorf("unknown background terminal task %q", id)
	}
	return task, nil
}

// Watch returns a completion signal and a status accessor bound to this
// exact process. No output is copied and no tool invocation is needed.
func (session TerminalSession) Watch(id string) (<-chan struct{}, func() ShellBackgroundTaskSummary, error) {
	task, err := session.task(id)
	if err != nil {
		return nil, nil, err
	}
	return task.done, task.summary, nil
}

func terminalStatus(t *shellBackgroundTask) string {
	s := t.summary()
	msg := fmt.Sprintf("task_id=%s\nstate=%s\ntotal_bytes=%d", s.TaskID, s.State, s.TotalBytes)
	if s.ExitCode != nil {
		msg += fmt.Sprintf("\nexit_code=%d", *s.ExitCode)
	}
	return msg
}

func killTaskInternal(task *shellBackgroundTask) (wasRunning bool) {
	task.mu.Lock()
	if !task.running() || task.killed {
		task.mu.Unlock()
		<-task.done
		task.closeStdin()
		return false
	}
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

// Sessionless SDK entry points cannot access tasks owned by an Agent session.
func ShellBackgroundList() []ShellBackgroundTaskSummary { return TerminalSession("").List() }
func ShellBackgroundOutput(id string, offset int64, limit int) (ShellBackgroundOutputChunk, error) {
	return TerminalSession("").Output(id, offset, limit)
}
func ShellBackgroundWriteInput(id, input string, eof bool) (int, error) {
	return TerminalSession("").WriteInput(id, input, eof)
}
func ShellBackgroundKill(id string) error { return TerminalSession("").Kill(id) }

func (session TerminalSession) Output(id string, offset int64, limit int) (ShellBackgroundOutputChunk, error) {
	t, err := session.task(id)
	if err != nil {
		return ShellBackgroundOutputChunk{}, err
	}
	return t.readFromOffset(offset, limit), nil
}

func (session TerminalSession) WriteInput(id, input string, eof bool) (int, error) {
	t, err := session.task(id)
	if err != nil {
		return 0, err
	}
	return t.writeStdin(input, eof)
}

func (session TerminalSession) Kill(id string) error {
	t, err := session.task(id)
	if err != nil {
		return err
	}
	if !killTaskInternal(t) {
		return fmt.Errorf("background terminal task %s is not running", id)
	}
	return nil
}

func sessionTerminalHandler(fn func(TerminalSession, context.Context, map[string]any) (string, error)) func(ExecutionContext, map[string]any) (ToolCallResult, error) {
	return func(exec ExecutionContext, args map[string]any) (ToolCallResult, error) {
		ctx := exec.Context
		if ctx == nil {
			ctx = context.Background()
		}
		output, err := fn(TerminalSession(exec.SessionID), ctx, args)
		return ToolCallResult{Output: output}, err
	}
}

func handleShellOutput(args map[string]any) (string, error) {
	return TerminalSession("").handleOutput(context.Background(), args)
}

func (session TerminalSession) handleOutput(ctx context.Context, args map[string]any) (string, error) {
	id, _ := args["task_id"].(string)
	if strings.TrimSpace(id) == "" {
		return "", fmt.Errorf("task_id is required")
	}
	offset, hasOffset := shellInt64Arg(args, "offset")
	limitVal, hasLimit := shellInt64Arg(args, "limit")
	if _, ok := args["offset"]; ok && !hasOffset {
		return "", fmt.Errorf("invalid offset")
	}
	if _, ok := args["limit"]; ok && !hasLimit {
		return "", fmt.Errorf("invalid limit")
	}
	if offset < 0 || limitVal < 0 {
		return "", fmt.Errorf("negative terminal offset or limit")
	}
	task, err := session.task(id)
	if err != nil {
		return "", err
	}
	if seconds := shellOutputWaitArg(args); seconds > 0 {
		timer := time.NewTimer(time.Duration(min(seconds, 30)) * time.Second)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-task.done:
		case <-timer.C:
		}
	}
	if !hasOffset && !hasLimit {
		return terminalStatus(task), nil
	}
	if limitVal == 0 {
		limitVal = 1024
	}
	chunk := task.readFromOffset(offset, int(min(limitVal, 4096)))
	return prettyStructuredValue(chunk)
}

func handleShellInput(args map[string]any) (string, error) {
	return TerminalSession("").handleInput(context.Background(), args)
}

func (session TerminalSession) handleInput(ctx context.Context, args map[string]any) (string, error) {
	id, _ := args["task_id"].(string)
	if strings.TrimSpace(id) == "" {
		return "", fmt.Errorf("task_id is required")
	}
	input, _ := args["input"].(string)
	eof := shellBoolArg(args, "eof")
	if input == "" && !eof {
		return "", fmt.Errorf("input or eof=true is required")
	}
	written, err := session.WriteInput(id, input, eof)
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
	return TerminalSession("").handleList(context.Background(), args)
}

func (session TerminalSession) handleList(ctx context.Context, args map[string]any) (string, error) {
	rows := session.List()
	for i := range rows {
		rows[i].Command = ""
		rows[i].Workdir = ""
	}
	return prettyStructuredValue(rows)
}

func handleShellKill(args map[string]any) (string, error) {
	return TerminalSession("").handleKill(context.Background(), args)
}

func (session TerminalSession) handleKill(ctx context.Context, args map[string]any) (string, error) {
	id, _ := args["task_id"].(string)
	if strings.TrimSpace(id) == "" {
		return "", fmt.Errorf("task_id is required")
	}
	task, err := session.task(id)
	if err != nil {
		return "", err
	}
	killTaskInternal(task)
	return terminalStatus(task), nil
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
