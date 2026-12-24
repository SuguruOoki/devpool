package daemon

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/SuguruOoki/devpool/internal/config"
	"github.com/SuguruOoki/devpool/internal/ipc"
	"github.com/SuguruOoki/devpool/internal/redact"
)

const outputHeader = "devpool: filtered job output v1\n"
const maxLine = 8192

type partial struct {
	line      []byte
	skip, pem bool
}

// Protected by run.mu. The foreground stream is delivered independently.
// Incomplete lines never reach replay or disk before filtering.
type outputBuffer struct {
	max     int
	out     bytes.Buffer
	streams [2]partial
	disk    bool
	closed  bool
}

func newOutput(c config.LogConfig) *outputBuffer {
	if c.Mode != "memory" && c.Mode != "redacted" {
		return nil
	}
	return &outputBuffer{max: min(256, max(1, c.MaxKiB)) * 1024, disk: c.Mode == "redacted"}
}

func (b *outputBuffer) write(stream string, data []byte) {
	if b == nil || b.closed {
		return
	}
	x := &b.streams[0]
	if stream == "stderr" {
		x = &b.streams[1]
	}
	for len(data) > 0 {
		n := bytes.IndexByte(data, '\n')
		if n < 0 {
			n = len(data)
		}
		if len(x.line)+n > min(maxLine, b.max-1) {
			x.skip = true
		}
		if !x.skip {
			x.line = append(x.line, data[:n]...)
		}
		if n == len(data) {
			break
		}
		b.emit(x)
		data = data[n+1:]
	}
}

func (b *outputBuffer) emit(x *partial) {
	line := strings.TrimSuffix(string(x.line), "\r")
	if strings.Contains(line, "-----BEGIN ") {
		x.pem = true
	}
	value := redact.Omitted
	if !x.skip && !x.pem {
		value = redact.Line(line)
	}
	if strings.Contains(line, "-----END ") {
		x.pem = false
	}
	clear(x.line)
	x.line = x.line[:0]
	x.skip = false
	for b.out.Len()+len(value)+1 > b.max {
		i := bytes.IndexByte(b.out.Bytes(), '\n')
		if i < 0 {
			b.out.Reset()
			break
		}
		b.out.Next(i + 1)
	}
	b.out.WriteString(value)
	b.out.WriteByte('\n')
}

func (b *outputBuffer) finish() {
	if b == nil || b.closed {
		return
	}
	for i := range b.streams {
		x := &b.streams[i]
		if x.skip || len(x.line) > 0 {
			b.emit(x)
		}
		x.line = nil
	}
	b.closed = true
}

func (b *outputBuffer) snapshot() []byte {
	if b == nil {
		return nil
	}
	return bytes.Clone(b.out.Bytes())
}

func replay(cl *client, id int64, b []byte) {
	for len(b) > 0 {
		n := min(len(b), 32*1024)
		cl.send(ipc.Event{Type: ipc.EvOutput, JobID: id, Stream: "stdout", Data: b[:n:n]})
		b = b[n:]
	}
}

type retainedOutput struct {
	id   int64
	end  time.Time
	data []byte
}

// Protected by d.mu, oldest completion first. Only bounded filtered records
// survive a job. No run, process, token, environment or listener is retained.
func (d *Daemon) keepOutput(id int64, now time.Time, b []byte) {
	c := d.cfg.Logs
	d.trimOutputs(now, c)
	if len(b) == 0 || c.Mode == "off" || c.RetainJobs < 1 {
		return
	}
	d.outputs = append(d.outputs, retainedOutput{id, now, b})
	d.trimOutputs(now, c)
}

func (d *Daemon) trimOutputs(now time.Time, c config.LogConfig) {
	for len(d.outputs) > 0 && (c.Mode == "off" || len(d.outputs) > c.RetainJobs ||
		now.Sub(d.outputs[0].end) >= time.Duration(c.RetentionHours)*time.Hour) {
		d.outputs[0] = retainedOutput{}
		d.outputs = d.outputs[1:]
	}
}

func (d *Daemon) retained(id int64, path string) []byte {
	d.mu.Lock()
	cfg := d.cfg.Logs
	d.trimOutputs(time.Now(), cfg)
	for _, o := range d.outputs {
		if o.id == id {
			d.mu.Unlock()
			return o.data
		}
	}
	d.mu.Unlock()
	if cfg.Mode != "redacted" || id < 1 || path != d.logPath(id) {
		return nil
	}
	return filteredFile(path, cfg, time.Now())
}

