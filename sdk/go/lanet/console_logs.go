package lanet

import (
	"bytes"
	"io"
	"log"
	"sync"
)

const (
	consoleLogCapacity   = 2048
	consoleLogBytes      = 2 * 1024 * 1024
	consoleLogLineBytes  = 4096
	consoleLogBatchCount = 64
	consoleLogBatchBytes = 64 * 1024
)

type consoleLogRecord struct {
	ID   uint64 `json:"id"`
	Text string `json:"text"`
}

type consoleLogBatch struct {
	Records    []consoleLogRecord `json:"records"`
	Cursor     uint64             `json:"cursor"`
	Generation uint64             `json:"generation"`
	Reset      bool               `json:"reset"`
	More       bool               `json:"more"`
}

// consoleLogBuffer 固定容量的内存环形日志缓冲（最多 2048 行 / 2 MiB，单行截断 4 KiB）。
// 仅保留进程内最近日志供 Web 控制台查看，不为每个浏览器连接单独堆积历史队列。
type consoleLogBuffer struct {
	mu                sync.Mutex
	records           [consoleLogCapacity]consoleLogRecord
	head, count, size int
	next, generation  uint64
}

var processConsoleLogs = &consoleLogBuffer{generation: 1}
var captureConsoleLogsOnce sync.Once

// CaptureConsoleLogs 将进程标准日志分流写入有界控制台内存缓冲，同时保留原有输出目标
// （stderr、Docker 日志或滚动日志文件）。必须在配置完 log.SetOutput 后、启动节点前调用；
// 清空控制台日志缓冲不会影响原始输出或磁盘日志文件。
func CaptureConsoleLogs() {
	captureConsoleLogsOnce.Do(func() {
		log.SetOutput(consoleLogWriter{destination: log.Writer(), buffer: processConsoleLogs})
	})
}

type consoleLogWriter struct {
	destination io.Writer
	buffer      *consoleLogBuffer
}

func (w consoleLogWriter) Write(p []byte) (int, error) {
	w.buffer.write(p)
	return w.destination.Write(p)
}

func (b *consoleLogBuffer) write(p []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for len(p) > 0 {
		end := bytes.IndexByte(p, '\n')
		if end < 0 {
			end = len(p)
		}
		line := p[:end]
		if len(line) > consoleLogLineBytes {
			line = line[:consoleLogLineBytes]
		}
		text := string(line)
		if end > consoleLogLineBytes {
			text += " [truncated]"
		}
		for b.count > 0 && (b.count == consoleLogCapacity || b.size+len(text) > consoleLogBytes) {
			b.size -= len(b.records[b.head].Text)
			b.records[b.head] = consoleLogRecord{}
			b.head = (b.head + 1) % consoleLogCapacity
			b.count--
		}
		b.next++
		b.records[(b.head+b.count)%consoleLogCapacity] = consoleLogRecord{ID: b.next, Text: text}
		b.count++
		b.size += len(text)
		if end == len(p) {
			break
		}
		p = p[end+1:]
	}
}

func (b *consoleLogBuffer) clear() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.records = [consoleLogCapacity]consoleLogRecord{}
	b.head, b.count, b.size = 0, 0, 0
	b.generation++
}

// recent 复制最近一段可放入控制台快照的日志行（最多 1000 行 / 1 MiB）。
// 仅在持锁期间拷贝字符串切片，把 JSON 编码与网络写入留在锁外执行，避免慢连接拖住日志写入。
func (b *consoleLogBuffer) recent() []string {
	const maxLines, maxBytes = 1000, 1024 * 1024
	b.mu.Lock()
	defer b.mu.Unlock()
	start, size := b.count, 0
	for start > 0 && b.count-start < maxLines {
		text := b.records[(b.head+start-1)%consoleLogCapacity].Text
		if size+len(text)+1 > maxBytes {
			break
		}
		size += len(text) + 1 // Include the newline used to render each line.
		start--
	}
	lines := make([]string, b.count-start)
	for i := range lines {
		lines[i] = b.records[(b.head+start+i)%consoleLogCapacity].Text
	}
	return lines
}

func (b *consoleLogBuffer) batch(cursor, generation uint64) consoleLogBatch {
	b.mu.Lock()
	defer b.mu.Unlock()
	result := consoleLogBatch{Records: make([]consoleLogRecord, 0, consoleLogBatchCount), Cursor: cursor, Generation: b.generation}
	if generation != b.generation || cursor > b.next || (b.count > 0 && cursor < b.records[b.head].ID-1) {
		result.Reset = true
		result.Cursor = 0
		if b.count > 0 {
			result.Cursor = b.records[b.head].ID - 1
		} else {
			result.Cursor = b.next
		}
	}
	size := 0
	for i := 0; i < b.count; i++ {
		record := b.records[(b.head+i)%consoleLogCapacity]
		if record.ID <= result.Cursor {
			continue
		}
		if len(result.Records) == consoleLogBatchCount || size+len(record.Text) > consoleLogBatchBytes {
			result.More = true
			break
		}
		result.Records = append(result.Records, record)
		result.Cursor = record.ID
		size += len(record.Text)
	}
	return result
}
