package tool

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestTaskOutputRingOffsets(t *testing.T) {
	for _, n := range []int{1, 2, 7, 33, 512} {
		task := &shellBackgroundTask{maxRetainedBytes: n, done: make(chan struct{})}
		var full string
		for i := 0; i < 100; i++ {
			data := strings.Repeat(string(rune('a'+i%26)), 1+(i*7)%(n+3))
			task.appendCombinedLocked([]byte(data))
			full += data
			head := max(0, len(full)-n)
			for _, pos := range []int{0, head, max(0, len(full)-2), len(full), len(full) + 1} {
				r := task.readFromOffset(int64(pos), 5)
				start := min(len(full), max(head, pos))
				end := min(len(full), start+5)
				if r.Chunk != full[start:end] || int(r.Offset) != start || int(r.NextOffset) != end || r.Truncated != (pos < head || end < len(full)) {
					t.Fatalf("n=%d step=%d offset=%d got %+v", n, i, pos, r)
				}
			}
		}
	}
}

func TestFinishedShellHistoryBounded(t *testing.T) {
	now := time.Now()
	r := &shellBackgroundRegistry{tasks: map[string]*shellBackgroundTask{}}
	live := &shellBackgroundTask{id: "live", done: make(chan struct{})}
	r.tasks[live.id] = live
	for i := 0; i < 1000; i++ {
		task := &shellBackgroundTask{id: fmt.Sprint(i), seq: i, finishedAt: now, done: make(chan struct{})}
		close(task.done)
		r.tasks[task.id] = task
	}
	r.pruneLocked(now)
	if len(r.tasks) != shellHistoryCount+1 || r.tasks[live.id] != live || r.tasks["999"] == nil || r.tasks["0"] != nil {
		t.Fatal(len(r.tasks))
	}
	// Use a shared backing array to exercise accounting without allocating
	// the entire production budget.
	data := make([]byte, 3<<20)
	for _, x := range r.tasks {
		if x != live {
			x.combined = data
		}
	}
	r.pruneLocked(now)
	if len(r.tasks) != 1+shellHistoryBytes/(3<<20) {
		t.Fatalf("byte cap: %d entries", len(r.tasks))
	}
	r.pruneLocked(now.Add(shellHistoryTTL + time.Second))
	if len(r.tasks) != 1 || r.tasks[live.id] != live {
		t.Fatal("expired task retained or live task evicted")
	}
}
func BenchmarkFullOutputWindow(b *testing.B) {
	t := shellBackgroundTask{}
	t.appendCombinedLocked(make([]byte, 1<<20))
	data := make([]byte, 4096)
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		t.appendCombinedLocked(data)
	}
}

func TestTerminalSessionWrappedRuneWithLiveTail(t *testing.T) {
	task := &shellBackgroundTask{done: make(chan struct{}), maxRetainedBytes: 8}
	task.appendCombinedLocked([]byte("1234567界x"))
	got := task.readFromOffset(7, 1)
	if got.Chunk != "界" || got.NextOffset != 10 || got.TotalBytes != 11 || !got.Truncated {
		t.Fatalf("wrap %+v", got)
	}
	task.appendCombinedLocked([]byte("雪")[:2])
	if got := task.readFromOffset(11, 4); got.Chunk != "" || got.NextOffset != 11 {
		t.Fatalf("partial %+v", got)
	}
	task.appendCombinedLocked([]byte("雪")[2:])
	if got := task.readFromOffset(11, 4); got.Chunk != "雪" || got.NextOffset != 14 {
		t.Fatalf("resumed %+v", got)
	}
}