func filteredFile(path string, c config.LogConfig, now time.Time) []byte {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !privateLog(st) || st.Size() > int64(c.MaxKiB)*1024+int64(len(outputHeader)) ||
		now.Sub(st.ModTime()) >= time.Duration(c.RetentionHours)*time.Hour {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(f, st.Size()+1))
	if err != nil || !bytes.HasPrefix(data, []byte(outputHeader)) || int64(len(data)) != st.Size() {
		return nil
	}
	b := newOutput(c)
	if b == nil {
		return nil
	}
	b.write("stdout", data[len(outputHeader):])
	b.finish()
	return b.snapshot()
}

// Caller holds d.mu. Exclusive creation refuses to follow a symlink or
// overwrite an existing file. This function never stores unfiltered bytes.
func (d *Daemon) persistOutput(id int64, data []byte) string {
	if id < 1 || d.cfg.Logs.Mode != "redacted" || len(data) == 0 || len(data) > d.cfg.Logs.MaxKiB*1024 {
		return ""
	}
	path := d.logPath(id)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return ""
	}
	_, err = f.Write(append([]byte(outputHeader), data...))
	if cerr := f.Close(); err != nil || cerr != nil {
		return ""
	}
	return path
}

// Only new, devpool-owned, header-marked replay files with matching database
// records can be automatically expired. Never remove legacy logs here.
func (d *Daemon) expireOutputs(now time.Time) {
	d.outputMu.Lock()
	defer d.outputMu.Unlock()
	d.mu.Lock()
	c := d.cfg.Logs
	d.trimOutputs(now, c)
	d.mu.Unlock()
	if c.RetainJobs < 1 || d.store == nil {
		return
	}
	items := d.ownedOutputs()
	for i, info := range items {
		if i < c.RetainJobs && now.Sub(info.ModTime()) < time.Duration(c.RetentionHours)*time.Hour {
			continue
		}
		d.removeOutput(info, false)
	}
}

// cleanupOutputs uses the same identity checks for explicit cleanup and
// automatic expiry. Old raw logs and unrelated job-* files are not touched.
func (d *Daemon) cleanupOutputs(dry bool, cutoff time.Time, days int) []cleanupItem {
	d.outputMu.Lock()
	defer d.outputMu.Unlock()
	var result []cleanupItem
	for _, info := range d.ownedOutputs() {
		if info.ModTime().After(cutoff) || !d.removeOutput(info, dry) {
			continue
		}
		result = append(result, cleanupItem{Path: filepath.Join(d.paths.Logs, info.Name()), Bytes: info.Size(), Reason: fmt.Sprintf("%d 日より古いフィルター済みのジョブログ", days)})
	}
	return result
}

func privateLog(info os.FileInfo) bool {
	if info == nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 1 && int(st.Uid) == os.Getuid()
}

func (d *Daemon) ownedOutputs() []os.FileInfo {
	if d.store == nil {
		return nil
	}
	if st, err := os.Lstat(d.paths.Logs); err != nil || !st.IsDir() {
		return nil
	}
	ents, err := os.ReadDir(d.paths.Logs)
	if err != nil {
		return nil
	}
	var items []os.FileInfo
	for _, e := range ents {
		if !strings.HasPrefix(e.Name(), "job-") || !strings.HasSuffix(e.Name(), ".filtered.log") {
			continue
		}
		n := strings.TrimSuffix(strings.TrimPrefix(e.Name(), "job-"), ".filtered.log")
		id, err := strconv.ParseInt(n, 10, 64)
		if err != nil || id < 1 || e.Name() != fmt.Sprintf("job-%d.filtered.log", id) {
			continue
		}
		st, err := e.Info()
		if err != nil || !privateLog(st) {
			continue
		}
		r, ok, err := d.store.GetJob(id)
		if err != nil || !ok || !r.State.Terminal() || r.LogPath != d.logPath(id) {
			continue
		}
		items = append(items, st)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].ModTime().Equal(items[j].ModTime()) {
			return items[i].Name() > items[j].Name()
		}
		return items[i].ModTime().After(items[j].ModTime())
	})
	return items
}

func (d *Daemon) removeOutput(info os.FileInfo, dry bool) bool {
	path := filepath.Join(d.paths.Logs, info.Name())
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	st, statErr := f.Stat()
	header, readErr := io.ReadAll(io.LimitReader(f, int64(len(outputHeader))))
	_ = f.Close()
	if statErr != nil || !privateLog(st) || !os.SameFile(st, info) || readErr != nil || string(header) != outputHeader {
		return false
	}
	current, err := os.Lstat(path)
	if err != nil || !privateLog(current) || !os.SameFile(info, current) {
		return false
	}
	return dry || os.Remove(path) == nil
}
